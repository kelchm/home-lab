package reconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/handoff"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/metrics"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

const (
	StopPolicyHold = "Hold"
	StopPolicyNone = "None"

	ControllerAppLabelKey   = "app.kubernetes.io/name"
	ControllerAppLabelValue = "compute-controller"
)

// Clock supplies timestamps to make the state machine deterministic in tests.
type Clock interface {
	Now() time.Time
}

// RealClock uses time.Now().
type RealClock struct{}

// Now returns the current UTC time.
func (RealClock) Now() time.Time { return time.Now().UTC() }

// PodSummary is the minimal pod metadata required for release verification and
// expired borrower eviction.
type PodSummary struct {
	Namespace         string
	Name              string
	NodeName          string
	Phase             string
	Labels            map[string]string
	DeletionTimestamp *time.Time
}

// ClusterClient abstracts Kubernetes API interactions for testability.
type ClusterClient interface {
	ListReservations(ctx context.Context, namespace string) ([]types.ComputeReservation, error)
	UpdateReservation(ctx context.Context, cr *types.ComputeReservation) (*types.ComputeReservation, error)
	UpdateReservationStatus(ctx context.Context, cr *types.ComputeReservation) (*types.ComputeReservation, error)

	GetDeploymentReplicas(ctx context.Context, namespace, name string) (desired int32, ready int32, err error)
	ScaleDeployment(ctx context.Context, namespace, name string, replicas int32) error

	GetLeaderWorkerSetReplicas(ctx context.Context, namespace, name string) (desired int32, ready int32, err error)
	ScaleLeaderWorkerSet(ctx context.Context, namespace, name string, replicas int32) error

	ListPodsOnNodes(ctx context.Context, namespaces []string, nodeNames []string) ([]PodSummary, error)
	DeletePod(ctx context.Context, namespace, name string) error

	GetClusterQueueStopPolicy(ctx context.Context, name string) (string, error)
	SetClusterQueueStopPolicy(ctx context.Context, name string, stopPolicy string) error
}

// MetricsClient scrapes TensorFold and spark-memguard Prometheus endpoints.
type MetricsClient interface {
	GetInferenceRequestsRunning(ctx context.Context, model string) (int, error)
	GetEffectiveAvailableBytes(ctx context.Context, target string) (int64, error)
}

// InferenceProbe performs real non-cached generation smoke checks after restoration.
type InferenceProbe interface {
	SmokeTest(ctx context.Context, model string) error
}

// HandoffController manages in-memory pre-dispatch Hold/Refuse/PassThrough states.
type HandoffController interface {
	SetState(model string, state handoff.ModelState)
	GetState(model string) handoff.ModelState
}

// Config holds reconciler settings.
type Config struct {
	Namespace          string
	InferenceNamespace string
	BorrowerNamespaces []string
	GlimmerDeployment  string
	GLMLWS             string
	ResidualQueue      string
	ExclusiveQueue     string
	DryRun             bool
	AllowGLMShrink     bool
	GlimmerHoldTTL     time.Duration
}

// DefaultConfig returns production defaults aligned with k8s-prod manifests.
func DefaultConfig() Config {
	return Config{
		Namespace:          "compute",
		InferenceNamespace: "inference",
		BorrowerNamespaces: []string{"compute", "build-jobs"},
		GlimmerDeployment:  "glimmer15-mia",
		GLMLWS:             "glm53-native-tp2",
		ResidualQueue:      "spark-residual",
		ExclusiveQueue:     "spark-exclusive",
		DryRun:             true,
		AllowGLMShrink:     false,
		GlimmerHoldTTL:     45 * time.Second,
	}
}

// Reconciler executes the deterministic 5-gate ComputeReservation state machine.
type Reconciler struct {
	cfg     Config
	cluster ClusterClient
	metrics MetricsClient
	probe   InferenceProbe
	handoff HandoffController
	reg     *metrics.Registry
	clock   Clock
	logger  *slog.Logger

	mu                     sync.RWMutex
	restorationBlocked     bool
	restorationBlockReason string
}

// New constructs a Reconciler.
func New(
	cfg Config,
	cluster ClusterClient,
	metricsClient MetricsClient,
	probe InferenceProbe,
	handoffCtrl HandoffController,
	reg *metrics.Registry,
	clock Clock,
	logger *slog.Logger,
) *Reconciler {
	if cfg.Namespace == "" {
		cfg.Namespace = "compute"
	}
	if cfg.InferenceNamespace == "" {
		cfg.InferenceNamespace = "inference"
	}
	if len(cfg.BorrowerNamespaces) == 0 {
		cfg.BorrowerNamespaces = []string{"compute", "build-jobs"}
	}
	if cfg.GlimmerDeployment == "" {
		cfg.GlimmerDeployment = "glimmer15-mia"
	}
	if cfg.GLMLWS == "" {
		cfg.GLMLWS = "glm53-native-tp2"
	}
	if cfg.ResidualQueue == "" {
		cfg.ResidualQueue = "spark-residual"
	}
	if cfg.ExclusiveQueue == "" {
		cfg.ExclusiveQueue = "spark-exclusive"
	}
	if cfg.GlimmerHoldTTL <= 0 {
		cfg.GlimmerHoldTTL = 45 * time.Second
	}
	if clock == nil {
		clock = RealClock{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Reconciler{
		cfg:     cfg,
		cluster: cluster,
		metrics: metricsClient,
		probe:   probe,
		handoff: handoffCtrl,
		reg:     reg,
		clock:   clock,
		logger:  logger,
	}
}

// RestorationBlocked reports whether new admissions are fail-closed blocked.
func (r *Reconciler) RestorationBlocked() (bool, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.restorationBlocked, r.restorationBlockReason
}

func (r *Reconciler) setRestorationBlocked(blocked bool, reason string) {
	r.mu.Lock()
	r.restorationBlocked = blocked
	r.restorationBlockReason = reason
	r.mu.Unlock()
	if r.reg != nil {
		r.reg.SetRestorationBlocked(blocked)
	}
}

// Run executes ReconcileOnce on interval until ctx is canceled.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil {
		r.logger.Warn("initial reconcile failed", "error", err.Error())
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil {
				r.logger.Warn("reconcile tick failed", "error", err.Error())
			}
		}
	}
}

