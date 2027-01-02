package guard

import (
	"context"
	"log/slog"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/k8s"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/mem"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/metrics"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/procscan"
)

const (
	// DefaultScanThresholdBytes skips /proc and per-pod cgroup scans when
	// EffectiveAvail is at or above 16 GiB (well above the 10 GiB soft tier),
	// keeping normal idle ticks under 1 ms.
	DefaultScanThresholdBytes uint64 = 16 << 30
)

// Signaller delivers a POSIX signal to a verified container PID.
type Signaller interface {
	Send(pid int, expectedPodUID string, sig policy.Signal) error
}

// Config configures the Guard runtime loop.
type Config struct {
	Interval                        time.Duration
	DryRun                          bool
	ScanThresholdBytes              uint64
	AllowUnmigratedPrimaryInference bool
	Realtime                        bool
	SchedPriority                   int
}

// TickResult captures the observable outcome of a single Guard tick.
type TickResult struct {
	Snapshot      mem.Snapshot
	Decision      policy.Decision
	SignalsSent   int
	SignalErrs    int
	CacheSynced   bool
	ScanSkipped   bool
	SafetyBlocked bool
}

// Guard coordinates memory sensing, local process/cgroup inspection, cached
// Pod metadata, tiered policy evaluation, signalling, and Prometheus metrics.
type Guard struct {
	cfg                 Config
	memReader           *mem.Reader
	scanner             *procscan.Scanner
	podCache            *k8s.Cache
	evaluator           *policy.Evaluator
	signaller           Signaller
	metrics             *metrics.Registry
	logger              *slog.Logger
	nowFn               func() time.Time
	realtimeApplied     atomic.Bool
	safetyBlockedLogged bool
}

// New constructs a Guard with all dependencies wired.
func New(
	cfg Config,
	memReader *mem.Reader,
	scanner *procscan.Scanner,
	podCache *k8s.Cache,
	evaluator *policy.Evaluator,
	signaller Signaller,
	reg *metrics.Registry,
	logger *slog.Logger,
) *Guard {
	if cfg.Interval <= 0 {
		cfg.Interval = 250 * time.Millisecond
	}
	if cfg.ScanThresholdBytes == 0 {
		cfg.ScanThresholdBytes = DefaultScanThresholdBytes
	}
	if evaluator != nil && cfg.ScanThresholdBytes < evaluator.Config().SoftThresholdBytes {
		cfg.ScanThresholdBytes = evaluator.Config().SoftThresholdBytes
	}
	if cfg.SchedPriority == 0 {
		cfg.SchedPriority = 50
	}
	if signaller == nil {
		procRoot := "/proc"
		if scanner != nil && scanner.ProcRoot != "" {
			procRoot = scanner.ProcRoot
		}
		signaller = OSSignaller{ProcRoot: procRoot}
	}
	if reg == nil {
		reg = metrics.NewRegistry()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Guard{
		cfg:       cfg,
		memReader: memReader,
		scanner:   scanner,
		podCache:  podCache,
		evaluator: evaluator,
		signaller: signaller,
		metrics:   reg,
		logger:    logger,
		nowFn:     time.Now,
	}
}

// RealtimeApplied reports whether SCHED_FIFO was successfully applied on the
// pinned guard-loop OS thread.
func (g *Guard) RealtimeApplied() bool {
	return g.realtimeApplied.Load()
}

// Run executes the memory-guard loop at cfg.Interval until ctx is canceled.
// When cfg.Realtime is enabled, the loop goroutine pins itself to an OS thread
// via runtime.LockOSThread() BEFORE applying SCHED_FIFO so realtime scheduling
// governs the actual loop thread.
func (g *Guard) Run(ctx context.Context) {
	if g.cfg.Realtime {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		applied, err := applyRealtimeOnPinnedThread(g.cfg.SchedPriority)
		g.realtimeApplied.Store(applied)
		if err != nil {
			g.logger.Warn("SCHED_FIFO unavailable on pinned guard thread, continuing with default scheduler",
				"error", err.Error(),
				"realtime_applied", false,
			)
		} else {
			g.logger.Info("applied SCHED_FIFO on pinned guard loop thread",
				"sched_priority", g.cfg.SchedPriority,
				"realtime_applied", true,
			)
		}
	} else {
		g.realtimeApplied.Store(false)
		g.logger.Info("guard loop started with default scheduler", "realtime_applied", false)
	}

	ticker := time.NewTicker(g.cfg.Interval)
	defer ticker.Stop()

	_, _ = g.Tick(g.nowFn())

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			_, _ = g.Tick(now)
		}
	}
}

