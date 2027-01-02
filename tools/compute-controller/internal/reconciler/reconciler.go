package reconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/handoff"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/metrics"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

const (
	StopPolicyHold         = "Hold"
	StopPolicyHoldAndDrain = "HoldAndDrain"
	StopPolicyNone         = "None"

	ControllerAppLabelKey        = "app.kubernetes.io/name"
	ControllerAppLabelValue      = "compute-controller"
	ControllerServiceAccountName = "compute-controller"

	KueueQueueNameLabel        = "kueue.x-k8s.io/queue-name"
	KueueLocalQueueNameLabel   = "kueue.x-k8s.io/local-queue-name"
	KueueClusterQueueNameLabel = "kueue.x-k8s.io/cluster-queue-name"
	KueueAdmissionGateName     = "kueue.x-k8s.io/admission"
	ReservationLabelKey        = "compute.home.kelch.io/reservation"
	PoolLabelKey               = "compute.home.kelch.io/pool"
	LocalQueueSpark            = "spark"

	DefaultReleaseTimeout = 5 * time.Minute
)

// Clock supplies timestamps to make the state machine deterministic in tests.
type Clock interface {
	Now() time.Time
}

// RealClock uses time.Now().
type RealClock struct{}

// Now returns the current UTC time.
func (RealClock) Now() time.Time { return time.Now().UTC() }

// NodeSelectorRequirement models the subset of core/v1 NodeSelectorRequirement
// used to evaluate required nodeAffinity targeting against Spark nodes.
type NodeSelectorRequirement struct {
	Key      string
	Operator string
	Values   []string
}

// NodeSelectorTerm models the subset of core/v1 NodeSelectorTerm used to
// evaluate required nodeAffinity targeting against Spark nodes.
type NodeSelectorTerm struct {
	MatchExpressions []NodeSelectorRequirement
}

// PodSummary is the minimal pod metadata required for release verification,
// residual drain verification, and exclusive borrower checks.
type PodSummary struct {
	Namespace                        string
	Name                             string
	NodeName                         string
	ServiceAccountName               string
	RuntimeClassName                 string
	NodeSelector                     map[string]string
	Phase                            string
	Labels                           map[string]string
	DeletionTimestamp                *time.Time
	HasSchedulingGates               bool
	SchedulingGates                  []string
	RequestsGPU                      bool
	ToleratesSparkGPU                bool
	RequiredNodeAffinityTargetsSpark bool
	RequiredNodeAffinityTerms        []NodeSelectorTerm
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
	GlimmerHoldTTL     time.Duration
	ReleaseTimeout     time.Duration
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
		GlimmerHoldTTL:     45 * time.Second,
		ReleaseTimeout:     DefaultReleaseTimeout,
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

	mu            sync.RWMutex
	blockedModels map[string]string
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
	if cfg.ReleaseTimeout <= 0 {
		cfg.ReleaseTimeout = DefaultReleaseTimeout
	}
	if clock == nil {
		clock = RealClock{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Reconciler{
		cfg:           cfg,
		cluster:       cluster,
		metrics:       metricsClient,
		probe:         probe,
		handoff:       handoffCtrl,
		reg:           reg,
		clock:         clock,
		logger:        logger,
		blockedModels: make(map[string]string),
	}
}

// RestorationBlocked reports whether new admissions are fail-closed blocked due
// to one or more models failing post-restoration verification.
func (r *Reconciler) RestorationBlocked() (bool, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.blockedModels) == 0 {
		return false, ""
	}
	models := make([]string, 0, len(r.blockedModels))
	for m := range r.blockedModels {
		models = append(models, m)
	}
	sort.Strings(models)
	parts := make([]string, 0, len(models))
	for _, m := range models {
		if reason := r.blockedModels[m]; reason != "" {
			parts = append(parts, m+": "+reason)
		} else {
			parts = append(parts, m)
		}
	}
	return true, strings.Join(parts, "; ")
}

// BlockedModels returns the sorted canonical IDs of all models currently
// holding the fail-closed RestorationBlocked lock.
func (r *Reconciler) BlockedModels() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.blockedModels))
	for m := range r.blockedModels {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func (r *Reconciler) blockModel(model, reason string) {
	canon := types.NormalizeModel(model)
	r.mu.Lock()
	r.blockedModels[canon] = reason
	blocked := len(r.blockedModels) > 0
	r.mu.Unlock()
	if r.reg != nil {
		r.reg.SetRestorationBlocked(blocked)
	}
}

func (r *Reconciler) unblockModel(model string) {
	canon := types.NormalizeModel(model)
	r.mu.Lock()
	delete(r.blockedModels, canon)
	blocked := len(r.blockedModels) > 0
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

	// Detect persisted Restored=False locks across ALL reservations (surviving restarts).
	r.syncPersistedRestorationLock(items)

	// In dry-run mode, run read-only preflight checks (memguard discovery &
	// freshness, inference /metrics reachability, Kueue ClusterQueue reads)
	// and NEVER send /v1/chat/completions POST probes.
	if r.cfg.DryRun {
		r.runDryRunPreflight(ctx)
	} else {
		// For any blocked model that has NO active PhaseRestoring reservation
		// currently managing its recovery (e.g. after manual object cleanup),
		// verify THAT specific model's health + real-token smoke probe before
		// clearing its lock.
		for _, model := range r.BlockedModels() {
			if r.hasRestoringForModel(items, model) {
				continue
			}
			if err := r.verifyModelHealthy(ctx, model); err == nil {
				r.logger.Info("model health and smoke test passed; clearing per-model restoration lock", "model", model)
				r.unblockModel(model)
			} else {
				r.logger.Warn("per-model RestorationBlocked lock remains active", "model", model, "error", err.Error())
			}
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
			r.reg.RecordReconcileError(r.clock.Now().UTC(), firstErr)
		} else {
			r.reg.RecordReconcile(r.clock.Now().UTC(), activeCount, phases, blocked)
		}
	}

	return firstErr
}

func (r *Reconciler) runDryRunPreflight(ctx context.Context) {
	record := func(check string, err error) {
		ok := err == nil
		if r.reg != nil {
			r.reg.SetPreflightStatus(check, ok)
		}
		if err != nil {
			r.logger.Warn("dry-run preflight check failed", "dry_run", true, "check", check, "error", err.Error())
		}
	}

	if r.metrics != nil {
		for _, target := range []string{types.TargetSpark1, types.TargetSpark2} {
			_, err := r.metrics.GetEffectiveAvailableBytes(ctx, target)
			record("memguard_"+target, err)
		}
		_, err := r.metrics.GetInferenceRequestsRunning(ctx, types.ModelGLM)
		record("inference_metrics_glm", err)
		_, err = r.metrics.GetInferenceRequestsRunning(ctx, types.ModelGlimmer)
		record("inference_metrics_glimmer", err)
	}
	if r.cluster != nil {
		_, err := r.cluster.GetClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue)
		record("clusterqueue_"+r.cfg.ResidualQueue, err)
		_, err = r.cluster.GetClusterQueueStopPolicy(ctx, r.cfg.ExclusiveQueue)
		record("clusterqueue_"+r.cfg.ExclusiveQueue, err)
	}
}