// ReconcileOnce lists all ComputeReservations in the configured namespace and
// advances each one deterministically through the 5-gate state machine.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	now := r.clock.Now().UTC()
	items, err := r.cluster.ListReservations(ctx, r.cfg.Namespace)
	if err != nil {
		if r.reg != nil {
			r.reg.RecordReconcileError(now, err)
		}
		return fmt.Errorf("list compute reservations: %w", err)
	}

	// Deterministic FIFO order by creation timestamp, then name.
	sort.Slice(items, func(i, j int) bool {
		ti, tj := items[i].Metadata.CreationTimestamp, items[j].Metadata.CreationTimestamp
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return items[i].Metadata.Name < items[j].Metadata.Name
	})

	// Detect persisted Restored=False lock across controller restarts.
	r.syncPersistedRestorationLock(items)

	// If locked and no reservation is currently in PhaseRestoring (for example
	// after a manual cleanup or a failed reservation), check whether GLM health +
	// real-token smoke check now passes so the lock can clear safely.
	if blocked, _ := r.RestorationBlocked(); blocked && !hasPhase(items, types.PhaseRestoring) {
		if err := r.verifyGLMHealthy(ctx); err == nil {
			r.logger.Info("GLM-5.3-Flash health and smoke test passed; clearing RestorationBlocked lock")
			r.setRestorationBlocked(false, "")
		} else {
			r.logger.Warn("RestorationBlocked lock remains active", "error", err.Error())
		}
	}

	// Process active/transitioning reservations first so completions in this
	// pass accurately reflect current target occupancy before evaluating Pending
	// reservations.
	working := make([]*types.ComputeReservation, len(items))
	for i := range items {
		working[i] = items[i].DeepCopy()
	}

	var firstErr error
	for _, cr := range working {
		if cr.IsActiveOrTransitioning() {
			if err := r.reconcileOne(ctx, now, cr, working); err != nil {
				r.logger.Warn("reconcile active reservation error",
					"reservation", cr.Metadata.Name,
					"phase", cr.EffectivePhase(),
					"error", err.Error(),
				)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	}

	for _, cr := range working {
		if !cr.IsActiveOrTransitioning() {
			if err := r.reconcileOne(ctx, now, cr, working); err != nil {
				r.logger.Warn("reconcile reservation error",
					"reservation", cr.Metadata.Name,
					"phase", cr.EffectivePhase(),
					"error", err.Error(),
				)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	}

	// Export phase and occupancy metrics.
	activeCount := 0
	phases := make([]metrics.PhaseInfo, 0, len(working))
	for _, cr := range working {
		phase := cr.EffectivePhase()
		if cr.IsActiveOrTransitioning() {
			activeCount++
		}
		ns := cr.Metadata.Namespace
		if ns == "" {
			ns = r.cfg.Namespace
		}
		phases = append(phases, metrics.PhaseInfo{
			Namespace: ns,
			Name:      cr.Metadata.Name,
			Mode:      cr.Spec.Mode,
			Phase:     phase,
		})
	}
	blocked, _ := r.RestorationBlocked()
	if r.reg != nil {
		if firstErr != nil {
			r.reg.RecordReconcileError(now, firstErr)
		} else {
			r.reg.RecordReconcile(now, activeCount, phases, blocked)
		}
	}

	return firstErr
}

func (r *Reconciler) syncPersistedRestorationLock(items []types.ComputeReservation) {
	for i := range items {
		cond := items[i].Status.FindCondition(types.ConditionRestored)
		if cond != nil && cond.Status == types.ConditionFalse {
			r.setRestorationBlocked(true, fmt.Sprintf("reservation %s restoration failed: %s", items[i].Metadata.Name, cond.Message))
			return
		}
	}
}

func hasPhase(items []types.ComputeReservation, phase string) bool {
	for i := range items {
		if items[i].EffectivePhase() == phase {
			return true
		}
	}
	return false
}

func (r *Reconciler) reconcileOne(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	phase := cr.EffectivePhase()

	if cr.IsTerminal() {
		// Safety net: if a terminal reservation somehow still carries our finalizer
		// without Restored=False, clean it up so deletion does not hang.
		if cr.HasFinalizer(types.FinalizerName) {
			cond := cr.Status.FindCondition(types.ConditionRestored)
			if cond == nil || cond.Status != types.ConditionFalse {
				return r.removeFinalizer(ctx, cr)
			}
		}
		return nil
	}

	switch phase {
	case types.PhasePending:
		return r.reconcilePending(ctx, now, cr, all)
	case types.PhaseDraining:
		return r.reconcileDraining(ctx, now, cr, all)
	case types.PhaseVerifyingRelease:
		return r.reconcileVerifyingRelease(ctx, now, cr, all)
	case types.PhaseActive:
		return r.reconcileActive(ctx, now, cr, all)
	case types.PhaseRestoring:
		return r.reconcileRestoring(ctx, now, cr, all)
	default:
		return fmt.Errorf("unknown reservation phase %q on %s", phase, cr.Metadata.Name)
	}
}

// Gate 1: Validation, glm-shrink gate, fail-closed restoration lock, mutual exclusion,
// finalizer stamping, and expiresAt calculation.
func (r *Reconciler) reconcilePending(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	// If deleted or canceled before admission, never touch cluster resources.
	if cr.Metadata.DeletionTimestamp != nil || cr.Spec.Canceled {
		if cr.HasFinalizer(types.FinalizerName) {
			if err := r.removeFinalizer(ctx, cr); err != nil {
				return err
			}
		}
		if cr.Metadata.DeletionTimestamp == nil {
			return r.transitionStatus(ctx, now, cr, types.PhaseCompleted, "canceled before admission",
				types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "Canceled", Message: "reservation canceled before admission"})
		}
		return nil
	}

	// Explicit glm-shrink qualification gate.
	if cr.Spec.Mode == types.ModeGLMShrink && !r.cfg.AllowGLMShrink {
		msg := "1-Spark standby GLM is not yet hardware-qualified; use mode=glm-off or qualify standby per docs/compute/inference-elasticity.md"
		return r.transitionStatus(ctx, now, cr, types.PhaseFailed, msg,
			types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "GLMShrinkNotQualified", Message: msg})
	}

	// Defense-in-depth spec validation.
	if err := types.ValidateSpec(cr.Spec); err != nil {
		return r.transitionStatus(ctx, now, cr, types.PhaseFailed, err.Error(),
			types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "InvalidSpec", Message: err.Error()})
	}

	ttl, _ := types.ParseTTL(cr.Spec.TTL)
	baseTime := cr.Metadata.CreationTimestamp
	if baseTime.IsZero() {
		baseTime = now
	}
	expiresAt := baseTime.Add(ttl).UTC()
	if !now.Before(expiresAt) {
		msg := fmt.Sprintf("reservation TTL (%s) expired before admission", ttl)
		cr.Status.ExpiresAt = &expiresAt
		return r.transitionStatus(ctx, now, cr, types.PhaseExpired, msg,
			types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "ExpiredWhilePending", Message: msg})
	}

	// Fail-closed restoration lock: refuse all new admissions until GLM smoke test passes.
	if blocked, reason := r.RestorationBlocked(); blocked {
		msg := "admission refused: fail-closed RestorationBlocked active pending GLM-5.3-Flash health and real-token smoke test"
		if reason != "" {
			msg += " (" + reason + ")"
		}
		return r.updatePendingCondition(ctx, now, cr, "RestorationBlocked", msg)
	}

	// Mutual exclusion: reject overlapping targets while another reservation is active/transitioning.
	for _, other := range all {
		if other.Metadata.Name == cr.Metadata.Name {
			continue
		}
		if !other.IsActiveOrTransitioning() {
			continue
		}
		if types.TargetsOverlap(cr.Spec.Targets, other.Spec.Targets) {
			msg := fmt.Sprintf("waiting for overlapping reservation %s (phase=%s) to complete and restore",
				other.Metadata.Name, other.EffectivePhase())
			return r.updatePendingCondition(ctx, now, cr, "TargetBusy", msg)
		}
	}

	// Gate 1 admission: stamp finalizer and expiresAt, transition Pending -> Draining.
	if err := r.ensureFinalizer(ctx, cr); err != nil {
		return err
	}
	cr.Status.ExpiresAt = &expiresAt
	msg := fmt.Sprintf("admitted reservation %s (mode=%s, expires=%s)", cr.Metadata.Name, cr.Spec.Mode, expiresAt.Format(time.RFC3339))
	if err := r.transitionStatus(ctx, now, cr, types.PhaseDraining, msg,
		types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "Draining", Message: msg},
		types.Condition{Type: types.ConditionDrained, Status: types.ConditionFalse, Reason: "Draining", Message: "waiting for gateway notice and in-flight drain"},
	); err != nil {
		return err
	}

	// In dry-run mode, do not immediately chain mutations; log planned Gate 2/3 evaluation cleanly.
	if r.cfg.DryRun {
		return nil
	}

	// Immediately apply Gate 2 gateway notice on admission so callers see the
	// transition state without waiting for the next poll interval.
	r.applyGatewayNotice(cr, types.PhaseDraining)
	return nil
}