// Tick performs one non-blocking memory sensing and policy evaluation cycle.
func (g *Guard) Tick(now time.Time) (TickResult, error) {
	var res TickResult

	snap, err := g.memReader.Read()
	if err != nil {
		g.metrics.RecordTickError(now, err)
		g.logger.Error("read memory snapshot failed", "error", err.Error())
		return res, err
	}
	res.Snapshot = snap

	pods, synced := g.podCache.Snapshot()
	res.CacheSynced = synced
	g.metrics.RecordTick(now, snap, synced, len(pods))

	if !synced {
		return res, nil
	}

	unmigrated := findUnmigratedPrimaryInference(pods)
	safetyBlocked := !g.cfg.DryRun && !g.cfg.AllowUnmigratedPrimaryInference && unmigrated != nil
	res.SafetyBlocked = safetyBlocked
	if safetyBlocked {
		if !g.safetyBlockedLogged {
			g.safetyBlockedLogged = true
			g.logger.Error("enforcement safety block active: primary inference pod missing inference-primary PriorityClass; staying read-only until migration completes",
				"event", "ENFORCEMENT_SAFETY_BLOCK",
				"pod_namespace", unmigrated.Namespace,
				"pod_name", unmigrated.Name,
				"pod_uid", unmigrated.UID,
				"priority_class", unmigrated.PriorityClassName,
				"required_priority_class", policy.InferencePrimaryClassName,
				"model_label", policy.PrimaryInferenceModelValue,
			)
		}
	} else if g.safetyBlockedLogged {
		g.safetyBlockedLogged = false
		g.logger.Info("enforcement safety block cleared: primary inference pods migrated to inference-primary")
	}

	// Fast idle path: skip /proc and per-pod cgroup walks when headroom is well
	// above the soft shedding threshold, reading only the top-level kubepods
	// WorkingSet so the rolling uncharged-GPU baseline remains warm.
	if snap.EffectiveAvailBytes >= g.cfg.ScanThresholdBytes {
		res.ScanSkipped = true
		kubepodsWS, _ := g.scanner.ReadKubepodsWorkingSet()
		g.evaluator.RecordIdle(now, snap.EffectiveAvailBytes, kubepodsWS)
		return res, nil
	}

	scanRes := g.scanner.Scan()
	candidates := buildCandidates(pods, scanRes)
	decision := g.evaluator.Evaluate(now, snap.EffectiveAvailBytes, scanRes.TotalKubepodsWorkingSet, candidates)
	res.Decision = decision

	if decision.WaitingForExit {
		return res, nil
	}

	if decision.NoEligibleVictim {
		g.logger.Warn("memory pressure sustained with no eligible victim",
			"tier", string(decision.Tier),
			"effective_available_bytes", snap.EffectiveAvailBytes,
			"mem_available_bytes", snap.MemAvailableBytes,
			"parked_bytes", snap.ParkedBytes,
			"psi_some_avg10", snap.PSI.Some.Avg10,
			"psi_full_avg10", snap.PSI.Full.Avg10,
		)
		return res, nil
	}

	if !decision.Action {
		return res, nil
	}

	priorityClass := decision.Victim.PriorityClassName
	if priorityClass == "" {
		priorityClass = "default"
	}

	if safetyBlocked {
		g.logger.Error("refusing to shed in enforcement mode while primary inference pod lacks inference-primary PriorityClass",
			"event", "SHED_BLOCKED_UNMIGRATED_PRIMARY",
			"tier", string(decision.Tier),
			"signal", string(decision.Signal),
			"unmigrated_pod_namespace", unmigrated.Namespace,
			"unmigrated_pod_name", unmigrated.Name,
			"unmigrated_priority_class", unmigrated.PriorityClassName,
			"would_shed_namespace", decision.Victim.Namespace,
			"would_shed_pod", decision.Victim.Name,
			"would_shed_priority_class", priorityClass,
			"effective_available_bytes", snap.EffectiveAvailBytes,
		)
		return res, nil
	}

	mode := "enforce"
	event := "SHED"
	if g.cfg.DryRun {
		mode = "dry_run"
		event = "WOULD_SHED"
		g.evaluator.RecordDryRunShed(now, decision.Tier)
		g.metrics.IncShed(mode, string(decision.Tier), priorityClass)
	} else {
		signaledPIDs := make([]int, 0, len(decision.Victim.ContainerPIDs))
		for _, pid := range decision.Victim.ContainerPIDs {
			if sigErr := g.signaller.Send(pid, decision.Victim.UID, decision.Signal); sigErr != nil {
				res.SignalErrs++
				g.logger.Error("send signal failed",
					"pid", pid,
					"signal", string(decision.Signal),
					"victim_namespace", decision.Victim.Namespace,
					"victim_pod", decision.Victim.Name,
					"victim_uid", decision.Victim.UID,
					"error", sigErr.Error(),
				)
			} else {
				res.SignalsSent++
				signaledPIDs = append(signaledPIDs, pid)
			}
		}
		if len(signaledPIDs) > 0 {
			g.evaluator.CommitShed(now, decision, signaledPIDs...)
			g.metrics.IncShed(mode, string(decision.Tier), priorityClass)
		}
	}

	g.logger.Warn("shedding decision",
		"event", event,
		"mode", mode,
		"tier", string(decision.Tier),
		"signal", string(decision.Signal),
		"victim_namespace", decision.Victim.Namespace,
		"victim_pod", decision.Victim.Name,
		"victim_uid", decision.Victim.UID,
		"priority_class", priorityClass,
		"priority", decision.Victim.Priority,
		"working_set_bytes", decision.Victim.WorkingSetBytes,
		"has_gpu", decision.Victim.HasGPU,
		"uncharged_gpu_pressure", decision.UnchargedGPUPressure,
		"avail_drop_bytes", decision.AvailDropBytes,
		"kubepods_ws_rise_bytes", decision.KubepodsWSRiseBytes,
		"target_pids", decision.Victim.ContainerPIDs,
		"skipped_pause_pids", decision.Victim.PausePIDs,
		"signals_sent", res.SignalsSent,
		"signal_errors", res.SignalErrs,
		"effective_available_bytes", snap.EffectiveAvailBytes,
		"mem_available_bytes", snap.MemAvailableBytes,
		"parked_bytes", snap.ParkedBytes,
		"psi_some_avg10", snap.PSI.Some.Avg10,
		"psi_full_avg10", snap.PSI.Full.Avg10,
		"ranked_candidates", summarizeRanked(decision.Ranked),
	)

	return res, nil
}