func (r *Reconciler) syncPersistedRestorationLock(items []types.ComputeReservation) {
	for i := range items {
		cond := items[i].Status.FindCondition(types.ConditionRestored)
		if cond == nil || cond.Status != types.ConditionFalse {
			continue
		}
		reason := fmt.Sprintf("reservation %s restoration failed: %s", items[i].Metadata.Name, cond.Message)
		for _, model := range r.failedModelsForReservation(&items[i], cond) {
			r.blockModel(model, reason)
		}
	}
}

func (r *Reconciler) failedModelsForReservation(cr *types.ComputeReservation, cond *types.Condition) []string {
	var models []string
	if cond != nil {
		if strings.Contains(cond.Message, types.ModelGLM) {
			models = append(models, types.ModelGLM)
		}
		if strings.Contains(cond.Message, types.ModelGlimmer) {
			models = append(models, types.ModelGlimmer)
		}
	}
	if len(models) > 0 {
		return models
	}
	switch cr.Spec.Mode {
	case types.ModeGlimmerOff:
		return []string{types.ModelGlimmer}
	case types.ModeGLMOff:
		out := []string{types.ModelGLM}
		if r.restoreGlimmerTarget(cr) > 0 {
			out = append(out, types.ModelGlimmer)
		}
		return out
	default:
		return []string{types.ModelGLM}
	}
}