// Gate 2 (Gateway Notice) + Gate 3 (Drain & Teardown).
func (r *Reconciler) reconcileDraining(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	if r.shouldRestore(now, cr) {
		return r.enterRestoring(ctx, now, cr, all)
	}

	// Gate 2: ensure gateway notice is active (idempotent across controller restarts).
	r.applyGatewayNotice(cr, types.PhaseDraining)

	// Quiet mode only holds spark-residual without touching inference.
	if cr.Spec.Mode == types.ModeQuiet {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, StopPolicyHold); err != nil {
			return err
		}
		activeSince := now
		cr.Status.ActiveSince = &activeSince
		msg := "quiet reservation active; spark-residual held, inference untouched"
		return r.transitionStatus(ctx, now, cr, types.PhaseActive, msg,
			types.Condition{Type: types.ConditionDrained, Status: types.ConditionTrue, Reason: "QuietModeNoInferenceDrain", Message: "quiet mode does not drain inference"},
			types.Condition{Type: types.ConditionReleased, Status: types.ConditionTrue, Reason: "QuietModeNoMemoryRelease", Message: "quiet mode does not release inference memory"},
			types.Condition{Type: types.ConditionReady, Status: types.ConditionTrue, Reason: "ReservationActive", Message: msg},
		)
	}

	// For inference-disrupting modes that target spark-1 (glm-off, glm-shrink, or
	// glimmer-off spanning spark-1), hold spark-residual immediately so no new
	// residual jobs admit during drain.
	if r.requiresResidualHold(cr) {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, StopPolicyHold); err != nil {
			return err
		}
	}

	// Determine drain deadline.
	drainTimeout, err := types.ParseDrainTimeout(cr.Spec.DrainTimeout)
	if err != nil {
		drainTimeout = types.DefaultDrainTimeout
	}
	drainStart := cr.Metadata.CreationTimestamp
	if cond := cr.Status.FindCondition(types.ConditionDrained); cond != nil && !cond.LastTransitionTime.IsZero() {
		drainStart = cond.LastTransitionTime
	}
	if drainStart.IsZero() {
		drainStart = now
	}

	// Inspect current desired replicas so we save pre-reservation replica counts
	// before scaling down and skip scraping models already at 0 replicas.
	glimmerDesired, glimmerReady, err := r.inspectGlimmer(ctx, cr)
	if err != nil {
		return err
	}
	glmDesired, glmReady, err := r.inspectGLM(ctx, cr)
	if err != nil {
		return err
	}
	// Record pre-reservation replica counts immediately so restoration knows the
	// exact baseline even if canceled or deleted while draining.
	r.recordSavedReplicas(cr, glimmerDesired, glmDesired)

	// Gate 3a: check TensorFold /metrics requests_running == 0 for every live target model.
	modelsToCheck := r.modelsToDrain(cr, glimmerDesired, glimmerReady, glmDesired, glmReady)
	for _, model := range modelsToCheck {
		running, scrapeErr := r.metrics.GetInferenceRequestsRunning(ctx, model)
		if scrapeErr != nil || running > 0 {
			reasonDetail := ""
			if scrapeErr != nil {
				reasonDetail = fmt.Sprintf("unable to verify %s requests_running: %v", model, scrapeErr)
			} else {
				reasonDetail = fmt.Sprintf("%s still has %d active in-flight requests", model, running)
			}

			if now.Sub(drainStart) >= drainTimeout {
				// Drain timeout: fail cleanly, revert gateway notice, NEVER force-kill active streams!
				return r.abortDrainTimeout(ctx, now, cr, all, reasonDetail)
			}

			return r.updateStatusOnly(ctx, now, cr, fmt.Sprintf("draining: %s", reasonDetail),
				types.Condition{Type: types.ConditionDrained, Status: types.ConditionFalse, Reason: "WaitingForInFlightRequests", Message: reasonDetail})
		}
	}

	// Gate 3b: scale down target inference workloads cleanly (1 -> 0).
	if cr.Spec.Mode == types.ModeGlimmerOff || cr.Spec.Mode == types.ModeGLMOff {
		if glimmerDesired > 0 {
			if err := r.scaleDeployment(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment, 0); err != nil {
				return err
			}
		}
	}
	if cr.Spec.Mode == types.ModeGLMOff {
		if glmDesired > 0 {
			if err := r.scaleLeaderWorkerSet(ctx, r.cfg.InferenceNamespace, r.cfg.GLMLWS, 0); err != nil {
				return err
			}
		}
	}

	msg := "in-flight requests drained and target inference workloads scaled to 0; verifying physical memory release"
	return r.transitionStatus(ctx, now, cr, types.PhaseVerifyingRelease, msg,
		types.Condition{Type: types.ConditionDrained, Status: types.ConditionTrue, Reason: "InferenceDrained", Message: msg},
		types.Condition{Type: types.ConditionReleased, Status: types.ConditionFalse, Reason: "VerifyingRelease", Message: "waiting for inference pods to terminate and unified memory to return"},
	)
}

