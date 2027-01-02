package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultHealthStaleThreshold = 90 * time.Second

// PhaseInfo identifies one ComputeReservation's current phase for gauge export.
type PhaseInfo struct {
	Namespace string
	Name      string
	Mode      string
	Phase     string
}

type transitionKey struct {
	mode string
	from string
	to   string
}

type handoffReqKey struct {
	model   string
	mode    string
	outcome string
}

// Registry stores compute-controller Prometheus gauges and counters with zero
// third-party dependencies.
type Registry struct {
	mu                 sync.RWMutex
	dryRun             bool
	activeReservations int
	phaseInfos         []PhaseInfo
	transitions        map[transitionKey]uint64
	restorationBlocked bool
	handoffHeld        map[string]int64
	handoffReqs        map[handoffReqKey]uint64
	preflightChecks    map[string]bool
	reconcileErrors    uint64
	hasReconciled      bool
	lastReconcileOK    bool
	lastReconcileErr   string
	lastReconcileTime  time.Time
	lastReconcileUnix  float64
	staleThreshold     time.Duration
	nowFn              func() time.Time
}

// NewRegistry constructs an initialized Registry.
func NewRegistry(dryRun bool) *Registry {
	return &Registry{
		dryRun:          dryRun,
		transitions:     make(map[transitionKey]uint64),
		handoffHeld:     make(map[string]int64),
		handoffReqs:     make(map[handoffReqKey]uint64),
		preflightChecks: make(map[string]bool),
		staleThreshold:  defaultHealthStaleThreshold,
		nowFn:           time.Now,
	}
}

// SetStaleThreshold configures how long after the last reconcile /healthz stays healthy.
func (r *Registry) SetStaleThreshold(d time.Duration) {
	r.mu.Lock()
	r.staleThreshold = d
	r.mu.Unlock()
}

// SetNowFunc overrides the clock for health staleness tests.
func (r *Registry) SetNowFunc(fn func() time.Time) {
	r.mu.Lock()
	r.nowFn = fn
	r.mu.Unlock()
}

// RecordReconcile updates reservation phase gauges and marks the reconcile loop healthy.
func (r *Registry) RecordReconcile(now time.Time, active int, phases []PhaseInfo, restorationBlocked bool) {
	copied := make([]PhaseInfo, len(phases))
	copy(copied, phases)
	sort.Slice(copied, func(i, j int) bool {
		if copied[i].Namespace != copied[j].Namespace {
			return copied[i].Namespace < copied[j].Namespace
		}
		if copied[i].Name != copied[j].Name {
			return copied[i].Name < copied[j].Name
		}
		if copied[i].Mode != copied[j].Mode {
			return copied[i].Mode < copied[j].Mode
		}
		return copied[i].Phase < copied[j].Phase
	})

	r.mu.Lock()
	r.activeReservations = active
	r.phaseInfos = copied
	r.restorationBlocked = restorationBlocked
	r.hasReconciled = true
	r.lastReconcileOK = true
	r.lastReconcileErr = ""
	r.lastReconcileTime = now
	r.lastReconcileUnix = float64(now.UnixNano()) / 1e9
	r.mu.Unlock()
}

// TouchHeartbeat refreshes the reconcile loop liveness timestamp without
// modifying reconcile success state (used before and after slow probes).
func (r *Registry) TouchHeartbeat(now time.Time) {
	r.mu.Lock()
	if now.After(r.lastReconcileTime) {
		r.lastReconcileTime = now
		r.lastReconcileUnix = float64(now.UnixNano()) / 1e9
	}
	r.mu.Unlock()
}

// SetPreflightStatus records the outcome of a read-only dry-run preflight check.
func (r *Registry) SetPreflightStatus(check string, ok bool) {
	r.mu.Lock()
	r.preflightChecks[check] = ok
	r.mu.Unlock()
}

// RecordReconcileError increments reconcile error counters while keeping the
// reconcile loop heartbeat fresh; transient API blips do not flip /readyz off
// Service endpoints once initial reconciliation has succeeded.
func (r *Registry) RecordReconcileError(now time.Time, err error) {
	r.mu.Lock()
	r.reconcileErrors++
	r.lastReconcileOK = false
	if err != nil {
		r.lastReconcileErr = err.Error()
	} else {
		r.lastReconcileErr = "reconcile failed"
	}
	r.lastReconcileTime = now
	r.lastReconcileUnix = float64(now.UnixNano()) / 1e9
	r.mu.Unlock()
}

// SetRestorationBlocked updates the restoration lock gauge directly.
func (r *Registry) SetRestorationBlocked(blocked bool) {
	r.mu.Lock()
	r.restorationBlocked = blocked
	r.mu.Unlock()
}