func (r *Reconciler) hasRestoringForModel(items []types.ComputeReservation, model string) bool {
	canon := types.NormalizeModel(model)
	for i := range items {
		if items[i].EffectivePhase() != types.PhaseRestoring {
			continue
		}
		switch items[i].Spec.Mode {
		case types.ModeGlimmerOff:
			if canon == types.ModelGlimmer && r.restoreGlimmerTarget(&items[i]) > 0 {
				return true
			}
		case types.ModeGLMOff:
			if (canon == types.ModelGLM && r.restoreGLMTarget(&items[i]) > 0) ||
				(canon == types.ModelGlimmer && r.restoreGlimmerTarget(&items[i]) > 0) {
				return true
			}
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

// Gate 1: Validation, unconditional glm-shrink rejection, fail-closed
// restoration lock, mutual exclusion, finalizer stamping, and expiresAt.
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

	// Unconditionally reject mode=glm-shrink until 1-Spark standby GLM transition
	// is implemented and hardware-qualified.
	if cr.Spec.Mode == types.ModeGLMShrink {
		return r.failUnsupportedGLMShrink(ctx, now, cr)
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

	// Fail-closed restoration lock: refuse all new admissions until every blocked
	// model passes its own health + real-token smoke test.
	if blocked, reason := r.RestorationBlocked(); blocked {
		msg := "admission refused: fail-closed RestorationBlocked active pending model health and real-token smoke test"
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

func (r *Reconciler) failUnsupportedGLMShrink(ctx context.Context, now time.Time, cr *types.ComputeReservation) error {
	msg := "mode=glm-shrink (1-Spark standby GLM transition) is not yet implemented or hardware-qualified; use mode=glm-off or mode=glimmer-off per docs/compute/inference-elasticity.md"
	if err := r.transitionStatus(ctx, now, cr, types.PhaseFailed, msg,
		types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: "GLMShrinkNotSupported", Message: msg},
	); err != nil {
		return err
	}
	if cr.HasFinalizer(types.FinalizerName) {
		return r.removeFinalizer(ctx, cr)
	}
	return nil
}

// Gate 2 (Gateway Notice) + Gate 3 (Drain & Teardown).
func (r *Reconciler) reconcileDraining(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	if cr.Spec.Mode == types.ModeGLMShrink {
		return r.failUnsupportedGLMShrink(ctx, now, cr)
	}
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

	// Hold (or HoldAndDrain for glm-off) spark-residual immediately so no new
	// residual jobs admit during drain and existing residual jobs start draining.
	if r.requiresResidualHold(cr) {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, r.desiredResidualStopPolicy(cr)); err != nil {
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

	// Inspect current desired replicas for target inference workloads.
	glimmerDesired, glimmerReady, err := r.inspectGlimmer(ctx, cr)
	if err != nil {
		return err
	}
	glmDesired, glmReady, err := r.inspectGLM(ctx, cr)
	if err != nil {
		return err
	}

	// Blocker B1: Capture AND persist original desired replica counts to CRD
	// /status in a dedicated verified status update BEFORE any scale-down API
	// call is issued.
	if err := r.persistSavedReplicas(ctx, now, cr, glimmerDesired, glmDesired); err != nil {
		return err
	}

	alreadyScaled := r.hasScaledDown(cr, glimmerDesired, glmDesired)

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
				if alreadyScaled {
					// Workloads were already partially scaled down; route through
					// Restoring so inference is never stranded at 0.
					return r.enterAbortRestoring(ctx, now, cr, all, "DrainTimeout",
						fmt.Sprintf("drain timed out after partial scale-down (%s); routing through Restoring to recover inference", reasonDetail))
				}
				// Drain timeout before any scale-down: fail cleanly, revert gateway notice, NEVER force-kill active streams!
				return r.abortDrainTimeout(ctx, now, cr, all, reasonDetail)
			}

			return r.updateStatusOnly(ctx, now, cr, fmt.Sprintf("draining: %s", reasonDetail),
				types.Condition{Type: types.ConditionDrained, Status: types.ConditionFalse, Reason: "WaitingForInFlightRequests", Message: reasonDetail})
		}
	}

	// High H4 pre-check: ALWAYS verify spark-memguard is reachable, Ready, and
	// fresh on ALL target Sparks BEFORE scaling down any remaining inference
	// workload (including GLM during partial teardown recovery after a restart
	// when Glimmer is already at 0).
	needsScaleDown := ((cr.Spec.Mode == types.ModeGlimmerOff || cr.Spec.Mode == types.ModeGLMOff) && glimmerDesired > 0) ||
		(cr.Spec.Mode == types.ModeGLMOff && glmDesired > 0)
	if needsScaleDown {
		for _, target := range cr.Spec.Targets {
			if _, mgErr := r.metrics.GetEffectiveAvailableBytes(ctx, target); mgErr != nil {
				detail := fmt.Sprintf("spark-memguard pre-check failed on %s: %v", target, mgErr)
				if now.Sub(drainStart) >= drainTimeout {
					if alreadyScaled {
						return r.enterAbortRestoring(ctx, now, cr, all, "DrainTimeout",
							fmt.Sprintf("spark-memguard pre-check timed out after partial scale-down (%s); routing through Restoring to recover inference", detail))
					}
					return r.abortDrainTimeout(ctx, now, cr, all, detail)
				}
				return r.updateStatusOnly(ctx, now, cr, "waiting for healthy spark-memguard before teardown: "+detail,
					types.Condition{Type: types.ConditionDrained, Status: types.ConditionFalse, Reason: "MemguardUnavailable", Message: detail})
			}
		}
	}

	// Gate 3b: scale down target inference workloads cleanly (1 -> 0).
	if !r.cfg.DryRun && !r.savedReplicasComplete(cr) {
		return fmt.Errorf("refusing to scale down inference for %s: savedReplicas not persisted", cr.Metadata.Name)
	}

	scaledAny := alreadyScaled
	if cr.Spec.Mode == types.ModeGlimmerOff || cr.Spec.Mode == types.ModeGLMOff {
		if glimmerDesired > 0 {
			if err := r.scaleDeployment(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment, 0); err != nil {
				if scaledAny {
					return r.enterAbortRestoring(ctx, now, cr, all, "ScaleDownFailed",
						fmt.Sprintf("scale-down failed partway (%v); routing through Restoring", err))
				}
				return err
			}
			scaledAny = true
		}
	}
	if cr.Spec.Mode == types.ModeGLMOff {
		if glmDesired > 0 {
			if err := r.scaleLeaderWorkerSet(ctx, r.cfg.InferenceNamespace, r.cfg.GLMLWS, 0); err != nil {
				if scaledAny {
					return r.enterAbortRestoring(ctx, now, cr, all, "ScaleDownFailed",
						fmt.Sprintf("scale-down failed partway after Glimmer scaled down (%v); routing through Restoring", err))
				}
				return err
			}
			scaledAny = true
		}
	}

	msg := "in-flight requests drained and target inference workloads scaled to 0; verifying physical memory release"
	return r.transitionStatus(ctx, now, cr, types.PhaseVerifyingRelease, msg,
		types.Condition{Type: types.ConditionDrained, Status: types.ConditionTrue, Reason: "InferenceDrained", Message: msg},
		types.Condition{Type: types.ConditionReleased, Status: types.ConditionFalse, Reason: "VerifyingRelease", Message: "waiting for inference pods to terminate and unified memory to return"},
	)
}

// Gate 4: Verify 0 target inference pods, 0 active spark-residual pods (when
// opening spark-exclusive), AND spark-memguard effective available bytes >=
// target threshold BEFORE unholding spark-exclusive. Enforces a bounded release
// timeout that automatically routes through Restoring if memory fails to recover.
func (r *Reconciler) reconcileVerifyingRelease(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	if cr.Spec.Mode == types.ModeGLMShrink {
		return r.failUnsupportedGLMShrink(ctx, now, cr)
	}
	if r.shouldRestore(now, cr) {
		return r.enterRestoring(ctx, now, cr, all)
	}

	r.applyGatewayNotice(cr, types.PhaseVerifyingRelease)

	releaseStart := cr.Metadata.CreationTimestamp
	if cond := cr.Status.FindCondition(types.ConditionReleased); cond != nil && !cond.LastTransitionTime.IsZero() {
		releaseStart = cond.LastTransitionTime
	}
	if releaseStart.IsZero() {
		releaseStart = now
	}
	// Enforce releaseTimeout FIRST, before any ClusterQueue / ListPods /
	// memguard API calls, so persistent API or pod-list errors cannot trap
	// inference at 0 replicas past ReleaseTimeout (default 5m).
	if r.cfg.ReleaseTimeout > 0 && now.Sub(releaseStart) >= r.cfg.ReleaseTimeout {
		detail := "release verification exceeded timeout"
		if cond := cr.Status.FindCondition(types.ConditionReleased); cond != nil && cond.Message != "" {
			detail = cond.Message
		}
		return r.enterAbortRestoring(ctx, now, cr, all, "ReleaseTimeout",
			fmt.Sprintf("physical memory release timed out after %s (%s); routing through Restoring to recover inference", r.cfg.ReleaseTimeout, detail))
	}

	// Ensure spark-residual stays held/draining throughout release verification.
	if r.requiresResidualHold(cr) {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, r.desiredResidualStopPolicy(cr)); err != nil {
			return err
		}
	}

	// 1. Verify target inference pods are 0.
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

	// 2. Blocker B2 / High H2: Before opening spark-exclusive, verify ZERO
	// active/non-terminal spark-residual borrower pods exist on target Sparks,
	// including Pending unassigned pods (NodeName == "") queued on spark.
	if cr.Spec.Mode == types.ModeGLMOff {
		allBorrowerPods, err := r.cluster.ListPodsOnNodes(ctx, r.cfg.BorrowerNamespaces, nil)
		if err != nil {
			return fmt.Errorf("list borrower pods for residual drain check: %w", err)
		}
		activeResidual := filterActiveResidualPods(allBorrowerPods, r.cfg.Namespace, r.cfg.ResidualQueue, r.cfg.ExclusiveQueue, "", targetNodes)
		if len(activeResidual) > 0 {
			msg := fmt.Sprintf("waiting for %d active spark-residual pod(s) to drain before opening %s",
				len(activeResidual), r.cfg.ExclusiveQueue)
			return r.updateStatusOnly(ctx, now, cr, msg,
				types.Condition{Type: types.ConditionReleased, Status: types.ConditionFalse, Reason: "WaitingForResidualDrain", Message: msg})
		}
	}

	// 3. Query spark-memguard effective_available_bytes on every target Spark.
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

	// 4. Kueue quota switch (for glm-off): spark-residual is HoldAndDrain with 0
	// active residual pods AND physical memory meets threshold, so opening
	// spark-exclusive can never double-book 28 GiB + 96 GiB (#2195).
	if cr.Spec.Mode == types.ModeGLMOff {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, StopPolicyHoldAndDrain); err != nil {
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

// Active phase: re-assert Kueue stopPolicies against external drift (e.g. Flux
// hourly reconcile), enforce gateway notice idempotently, and watch TTL /
// deletion / cancellation.
func (r *Reconciler) reconcileActive(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	if cr.Spec.Mode == types.ModeGLMShrink {
		return r.failUnsupportedGLMShrink(ctx, now, cr)
	}
	if r.shouldRestore(now, cr) {
		return r.enterRestoring(ctx, now, cr, all)
	}
	// High H1 + Active drift safety: Re-assert spark-residual BEFORE checking
	// or opening spark-exclusive on every active tick so external Flux
	// reconciles of clusterqueues.yaml cannot silently re-hold spark-exclusive
	// or double-book spark-residual during an active lease.
	if r.requiresResidualHold(cr) {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, r.desiredResidualStopPolicy(cr)); err != nil {
			return err
		}
	}
	if cr.Spec.Mode == types.ModeGLMOff {
		targetNodes := targetNodeNames(cr.Spec.Targets)
		allBorrowerPods, err := r.cluster.ListPodsOnNodes(ctx, r.cfg.BorrowerNamespaces, nil)
		if err != nil {
			return fmt.Errorf("list borrower pods during active drift check: %w", err)
		}
		activeResidual := filterActiveResidualPods(allBorrowerPods, r.cfg.Namespace, r.cfg.ResidualQueue, r.cfg.ExclusiveQueue, cr.Metadata.Name, targetNodes)
		if len(activeResidual) > 0 {
			// Residual pods appeared during a drift window: hold spark-exclusive
			// (without draining already-running exclusive pods) until they clear
			// so 28 GiB residual + 96 GiB exclusive can never double-book.
			if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ExclusiveQueue, StopPolicyHold); err != nil {
				return err
			}
			r.applyGatewayNotice(cr, types.PhaseActive)
			msg := fmt.Sprintf("holding %s until %d active/pending spark-residual pod(s) drain after queue drift",
				r.cfg.ExclusiveQueue, len(activeResidual))
			return r.updateStatusOnly(ctx, now, cr, msg)
		}
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ExclusiveQueue, StopPolicyNone); err != nil {
			return err
		}
	}
	// Keep in-memory Handoff synchronized across controller restarts.
	r.applyGatewayNotice(cr, types.PhaseActive)
	return nil
}