// Gate 4: Verify 0 target inference pods AND spark-memguard effective available
// bytes >= target threshold BEFORE unholding spark-exclusive (while holding spark-residual).
func (r *Reconciler) reconcileVerifyingRelease(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	if r.shouldRestore(now, cr) {
		return r.enterRestoring(ctx, now, cr, all)
	}

	r.applyGatewayNotice(cr, types.PhaseVerifyingRelease)

	// Verify target inference pods are 0.
	targetNodes := targetNodeNames(cr.Spec.Targets)
	infPods, err := r.cluster.ListPodsOnNodes(ctx, []string{r.cfg.InferenceNamespace}, targetNodes)
	if err != nil {
		return fmt.Errorf("list inference pods: %w", err)
	}
	remaining := countTargetInferencePods(cr.Spec.Mode, infPods)
	if remaining > 0 {
		msg := fmt.Sprintf("waiting for %d target inference pod(s) to terminate before checking memory release", remaining)
		return r.updateStatusOnly(ctx, now, cr, msg,
			types.Condition{Type: types.ConditionReleased, Status: types.ConditionFalse, Reason: "WaitingForPodTermination", Message: msg})
	}

	// Query spark-memguard effective_available_bytes on every target Spark.
	threshold := cr.Spec.EffectiveMinAvailableBytes()
	var minObserved int64 = -1
	for _, target := range cr.Spec.Targets {
		avail, err := r.metrics.GetEffectiveAvailableBytes(ctx, target)
		if err != nil {
			msg := fmt.Sprintf("waiting for spark-memguard effective_available_bytes on %s: %v", target, err)
			return r.updateStatusOnly(ctx, now, cr, msg,
				types.Condition{Type: types.ConditionReleased, Status: types.ConditionFalse, Reason: "MemguardScrapeFailed", Message: msg})
		}
		if minObserved < 0 || avail < minObserved {
			minObserved = avail
		}
		if avail < threshold {
			msg := fmt.Sprintf("waiting for physical memory release on %s: effective_available=%d bytes < threshold=%d bytes",
				target, avail, threshold)
			return r.updateStatusOnly(ctx, now, cr, msg,
				types.Condition{Type: types.ConditionReleased, Status: types.ConditionFalse, Reason: "WaitingForMemoryRelease", Message: msg})
		}
	}
	if minObserved < 0 {
		minObserved = 0
	}

	// Kueue quota switch (for glm-off): ALWAYS hold spark-residual BEFORE
	// unholding spark-exclusive so 28 GiB + 96 GiB can never double-book (#2195).
	if cr.Spec.Mode == types.ModeGLMOff {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, StopPolicyHold); err != nil {
			return err
		}
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ExclusiveQueue, StopPolicyNone); err != nil {
			return err
		}
	}

	// Transition gateway state to Active notice (Refuse for glimmer-off/glm-off).
	r.applyGatewayNotice(cr, types.PhaseActive)

	activeSince := now
	cr.Status.ActiveSince = &activeSince
	cr.Status.ReleasedBytes = minObserved
	msg := fmt.Sprintf("physical memory release verified (%d bytes available across targets); reservation active", minObserved)
	return r.transitionStatus(ctx, now, cr, types.PhaseActive, msg,
		types.Condition{Type: types.ConditionReleased, Status: types.ConditionTrue, Reason: "PhysicalMemoryVerified", Message: msg},
		types.Condition{Type: types.ConditionReady, Status: types.ConditionTrue, Reason: "ReservationActive", Message: msg},
	)
}

// Active phase: enforce gateway notice idempotently and watch TTL / deletion / cancellation.
func (r *Reconciler) reconcileActive(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	if r.shouldRestore(now, cr) {
		return r.enterRestoring(ctx, now, cr, all)
	}
	// Keep in-memory Handoff synchronized across controller restarts.
	r.applyGatewayNotice(cr, types.PhaseActive)
	return nil
}