// IncTransition increments compute_controller_transitions_total.
func (r *Registry) IncTransition(mode, from, to string) {
	if from == "" {
		from = "None"
	}
	key := transitionKey{mode: mode, from: from, to: to}
	r.mu.Lock()
	r.transitions[key]++
	r.mu.Unlock()
}

// TransitionCount returns the recorded count for a transition tuple.
func (r *Registry) TransitionCount(mode, from, to string) uint64 {
	if from == "" {
		from = "None"
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.transitions[transitionKey{mode: mode, from: from, to: to}]
}

// AddHandoffHeld adjusts the in-flight held request gauge for model by delta (+1 or -1).
func (r *Registry) AddHandoffHeld(model string, delta int64) {
	r.mu.Lock()
	next := r.handoffHeld[model] + delta
	if next < 0 {
		next = 0
	}
	r.handoffHeld[model] = next
	r.mu.Unlock()
}

// HandoffHeld returns the current held request count for model.
func (r *Registry) HandoffHeld(model string) int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.handoffHeld[model]
}

// IncHandoffRequest increments compute_controller_handoff_requests_total.
func (r *Registry) IncHandoffRequest(model, mode, outcome string) {
	key := handoffReqKey{model: model, mode: mode, outcome: outcome}
	r.mu.Lock()
	r.handoffReqs[key]++
	r.mu.Unlock()
}

// HandoffRequestCount returns the recorded handoff request counter for a label tuple.
func (r *Registry) HandoffRequestCount(model, mode, outcome string) uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.handoffReqs[handoffReqKey{model: model, mode: mode, outcome: outcome}]
}

// Render formats all metrics in standard Prometheus text exposition format (0.0.4).
func (r *Registry) Render() string {
	r.mu.RLock()
	dryRun := r.dryRun
	active := r.activeReservations
	phases := make([]PhaseInfo, len(r.phaseInfos))
	copy(phases, r.phaseInfos)
	restorationBlocked := r.restorationBlocked
	reconcileErrors := r.reconcileErrors
	lastReconcile := r.lastReconcileUnix

	transKeys := make([]transitionKey, 0, len(r.transitions))
	transCounts := make(map[transitionKey]uint64, len(r.transitions))
	for k, v := range r.transitions {
		transKeys = append(transKeys, k)
		transCounts[k] = v
	}

	heldModels := make([]string, 0, len(r.handoffHeld))
	heldCounts := make(map[string]int64, len(r.handoffHeld))
	for k, v := range r.handoffHeld {
		heldModels = append(heldModels, k)
		heldCounts[k] = v
	}

	reqKeys := make([]handoffReqKey, 0, len(r.handoffReqs))
	reqCounts := make(map[handoffReqKey]uint64, len(r.handoffReqs))
	for k, v := range r.handoffReqs {
		reqKeys = append(reqKeys, k)
		reqCounts[k] = v
	}

	preflightKeys := make([]string, 0, len(r.preflightChecks))
	preflightVals := make(map[string]bool, len(r.preflightChecks))
	for k, v := range r.preflightChecks {
		preflightKeys = append(preflightKeys, k)
		preflightVals[k] = v
	}
	r.mu.RUnlock()

	sort.Slice(transKeys, func(i, j int) bool {
		if transKeys[i].mode != transKeys[j].mode {
			return transKeys[i].mode < transKeys[j].mode
		}
		if transKeys[i].from != transKeys[j].from {
			return transKeys[i].from < transKeys[j].from
		}
		return transKeys[i].to < transKeys[j].to
	})
	sort.Strings(heldModels)
	sort.Strings(preflightKeys)
	sort.Slice(reqKeys, func(i, j int) bool {
		if reqKeys[i].model != reqKeys[j].model {
			return reqKeys[i].model < reqKeys[j].model
		}
		if reqKeys[i].mode != reqKeys[j].mode {
			return reqKeys[i].mode < reqKeys[j].mode
		}
		return reqKeys[i].outcome < reqKeys[j].outcome
	})

	dryRunVal := 0
	if dryRun {
		dryRunVal = 1
	}
	blockedVal := 0
	if restorationBlocked {
		blockedVal = 1
	}

	var b strings.Builder
	b.Grow(1536)

	b.WriteString("# HELP compute_controller_active_reservations Number of ComputeReservations currently holding or transitioning Spark targets.\n")
	b.WriteString("# TYPE compute_controller_active_reservations gauge\n")
	fmt.Fprintf(&b, "compute_controller_active_reservations %d\n", active)

	b.WriteString("# HELP compute_controller_phase_info Current phase of each ComputeReservation (1 for active phase).\n")
	b.WriteString("# TYPE compute_controller_phase_info gauge\n")
	for _, p := range phases {
		fmt.Fprintf(&b, "compute_controller_phase_info{namespace=%q,name=%q,mode=%q,phase=%q} 1\n",
			p.Namespace, p.Name, p.Mode, p.Phase)
	}

	b.WriteString("# HELP compute_controller_transitions_total Total ComputeReservation state transitions by mode, source phase, and destination phase.\n")
	b.WriteString("# TYPE compute_controller_transitions_total counter\n")
	for _, k := range transKeys {
		fmt.Fprintf(&b, "compute_controller_transitions_total{mode=%q,from=%q,to=%q} %d\n",
			k.mode, k.from, k.to, transCounts[k])
	}

	b.WriteString("# HELP compute_controller_restoration_blocked Whether new reservation admissions are fail-closed blocked pending GLM restoration verification (1 or 0).\n")
	b.WriteString("# TYPE compute_controller_restoration_blocked gauge\n")
	fmt.Fprintf(&b, "compute_controller_restoration_blocked %d\n", blockedVal)

	b.WriteString("# HELP compute_controller_handoff_held_requests Number of inference requests currently held pre-dispatch in the embedded transition holder.\n")
	b.WriteString("# TYPE compute_controller_handoff_held_requests gauge\n")
	for _, m := range heldModels {
		fmt.Fprintf(&b, "compute_controller_handoff_held_requests{model=%q} %d\n", m, heldCounts[m])
	}

	b.WriteString("# HELP compute_controller_handoff_requests_total Total inference requests processed by the embedded transition holder / refusal responder.\n")
	b.WriteString("# TYPE compute_controller_handoff_requests_total counter\n")
	for _, k := range reqKeys {
		fmt.Fprintf(&b, "compute_controller_handoff_requests_total{model=%q,mode=%q,outcome=%q} %d\n",
			k.model, k.mode, k.outcome, reqCounts[k])
	}

	b.WriteString("# HELP compute_controller_dry_run Whether compute-controller is running in non-mutating dry-run mode (1 or 0).\n")
	b.WriteString("# TYPE compute_controller_dry_run gauge\n")
	fmt.Fprintf(&b, "compute_controller_dry_run %d\n", dryRunVal)

	b.WriteString("# HELP compute_controller_last_reconcile_timestamp_seconds Unix timestamp of the last reconcile attempt.\n")
	b.WriteString("# TYPE compute_controller_last_reconcile_timestamp_seconds gauge\n")
	fmt.Fprintf(&b, "compute_controller_last_reconcile_timestamp_seconds %s\n", strconv.FormatFloat(lastReconcile, 'f', 3, 64))

	b.WriteString("# HELP compute_controller_reconcile_errors_total Total reconcile loop errors.\n")
	b.WriteString("# TYPE compute_controller_reconcile_errors_total counter\n")
	fmt.Fprintf(&b, "compute_controller_reconcile_errors_total %d\n", reconcileErrors)

	if len(preflightKeys) > 0 {
		b.WriteString("# HELP compute_controller_preflight_ok Read-only dry-run preflight check status (1=ok, 0=failed).\n")
		b.WriteString("# TYPE compute_controller_preflight_ok gauge\n")
		for _, k := range preflightKeys {
			v := 0
			if preflightVals[k] {
				v = 1
			}
			fmt.Fprintf(&b, "compute_controller_preflight_ok{check=%q} %d\n", k, v)
		}
	}

	return b.String()
}