// Gate 5: Guaranteed Auto-Restoration on Expiry / Deletion / Cancellation / Abort.
func (r *Reconciler) reconcileRestoring(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation) error {
	if cr.Spec.Mode == types.ModeGLMShrink {
		return r.failUnsupportedGLMShrink(ctx, now, cr)
	}

	finalPhase := types.PhaseCompleted
	if isAbortRestore(cr) {
		finalPhase = types.PhaseFailed
	} else if r.isExpired(now, cr) && cr.Metadata.DeletionTimestamp == nil && !cr.Spec.Canceled {
		finalPhase = types.PhaseExpired
	}

	// Step 1 (Blocker B3 / High H3): Patch spark-exclusive to HoldAndDrain FIRST
	// so Kueue cleanly evicts ONLY spark-exclusive-owned workloads and keeps
	// owning Job controllers suspended while GLM scales up.
	if cr.Spec.Mode == types.ModeGLMOff {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ExclusiveQueue, StopPolicyHoldAndDrain); err != nil {
			return err
		}
	}

	// Keep gateway fenced while restoring (Refuse for glm-off, Hold 45s for glimmer-off).
	r.applyGatewayNotice(cr, types.PhaseRestoring)

	// Step 2: Wait for spark-exclusive / reservation-owned borrower pods to
	// terminate. NEVER blindly delete unrelated spark-residual pods on expiry!
	if cr.Spec.Mode != types.ModeQuiet {
		targetNodes := targetNodeNames(cr.Spec.Targets)
		borrowerPods, err := r.cluster.ListPodsOnNodes(ctx, r.cfg.BorrowerNamespaces, nil)
		if err != nil {
			return fmt.Errorf("list borrower pods: %w", err)
		}
		activeExclusive := filterExclusiveBorrowerPods(borrowerPods, r.cfg.Namespace, cr.Spec.Mode, r.cfg.ExclusiveQueue, cr.Metadata.Name, targetNodes)
		if len(activeExclusive) > 0 {
			expired := r.isExpired(now, cr)
			if expired {
				for _, pod := range activeExclusive {
					// In glm-off, Kueue HoldAndDrain on spark-exclusive cleanly
					// evicts spark-exclusive workloads without fighting Job
					// controllers. Directly evict pods explicitly labeled with
					// this reservation whenever they are NOT already drained by
					// spark-exclusive HoldAndDrain (bare reservation pods in
					// glm-off, and any explicitly reservation-owned pod in
					// glimmer-off where spark-residual is never HoldAndDrain).
					// Unrelated residual pods are never included in
					// activeExclusive and are never deleted.
					handledByExclusiveDrain := cr.Spec.Mode == types.ModeGLMOff &&
						podBelongsToQueue(pod, r.cfg.ExclusiveQueue, r.cfg.ExclusiveQueue)
					if pod.DeletionTimestamp == nil &&
						!handledByExclusiveDrain &&
						pod.Labels[ReservationLabelKey] == cr.Metadata.Name {
						if delErr := r.deletePod(ctx, pod.Namespace, pod.Name); delErr != nil {
							return delErr
						}
					}
				}
			}
			msg := fmt.Sprintf("waiting for %d exclusive/reservation borrower pod(s) on target Sparks to terminate before restoring inference",
				len(activeExclusive))
			return r.updateStatusOnly(ctx, now, cr, msg,
				types.Condition{Type: types.ConditionRestored, Status: types.ConditionUnknown, Reason: "WaitingForBorrowers", Message: msg})
		}
	}

	// In dry-run mode, NEVER issue /v1/chat/completions smoke-test POSTs or
	// mutate workloads/queues/status; log the planned restoration cleanly.
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned Gate 5 restoration (skipping scale-up, smoke probes, and queue restore)",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"mode", cr.Spec.Mode,
			"planned_final_phase", finalPhase,
		)
		return nil
	}

	// Step 3: Restore inference workloads and run real non-cached smoke tests.
	// Track every model whose smoke probe actually executed and succeeded.
	var probedModels []string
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
			if err := r.runSmokeTest(ctx, types.ModelGlimmer); err != nil {
				return r.handleSmokeTestFailure(ctx, now, cr, types.ModelGlimmer, err)
			}
			r.unblockModel(types.ModelGlimmer)
			probedModels = append(probedModels, types.ModelGlimmer)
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
			if err := r.runSmokeTest(ctx, types.ModelGLM); err != nil {
				return r.handleSmokeTestFailure(ctx, now, cr, types.ModelGLM, err)
			}
			r.unblockModel(types.ModelGLM)
			probedModels = append(probedModels, types.ModelGLM)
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
			if err := r.runSmokeTest(ctx, types.ModelGlimmer); err != nil {
				return r.handleSmokeTestFailure(ctx, now, cr, types.ModelGlimmer, err)
			}
			r.unblockModel(types.ModelGlimmer)
			probedModels = append(probedModels, types.ModelGlimmer)
		}
	}

	// Step 4: Only AFTER smoke tests pass for all restored models, restore
	// spark-residual (if no other active reservation still requires it held),
	// restore Handoff to PassThrough, mark terminal phase with Restored=True,
	// and remove finalizer.
	if r.requiresResidualHold(cr) && !r.otherReservationHoldsResidual(cr, all) {
		if err := r.setClusterQueueStopPolicy(ctx, r.cfg.ResidualQueue, StopPolicyNone); err != nil {
			return err
		}
	}
	r.clearGatewayNotice(cr)

	restoredAt := now
	cr.Status.RestoredAt = &restoredAt

	// Never claim "verified via real-token smoke test" unless smoke probe(s)
	// actually executed and succeeded for restored model(s).
	var msg string
	switch {
	case cr.Spec.Mode == types.ModeQuiet:
		msg = "quiet reservation released and spark-residual restored"
	case len(probedModels) > 0:
		msg = fmt.Sprintf("inference restored and verified via real-token smoke test (%s)", strings.Join(probedModels, ", "))
	default:
		msg = "reservation released; no inference workloads required restoration"
	}

	if err := r.transitionStatus(ctx, now, cr, finalPhase, msg,
		types.Condition{Type: types.ConditionRestored, Status: types.ConditionTrue, Reason: "Restored", Message: msg},
		types.Condition{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: finalPhase, Message: msg},
	); err != nil {
		return err
	}
	return r.removeFinalizer(ctx, cr)
}