// Gate 5: Guaranteed Auto-Restoration on Expiry / Deletion / Cancellation.
func (r *Reconciler) reconcileRestoring(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	finalPhase := types.PhaseCompleted
	if r.isExpired(now, cr) && cr.Metadata.DeletionTimestamp == nil && !cr.Spec.Canceled {
		finalPhase = types.PhaseExpired
	}

	// Step 1: Hold spark-exclusive immediately when restoring from glm-off.
	if cr.Spec.Mode == types.ModeGLMOff {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ExclusiveQueue, StopPolicyHold); err != nil {
			return err
		}
	}

	// Keep gateway fenced while restoring (Refuse for glm-off, Hold 45s for glimmer-off).
	r.applyGatewayNotice(cr, types.PhaseRestoring)

	// Step 2: Wait for borrower pods in compute/build-jobs on target Sparks to exit.
	// If the lease TTL has expired, evict remaining borrower pods so GLM restoration
	// is guaranteed and never collides with a 96 GiB exclusive job.
	if cr.Spec.Mode != types.ModeQuiet {
		targetNodes := targetNodeNames(cr.Spec.Targets)
		borrowerPods, err := r.cluster.ListPodsOnNodes(ctx, r.cfg.BorrowerNamespaces, targetNodes)
		if err != nil {
			return fmt.Errorf("list borrower pods: %w", err)
		}
		activeBorrowers := filterActiveBorrowerPods(borrowerPods)
		if len(activeBorrowers) > 0 {
			expired := r.isExpired(now, cr)
			if expired {
				for _, pod := range activeBorrowers {
					if pod.DeletionTimestamp == nil {
						if delErr := r.deletePod(ctx, pod.Namespace, pod.Name); delErr != nil {
							return delErr
						}
					}
				}
			}
			msg := fmt.Sprintf("waiting for %d borrower pod(s) on target Sparks to terminate before restoring inference (evicting=%t)",
				len(activeBorrowers), expired)
			return r.updateStatusOnly(ctx, now, cr, msg,
				types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "WaitingForBorrowers", Message: msg})
		}
	}

	// Step 3: Restore inference workloads and run real non-cached smoke tests.
	switch cr.Spec.Mode {
	case types.ModeQuiet:
		// Quiet mode never disrupted inference.

	case types.ModeGlimmerOff:
		targetGlimmer := r.restoreGlimmerTarget(cr)
		if targetGlimmer > 0 {
			desired, ready, err := r.cluster.GetDeploymentReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment)
			if err != nil {
				return fmt.Errorf("get glimmer deployment: %w", err)
			}
			if desired < targetGlimmer {
				if err := r.scaleDeployment(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment, targetGlimmer); err != nil {
					return err
				}
				msg := fmt.Sprintf("scaling %s back to %d replica(s)", r.cfg.GlimmerDeployment, targetGlimmer)
				return r.updateStatusOnly(ctx, now, cr, msg,
					types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "RestoringGlimmer", Message: msg})
			}
			if ready < targetGlimmer {
				msg := fmt.Sprintf("waiting for %s to become Ready (%d/%d)", r.cfg.GlimmerDeployment, ready, targetGlimmer)
				return r.updateStatusOnly(ctx, now, cr, msg,
					types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "WaitingForGlimmerReady", Message: msg})
			}
			if err := r.probe.SmokeTest(ctx, types.ModelGlimmer); err != nil {
				return r.handleSmokeTestFailure(ctx, now, cr, types.ModelGlimmer, err)
			}
		}

	case types.ModeGLMOff:
		targetGLM := r.restoreGLMTarget(cr)
		if targetGLM > 0 {
			desired, ready, err := r.cluster.GetLeaderWorkerSetReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GLMLWS)
			if err != nil {
				return fmt.Errorf("get GLM LeaderWorkerSet: %w", err)
			}
			if desired < targetGLM {
				if err := r.scaleLeaderWorkerSet(ctx, r.cfg.InferenceNamespace, r.cfg.GLMLWS, targetGLM); err != nil {
					return err
				}
				msg := fmt.Sprintf("scaling %s back to %d replica(s)", r.cfg.GLMLWS, targetGLM)
				return r.updateStatusOnly(ctx, now, cr, msg,
					types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "RestoringGLM", Message: msg})
			}
			if ready < targetGLM {
				msg := fmt.Sprintf("waiting for %s to become Ready (%d/%d)", r.cfg.GLMLWS, ready, targetGLM)
				return r.updateStatusOnly(ctx, now, cr, msg,
					types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "WaitingForGLMReady", Message: msg})
			}
			if err := r.probe.SmokeTest(ctx, types.ModelGLM); err != nil {
				return r.handleSmokeTestFailure(ctx, now, cr, types.ModelGLM, err)
			}
		}

		targetGlimmer := r.restoreGlimmerTarget(cr)
		if targetGlimmer > 0 {
			desired, ready, err := r.cluster.GetDeploymentReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment)
			if err != nil {
				return fmt.Errorf("get glimmer deployment: %w", err)
			}
			if desired < targetGlimmer {
				if err := r.scaleDeployment(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment, targetGlimmer); err != nil {
					return err
				}
				msg := fmt.Sprintf("GLM verified; scaling %s back to %d replica(s)", r.cfg.GlimmerDeployment, targetGlimmer)
				return r.updateStatusOnly(ctx, now, cr, msg,
					types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "RestoringGlimmer", Message: msg})
			}
			if ready < targetGlimmer {
				msg := fmt.Sprintf("GLM verified; waiting for %s to become Ready (%d/%d)", r.cfg.GlimmerDeployment, ready, targetGlimmer)
				return r.updateStatusOnly(ctx, now, cr, msg,
					types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "WaitingForGlimmerReady", Message: msg})
			}
			if err := r.probe.SmokeTest(ctx, types.ModelGlimmer); err != nil {
				return r.handleSmokeTestFailure(ctx, now, cr, types.ModelGlimmer, err)
			}
		}
	}

	// If a prior restoration lock was active and this mode didn't probe GLM directly,
	// ensure GLM health + smoke test passes before clearing the lock.
	if blocked, _ := r.RestorationBlocked(); blocked {
		if cr.Spec.Mode != types.ModeGLMOff {
			if err := r.verifyGLMHealthy(ctx); err != nil {
				return r.handleSmokeTestFailure(ctx, now, cr, types.ModelGLM, err)
			}
		}
		r.setRestorationBlocked(false, "")
	}

	// Step 4: Only AFTER smoke tests pass, restore spark-residual (if no other
	// active reservation still requires it held), restore Handoff to PassThrough,
	// mark Completed/Expired with Restored=True, and remove finalizer.
	if r.requiresResidualHold(cr) && !r.otherReservationHoldsResidual(cr, all) {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, StopPolicyNone); err != nil {
			return err
		}
	}
	r.clearGatewayNotice(cr)

	restoredAt := now
	cr.Status.RestoredAt = &restoredAt
	msg := "inference restored and verified via real-token smoke test"
	if cr.Spec.Mode == types.ModeQuiet {
		msg = "quiet reservation released and spark-residual restored"
	}
	if err := r.transitionStatus(ctx, now, cr, finalPhase, msg,
		types.Condition{Type: types.ConditionRestored, Status: types.ConditionTrue, Reason: "Restored", Message: msg},
		types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: finalPhase, Message: msg},
	); err != nil {
		return err
	}
	return r.removeFinalizer(ctx, cr)
}