func findUnmigratedPrimaryInference(pods map[string]k8s.PodInfo) *k8s.PodInfo {
	for _, p := range pods {
		if p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue
		}
		if p.Labels[policy.InferenceModelLabelKey] == policy.PrimaryInferenceModelValue &&
			p.PriorityClassName != policy.InferencePrimaryClassName {
			copyPod := p
			return &copyPod
		}
	}
	return nil
}

func buildCandidates(pods map[string]k8s.PodInfo, scan procscan.ScanResult) []policy.Candidate {
	candidates := make([]policy.Candidate, 0, len(pods))
	for uid, info := range pods {
		ps, ok := scan.Pods[uid]
		if !ok {
			continue
		}
		candidates = append(candidates, policy.Candidate{
			UID:                info.UID,
			Name:               info.Name,
			Namespace:          info.Namespace,
			Labels:             info.Labels,
			PriorityClassName:  info.PriorityClassName,
			Priority:           info.Priority,
			CreationTimestamp:  info.CreationTimestamp,
			WorkingSetBytes:    ps.WorkingSetBytes,
			MemoryRequestBytes: info.MemoryRequestBytes,
			HasGPU:             ps.HasGPU,
			ContainerPIDs:      ps.ContainerPIDs,
			PausePIDs:          ps.PausePIDs,
		})
	}
	return candidates
}

type rankedSummary struct {
	Namespace       string `json:"namespace"`
	Pod             string `json:"pod"`
	PriorityClass   string `json:"priority_class"`
	Priority        int32  `json:"priority"`
	HasGPU          bool   `json:"has_gpu"`
	WorkingSetBytes uint64 `json:"working_set_bytes"`
}

func summarizeRanked(ranked []policy.Candidate) []rankedSummary {
	limit := min(len(ranked), 5)
	out := make([]rankedSummary, 0, limit)
	for i := 0; i < limit; i++ {
		c := ranked[i]
		pc := c.PriorityClassName
		if pc == "" {
			pc = "default"
		}
		out = append(out, rankedSummary{
			Namespace:       c.Namespace,
			Pod:             c.Name,
			PriorityClass:   pc,
			Priority:        c.Priority,
			HasGPU:          c.HasGPU,
			WorkingSetBytes: c.WorkingSetBytes,
		})
	}
	return out
}