func (r *Reconciler) runSmokeTest(ctx context.Context, model string) error {
	if r.cfg.DryRun {
		r.logger.Info("dry-run: skipping real-token smoke test", "dry_run", true, "model", model)
		return nil
	}
	if r.reg != nil {
		r.reg.TouchHeartbeat(r.clock.Now().UTC())
	}
	err := r.probe.SmokeTest(ctx, model)
	if r.reg != nil {
		r.reg.TouchHeartbeat(r.clock.Now().UTC())
	}
	return err
}

func (r *Reconciler) handleSmokeTestFailure(ctx context.Context, now time.Time, cr *types.ComputeReservation, model string, smokeErr error) error {
	msg := fmt.Sprintf("real-token smoke test failed for %s: %v", model, smokeErr)
	r.blockModel(model, msg)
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

func (r *Reconciler) verifyModelHealthy(ctx context.Context, model string) error {
	if r.cfg.DryRun {
		return errors.New("cannot run active smoke probe in dry-run mode")
	}
	canon := types.NormalizeModel(model)
	switch canon {
	case types.ModelGLM:
		desired, ready, err := r.cluster.GetLeaderWorkerSetReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GLMLWS)
		if err != nil {
			return fmt.Errorf("check GLM LeaderWorkerSet health: %w", err)
		}
		if desired < 1 || ready < 1 {
			return fmt.Errorf("GLM LeaderWorkerSet %s not ready (desired=%d, ready=%d)", r.cfg.GLMLWS, desired, ready)
		}
	case types.ModelGlimmer:
		desired, ready, err := r.cluster.GetDeploymentReplicas(ctx, r.cfg.InferenceNamespace, r.cfg.GlimmerDeployment)
		if err != nil {
			return fmt.Errorf("check Glimmer Deployment health: %w", err)
		}
		if desired < 1 || ready < 1 {
			return fmt.Errorf("Glimmer Deployment %s not ready (desired=%d, ready=%d)", r.cfg.GlimmerDeployment, desired, ready)
		}
	default:
		return fmt.Errorf("unknown model %q for health verification", canon)
	}
	if err := r.runSmokeTest(ctx, canon); err != nil {
		return fmt.Errorf("%s smoke test failed: %w", canon, err)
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

func (r *Reconciler) enterAbortRestoring(ctx context.Context, now time.Time, cr *types.ComputeReservation, all []*types.ComputeReservation, reason, msg string) error {
	conds := []types.Condition{
		{Type: types.ConditionReady, Status: types.ConditionFalse, Reason: reason, Message: msg},
	}
	switch reason {
	case "ReleaseTimeout":
		conds = append(conds, types.Condition{Type: types.ConditionReleased, Status: types.ConditionFalse, Reason: reason, Message: msg})
	default:
		conds = append(conds, types.Condition{Type: types.ConditionDrained, Status: types.ConditionFalse, Reason: reason, Message: msg})
	}
	if err := r.transitionStatus(ctx, now, cr, types.PhaseRestoring, msg, conds...); err != nil {
		return err
	}
	if r.cfg.DryRun {
		return nil
	}
	return r.reconcileRestoring(ctx, now, cr, all)
}

func isAbortRestore(cr *types.ComputeReservation) bool {
	if cond := cr.Status.FindCondition(types.ConditionDrained); cond != nil && cond.Status == types.ConditionFalse {
		if cond.Reason == "DrainTimeout" || cond.Reason == "ScaleDownFailed" {
			return true
		}
	}
	if cond := cr.Status.FindCondition(types.ConditionReleased); cond != nil && cond.Status == types.ConditionFalse {
		if cond.Reason == "ReleaseTimeout" {
			return true
		}
	}
	return false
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

func (r *Reconciler) desiredResidualStopPolicy(cr *types.ComputeReservation) string {
	if cr.Spec.Mode == types.ModeGLMOff {
		return StopPolicyHoldAndDrain
	}
	return StopPolicyHold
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

func (r *Reconciler) savedReplicasComplete(cr *types.ComputeReservation) bool {
	if cr.Status.SavedReplicas == nil {
		return false
	}
	switch cr.Spec.Mode {
	case types.ModeGlimmerOff:
		return cr.Status.SavedReplicas.Glimmer != nil
	case types.ModeGLMOff:
		return cr.Status.SavedReplicas.Glimmer != nil && cr.Status.SavedReplicas.GLM != nil
	default:
		return true
	}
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

func (r *Reconciler) persistSavedReplicas(ctx context.Context, _ time.Time, cr *types.ComputeReservation, glimmerDesired, glmDesired int32) error {
	if r.savedReplicasComplete(cr) {
		return nil
	}
	if r.cfg.DryRun {
		r.logger.Info("dry-run: planned savedReplicas status persistence",
			"dry_run", true,
			"reservation", cr.Metadata.Name,
			"glimmer", glimmerDesired,
			"glm", glmDesired,
		)
		return nil
	}
	next := cr.DeepCopy()
	r.recordSavedReplicas(next, glimmerDesired, glmDesired)
	next.Status.ObservedGeneration = next.Metadata.Generation
	if next.Status.Phase == "" {
		next.Status.Phase = types.PhaseDraining
	}
	updated, err := r.cluster.UpdateReservationStatus(ctx, next)
	if err != nil {
		return fmt.Errorf("persist savedReplicas on %s before scale-down: %w", cr.Metadata.Name, err)
	}
	if updated == nil || !r.savedReplicasComplete(updated) {
		return fmt.Errorf("persist savedReplicas on %s did not verify persisted replica counts", cr.Metadata.Name)
	}
	cr.Metadata.ResourceVersion = updated.Metadata.ResourceVersion
	cr.Status = updated.Status
	return nil
}

func (r *Reconciler) hasScaledDown(cr *types.ComputeReservation, glimmerDesired, glmDesired int32) bool {
	if cr.Status.SavedReplicas == nil {
		return false
	}
	if cr.Status.SavedReplicas.Glimmer != nil && *cr.Status.SavedReplicas.Glimmer > 0 && glimmerDesired < *cr.Status.SavedReplicas.Glimmer {
		return true
	}
	if cr.Status.SavedReplicas.GLM != nil && *cr.Status.SavedReplicas.GLM > 0 && glmDesired < *cr.Status.SavedReplicas.GLM {
		return true
	}
	return false
}

func (r *Reconciler) restoreGlimmerTarget(cr *types.ComputeReservation) int32 {
	if cr.Status.SavedReplicas != nil && cr.Status.SavedReplicas.Glimmer != nil {
		return *cr.Status.SavedReplicas.Glimmer
	}
	return 0
}

func (r *Reconciler) restoreGLMTarget(cr *types.ComputeReservation) int32 {
	if cr.Status.SavedReplicas != nil && cr.Status.SavedReplicas.GLM != nil {
		return *cr.Status.SavedReplicas.GLM
	}
	return 0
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
		r.logger.Info("dry-run: planned expired reservation pod eviction",
			"dry_run", true,
			"namespace", namespace,
			"pod", name,
		)
		return nil
	}
	if err := r.cluster.DeletePod(ctx, namespace, name); err != nil {
		return fmt.Errorf("evict reservation pod %s/%s: %w", namespace, name, err)
	}
	r.logger.Info("evicted expired reservation pod", "namespace", namespace, "pod", name)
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

// podBelongsToQueue reports whether pod belongs to the given Kueue LocalQueue
// or ClusterQueue. Kueue v0.21.2 stamps batch/v1 Job pods with
// kueue.x-k8s.io/local-queue-name and kueue.x-k8s.io/cluster-queue-name (not
// kueue.x-k8s.io/queue-name, which is used on standalone Pod workloads), so all
// three labels are recognized consistently across residual filtering, exclusive
// filtering, and eviction checks.
func podBelongsToQueue(pod PodSummary, localQueue, clusterQueue string) bool {
	if len(pod.Labels) == 0 {
		return false
	}
	if q := pod.Labels[KueueQueueNameLabel]; q != "" &&
		((localQueue != "" && q == localQueue) || (clusterQueue != "" && q == clusterQueue)) {
		return true
	}
	if lq := pod.Labels[KueueLocalQueueNameLabel]; lq != "" &&
		((localQueue != "" && lq == localQueue) || (clusterQueue != "" && lq == clusterQueue)) {
		return true
	}
	if cq := pod.Labels[KueueClusterQueueNameLabel]; cq != "" &&
		clusterQueue != "" && cq == clusterQueue {
		return true
	}
	return false
}

// isKueueAdmissionGated reports whether an unassigned Pending pod is currently
// held by Kueue's own admission scheduling gate (kueue.x-k8s.io/admission).
// Only pods whose explicit SchedulingGates list includes
// kueue.x-k8s.io/admission are guaranteed not to bind while the ClusterQueue
// stopPolicy is Hold/HoldAndDrain; pods with no gates, unnamed/empty gate
// lists, or only non-Kueue scheduling gates may still bind and must block
// spark-exclusive.
func isKueueAdmissionGated(p PodSummary) bool {
	return len(p.SchedulingGates) > 0 && slices.Contains(p.SchedulingGates, KueueAdmissionGateName)
}

// isControllerSelfPod reports whether pod is the compute-controller itself and
// safe to exclude from borrower blocking/eviction checks. A pod is excluded
// ONLY when it lives in controllerNamespace (default "compute"), carries
// app.kubernetes.io/name=compute-controller, runs with
// serviceAccountName=compute-controller, AND is NOT scheduled onto any target
// Spark node (a pod actually scheduled on a Spark node is never ignored).
func isControllerSelfPod(p PodSummary, controllerNamespace string, targetNodes []string) bool {
	if controllerNamespace == "" {
		controllerNamespace = "compute"
	}
	if p.Namespace != controllerNamespace {
		return false
	}
	if p.Labels[ControllerAppLabelKey] != ControllerAppLabelValue {
		return false
	}
	if p.ServiceAccountName != ControllerServiceAccountName {
		return false
	}
	if p.NodeName != "" && slices.Contains(targetNodes, p.NodeName) {
		return false
	}
	return true
}

// filterActiveResidualPods returns active/non-terminal borrower pods that could
// consume Spark residual capacity (including Pending unassigned pods queued on
// spark or targeting Spark nodes unless held by Kueue's admission gate) so
// spark-exclusive is never opened or re-opened while blocking workloads remain.
// When activeReservationName is empty (VerifyingRelease), already-scheduled
// spark-exclusive pods on targetNodes also block opening. When non-empty
// (Active drift recovery), pods owned by spark-exclusive or explicitly labeled
// for activeReservationName are excluded as legitimate lease consumers.
func filterActiveResidualPods(pods []PodSummary, controllerNamespace, residualQueue, exclusiveQueue, activeReservationName string, targetNodes []string) []PodSummary {
	var out []PodSummary
	for _, p := range pods {
		if p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue
		}
		if isControllerSelfPod(p, controllerNamespace, targetNodes) {
			continue
		}
		if podBelongsToQueue(p, LocalQueueSpark, residualQueue) {
			// Include both Spark-scheduled residual pods and Pending unassigned
			// pods (NodeName == "") unless held by Kueue's admission gate.
			if p.NodeName == "" {
				if !isKueueAdmissionGated(p) {
					out = append(out, p)
				}
				continue
			}
			if slices.Contains(targetNodes, p.NodeName) {
				out = append(out, p)
			}
			continue
		}
		if podBelongsToQueue(p, exclusiveQueue, exclusiveQueue) {
			// During Active drift recovery, running spark-exclusive pods belong
			// to this active lease and must not block re-opening spark-exclusive.
			if activeReservationName != "" {
				continue
			}
			// Never block opening spark-exclusive on a Pending unassigned exclusive
			// pod waiting for spark-exclusive itself to open, but do still block if
			// an already-scheduled pod occupies a target Spark during VerifyingRelease.
			if p.NodeName == "" {
				continue
			}
			if slices.Contains(targetNodes, p.NodeName) {
				out = append(out, p)
			}
			continue
		}
		if activeReservationName != "" && p.Labels[ReservationLabelKey] == activeReservationName {
			continue
		}
		if p.NodeName != "" {
			if slices.Contains(targetNodes, p.NodeName) {
				out = append(out, p)
			}
			continue
		}
		if !isKueueAdmissionGated(p) && podTargetsSpark(p, targetNodes) {
			out = append(out, p)
		}
	}
	return out
}

// IsSparkOnlyNodeLabel reports whether key=value matches an exclusive DGX Spark
// capability label from talos/patches/worker/node-labels-spark.yaml,
// talos/patches/worker/machine-kubelet-gpu.yaml, or arm64 architecture.
func IsSparkOnlyNodeLabel(key, value string) bool {
	switch key {
	case "lab.kelch.io/pool":
		return value == "compute"
	case "lab.kelch.io/hardware-profile":
		return value == "dgx-spark-gb10"
	case "lab.kelch.io/gpu":
		return value == "nvidia"
	case "lab.kelch.io/gpu-class":
		return value == "gb10"
	case "lab.kelch.io/page-size":
		return value == "64k"
	case "lab.kelch.io/memory-model":
		return value == "unified"
	case "lab.kelch.io/fabric":
		return value == "roce-200g-p2p"
	case "lab.kelch.io/fabric-domain":
		return value == "spark-p2p-a"
	case "lab.kelch.io/storage-local-nvme":
		return value == "true"
	case "nvidia.com/gpu.present":
		return value == "true"
	case "kubernetes.io/arch":
		return value == "arm64"
	default:
		return false
	}
}

func isSparkKnownLabelKey(key string) bool {
	switch key {
	case "lab.kelch.io/pool",
		"lab.kelch.io/hardware-profile",
		"lab.kelch.io/gpu",
		"lab.kelch.io/gpu-class",
		"lab.kelch.io/page-size",
		"lab.kelch.io/memory-model",
		"lab.kelch.io/fabric",
		"lab.kelch.io/fabric-domain",
		"lab.kelch.io/storage-local-nvme",
		"nvidia.com/gpu.present",
		"kubernetes.io/arch":
		return true
	default:
		return false
	}
}

func isSparkHostname(host string) bool {
	return host == types.NodeSpark1 || host == types.NodeSpark2 || strings.HasPrefix(host, "k8s-prod-spark-")
}

func selectorExcludesSpark(sel map[string]string) bool {
	return sel["lab.kelch.io/pool"] == "core" ||
		sel["kubernetes.io/arch"] == "amd64" ||
		sel["lab.kelch.io/hardware-profile"] == "hp-705-g4" ||
		sel["lab.kelch.io/page-size"] == "4k" ||
		sel["lab.kelch.io/memory-model"] == "host" ||
		sel["lab.kelch.io/gpu"] == "none" ||
		sel["lab.kelch.io/fabric"] == "none"
}

// EvalRequiredNodeAffinity evaluates requiredDuringSchedulingIgnoredDuringExecution
// nodeSelectorTerms (OR across terms, AND across matchExpressions within a term).
// When targetNodes is non-empty, hostname expressions are checked against that
// exact target set; when empty, any Spark hostname (k8s-prod-spark-*) matches.
// Returns whether at least one term can match a target Spark node, and whether
// any matchable term explicitly targets Spark via an In matchExpression.
func EvalRequiredNodeAffinity(terms []NodeSelectorTerm, targetNodes []string) (canMatchTarget bool, targetsSpark bool) {
	if len(terms) == 0 {
		return true, false
	}
	for _, term := range terms {
		if len(term.MatchExpressions) == 0 {
			canMatchTarget = true
			continue
		}
		candidates := slices.Clone(targetNodes)
		termMatches := true
		termTargets := false

		for _, expr := range term.MatchExpressions {
			switch expr.Operator {
			case "In":
				if len(expr.Values) == 0 {
					termMatches = false
					break
				}
				if expr.Key == "kubernetes.io/hostname" {
					if len(targetNodes) > 0 {
						filtered := candidates[:0]
						for _, node := range candidates {
							if slices.Contains(expr.Values, node) {
								filtered = append(filtered, node)
							}
						}
						candidates = filtered
						if len(candidates) == 0 {
							termMatches = false
							break
						}
						termTargets = true
					} else {
						matchedSparkHost := false
						for _, v := range expr.Values {
							if isSparkHostname(v) {
								matchedSparkHost = true
								break
							}
						}
						if !matchedSparkHost {
							termMatches = false
							break
						}
						termTargets = true
					}
				} else if isSparkKnownLabelKey(expr.Key) {
					matchedSparkVal := false
					for _, v := range expr.Values {
						if IsSparkOnlyNodeLabel(expr.Key, v) {
							matchedSparkVal = true
							break
						}
					}
					if !matchedSparkVal {
						termMatches = false
						break
					}
					termTargets = true
				}
			case "NotIn":
				if expr.Key == "kubernetes.io/hostname" && len(targetNodes) > 0 {
					filtered := candidates[:0]
					for _, node := range candidates {
						if !slices.Contains(expr.Values, node) {
							filtered = append(filtered, node)
						}
					}
					candidates = filtered
					if len(candidates) == 0 {
						termMatches = false
						break
					}
				} else if isSparkKnownLabelKey(expr.Key) {
					for _, v := range expr.Values {
						if IsSparkOnlyNodeLabel(expr.Key, v) {
							termMatches = false
							break
						}
					}
				}
			case "DoesNotExist":
				if expr.Key == "kubernetes.io/hostname" || isSparkKnownLabelKey(expr.Key) {
					termMatches = false
				}
			}
			if !termMatches {
				break
			}
		}

		if termMatches {
			canMatchTarget = true
			if termTargets {
				targetsSpark = true
			}
		}
	}
	return canMatchTarget, targetsSpark
}

// podTargetsSpark reports whether an unassigned Pending pod targets one of
// targetNodes via spec.nodeSelector, required nodeAffinity, GPU resource
// requests, runtimeClassName=nvidia, Spark GPU tolerations, or the opt-in
// compute.home.kelch.io/pool=spark pod label, without false-matching core/amd64
// pods or pods pinned to non-target hosts (including another non-target Spark).
func podTargetsSpark(p PodSummary, targetNodes []string) bool {
	effectiveTargets := targetNodes
	if len(p.NodeSelector) > 0 {
		if selectorExcludesSpark(p.NodeSelector) {
			return false
		}
		if host, ok := p.NodeSelector["kubernetes.io/hostname"]; ok && host != "" {
			if !slices.Contains(targetNodes, host) {
				return false
			}
			effectiveTargets = []string{host}
		}
	}

	affinityTargetsSpark := p.RequiredNodeAffinityTargetsSpark
	if len(p.RequiredNodeAffinityTerms) > 0 {
		canMatch, targets := EvalRequiredNodeAffinity(p.RequiredNodeAffinityTerms, effectiveTargets)
		if !canMatch {
			return false
		}
		affinityTargetsSpark = targets
	}

	if targetsSparkBySelector(p.NodeSelector, targetNodes) {
		return true
	}
	if p.Labels[PoolLabelKey] == "spark" {
		return true
	}
	if p.RuntimeClassName == "nvidia" {
		return true
	}
	if p.RequestsGPU {
		return true
	}
	if p.ToleratesSparkGPU {
		return true
	}
	return affinityTargetsSpark
}

// targetsSparkBySelector reports whether a pod's spec.nodeSelector targets the
// DGX Spark nodes using live capability labels from
// talos/patches/worker/node-labels-spark.yaml, nvidia.com/gpu.present,
// kubernetes.io/arch=arm64, or kubernetes.io/hostname in targetNodes, while
// excluding explicit x86 core selectors and non-target host pins.
func targetsSparkBySelector(sel map[string]string, targetNodes []string) bool {
	if len(sel) == 0 {
		return false
	}
	// Explicit x86 core selectors cannot schedule onto arm64 DGX Spark nodes.
	if selectorExcludesSpark(sel) {
		return false
	}
	// Explicit hostname pin takes precedence over broad pool/capability keys.
	if host, ok := sel["kubernetes.io/hostname"]; ok && host != "" {
		return slices.Contains(targetNodes, host)
	}
	for k, v := range sel {
		if IsSparkOnlyNodeLabel(k, v) {
			return true
		}
	}
	return false
}

// filterExclusiveBorrowerPods returns active/non-terminal pods owned by
// spark-exclusive or explicitly labeled with the current reservation.
// Unrelated spark-residual pods are never included and never evicted.
func filterExclusiveBorrowerPods(pods []PodSummary, controllerNamespace, mode, exclusiveQueue, reservationName string, targetNodes []string) []PodSummary {
	var out []PodSummary
	for _, p := range pods {
		if p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue
		}
		if isControllerSelfPod(p, controllerNamespace, targetNodes) {
			continue
		}
		if p.NodeName == "" && isKueueAdmissionGated(p) {
			continue
		}
		ownedByExclusive := mode == types.ModeGLMOff && podBelongsToQueue(p, exclusiveQueue, exclusiveQueue)
		ownedByReservation := reservationName != "" && p.Labels[ReservationLabelKey] == reservationName
		if !ownedByExclusive && !ownedByReservation {
			continue
		}
		if p.NodeName != "" && !slices.Contains(targetNodes, p.NodeName) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// ErrNilDependency is returned when required constructor dependencies are missing.
var ErrNilDependency = errors.New("required dependency is nil")