func (r *Reconciler) handleSmokeTestFailure(ctx context.Context, now time.Time, cr *types.ComputeReservation, model string, smokeErr error) error {
	msg := fmt.Sprintf("real-token smoke test failed for %s: %v", model, smokeErr)
	r.setRestorationBlocked(true, msg)
	r.logger.Error("restoration smoke test failed; entering fail-closed RestorationBlocked state",
		"reservation", cr.Metadata.Name,
		"model", model,
		"error", smokeErr.Error(),
	)
	return r.updateStatusOnly(ctx, now, cr, msg,
		types.Condition{Type: types.ConditionRestored, Status: types.ConditionFalse, Reason: "SmokeTestFailed", Message: msg},
		types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "RestorationBlocked", Message: msg},
	)
}

func (r *Reconciler) verifyGLMHealthy(ctx context.Context) error {
	desired, ready, err := r.cluster.GetLeaderWorkerSetReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GLMLWS)
	if err != nil {
		return fmt.Errorf("check GLM LeaderWorkerSet health: %w", err)
	}
	if desired < 1 || ready < 1 {
		return fmt.Errorf("GLM LeaderWorkerSet %s not ready (desired=%d, ready=%d)", r.cfg.GLMLWS, desired, ready)
	}
	if err := r.probe.SmokeTest(ctx, types.ModelGLM); err != nil {
		return fmt.Errorf("GLM smoke test failed: %w", err)
	}
	return nil
}

func (r *Reconciler) enterRestoring(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	reason := "Restoring"
	msg := "restoring target inference workloads and queues"
	if cr.Metadata.DeletionTimestamp != nil {
		reason = "Deleting"
		msg = "reservation deleted; restoring target inference workloads and queues"
	} else if cr.Spec.Canceled {
		reason = "Canceled"
		msg = "reservation canceled; restoring target inference workloads and queues"
	} else if r.isExpired(now, cr) {
		reason = "TTLExpired"
		msg = "reservation TTL expired; restoring target inference workloads and queues"
	}
	if err := r.transitionStatus(ctx, now, cr, types.PhaseRestoring, msg,
		types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: reason, Message: msg},
	); err != nil {
		return err
	}
	if r.cfg.DryRun {
		return nil
	}
	return r.reconcileRestoring(ctx, now, cr, all)
}

func (r *Reconciler) abortDrainTimeout(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation, detail string) error {
	r.clearGatewayNotice(cr)
	if r.requiresResidualHold(cr) && !r.otherReservationHoldsResidual(cr, all) {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, StopPolicyNone); err != nil {
			return err
		}
	}
	msg := fmt.Sprintf("drain timed out without force-killing active streams (%s); reverted gateway notice", detail)
	if err := r.transitionStatus(ctx, now, cr, types.PhaseFailed, msg,
		types.Condition{Type: types.ConditionDrained, Status: types.ConditionFalse, Reason: "DrainTimeout", Message: msg},
		types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "DrainTimeout", Message: msg},
	); err != nil {
		return err
	}
	return r.removeFinalizer(ctx, cr)
}

func (r *Reconciler) shouldRestore(now time.Time, cr *types.ComputeReservation) bool {
	if cr.Metadata.DeletionTimestamp != nil || cr.Spec.Canceled {
		return true
	}
	return r.isExpired(now, cr)
}

func (r *Reconciler) isExpired(now time.Time, cr *types.ComputeReservation) bool {
	if cr.Status.ExpiresAt != nil && !cr.Status.ExpiresAt.IsZero() {
		return !now.Before(*cr.Status.ExpiresAt)
	}
	ttl, err := types.ParseTTL(cr.Spec.TTL)
	if err != nil {
		ttl = types.DefaultTTL
	}
	if cr.Metadata.CreationTimestamp.IsZero() {
		return false
	}
	return !now.Before(cr.Metadata.CreationTimestamp.Add(ttl))
}

func (r *Reconciler) requiresResidualHold(cr *types.ComputeReservation) bool {
	switch cr.Spec.Mode {
	case types.ModeQuiet, types.ModeGLMOff, types.ModeGLMShrink:
		return true
	case types.ModeGlimmerOff:
		return slices.Contains(cr.Spec.Targets, types.TargetSpark1)
	default:
		return false
	}
}

func (r *Reconciler) otherReservationHoldsResidual(self *types.ComputeReservation, all []*types.ComputeReservation) bool {
	for _, other := range all {
		if other.Metadata.Name == self.Metadata.Name {
			continue
		}
		if other.IsActiveOrTransitioning() && r.requiresResidualHold(other) {
			return true
		}
	}
	return false
}

func (r *Reconciler) inspectGlimmer(ctx context.Context, cr *types.ComputeReservation) (int32, int32, error) {
	if cr.Spec.Mode != types.ModeGlimmerOff && cr.Spec.Mode != types.ModeGLMOff {
		return 0, 0, nil
	}
	desired, ready, err := r.cluster.GetDeploymentReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment)
	if err != nil {
		return 0, 0, fmt.Errorf("get glimmer deployment replicas: %w", err)
	}
	return desired, ready, nil
}

func (r *Reconciler) inspectGLM(ctx context.Context, cr *types.ComputeReservation) (int32, int32, error) {
	if cr.Spec.Mode != types.ModeGLMOff {
		return 0, 0, nil
	}
	desired, ready, err := r.cluster.GetLeaderWorkerSetReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GLMLWS)
	if err != nil {
		return 0, 0, fmt.Errorf("get GLM LWS replicas: %w", err)
	}
	return desired, ready, nil
}