// MetricsHandler serves Prometheus metrics on /metrics.
func (r *Registry) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(r.Render()))
	})
	return mux
}

// HealthHandler serves /healthz and /readyz probes.
func (r *Registry) HealthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		ok, reason := r.healthStatus()
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(reason + "\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		ok, reason := r.readyStatus()
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(reason + "\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func (r *Registry) healthStatus() (bool, string) {
	r.mu.RLock()
	hasReconciled := r.hasReconciled
	lastTime := r.lastReconcileTime
	stale := r.staleThreshold
	nowFn := r.nowFn
	r.mu.RUnlock()

	if !hasReconciled {
		// Process is alive during initial startup; /readyz stays 503 until the
		// first reconcile completes, while /healthz only trips if the loop wedges
		// after starting or errors continuously beyond the stale threshold.
		if !lastTime.IsZero() && nowFn().Sub(lastTime) > stale {
			return false, "not healthy: reconcile loop stale"
		}
		return true, "ok"
	}
	if nowFn().Sub(lastTime) > stale {
		return false, "not healthy: reconcile loop stale"
	}
	return true, "ok"
}

func (r *Registry) readyStatus() (bool, string) {
	r.mu.RLock()
	hasReconciled := r.hasReconciled
	lastTime := r.lastReconcileTime
	stale := r.staleThreshold
	nowFn := r.nowFn
	r.mu.RUnlock()

	if !hasReconciled {
		return false, "not ready: initial reconcile not completed"
	}
	if nowFn().Sub(lastTime) > stale {
		return false, "not ready: reconcile loop stale"
	}
	return true, "ok"
}