func (r *Reconciler) modelsToDrain(cr *types.ComputeReservation, glimmerDesired, glimmerReady, glmDesired, glmReady int32) []string {
	var models []string
	if cr.Spec.Mode == types.ModeGLMOff && (glmDesired > 0 || glmReady > 0) {
		models = append(models, types.ModelGLM)
	}
	if (cr.Spec.Mode == types.ModeGlimmerOff || cr.Spec.Mode == types.ModeGLMOff) && (glimmerDesired > 0 || glimmerReady > 0) {
		models = append(models, types.ModelGlimmer)
	}
	return models
}

func (r *Reconciler) recordSavedReplicas(cr *types.ComputeReservation, glimmerDesired, glmDesired int32) {
	if cr.Status.SavedReplicas == nil {
		cr.Status.SavedReplicas = &types.SavedReplicas{}
	}
	if (cr.Spec.Mode == types.ModeGlimmerOff || cr.Spec.Mode == types.ModeGLMOff) && cr.Status.SavedReplicas.Glimmer == nil {
		v := glimmerDesired
		cr.Status.SavedReplicas.Glimmer = &v
	}
	if cr.Spec.Mode == types.ModeGLMOff && cr.Status.SavedReplicas.GLM == nil {
		v := glmDesired
		cr.Status.SavedReplicas.GLM = &v
	}
}

func (r *Reconciler) restoreGlimmerTarget(cr *types.ComputeReservation) int32 {
	if cr.Status.SavedReplicas != nil && cr.Status.SavedReplicas.Glimmer != nil {
		return *cr.Status.SavedReplicas.Glimmer
	}
	return 1
}

func (r *Reconciler) restoreGLMTarget(cr *types.ComputeReservation) int32 {
	if cr.Status.SavedReplicas != nil && cr.Status.SavedReplicas.GLM != nil {
		return *cr.Status.SavedReplicas.GLM
	}
	return 1
}

func (r *Reconciler) applyGatewayNotice(cr *types.ComputeReservation, phase string) {
	if r.handoff == nil {
		return
	}
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned gateway notice",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"mode", cr.Spec.Mode,
			"phase", phase,
		)
		return
	}

	switch cr.Spec.Mode {
	case types.ModeGLMOff:
		st := handoff.ModelState{
			Mode:            handoff.ModeRefuse,
			ReservationName: cr.Metadata.Name,
			ExpiresAt:       cr.Status.ExpiresAt,
			Reason:          cr.Spec.Reason,
		}
		r.handoff.SetState(types.ModelGLM, st)
		r.handoff.SetState(types.ModelGlimmer, st)
	case types.ModeGlimmerOff:
		// Never touch GLM-5.3-Flash!
		mode := handoff.ModeHold
		if phase == types.PhaseActive {
			mode = handoff.ModeRefuse
		}
		r.handoff.SetState(types.ModelGlimmer, handoff.ModelState{
			Mode:            mode,
			ReservationName: cr.Metadata.Name,
			ExpiresAt:       cr.Status.ExpiresAt,
			Reason:          cr.Spec.Reason,
			HoldTTL:         r.cfg.GlimmerHoldTTL,
		})
	case types.ModeQuiet:
		// Quiet mode never touches inference gateway state.
	}
}

func (r *Reconciler) clearGatewayNotice(cr *types.ComputeReservation) {
	if r.handoff == nil {
		return
	}
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned gateway notice clear",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"mode", cr.Spec.Mode,
		)
		return
	}
	pass := handoff.ModelState{Mode: handoff.ModePassThrough}
	switch cr.Spec.Mode {
	case types.ModeGLMOff:
		r.handoff.SetState(types.ModelGLM, pass)
		r.handoff.SetState(types.ModelGlimmer, pass)
	case types.ModeGlimmerOff:
		r.handoff.SetState(types.ModelGlimmer, pass)
	}
}

// Mutation wrappers enforcing strict zero-mutation guarantee in --dry-run=true.

func (r *Reconciler) ensureFinalizer(ctx context.Context, cr *types.ComputeReservation) error {
	if cr.HasFinalizer(types.FinalizerName) {
		return nil
	}
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned finalizer addition",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"finalizer", types.FinalizerName,
		)
		return nil
	}
	cr.AddFinalizer(types.FinalizerName)
	updated, err := r.cluster.UpdateReservation(ctx, cr)
	if err != nil {
		return fmt.Errorf("add finalizer on %s: %w", cr.Metadata.Name, err)
	}
	if updated != nil {
		cr.Metadata.ResourceVersion = updated.Metadata.ResourceVersion
		cr.Metadata.Finalizers = slices.Clone(updated.Metadata.Finalizers)
	}
	return nil
}

func (r *Reconciler) removeFinalizer(ctx context.Context, cr *types.ComputeReservation) error {
	if !cr.HasFinalizer(types.FinalizerName) {
		return nil
	}
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned finalizer removal",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"finalizer", types.FinalizerName,
		)
		return nil
	}
	cr.RemoveFinalizer(types.FinalizerName)
	updated, err := r.cluster.UpdateReservation(ctx, cr)
	if err != nil {
		return fmt.Errorf("remove finalizer on %s: %w", cr.Metadata.Name, err)
	}
	if updated != nil {
		cr.Metadata.ResourceVersion = updated.Metadata.ResourceVersion
		cr.Metadata.Finalizers = slices.Clone(updated.Metadata.Finalizers)
	}
	return nil
}

func (r *Reconciler) transitionStatus(ctx context.Context, now time.Time, cr *types.ComputeReservation, nextPhase, msg string, conds ...types.Condition) error {
	fromPhase := cr.EffectivePhase()
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned phase transition",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"mode", cr.Spec.Mode,
			"from", fromPhase,
			"to", nextPhase,
			"message", msg,
		)
		if r.reg != nil && fromPhase != nextPhase {
			r.reg.IncTransition(cr.Spec.Mode, fromPhase, nextPhase)
		}
		return nil
	}

	cr.Status.Phase = nextPhase
	cr.Status.ObservedGeneration = cr.Metadata.Generation
	cr.Status.Message = msg
	for _, c := range conds {
		c.ObservedGeneration = cr.Metadata.Generation
		if c.LastTransitionTime.IsZero() {
			c.LastTransitionTime = now
		}
		cr.Status.SetCondition(c)
	}

	updated, err := r.cluster.UpdateReservationStatus(ctx, cr)
	if err != nil {
		return fmt.Errorf("update status %s (%s -> %s): %w", cr.Metadata.Name, fromPhase, nextPhase, err)
	}
	if updated != nil {
		cr.Metadata.ResourceVersion = updated.Metadata.ResourceVersion
		cr.Status = updated.Status
	}
	if r.reg != nil && fromPhase != nextPhase {
		r.reg.IncTransition(cr.Spec.Mode, fromPhase, nextPhase)
	}
	r.logger.Info("reservation phase transition",
		"reservation", cr.Metadata.Name,
		"mode", cr.Spec.Mode,
		"from", fromPhase,
		"to", nextPhase,
		"message", msg,
	)
	return nil
}

func (r *Reconciler) updatePendingCondition(ctx context.Context, now time.Time, cr *types.ComputeReservation, reason, msg string) error {
	cond := types.Condition{
		Type:               types.ConditionReady,
		Status:             types.ConditionFalse,
		ObservedGeneration: cr.Metadata.Generation,
		LastTransitionTime: now,
		Reason:             reason,
		Message:            msg,
	}
	return r.updateStatusOnly(ctx, now, cr, msg, cond)
}

func (r *Reconciler) updateStatusOnly(ctx context.Context, now time.Time, cr *types.ComputeReservation, msg string, conds ...types.Condition) error {
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned status update",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"phase", cr.EffectivePhase(),
			"message", msg,
		)
		return nil
	}
	changed := cr.Status.Message != msg || cr.Status.Phase == "" || cr.Status.ObservedGeneration != cr.Metadata.Generation
	if cr.Status.Phase == "" {
		cr.Status.Phase = types.PhasePending
	}
	cr.Status.ObservedGeneration = cr.Metadata.Generation
	cr.Status.Message = msg
	for _, c := range conds {
		existing := cr.Status.FindCondition(c.Type)
		if existing == nil || existing.Status != c.Status || existing.Reason != c.Reason || existing.Message != c.Message {
			changed = true
		}
		c.ObservedGeneration = cr.Metadata.Generation
		if c.LastTransitionTime.IsZero() {
			c.LastTransitionTime = now
		}
		cr.Status.SetCondition(c)
	}
	if !changed {
		return nil
	}
	updated, err := r.cluster.UpdateReservationStatus(ctx, cr)
	if err != nil {
		return fmt.Errorf("update status on %s: %w", cr.Metadata.Name, err)
	}
	if updated != nil {
		cr.Metadata.ResourceVersion = updated.Metadata.ResourceVersion
		cr.Status = updated.Status
	}
	return nil
}

func (r *Reconciler) scaleDeployment(ctx context.Context, namespace, name string, replicas int32) error {
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned Deployment scale",
			"dry_run", true,
			"namespace", namespace,
			"deployment", name,
			"replicas", replicas,
		)
		return nil
	}
	if err := r.cluster.ScaleDeployment(ctx, namespace, name, replicas); err != nil {
		return fmt.Errorf("scale deployment %s/%s to %d: %w", namespace, name, replicas, err)
	}
	return nil
}

func (r *Reconciler) scaleLeaderWorkerSet(ctx context.Context, namespace, name string, replicas int32) error {
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned LeaderWorkerSet scale",
			"dry_run", true,
			"namespace", namespace,
			"leaderworkerset", name,
			"replicas", replicas,
		)
		return nil
	}
	if err := r.cluster.ScaleLeaderWorkerSet(ctx, namespace, name, replicas); err != nil {
		return fmt.Errorf("scale leaderworkerset %s/%s to %d: %w", namespace, name, replicas, err)
	}
	return nil
}

func (r *Reconciler) setClusterQueueStopPolicy(ctx context.Context, name, policy string) error {
	current, err := r.cluster.GetClusterQueueStopPolicy(ctx, name)
	if err != nil {
		return fmt.Errorf("get ClusterQueue %s stopPolicy: %w", name, err)
	}
	if current == "" {
		current = StopPolicyNone
	}
	if current == policy {
		return nil
	}
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned ClusterQueue stopPolicy change",
			"dry_run", true,
			"clusterqueue", name,
			"from", current,
			"to", policy,
		)
		return nil
	}
	if err := r.cluster.SetClusterQueueStopPolicy(ctx, name, policy); err != nil {
		return fmt.Errorf("set ClusterQueue %s stopPolicy=%s: %w", name, policy, err)
	}
	r.logger.Info("updated ClusterQueue stopPolicy", "clusterqueue", name, "from", current, "to", policy)
	return nil
}

func (r *Reconciler) deletePod(ctx context.Context, namespace, name string) error {
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned expired borrower pod eviction",
			"dry_run", true,
			"namespace", namespace,
			"pod", name,
		)
		return nil
	}
	if err := r.cluster.DeletePod(ctx, namespace, name); err != nil {
		return fmt.Errorf("evict borrower pod %s/%s: %w", namespace, name, err)
	}
	r.logger.Info("evicted expired borrower pod", "namespace", namespace, "pod", name)
	return nil
}

func targetNodeNames(targets []string) []string {
	nodes := make([]string, 0, len(targets))
	for _, t := range targets {
		nodes = append(nodes, types.NodeNameForTarget(t))
	}
	return nodes
}

func countTargetInferencePods(mode string, pods []PodSummary) int {
	count := 0
	for _, p := range pods {
		if p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue
		}
		model := p.Labels["inference.model"]
		app := p.Labels["app.kubernetes.io/name"]
		switch mode {
		case types.ModeGlimmerOff:
			if model == types.ModelGlimmer || app == "glimmer" {
				count++
			}
		case types.ModeGLMOff:
			if model == types.ModelGLM || model == types.ModelGlimmer || app == "tensorfold" || app == "glimmer" {
				count++
			}
		}
	}
	return count
}

func filterActiveBorrowerPods(pods []PodSummary) []PodSummary {
	var out []PodSummary
	for _, p := range pods {
		if p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue
		}
		if p.Labels[ControllerAppLabelKey] == ControllerAppLabelValue {
			continue
		}
		out = append(out, p)
	}
	return out
}

// ErrNilDependency is returned when required constructor dependencies are missing.
var ErrNilDependency = errors.New("required dependency is nil")
