package reconciler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/handoff"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/metrics"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeCluster struct {
	mu sync.Mutex

	reservations map[string]*types.ComputeReservation
	deployments  map[string][2]int32 // desired, ready
	lws          map[string][2]int32 // desired, ready
	pods         []PodSummary
	queues       map[string]string

	deletedPods     []string
	queueOps        []string // "name=policy" in exact call order
	mutations       int
	statusUpdateFn  func(cr *types.ComputeReservation) error
	listPodsErrFn   func(namespaces []string) error
	scaleDeployErr  error
	scaleLWSErr     error
	scaleDeployOps  int
	scaleLWSOps     int
}

func newFakeCluster() *fakeCluster {
	return &fakeCluster{
		reservations: make(map[string]*types.ComputeReservation),
		deployments: map[string][2]int32{
			"inference/glimmer15-mia": {1, 1},
		},
		lws: map[string][2]int32{
			"inference/glm53-native-tp2": {1, 1},
		},
		queues: map[string]string{
			"spark-residual":  StopPolicyNone,
			"spark-exclusive": StopPolicyHold,
		},
	}
}

func (f *fakeCluster) putReservation(cr *types.ComputeReservation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reservations[cr.Metadata.Name] = cr.DeepCopy()
}

func (f *fakeCluster) getReservation(name string) *types.ComputeReservation {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reservations[name].DeepCopy()
}

func (f *fakeCluster) ListReservations(_ context.Context, _ string) ([]types.ComputeReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]types.ComputeReservation, 0, len(f.reservations))
	for _, cr := range f.reservations {
		out = append(out, *cr.DeepCopy())
	}
	return out, nil
}

func (f *fakeCluster) UpdateReservation(_ context.Context, cr *types.ComputeReservation) (*types.ComputeReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations++
	existing, ok := f.reservations[cr.Metadata.Name]
	if !ok {
		return nil, errors.New("not found")
	}
	existing.Metadata.Finalizers = slices.Clone(cr.Metadata.Finalizers)
	return existing.DeepCopy(), nil
}

func (f *fakeCluster) UpdateReservationStatus(_ context.Context, cr *types.ComputeReservation) (*types.ComputeReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusUpdateFn != nil {
		if err := f.statusUpdateFn(cr); err != nil {
			return nil, err
		}
	}
	f.mutations++
	existing, ok := f.reservations[cr.Metadata.Name]
	if !ok {
		return nil, errors.New("not found")
	}
	existing.Status = cr.DeepCopy().Status
	return existing.DeepCopy(), nil
}

func (f *fakeCluster) GetDeploymentReplicas(_ context.Context, ns, name string) (int32, int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pair := f.deployments[ns+"/"+name]
	return pair[0], pair[1], nil
}

func (f *fakeCluster) ScaleDeployment(_ context.Context, ns, name string, replicas int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scaleDeployOps++
	if f.scaleDeployErr != nil {
		return f.scaleDeployErr
	}
	f.mutations++
	pair := f.deployments[ns+"/"+name]
	pair[0] = replicas
	if replicas == 0 {
		pair[1] = 0
	}
	f.deployments[ns+"/"+name] = pair
	return nil
}

func (f *fakeCluster) GetLeaderWorkerSetReplicas(_ context.Context, ns, name string) (int32, int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pair := f.lws[ns+"/"+name]
	return pair[0], pair[1], nil
}

func (f *fakeCluster) ScaleLeaderWorkerSet(_ context.Context, ns, name string, replicas int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scaleLWSOps++
	if f.scaleLWSErr != nil {
		return f.scaleLWSErr
	}
	f.mutations++
	pair := f.lws[ns+"/"+name]
	pair[0] = replicas
	if replicas == 0 {
		pair[1] = 0
	}
	f.lws[ns+"/"+name] = pair
	return nil
}

func (f *fakeCluster) ListPodsOnNodes(_ context.Context, namespaces, nodeNames []string) ([]PodSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listPodsErrFn != nil {
		if err := f.listPodsErrFn(namespaces); err != nil {
			return nil, err
		}
	}
	var out []PodSummary
	for _, p := range f.pods {
		if len(namespaces) > 0 && !slices.Contains(namespaces, p.Namespace) {
			continue
		}
		if len(nodeNames) > 0 && !slices.Contains(nodeNames, p.NodeName) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (f *fakeCluster) DeletePod(_ context.Context, ns, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations++
	f.deletedPods = append(f.deletedPods, ns+"/"+name)
	filtered := f.pods[:0]
	for _, p := range f.pods {
		if p.Namespace == ns && p.Name == name {
			continue
		}
		filtered = append(filtered, p)
	}
	f.pods = filtered
	return nil
}

func (f *fakeCluster) GetClusterQueueStopPolicy(_ context.Context, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queues[name], nil
}

func (f *fakeCluster) SetClusterQueueStopPolicy(_ context.Context, name, policy string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations++
	f.queues[name] = policy
	f.queueOps = append(f.queueOps, name+"="+policy)
	return nil
}

type fakeMetrics struct {
	mu          sync.Mutex
	running     map[string]int
	runningErr  map[string]error
	availBytes  map[string]int64
	availErr    map[string]error
}

func newFakeMetrics() *fakeMetrics {
	return &fakeMetrics{
		running: map[string]int{
			types.ModelGLM:     0,
			types.ModelGlimmer: 0,
		},
		runningErr: make(map[string]error),
		availBytes: map[string]int64{
			types.TargetSpark1: 100 << 30,
			types.TargetSpark2: 100 << 30,
		},
		availErr: make(map[string]error),
	}
}

func (m *fakeMetrics) GetInferenceRequestsRunning(_ context.Context, model string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.runningErr[model]; err != nil {
		return 0, err
	}
	return m.running[model], nil
}

func (m *fakeMetrics) GetEffectiveAvailableBytes(_ context.Context, target string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.availErr[target]; err != nil {
		return 0, err
	}
	return m.availBytes[target], nil
}

type fakeProbe struct {
	mu    sync.Mutex
	errs  map[string]error
	calls []string
}

func newFakeProbe() *fakeProbe {
	return &fakeProbe{errs: make(map[string]error)}
}

func (p *fakeProbe) SmokeTest(_ context.Context, model string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, model)
	return p.errs[model]
}

type fakeHandoff struct {
	mu     sync.Mutex
	states map[string]handoff.ModelState
	writes int
}

func newFakeHandoff() *fakeHandoff {
	return &fakeHandoff{states: make(map[string]handoff.ModelState)}
}

func (h *fakeHandoff) SetState(model string, st handoff.ModelState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.writes++
	h.states[model] = st
}

func (h *fakeHandoff) GetState(model string) handoff.ModelState {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.states[model]
	if !ok {
		return handoff.ModelState{Mode: handoff.ModePassThrough}
	}
	return st
}

func newTestReconciler(cfg Config) (*Reconciler, *fakeCluster, *fakeMetrics, *fakeProbe, *fakeHandoff, *fakeClock, *metrics.Registry) {
	fc := newFakeCluster()
	fm := newFakeMetrics()
	fp := newFakeProbe()
	fh := newFakeHandoff()
	clk := &fakeClock{now: time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)}
	reg := metrics.NewRegistry(cfg.DryRun)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := New(cfg, fc, fm, fp, fh, reg, clk, logger)
	return r, fc, fm, fp, fh, clk, reg
}

func TestGLMOffFullLifecycleAndAutoExpiryRestoration(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, fp, fh, clk, reg := newTestReconciler(cfg)
	ctx := context.Background()

	// Both inference pods start running on spark-1 & spark-2.
	fc.pods = []PodSummary{
		{Namespace: "inference", Name: "glm53-native-tp2-0", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{"inference.model": types.ModelGLM}},
		{Namespace: "inference", Name: "glm53-native-tp2-0-1", NodeName: types.NodeSpark2, Phase: "Running", Labels: map[string]string{"inference.model": types.ModelGLM}},
		{Namespace: "inference", Name: "glimmer15-mia-abc", NodeName: types.NodeSpark2, Phase: "Running", Labels: map[string]string{"inference.model": types.ModelGlimmer}},
	}
	fm.availBytes[types.TargetSpark1] = 35 << 30
	fm.availBytes[types.TargetSpark2] = 15 << 30

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "full-train",
			Namespace:         "compute",
			Generation:        1,
			CreationTimestamp: clk.Now(),
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "1h",
			Reason:  "full 2-spark training run",
			Holder:  "kelchm",
		},
	})

	// Tick 1 (Gate 1 + Gate 2): Pending -> Draining, finalizer stamped, Refuse on BOTH models.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	cr := fc.getReservation("full-train")
	if cr.Status.Phase != types.PhaseDraining {
		t.Fatalf("phase after tick 1 = %q, want Draining", cr.Status.Phase)
	}
	if !cr.HasFinalizer(types.FinalizerName) {
		t.Fatal("expected finalizer stamped in Gate 1")
	}
	if cr.Status.ExpiresAt == nil || !cr.Status.ExpiresAt.Equal(clk.Now().Add(time.Hour)) {
		t.Fatalf("unexpected expiresAt: %v", cr.Status.ExpiresAt)
	}
	if fh.GetState(types.ModelGLM).Mode != handoff.ModeRefuse || fh.GetState(types.ModelGlimmer).Mode != handoff.ModeRefuse {
		t.Fatalf("expected Refuse on both models, got GLM=%s Glimmer=%s", fh.GetState(types.ModelGLM).Mode, fh.GetState(types.ModelGlimmer).Mode)
	}

	// Tick 2 (Gate 3): requests_running > 0 keeps reservation in Draining without scaling down.
	fm.running[types.ModelGLM] = 2
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("must not scale down GLM while requests_running > 0")
	}
	if fc.queues["spark-residual"] != StopPolicyHoldAndDrain {
		t.Fatalf("expected spark-residual HoldAndDrain during glm-off drain, got %q", fc.queues["spark-residual"])
	}

	// Tick 3 (Gate 3): requests_running == 0 persists savedReplicas, pre-checks memguard, scales both to 0 -> VerifyingRelease.
	fm.running[types.ModelGLM] = 0
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	cr = fc.getReservation("full-train")
	if cr.Status.Phase != types.PhaseVerifyingRelease {
		t.Fatalf("phase after tick 3 = %q, want VerifyingRelease", cr.Status.Phase)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 0 || fc.lws["inference/glm53-native-tp2"][0] != 0 {
		t.Fatal("expected Glimmer and GLM scaled to 0")
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatal("must NOT unhold spark-exclusive before physical release verification")
	}

	// Tick 4 (Gate 4 blocked by pods still terminating): stays VerifyingRelease.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 4: %v", err)
	}
	if fc.getReservation("full-train").Status.Phase != types.PhaseVerifyingRelease || fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatal("must stay VerifyingRelease while inference pods exist")
	}

	// Tick 5 (Gate 4 blocked by low effective_available_bytes): pods gone, memory still 60 GiB < 96 GiB.
	fc.pods = nil
	fm.availBytes[types.TargetSpark1] = 100 << 30
	fm.availBytes[types.TargetSpark2] = 60 << 30
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 5: %v", err)
	}
	if fc.getReservation("full-train").Status.Phase != types.PhaseVerifyingRelease || fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatal("must NOT unhold spark-exclusive when spark-2 effective_available_bytes < 96 GiB")
	}

	// Tick 6 (Gate 4 passes): both Sparks >= 96 GiB -> spark-residual HoldAndDrain, spark-exclusive None -> Active.
	fm.availBytes[types.TargetSpark2] = 98 << 30
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 6: %v", err)
	}
	cr = fc.getReservation("full-train")
	if cr.Status.Phase != types.PhaseActive {
		t.Fatalf("phase after tick 6 = %q, want Active", cr.Status.Phase)
	}
	if cr.Status.ReleasedBytes != 98<<30 {
		t.Fatalf("releasedBytes = %d, want 98 GiB", cr.Status.ReleasedBytes)
	}
	if fc.queues["spark-residual"] != StopPolicyHoldAndDrain || fc.queues["spark-exclusive"] != StopPolicyNone {
		t.Fatalf("unexpected queue stopPolicies: %+v", fc.queues)
	}

	// Simulate an exclusive borrower pod running on spark-1 (managed by Kueue spark-exclusive)
	// plus compute-controller on an x86 core node (must never be touched).
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "exclusive-train-0", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{KueueQueueNameLabel: "spark-exclusive"}},
		{Namespace: "compute", Name: "compute-controller-0", NodeName: "k8s-prod-1", ServiceAccountName: ControllerServiceAccountName, Phase: "Running", Labels: map[string]string{ControllerAppLabelKey: ControllerAppLabelValue}},
	}

	// Tick 7 (Gate 5 triggered by TTL expiry): patches spark-exclusive HoldAndDrain and waits for Kueue to evict exclusive pod.
	clk.Advance(time.Hour)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 7: %v", err)
	}
	cr = fc.getReservation("full-train")
	if cr.Status.Phase != types.PhaseRestoring {
		t.Fatalf("phase after expiry = %q, want Restoring", cr.Status.Phase)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHoldAndDrain {
		t.Fatalf("expected spark-exclusive HoldAndDrain immediately on restoration, got %q", fc.queues["spark-exclusive"])
	}
	if slices.Contains(fc.deletedPods, "compute/compute-controller-0") {
		t.Fatal("must never evict compute-controller itself")
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 0 {
		t.Fatal("must wait for exclusive borrower pod to exit before scaling GLM back up")
	}

	// Simulate Kueue completing HoldAndDrain eviction of the exclusive pod.
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "compute-controller-0", NodeName: "k8s-prod-1", ServiceAccountName: ControllerServiceAccountName, Phase: "Running", Labels: map[string]string{ControllerAppLabelKey: ControllerAppLabelValue}},
	}

	// Tick 8: exclusive borrower gone -> scales GLM LWS back to 1.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 8: %v", err)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("expected GLM LWS scaled back to 1")
	}

	// Tick 9: GLM Ready -> smoke test GLM passes -> scales Glimmer back to 1.
	fc.lws["inference/glm53-native-tp2"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 9: %v", err)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 {
		t.Fatal("expected Glimmer scaled back to 1 after GLM smoke test passed")
	}

	// Tick 10: Glimmer Ready -> smoke test Glimmer passes -> restores spark-residual, Handoff, removes finalizer -> Expired.
	fc.deployments["inference/glimmer15-mia"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 10: %v", err)
	}
	cr = fc.getReservation("full-train")
	if cr.Status.Phase != types.PhaseExpired {
		t.Fatalf("final phase = %q, want Expired", cr.Status.Phase)
	}
	if cr.HasFinalizer(types.FinalizerName) {
		t.Fatal("expected finalizer removed after restoration succeeded")
	}
	restoredCond := cr.Status.FindCondition(types.ConditionRestored)
	if restoredCond == nil || restoredCond.Status != types.ConditionTrue || !strings.Contains(restoredCond.Message, "verified via real-token smoke test") {
		t.Fatalf("expected Restored=True citing smoke test, got %+v", restoredCond)
	}
	if fc.queues["spark-residual"] != StopPolicyNone {
		t.Fatalf("expected spark-residual restored to None, got %q", fc.queues["spark-residual"])
	}
	if fh.GetState(types.ModelGLM).Mode != handoff.ModePassThrough || fh.GetState(types.ModelGlimmer).Mode != handoff.ModePassThrough {
		t.Fatalf("expected PassThrough on both models after restore")
	}
	if !slices.Contains(fp.calls, types.ModelGLM) || !slices.Contains(fp.calls, types.ModelGlimmer) {
		t.Fatalf("expected real-token smoke tests for both models, got %v", fp.calls)
	}
	if reg.TransitionCount(types.ModeGLMOff, types.PhaseRestoring, types.PhaseExpired) != 1 {
		t.Fatal("expected Restoring->Expired transition counter incremented")
	}

	// Verify strict Kueue ordering: spark-residual=HoldAndDrain BEFORE spark-exclusive=None,
	// and spark-exclusive=HoldAndDrain BEFORE spark-residual=None (#2195 double-booking guard).
	wantOps := []string{
		"spark-residual=HoldAndDrain",
		"spark-exclusive=None",
		"spark-exclusive=HoldAndDrain",
		"spark-residual=None",
	}
	if !slices.Equal(fc.queueOps, wantOps) {
		t.Fatalf("queue transition order = %v, want %v", fc.queueOps, wantOps)
	}
}

func TestDisjointReservationsDoNotPrematurelyUnholdResidual(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fm.availBytes[types.TargetSpark1] = 40 << 30
	fm.availBytes[types.TargetSpark2] = 40 << 30
	t0 := clk.Now()

	// Two reservations that both hold spark-residual (non-overlapping targets:
	// quiet on spark-1 and quiet on spark-2).
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "q-spark1", Namespace: "compute", CreationTimestamp: t0},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeQuiet, Targets: []string{types.TargetSpark1}, TTL: "15m", Reason: "s1"},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "q-spark2", Namespace: "compute", CreationTimestamp: t0.Add(time.Second)},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeQuiet, Targets: []string{types.TargetSpark2}, TTL: "15m", Reason: "s2"},
	})

	// Admit both -> Active.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.getReservation("q-spark1").Status.Phase != types.PhaseActive || fc.getReservation("q-spark2").Status.Phase != types.PhaseActive {
		t.Fatalf("expected both disjoint quiet reservations Active")
	}

	// Cancel q-spark1 while q-spark2 is still Active -> spark-residual MUST remain Hold.
	r1 := fc.getReservation("q-spark1")
	r1.Spec.Canceled = true
	fc.putReservation(r1)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	if fc.getReservation("q-spark1").Status.Phase != types.PhaseCompleted {
		t.Fatalf("expected q-spark1 Completed, got %s", fc.getReservation("q-spark1").Status.Phase)
	}
	if fc.queues["spark-residual"] != StopPolicyHold {
		t.Fatal("must keep spark-residual Held while q-spark2 is still Active")
	}

	// Cancel q-spark2 -> now spark-residual restores to None.
	r2 := fc.getReservation("q-spark2")
	r2.Spec.Canceled = true
	fc.putReservation(r2)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 4: %v", err)
	}
	if fc.queues["spark-residual"] != StopPolicyNone {
		t.Fatal("expected spark-residual restored to None once all holders finished")
	}
}

func TestGlimmerOffNeverTouchesGLM(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, _, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fm.availBytes[types.TargetSpark2] = 30 << 30
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "glimmer-only",
			Namespace:         "compute",
			Generation:        1,
			CreationTimestamp: clk.Now(),
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGlimmerOff,
			Targets: []string{types.TargetSpark2},
			TTL:     "30m",
			Reason:  "free spark-2 memory without disturbing GLM",
		},
	})

	// Tick 1: Admit -> Draining, Glimmer enters Hold (45s), GLM untouched.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if fh.GetState(types.ModelGlimmer).Mode != handoff.ModeHold {
		t.Fatalf("expected Glimmer in Hold during drain, got %s", fh.GetState(types.ModelGlimmer).Mode)
	}
	if fh.GetState(types.ModelGLM).Mode != handoff.ModePassThrough {
		t.Fatalf("glimmer-off must NEVER touch GLM gateway state, got %s", fh.GetState(types.ModelGLM).Mode)
	}

	// Tick 2: Drain -> VerifyingRelease (Glimmer scaled 1->0, GLM untouched).
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 0 {
		t.Fatal("expected Glimmer scaled to 0")
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("glimmer-off must NEVER scale GLM LWS")
	}

	// Tick 3: Verify release -> Active (Glimmer enters Refuse, spark-exclusive remains Hold).
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	if fc.getReservation("glimmer-only").Status.Phase != types.PhaseActive {
		t.Fatalf("expected Active, got %s", fc.getReservation("glimmer-only").Status.Phase)
	}
	if fh.GetState(types.ModelGlimmer).Mode != handoff.ModeRefuse {
		t.Fatalf("expected Glimmer in Refuse while Active, got %s", fh.GetState(types.ModelGlimmer).Mode)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatal("glimmer-off must keep spark-exclusive Held while GLM is resident")
	}

	// Cancel via DeletionTimestamp -> restores Glimmer -> Completed & removes finalizer.
	now := clk.Now()
	cr := fc.getReservation("glimmer-only")
	cr.Metadata.DeletionTimestamp = &now
	fc.putReservation(cr)

	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 4 (delete -> restore): %v", err)
	}
	if fh.GetState(types.ModelGlimmer).Mode != handoff.ModeHold {
		t.Fatalf("expected Glimmer in Hold while restoring, got %s", fh.GetState(types.ModelGlimmer).Mode)
	}
	fc.deployments["inference/glimmer15-mia"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 5 (smoke pass -> complete): %v", err)
	}
	cr = fc.getReservation("glimmer-only")
	if cr.Status.Phase != types.PhaseCompleted || cr.HasFinalizer(types.FinalizerName) {
		t.Fatalf("expected Completed without finalizer, got phase=%s finalizers=%v", cr.Status.Phase, cr.Metadata.Finalizers)
	}
	if fh.GetState(types.ModelGlimmer).Mode != handoff.ModePassThrough {
		t.Fatal("expected Glimmer restored to PassThrough")
	}
}

func TestQuietModeHoldsResidualWithoutTouchingInference(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, fp, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "quiet-run", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeQuiet,
			Targets: []string{types.TargetSpark1},
			TTL:     "15m",
			Reason:  "quiet latency check",
		},
	})

	// Tick 1: Pending -> Draining. Tick 2: Draining -> Active.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.getReservation("quiet-run").Status.Phase != types.PhaseActive {
		t.Fatalf("expected Active, got %s", fc.getReservation("quiet-run").Status.Phase)
	}
	if fc.queues["spark-residual"] != StopPolicyHold || fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatalf("unexpected queues: %+v", fc.queues)
	}
	if fh.writes != 0 {
		t.Fatalf("quiet mode must not write gateway handoff state, writes=%d", fh.writes)
	}

	// Cancel via spec.canceled=true -> Completed, spark-residual back to None.
	cr := fc.getReservation("quiet-run")
	cr.Spec.Canceled = true
	fc.putReservation(cr)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	cr = fc.getReservation("quiet-run")
	if cr.Status.Phase != types.PhaseCompleted || cr.HasFinalizer(types.FinalizerName) {
		t.Fatalf("expected Completed without finalizer, got %+v", cr.Status)
	}
	if fc.queues["spark-residual"] != StopPolicyNone {
		t.Fatal("expected spark-residual restored to None")
	}
	if len(fp.calls) != 0 {
		t.Fatalf("quiet mode should not probe inference, calls=%v", fp.calls)
	}
}

func TestGLMShrinkUnconditionallyRejected(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, _, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "shrink-try", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMShrink,
			Targets: []string{types.TargetSpark1},
			TTL:     "1h",
			Reason:  "try standby",
		},
	})
	// Even a pre-existing glm-shrink object somehow placed in Draining must fail cleanly and never enter Active.
	exp := clk.Now().Add(time.Hour)
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "shrink-draining", Namespace: "compute", CreationTimestamp: clk.Now(), Finalizers: []string{types.FinalizerName}},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMShrink,
			Targets: []string{types.TargetSpark1},
			TTL:     "1h",
			Reason:  "stale draining standby",
		},
		Status: types.ComputeReservationStatus{Phase: types.PhaseDraining, ExpiresAt: &exp},
	})

	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	cr := fc.getReservation("shrink-try")
	if cr.Status.Phase != types.PhaseFailed {
		t.Fatalf("phase = %q, want Failed", cr.Status.Phase)
	}
	if !strings.Contains(cr.Status.Message, "1-Spark standby GLM transition") {
		t.Fatalf("unexpected rejection message: %q", cr.Status.Message)
	}
	if cr.HasFinalizer(types.FinalizerName) {
		t.Fatal("rejected glm-shrink must not stamp finalizer")
	}
	crDraining := fc.getReservation("shrink-draining")
	if crDraining.Status.Phase != types.PhaseFailed || crDraining.HasFinalizer(types.FinalizerName) {
		t.Fatalf("pre-existing draining glm-shrink must fail cleanly without finalizer, got phase=%q finalizers=%v", crDraining.Status.Phase, crDraining.Metadata.Finalizers)
	}
	if blocked, _ := r.RestorationBlocked(); blocked {
		t.Fatal("rejected glm-shrink must not trigger RestorationBlocked")
	}
	if fh.writes != 0 {
		t.Fatal("rejected glm-shrink must not touch gateway state")
	}
}

func TestMutualExclusionOverlappingTargetsWaitInPending(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	t0 := clk.Now()
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "res-a", Namespace: "compute", CreationTimestamp: t0},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeQuiet,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "30m",
			Reason:  "first reservation",
		},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "res-b", Namespace: "compute", CreationTimestamp: t0.Add(time.Second)},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGlimmerOff,
			Targets: []string{types.TargetSpark2},
			TTL:     "30m",
			Reason:  "overlapping reservation",
		},
	})

	// Tick 1: res-a admitted to Draining; res-b MUST remain Pending with TargetBusy.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if fc.getReservation("res-a").Status.Phase != types.PhaseDraining {
		t.Fatalf("res-a phase = %q, want Draining", fc.getReservation("res-a").Status.Phase)
	}
	resB := fc.getReservation("res-b")
	if resB.EffectivePhase() != types.PhasePending {
		t.Fatalf("res-b phase = %q, want Pending", resB.Status.Phase)
	}
	condB := resB.Status.FindCondition(types.ConditionReady)
	if condB == nil || condB.Reason != "TargetBusy" {
		t.Fatalf("expected TargetBusy condition on res-b, got %+v", condB)
	}

	// Complete res-a -> next tick admits res-b.
	resA := fc.getReservation("res-a")
	resA.Spec.Canceled = true
	fc.putReservation(resA)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.getReservation("res-a").Status.Phase != types.PhaseCompleted {
		t.Fatalf("res-a phase = %q, want Completed", fc.getReservation("res-a").Status.Phase)
	}
	if fc.getReservation("res-b").Status.Phase != types.PhaseDraining {
		t.Fatalf("res-b phase after res-a completed = %q, want Draining", fc.getReservation("res-b").Status.Phase)
	}
}

func TestDrainTimeoutFailsCleanlyWithoutKillingActiveStreams(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, _, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fm.running[types.ModelGLM] = 3
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "drain-busy", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec: types.ComputeReservationSpec{
			Mode:         types.ModeGLMOff,
			Targets:      []string{types.TargetSpark1, types.TargetSpark2},
			TTL:          "1h",
			DrainTimeout: "30s",
			Reason:       "test drain timeout",
		},
	})

	// Tick 1: Admit -> Draining.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	// Tick 2: Still busy at +10s -> remains Draining.
	clk.Advance(10 * time.Second)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.getReservation("drain-busy").Status.Phase != types.PhaseDraining {
		t.Fatal("expected still Draining before timeout")
	}

	// Tick 3: Exceeds 30s drainTimeout -> Failed, gateway reverted, GLM untouched!
	clk.Advance(25 * time.Second)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	cr := fc.getReservation("drain-busy")
	if cr.Status.Phase != types.PhaseFailed {
		t.Fatalf("phase = %q, want Failed", cr.Status.Phase)
	}
	if cr.HasFinalizer(types.FinalizerName) {
		t.Fatal("expected finalizer removed on clean drain abort")
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 || fc.deployments["inference/glimmer15-mia"][0] != 1 {
		t.Fatal("must NOT scale down inference on drain timeout")
	}
	if fh.GetState(types.ModelGLM).Mode != handoff.ModePassThrough || fh.GetState(types.ModelGlimmer).Mode != handoff.ModePassThrough {
		t.Fatal("expected gateway notice reverted to PassThrough on drain timeout")
	}
	if fc.queues["spark-residual"] != StopPolicyNone {
		t.Fatal("expected spark-residual restored to None on drain timeout")
	}
	if blocked, _ := r.RestorationBlocked(); blocked {
		t.Fatal("drain timeout without teardown must not trigger RestorationBlocked")
	}
}

func TestFailClosedRestorationLockBlocksNewAdmissionsUntilGLMSmokePasses(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, fp, fh, clk, reg := newTestReconciler(cfg)
	ctx := context.Background()

	zero := int32(0)
	one := int32(1)
	exp := clk.Now().Add(-time.Minute)
	fc.lws["inference/glm53-native-tp2"] = [2]int32{1, 1}
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
	fc.queues["spark-residual"] = StopPolicyHold
	fc.queues["spark-exclusive"] = StopPolicyHold
	fp.errs[types.ModelGLM] = errors.New("HTTP 500 CUDA init failed")

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "res-restoring",
			Namespace:         "compute",
			CreationTimestamp: clk.Now().Add(-time.Hour),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "1h",
			Reason:  "previous reservation",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseRestoring,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{GLM: &one, Glimmer: &zero},
		},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "res-next",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeQuiet,
			Targets: []string{types.TargetSpark1},
			TTL:     "15m",
			Reason:  "next reservation must be blocked",
		},
	})

	// Tick 1: GLM smoke test fails -> enters RestorationBlocked, blocks res-next!
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if blocked, _ := r.RestorationBlocked(); !blocked {
		t.Fatal("expected RestorationBlocked=true after smoke test failure")
	}
	if !strings.Contains(reg.Render(), "compute_controller_restoration_blocked 1") {
		t.Fatal("expected compute_controller_restoration_blocked 1 in metrics")
	}
	r1 := fc.getReservation("res-restoring")
	if cond := r1.Status.FindCondition(types.ConditionRestored); cond == nil || cond.Status != types.ConditionFalse {
		t.Fatalf("expected Restored=False on res-restoring, got %+v", cond)
	}
	if !r1.HasFinalizer(types.FinalizerName) {
		t.Fatal("must keep finalizer while restoration smoke test fails")
	}
	if fc.queues["spark-residual"] != StopPolicyHold {
		t.Fatal("must keep spark-residual held while restoration fails")
	}
	r2 := fc.getReservation("res-next")
	if r2.EffectivePhase() != types.PhasePending {
		t.Fatalf("res-next must remain Pending while locked, got %s", r2.Status.Phase)
	}
	if cond := r2.Status.FindCondition(types.ConditionReady); cond == nil || cond.Reason != "RestorationBlocked" {
		t.Fatalf("expected RestorationBlocked condition on res-next, got %+v", cond)
	}

	// Simulate controller restart: brand-new Reconciler reconstructs lock from persisted Restored=False!
	rRestart := New(cfg, fc, newFakeMetrics(), fp, fh, reg, clk, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := rRestart.ReconcileOnce(ctx); err != nil {
		t.Fatalf("restarted tick: %v", err)
	}
	if blocked, _ := rRestart.RestorationBlocked(); !blocked {
		t.Fatal("restarted controller must retain fail-closed RestorationBlocked lock")
	}
	if fc.getReservation("res-next").EffectivePhase() != types.PhasePending {
		t.Fatal("restarted controller must still refuse res-next")
	}

	// GLM recovers -> smoke test succeeds -> res-restoring completes, lock clears, res-next admits!
	fp.errs[types.ModelGLM] = nil
	if err := rRestart.ReconcileOnce(ctx); err != nil {
		t.Fatalf("recovery tick: %v", err)
	}
	if blocked, _ := rRestart.RestorationBlocked(); blocked {
		t.Fatal("expected RestorationBlocked cleared after GLM smoke test passes")
	}
	if fc.getReservation("res-restoring").Status.Phase != types.PhaseExpired {
		t.Fatalf("res-restoring phase = %q, want Expired", fc.getReservation("res-restoring").Status.Phase)
	}
	if fc.getReservation("res-next").Status.Phase != types.PhaseDraining {
		t.Fatalf("res-next should admit after recovery, got %q", fc.getReservation("res-next").Status.Phase)
	}
}

func TestDryRunZeroMutationsZeroProbesAndPreflight(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = true
	r, fc, _, fp, fh, clk, reg := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	expPast := clk.Now().Add(-time.Minute)
	expFuture := clk.Now().Add(time.Hour)
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "borrower-pod", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{KueueQueueNameLabel: "spark-exclusive"}},
	}

	// Seed reservations in every lifecycle phase simultaneously, including
	// pre-existing Restoring (with ready replicas!) AND persisted Restored=False lock.
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "p-pending", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeGLMOff, Targets: []string{types.TargetSpark1, types.TargetSpark2}, TTL: "1h", Reason: "pending"},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "p-shrink", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeGLMShrink, Targets: []string{types.TargetSpark1}, TTL: "1h", Reason: "shrink"},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "p-draining", Namespace: "compute", CreationTimestamp: clk.Now(), Finalizers: []string{types.FinalizerName}},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeGlimmerOff, Targets: []string{types.TargetSpark2}, TTL: "1h", Reason: "draining"},
		Status:   types.ComputeReservationStatus{Phase: types.PhaseDraining, ExpiresAt: &expFuture},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "p-expired", Namespace: "compute", CreationTimestamp: clk.Now().Add(-2 * time.Hour), Finalizers: []string{types.FinalizerName}},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeGLMOff, Targets: []string{types.TargetSpark1, types.TargetSpark2}, TTL: "1h", Reason: "expired"},
		Status:   types.ComputeReservationStatus{Phase: types.PhaseActive, ExpiresAt: &expPast},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "p-restoring", Namespace: "compute", CreationTimestamp: clk.Now().Add(-3 * time.Hour), Finalizers: []string{types.FinalizerName}},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeGlimmerOff, Targets: []string{types.TargetSpark2}, TTL: "1h", Reason: "restoring"},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseRestoring,
			ExpiresAt:     &expPast,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one},
		},
	})
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "p-locked", Namespace: "compute", CreationTimestamp: clk.Now().Add(-4 * time.Hour), Finalizers: []string{types.FinalizerName}},
		Spec:     types.ComputeReservationSpec{Mode: types.ModeGLMOff, Targets: []string{types.TargetSpark1, types.TargetSpark2}, TTL: "1h", Reason: "locked"},
		Status: types.ComputeReservationStatus{
			Phase: types.PhaseCompleted,
			Conditions: []types.Condition{
				{Type: types.ConditionRestored, Status: types.ConditionFalse, Reason: "SmokeTestFailed", Message: "real-token smoke test failed for GLM-5.3-Flash: boom"},
			},
		},
	})

	// Run multiple ticks to verify zero mutations, zero smoke POSTs, and zero phantom transition increments.
	for tick := 1; tick <= 2; tick++ {
		if err := r.ReconcileOnce(ctx); err != nil {
			t.Fatalf("dry-run reconcile tick %d failed: %v", tick, err)
		}
	}
	if fc.mutations != 0 {
		t.Fatalf("dry-run performed %d Kubernetes mutations, want 0", fc.mutations)
	}
	if fh.writes != 0 {
		t.Fatalf("dry-run performed %d gateway state writes, want 0", fh.writes)
	}
	if len(fp.calls) != 0 {
		t.Fatalf("dry-run MUST NEVER issue smoke-test POSTs, got calls=%v", fp.calls)
	}
	if got := reg.TransitionCount(types.ModeGLMOff, types.PhasePending, types.PhaseDraining); got != 0 {
		t.Fatalf("dry-run must NOT increment transitions_total, got %d", got)
	}
	rendered := reg.Render()
	for _, want := range []string{
		"compute_controller_dry_run 1",
		`compute_controller_preflight_ok{check="memguard_spark-1"} 1`,
		`compute_controller_preflight_ok{check="memguard_spark-2"} 1`,
		`compute_controller_preflight_ok{check="inference_metrics_glm"} 1`,
		`compute_controller_preflight_ok{check="inference_metrics_glimmer"} 1`,
		`compute_controller_preflight_ok{check="clusterqueue_spark-residual"} 1`,
		`compute_controller_preflight_ok{check="clusterqueue_spark-exclusive"} 1`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("dry-run metrics missing %q:\n%s", want, rendered)
		}
	}
}

// Regression test for Blocker B1 (Opus injected status-conflict test):
// savedReplicas MUST be persisted to CRD status BEFORE any scale-down call.
func TestSavedReplicasPersistedBeforeScaleDownStatusConflict(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "b1-conflict", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "1h",
			Reason:  "b1 status conflict test",
		},
	})

	// Tick 1: Pending -> Draining.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	// Inject 409 Conflict on savedReplicas status persistence BEFORE scaling down.
	fc.statusUpdateFn = func(cr *types.ComputeReservation) error {
		if cr.Status.Phase == types.PhaseDraining && cr.Status.SavedReplicas != nil {
			return errors.New("409 Conflict: resourceVersion mismatch")
		}
		return nil
	}
	if err := r.ReconcileOnce(ctx); err == nil {
		t.Fatal("expected error from injected 409 Conflict on savedReplicas write")
	}
	if fc.scaleDeployOps != 0 || fc.scaleLWSOps != 0 {
		t.Fatalf("MUST NOT call any scale-down API when savedReplicas persistence fails (deploy=%d lws=%d)", fc.scaleDeployOps, fc.scaleLWSOps)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 || fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("inference replicas must remain 1 when savedReplicas persistence fails")
	}

	// Now allow savedReplicas write to succeed, but inject 409 Conflict on the subsequent
	// Draining -> VerifyingRelease status transition AFTER scale-down.
	fc.statusUpdateFn = func(cr *types.ComputeReservation) error {
		if cr.Status.Phase == types.PhaseVerifyingRelease {
			return errors.New("409 Conflict on Draining->VerifyingRelease")
		}
		return nil
	}
	if err := r.ReconcileOnce(ctx); err == nil {
		t.Fatal("expected error from injected 409 Conflict on VerifyingRelease transition")
	}
	// Workloads were scaled to 0, AND savedReplicas={1,1} was ALREADY persisted on the API server!
	persisted := fc.getReservation("b1-conflict")
	if persisted.Status.SavedReplicas == nil || persisted.Status.SavedReplicas.Glimmer == nil || *persisted.Status.SavedReplicas.Glimmer != 1 ||
		persisted.Status.SavedReplicas.GLM == nil || *persisted.Status.SavedReplicas.GLM != 1 {
		t.Fatalf("expected persisted savedReplicas={1,1} surviving transition conflict, got %+v", persisted.Status.SavedReplicas)
	}

	// Next tick (conflict cleared): must NOT overwrite savedReplicas with {0,0}; advances cleanly to VerifyingRelease.
	fc.statusUpdateFn = nil
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("recovery tick: %v", err)
	}
	persisted = fc.getReservation("b1-conflict")
	if persisted.Status.Phase != types.PhaseVerifyingRelease {
		t.Fatalf("phase = %q, want VerifyingRelease", persisted.Status.Phase)
	}
	if *persisted.Status.SavedReplicas.Glimmer != 1 || *persisted.Status.SavedReplicas.GLM != 1 {
		t.Fatalf("savedReplicas overwritten after conflict: %+v", persisted.Status.SavedReplicas)
	}
}

// Regression test for Blocker B1: partial scale-down failure (Glimmer scaled 1->0,
// then GLM scale fails) MUST route through Restoring instead of stranding Glimmer at 0.
func TestPartialScaleDownFailureRoutesThroughRestoring(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, fp, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "b1-partial", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "1h",
			Reason:  "partial scale-down test",
		},
	})
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	// Fail GLM scale-down AFTER Glimmer scales to 0.
	fc.scaleLWSErr = errors.New("apiserver timeout scaling LWS")
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2 (partial scale -> restoring): %v", err)
	}
	cr := fc.getReservation("b1-partial")
	if cr.Status.Phase != types.PhaseRestoring {
		t.Fatalf("phase after partial scale-down failure = %q, want Restoring", cr.Status.Phase)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 {
		t.Fatalf("expected Glimmer immediately queued back to 1 during Restoring, got %d", fc.deployments["inference/glimmer15-mia"][0])
	}

	// Glimmer becomes Ready -> smoke tests pass -> finishes Failed with Restored=True, finalizer removed, queues/handoff clean.
	fc.scaleLWSErr = nil
	fc.deployments["inference/glimmer15-mia"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3 (restore complete): %v", err)
	}
	cr = fc.getReservation("b1-partial")
	if cr.Status.Phase != types.PhaseFailed {
		t.Fatalf("final phase = %q, want Failed", cr.Status.Phase)
	}
	if cr.HasFinalizer(types.FinalizerName) {
		t.Fatal("expected finalizer removed after abort restoration")
	}
	cond := cr.Status.FindCondition(types.ConditionRestored)
	if cond == nil || cond.Status != types.ConditionTrue {
		t.Fatalf("expected Restored=True after recovery, got %+v", cond)
	}
	if !slices.Contains(fp.calls, types.ModelGlimmer) {
		t.Fatalf("expected Glimmer smoke test executed, calls=%v", fp.calls)
	}
	if fc.queues["spark-residual"] != StopPolicyNone {
		t.Fatalf("expected spark-residual restored to None, got %q", fc.queues["spark-residual"])
	}
	if fh.GetState(types.ModelGLM).Mode != handoff.ModePassThrough || fh.GetState(types.ModelGlimmer).Mode != handoff.ModePassThrough {
		t.Fatal("expected gateway PassThrough after partial scale-down recovery")
	}
}

// Regression test for Blocker B1: drain timeout AFTER a workload was already
// scaled down MUST route through Restoring rather than straight to Failed.
func TestDrainTimeoutAfterPartialScaleRoutesThroughRestoring(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	exp := clk.Now().Add(time.Hour)
	// Simulate controller resuming a Draining reservation where Glimmer was already scaled to 0
	// while savedReplicas={1,1} was persisted, and GLM still has active streams past drainTimeout.
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{1, 1}
	fm.running[types.ModelGLM] = 2

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "b1-drain-partial",
			Namespace:         "compute",
			CreationTimestamp: clk.Now().Add(-5 * time.Minute),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:         types.ModeGLMOff,
			Targets:      []string{types.TargetSpark1, types.TargetSpark2},
			TTL:          "1h",
			DrainTimeout: "30s",
			Reason:       "drain timeout after partial scale",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseDraining,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
			Conditions: []types.Condition{
				{Type: types.ConditionDrained, Status: types.ConditionFalse, LastTransitionTime: clk.Now().Add(-time.Minute), Reason: "Draining", Message: "draining"},
			},
		},
	})

	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	cr := fc.getReservation("b1-drain-partial")
	if cr.Status.Phase != types.PhaseRestoring {
		t.Fatalf("drain timeout after partial scale must enter Restoring (not Failed), got %q", cr.Status.Phase)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 {
		t.Fatal("expected Glimmer scaled back up to 1")
	}
}

// Regression test for Blocker B1: Restored=True MUST NOT claim "verified via
// real-token smoke test" when no smoke probe actually executed (e.g. savedReplicas == 0).
func TestRestoredTrueNeverClaimsSmokeTestWhenNoModelsRestored(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, fp, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	zero := int32(0)
	exp := clk.Now().Add(-time.Minute)
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "zero-saved",
			Namespace:         "compute",
			CreationTimestamp: clk.Now().Add(-time.Hour),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGlimmerOff,
			Targets: []string{types.TargetSpark2},
			TTL:     "30m",
			Reason:  "glimmer already at 0",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseRestoring,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &zero},
		},
	})

	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(fp.calls) != 0 {
		t.Fatalf("expected 0 smoke probes when savedReplicas=0, got %v", fp.calls)
	}
	cr := fc.getReservation("zero-saved")
	cond := cr.Status.FindCondition(types.ConditionRestored)
	if cond == nil || cond.Status != types.ConditionTrue {
		t.Fatalf("expected Restored=True, got %+v", cond)
	}
	if strings.Contains(cond.Message, "verified via real-token smoke test") {
		t.Fatalf("Restored=True message falsely claimed smoke test verification: %q", cond.Message)
	}
}

// Regression test for Blocker B2 / High H2: spark-exclusive MUST stay closed
// while any spark-residual pod is running on spark-1 OR Pending unassigned.
func TestSparkExclusiveStaysClosedWhileResidualPodActiveOrPending(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	exp := clk.Now().Add(time.Hour)
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
	fm.availBytes[types.TargetSpark1] = 100 << 30
	fm.availBytes[types.TargetSpark2] = 100 << 30

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "b2-no-double-book",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "1h",
			Reason:  "prevent double booking",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseVerifyingRelease,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
			Conditions: []types.Condition{
				{Type: types.ConditionReleased, Status: types.ConditionFalse, LastTransitionTime: clk.Now(), Reason: "VerifyingRelease", Message: "verifying"},
			},
		},
	})

	// Case 1: Active residual pod running on spark-1 -> spark-residual patched HoldAndDrain, spark-exclusive MUST stay Hold!
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "atlas-residual-0", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{KueueQueueNameLabel: "spark"}},
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1 (running residual): %v", err)
	}
	if fc.queues["spark-residual"] != StopPolicyHoldAndDrain {
		t.Fatalf("expected spark-residual=HoldAndDrain, got %q", fc.queues["spark-residual"])
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatalf("MUST NOT open spark-exclusive while residual pod runs on spark-1, got %q", fc.queues["spark-exclusive"])
	}
	if fc.getReservation("b2-no-double-book").Status.Phase != types.PhaseVerifyingRelease {
		t.Fatal("reservation must stay in VerifyingRelease while residual pod is running")
	}

	// Case 2: Pending unassigned residual pod (NodeName == "") in build-jobs -> spark-exclusive STILL stays Hold!
	fc.pods = []PodSummary{
		{Namespace: "build-jobs", Name: "nix-build-pending", NodeName: "", Phase: "Pending", Labels: map[string]string{KueueQueueNameLabel: "spark"}},
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2 (pending unassigned residual): %v", err)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatalf("MUST NOT open spark-exclusive while Pending unassigned spark pod exists, got %q", fc.queues["spark-exclusive"])
	}

	// Case 3: Residual pods drained; only a Pending spark-exclusive pod waiting to admit -> spark-exclusive opens!
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "queued-exclusive-0", NodeName: "", Phase: "Pending", Labels: map[string]string{KueueQueueNameLabel: "spark-exclusive"}},
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3 (residual drained): %v", err)
	}
	if fc.queues["spark-exclusive"] != StopPolicyNone {
		t.Fatalf("expected spark-exclusive=None once residual pods drained, got %q", fc.queues["spark-exclusive"])
	}
	if fc.getReservation("b2-no-double-book").Status.Phase != types.PhaseActive {
		t.Fatalf("expected Active once residual drained and memory verified, got %q", fc.getReservation("b2-no-double-book").Status.Phase)
	}
}

// Regression test for Blocker B3 / High H3: expiry patches spark-exclusive to
// HoldAndDrain and NEVER blindly deletes pre-existing spark-residual pods.
func TestExpiryUsesHoldAndDrainAndNeverDeletesResidualPods(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	exp := clk.Now().Add(-time.Minute)
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
	fc.queues["spark-residual"] = StopPolicyHoldAndDrain
	fc.queues["spark-exclusive"] = StopPolicyNone

	// Both an exclusive pod AND an unrelated pre-existing spark-residual pod exist.
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "excl-job-0", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{KueueQueueNameLabel: "spark-exclusive"}},
		{Namespace: "build-jobs", Name: "preexisting-residual-0", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{KueueQueueNameLabel: "spark"}},
	}

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "b3-safe-expiry",
			Namespace:         "compute",
			CreationTimestamp: clk.Now().Add(-time.Hour),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "30m",
			Reason:  "safe expiry test",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseActive,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
		},
	})

	// Tick 1: Expiry enters Restoring, patches spark-exclusive=HoldAndDrain, deletes ZERO pods.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHoldAndDrain {
		t.Fatalf("expected spark-exclusive=HoldAndDrain on expiry, got %q", fc.queues["spark-exclusive"])
	}
	if len(fc.deletedPods) != 0 {
		t.Fatalf("expiry must NOT blindly delete pods (Kueue HoldAndDrain evicts exclusive jobs), deleted=%v", fc.deletedPods)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 0 {
		t.Fatal("must wait for exclusive pod to exit before scaling GLM")
	}

	// Kueue drains excl-job-0 while preexisting-residual-0 remains untouched!
	fc.pods = []PodSummary{
		{Namespace: "build-jobs", Name: "preexisting-residual-0", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{KueueQueueNameLabel: "spark"}},
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2 (exclusive drained -> scale GLM): %v", err)
	}
	if len(fc.deletedPods) != 0 {
		t.Fatalf("preexisting residual pod MUST NEVER be deleted, deleted=%v", fc.deletedPods)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("expected GLM scaled back to 1 once exclusive pod exited (unrelated residual pod must not block or be deleted)")
	}
}

// Regression test for High H1: reconcileActive re-asserts spark-residual and
// spark-exclusive stopPolicies on every tick against external Flux drift.
func TestActiveReAssertsQueuePoliciesAgainstFluxDrift(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	exp := clk.Now().Add(time.Hour)
	// Simulate Flux hourly reconcile reverting clusterqueues.yaml during Active!
	fc.queues["spark-residual"] = StopPolicyNone
	fc.queues["spark-exclusive"] = StopPolicyHold

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "h1-flux-drift",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "2h",
			Reason:  "flux drift test",
		},
		Status: types.ComputeReservationStatus{
			Phase:     types.PhaseActive,
			ExpiresAt: &exp,
		},
	})

	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if fc.queues["spark-residual"] != StopPolicyHoldAndDrain || fc.queues["spark-exclusive"] != StopPolicyNone {
		t.Fatalf("expected drifted queues re-asserted, got %+v", fc.queues)
	}
	wantOps := []string{"spark-residual=HoldAndDrain", "spark-exclusive=None"}
	if !slices.Equal(fc.queueOps, wantOps) {
		t.Fatalf("queue re-assertion order = %v, want %v (residual must be re-held before exclusive opens)", fc.queueOps, wantOps)
	}
}

// Regression test for High H4: Draining MUST pre-check spark-memguard readiness
// & freshness on ALL target Sparks BEFORE scaling down any inference workload.
func TestDrainingPreChecksMemguardBeforeScaleDown(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, _, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	fm.availErr[types.TargetSpark2] = errors.New("spark-memguard metrics on spark-2 are stale")

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{Name: "h4-memguard-precheck", Namespace: "compute", CreationTimestamp: clk.Now()},
		Spec: types.ComputeReservationSpec{
			Mode:         types.ModeGLMOff,
			Targets:      []string{types.TargetSpark1, types.TargetSpark2},
			TTL:          "1h",
			DrainTimeout: "30s",
			Reason:       "memguard precheck",
		},
	})

	// Tick 1: Pending -> Draining.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	// Tick 2: requests_running == 0, but spark-2 memguard is stale -> MUST NOT scale down Glimmer or GLM!
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 || fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("MUST NOT scale down inference when spark-memguard pre-check fails")
	}
	cr := fc.getReservation("h4-memguard-precheck")
	if cr.Status.Phase != types.PhaseDraining {
		t.Fatalf("phase = %q, want Draining", cr.Status.Phase)
	}
	if cond := cr.Status.FindCondition(types.ConditionDrained); cond == nil || cond.Reason != "MemguardUnavailable" {
		t.Fatalf("expected Drained Reason=MemguardUnavailable, got %+v", cond)
	}

	// Advancing past drainTimeout while memguard stays stale fails cleanly without scaling down inference.
	clk.Advance(35 * time.Second)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3 (timeout): %v", err)
	}
	cr = fc.getReservation("h4-memguard-precheck")
	if cr.Status.Phase != types.PhaseFailed || cr.HasFinalizer(types.FinalizerName) {
		t.Fatalf("expected clean Failed without finalizer, got phase=%q finalizers=%v", cr.Status.Phase, cr.Metadata.Finalizers)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 || fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("inference must remain untouched after pre-check timeout")
	}
	if fh.GetState(types.ModelGLM).Mode != handoff.ModePassThrough {
		t.Fatal("expected gateway PassThrough after pre-check abort")
	}
}

// Regression test for Astra Medium: bounded release timeout in VerifyingRelease
// automatically routes through Restoring instead of stranding GLM at 0 for 8h.
func TestVerifyingReleaseTimeoutRoutesThroughRestoring(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	cfg.ReleaseTimeout = 5 * time.Minute
	r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	exp := clk.Now().Add(8 * time.Hour)
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
	fm.availBytes[types.TargetSpark1] = 100 << 30
	fm.availBytes[types.TargetSpark2] = 40 << 30 // Stuck below 96 GiB threshold!

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "release-timeout",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "8h",
			Reason:  "release timeout test",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseVerifyingRelease,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
			Conditions: []types.Condition{
				{Type: types.ConditionReleased, Status: types.ConditionFalse, LastTransitionTime: clk.Now(), Reason: "VerifyingRelease", Message: "waiting"},
			},
		},
	})

	// Before 5m: stays VerifyingRelease.
	clk.Advance(4 * time.Minute)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1 (4m): %v", err)
	}
	if fc.getReservation("release-timeout").Status.Phase != types.PhaseVerifyingRelease {
		t.Fatal("expected still VerifyingRelease before releaseTimeout")
	}

	// Past 5m: automatically transitions to Restoring and begins restoring GLM!
	clk.Advance(2 * time.Minute)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2 (6m -> timeout): %v", err)
	}
	cr := fc.getReservation("release-timeout")
	if cr.Status.Phase != types.PhaseRestoring {
		t.Fatalf("phase after releaseTimeout = %q, want Restoring", cr.Status.Phase)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("expected GLM scaled back to 1 after releaseTimeout")
	}

	// Finish restoring GLM + Glimmer -> ends in Failed (with Restored=True), never stranded at 0!
	fc.lws["inference/glm53-native-tp2"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	fc.deployments["inference/glimmer15-mia"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 4: %v", err)
	}
	cr = fc.getReservation("release-timeout")
	if cr.Status.Phase != types.PhaseFailed || cr.HasFinalizer(types.FinalizerName) {
		t.Fatalf("expected Failed without finalizer after releaseTimeout recovery, got phase=%q finalizers=%v", cr.Status.Phase, cr.Metadata.Finalizers)
	}
	if cond := cr.Status.FindCondition(types.ConditionRestored); cond == nil || cond.Status != types.ConditionTrue {
		t.Fatalf("expected Restored=True, got %+v", cond)
	}
}

// Regression test for Astra High #4: per-model RestorationBlocked lock.
// Failed Glimmer smoke test on spark-2 followed by quiet restoration on spark-1
// MUST keep RestorationBlocked=true until Glimmer itself passes health + smoke probe!
func TestPerModelRestorationLockKeepsBlockedAcrossQuietRestore(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, fp, fh, clk, reg := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	expPast := clk.Now().Add(-time.Minute)
	expFuture := clk.Now().Add(time.Hour)
	fc.deployments["inference/glimmer15-mia"] = [2]int32{1, 1}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{1, 1}
	// Glimmer smoke test fails, while GLM is completely healthy!
	fp.errs[types.ModelGlimmer] = errors.New("HTTP 500 Glimmer engine wedged")

	// Reservation 1: glimmer-off on spark-2 in Restoring.
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "glimmer-broken",
			Namespace:         "compute",
			CreationTimestamp: clk.Now().Add(-time.Hour),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGlimmerOff,
			Targets: []string{types.TargetSpark2},
			TTL:     "30m",
			Reason:  "glimmer off",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseRestoring,
			ExpiresAt:     &expPast,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one},
		},
	})
	// Reservation 2: quiet on spark-1 currently Active (will be canceled next tick).
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "quiet-spark1",
			Namespace:         "compute",
			CreationTimestamp: clk.Now().Add(-10 * time.Minute),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeQuiet,
			Targets: []string{types.TargetSpark1},
			TTL:     "1h",
			Reason:  "quiet on spark-1",
		},
		Status: types.ComputeReservationStatus{
			Phase:     types.PhaseActive,
			ExpiresAt: &expFuture,
		},
	})
	// Reservation 3: new Pending reservation that MUST stay refused while Glimmer is broken.
	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "pending-blocked",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeQuiet,
			Targets: []string{types.TargetSpark1},
			TTL:     "15m",
			Reason:  "must remain blocked",
		},
	})

	// Tick 1: Glimmer smoke test fails -> RestorationBlocked=true for Muse-Glimmer-1.5.
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if blocked, _ := r.RestorationBlocked(); !blocked || !slices.Equal(r.BlockedModels(), []string{types.ModelGlimmer}) {
		t.Fatalf("expected RestorationBlocked=[%s], got blocked=%t models=%v", types.ModelGlimmer, blocked, r.BlockedModels())
	}

	// Tick 2: Cancel quiet-spark1 so it executes Gate 5 restoration while GLM is healthy.
	// quiet-spark1 completes, but RestorationBlocked MUST stay true because Glimmer is still broken!
	q := fc.getReservation("quiet-spark1")
	q.Spec.Canceled = true
	fc.putReservation(q)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.getReservation("quiet-spark1").Status.Phase != types.PhaseCompleted {
		t.Fatalf("expected quiet-spark1 Completed, got %q", fc.getReservation("quiet-spark1").Status.Phase)
	}
	if blocked, _ := r.RestorationBlocked(); !blocked {
		t.Fatal("quiet restoration on spark-1 MUST NOT clear RestorationBlocked when Glimmer failed on spark-2!")
	}
	if fc.getReservation("pending-blocked").EffectivePhase() != types.PhasePending {
		t.Fatalf("pending-blocked must remain Pending while Glimmer is broken, got %q", fc.getReservation("pending-blocked").Status.Phase)
	}

	// Simulate controller restart: lock MUST remain active for Muse-Glimmer-1.5.
	rRestart := New(cfg, fc, newFakeMetrics(), fp, fh, reg, clk, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := rRestart.ReconcileOnce(ctx); err != nil {
		t.Fatalf("restart tick: %v", err)
	}
	if blocked, _ := rRestart.RestorationBlocked(); !blocked || !slices.Equal(rRestart.BlockedModels(), []string{types.ModelGlimmer}) {
		t.Fatalf("restarted controller lost per-model Glimmer lock: blocked=%t models=%v", blocked, rRestart.BlockedModels())
	}

	// Now Glimmer recovers and passes its own real-token smoke probe -> lock clears and pending-blocked admits!
	fp.errs[types.ModelGlimmer] = nil
	if err := rRestart.ReconcileOnce(ctx); err != nil {
		t.Fatalf("recovery tick: %v", err)
	}
	if blocked, _ := rRestart.RestorationBlocked(); blocked {
		t.Fatalf("expected lock cleared once Glimmer smoke test passed, still blocked=%v", rRestart.BlockedModels())
	}
	if fc.getReservation("glimmer-broken").Status.Phase != types.PhaseExpired {
		t.Fatalf("expected glimmer-broken Expired, got %q", fc.getReservation("glimmer-broken").Status.Phase)
	}
	if fc.getReservation("pending-blocked").Status.Phase != types.PhaseDraining {
		t.Fatalf("expected pending-blocked admitted after Glimmer recovered, got %q", fc.getReservation("pending-blocked").Status.Phase)
	}
}

// Regression test for Opus Blocker #1: Kueue v0.21.2 batch/v1 Job pods carry
// kueue.x-k8s.io/local-queue-name + kueue.x-k8s.io/cluster-queue-name (NOT
// kueue.x-k8s.io/queue-name). GLM MUST NOT restore while such an exclusive Job
// pod is still Running, and spark-exclusive MUST NOT open while a Pending
// residual Job pod carries only those labels.
func TestKueueV021JobPodLabelsBlockGLMRestoreAndResidualDrain(t *testing.T) {
	// Unit-check podBelongsToQueue across all three Kueue label variants.
	jobExclusivePod := PodSummary{
		Namespace: "compute",
		Name:      "train-job-0",
		NodeName:  types.NodeSpark1,
		Phase:     "Running",
		Labels: map[string]string{
			KueueLocalQueueNameLabel:   "spark-exclusive",
			KueueClusterQueueNameLabel: "spark-exclusive",
		},
	}
	jobResidualPod := PodSummary{
		Namespace: "build-jobs",
		Name:      "nix-job-0",
		NodeName:  "",
		Phase:     "Pending",
		Labels: map[string]string{
			KueueLocalQueueNameLabel:   "spark",
			KueueClusterQueueNameLabel: "spark-residual",
		},
	}
	corePod := PodSummary{
		Namespace: "compute",
		Name:      "core-job-0",
		NodeName:  "k8s-prod-1",
		Phase:     "Running",
		Labels: map[string]string{
			KueueLocalQueueNameLabel:   "core",
			KueueClusterQueueNameLabel: "core-general",
		},
	}
	if !podBelongsToQueue(jobExclusivePod, "spark-exclusive", "spark-exclusive") {
		t.Fatal("expected jobExclusivePod to match spark-exclusive via local/cluster queue labels")
	}
	if podBelongsToQueue(jobExclusivePod, LocalQueueSpark, "spark-residual") {
		t.Fatal("jobExclusivePod must not match spark-residual")
	}
	if !podBelongsToQueue(jobResidualPod, LocalQueueSpark, "spark-residual") {
		t.Fatal("expected jobResidualPod to match spark-residual via local/cluster queue labels")
	}
	if podBelongsToQueue(corePod, LocalQueueSpark, "spark-residual") || podBelongsToQueue(corePod, "spark-exclusive", "spark-exclusive") {
		t.Fatal("core-general pod must not match Spark queues")
	}

	// Subtest 1: Running Kueue v0.21.2 batch/v1 Job pod on spark-exclusive
	// (NO queue-name label) MUST block GLM restore AND be left to Kueue HoldAndDrain
	// rather than directly deleted, even if it also carries the reservation label.
	t.Run("exclusive job pod blocks GLM restore", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DryRun = false
		r, fc, _, _, _, clk, _ := newTestReconciler(cfg)
		ctx := context.Background()

		one := int32(1)
		exp := clk.Now().Add(-time.Minute)
		fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
		fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
		fc.queues["spark-residual"] = StopPolicyHoldAndDrain
		fc.queues["spark-exclusive"] = StopPolicyNone

		podWithResLabel := jobExclusivePod
		podWithResLabel.Labels = map[string]string{
			KueueLocalQueueNameLabel:   "spark-exclusive",
			KueueClusterQueueNameLabel: "spark-exclusive",
			ReservationLabelKey:        "kueue-v021-restore",
		}
		fc.pods = []PodSummary{podWithResLabel}

		fc.putReservation(&types.ComputeReservation{
			Metadata: types.ObjectMeta{
				Name:              "kueue-v021-restore",
				Namespace:         "compute",
				CreationTimestamp: clk.Now().Add(-time.Hour),
				Finalizers:        []string{types.FinalizerName},
			},
			Spec: types.ComputeReservationSpec{
				Mode:    types.ModeGLMOff,
				Targets: []string{types.TargetSpark1, types.TargetSpark2},
				TTL:     "30m",
				Reason:  "kueue v0.21.2 job pod test",
			},
			Status: types.ComputeReservationStatus{
				Phase:         types.PhaseActive,
				ExpiresAt:     &exp,
				SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
			},
		})

		if err := r.ReconcileOnce(ctx); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if fc.queues["spark-exclusive"] != StopPolicyHoldAndDrain {
			t.Fatalf("expected spark-exclusive=HoldAndDrain, got %q", fc.queues["spark-exclusive"])
		}
		if fc.lws["inference/glm53-native-tp2"][0] != 0 {
			t.Fatal("GLM MUST NOT restore while Kueue v0.21.2 spark-exclusive Job pod is still Running")
		}
		if len(fc.deletedPods) != 0 {
			t.Fatalf("Kueue spark-exclusive Job pod should be evicted by HoldAndDrain, not directly deleted: %v", fc.deletedPods)
		}

		// Once Kueue finishes draining the Job pod, GLM scales back to 1.
		fc.pods = nil
		if err := r.ReconcileOnce(ctx); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if fc.lws["inference/glm53-native-tp2"][0] != 1 {
			t.Fatal("expected GLM scaled back to 1 once exclusive Job pod terminated")
		}
	})

	// Subtest 2: Pending unassigned Kueue v0.21.2 residual Job pod (NO queue-name,
	// NO nodeSelector) MUST block opening spark-exclusive during VerifyingRelease.
	t.Run("pending residual job pod blocks opening spark-exclusive", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DryRun = false
		r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
		ctx := context.Background()

		one := int32(1)
		exp := clk.Now().Add(time.Hour)
		fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
		fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
		fm.availBytes[types.TargetSpark1] = 100 << 30
		fm.availBytes[types.TargetSpark2] = 100 << 30
		fc.pods = []PodSummary{jobResidualPod}

		fc.putReservation(&types.ComputeReservation{
			Metadata: types.ObjectMeta{
				Name:              "kueue-v021-residual",
				Namespace:         "compute",
				CreationTimestamp: clk.Now(),
				Finalizers:        []string{types.FinalizerName},
			},
			Spec: types.ComputeReservationSpec{
				Mode:    types.ModeGLMOff,
				Targets: []string{types.TargetSpark1, types.TargetSpark2},
				TTL:     "1h",
				Reason:  "residual job pod check",
			},
			Status: types.ComputeReservationStatus{
				Phase:         types.PhaseVerifyingRelease,
				ExpiresAt:     &exp,
				SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
				Conditions: []types.Condition{
					{Type: types.ConditionReleased, Status: types.ConditionFalse, LastTransitionTime: clk.Now(), Reason: "VerifyingRelease", Message: "waiting"},
				},
			},
		})

		if err := r.ReconcileOnce(ctx); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if fc.queues["spark-exclusive"] != StopPolicyHold {
			t.Fatalf("MUST NOT open spark-exclusive while Pending Kueue v0.21.2 residual Job pod exists, got %q", fc.queues["spark-exclusive"])
		}
		if fc.getReservation("kueue-v021-residual").Status.Phase != types.PhaseVerifyingRelease {
			t.Fatal("reservation must remain in VerifyingRelease")
		}
	})
}

// Regression test for Astra Blocker: during PhaseActive, if Flux drift reverts
// spark-residual back to None and a residual pod starts (or is Pending ungated /
// non-Kueue-gated), reconcileActive MUST re-patch spark-residual to HoldAndDrain
// and hold spark-exclusive until zero active/pending residual pods remain
// before re-opening spark-exclusive, without being deadlocked by Kueue
// admission-gated pods or legitimate running spark-exclusive pods.
func TestActiveFluxDriftWithResidualPodHoldsExclusiveUntilDrained(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, _, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	exp := clk.Now().Add(time.Hour)
	// Simulate Flux hourly reconcile reverting both ClusterQueues during Active,
	// and a residual pod sneaking onto spark-1 during the drift window alongside
	// a legitimate running spark-exclusive pod on spark-2.
	fc.queues["spark-residual"] = StopPolicyNone
	fc.queues["spark-exclusive"] = StopPolicyHold
	fc.pods = []PodSummary{
		{
			Namespace: "compute",
			Name:      "drifted-residual-0",
			NodeName:  types.NodeSpark1,
			Phase:     "Running",
			Labels: map[string]string{
				KueueLocalQueueNameLabel:   "spark",
				KueueClusterQueueNameLabel: "spark-residual",
			},
		},
		{
			Namespace: "compute",
			Name:      "legit-exclusive-0",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				KueueLocalQueueNameLabel:   "spark-exclusive",
				KueueClusterQueueNameLabel: "spark-exclusive",
			},
		},
	}

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "active-drift-residual",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "2h",
			Reason:  "drift with residual pod test",
		},
		Status: types.ComputeReservationStatus{
			Phase:     types.PhaseActive,
			ExpiresAt: &exp,
		},
	})

	// Tick 1: Re-patches spark-residual=HoldAndDrain, MUST keep spark-exclusive=Hold!
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if fc.queues["spark-residual"] != StopPolicyHoldAndDrain {
		t.Fatalf("expected spark-residual=HoldAndDrain, got %q", fc.queues["spark-residual"])
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatalf("MUST NOT re-open spark-exclusive while residual pod runs on spark-1, got %q", fc.queues["spark-exclusive"])
	}
	if fh.GetState(types.ModelGLM).Mode != handoff.ModeRefuse {
		t.Fatal("gateway notice must remain Refuse while holding spark-exclusive")
	}

	// Tick 2: Even when spark-residual is already HoldAndDrain on subsequent ticks,
	// a Pending residual pod with a NON-Kueue scheduling gate (already admitted by
	// Kueue, custom gate could lift any time) MUST still keep spark-exclusive Held!
	fc.pods = []PodSummary{
		{
			Namespace:          "compute",
			Name:               "custom-gated-residual",
			NodeName:           "",
			Phase:              "Pending",
			HasSchedulingGates: true,
			SchedulingGates:    []string{"custom.io/wait-for-cache"},
			Labels: map[string]string{
				KueueQueueNameLabel: "spark",
			},
		},
		{
			Namespace: "compute",
			Name:      "legit-exclusive-0",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				KueueLocalQueueNameLabel:   "spark-exclusive",
				KueueClusterQueueNameLabel: "spark-exclusive",
			},
		},
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatalf("MUST keep spark-exclusive=Hold for non-Kueue-gated Pending residual pod, got %q", fc.queues["spark-exclusive"])
	}

	// Tick 2b: A Pending residual pod with HasSchedulingGates=true but empty
	// SchedulingGates names (unnamed/unknown gate) MUST NEVER be treated as a
	// Kueue admission gate and MUST still keep spark-exclusive Held!
	fc.pods = []PodSummary{
		{
			Namespace:          "compute",
			Name:               "unnamed-gated-residual",
			NodeName:           "",
			Phase:              "Pending",
			HasSchedulingGates: true,
			SchedulingGates:    nil,
			Labels: map[string]string{
				KueueQueueNameLabel: "spark",
			},
		},
		{
			Namespace: "compute",
			Name:      "legit-exclusive-0",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				KueueLocalQueueNameLabel:   "spark-exclusive",
				KueueClusterQueueNameLabel: "spark-exclusive",
			},
		},
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2b: %v", err)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatalf("MUST keep spark-exclusive=Hold for Pending residual pod with HasSchedulingGates=true and empty gate names, got %q", fc.queues["spark-exclusive"])
	}

	// Tick 3: If spark-exclusive had remained None while spark-residual drifted
	// and a residual pod appeared, reconcileActive actively holds spark-exclusive.
	fc.queues["spark-exclusive"] = StopPolicyNone
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatalf("expected spark-exclusive held to prevent double-booking, got %q", fc.queues["spark-exclusive"])
	}

	// Tick 4: Residual pod drains; only a Kueue admission-gated Pending residual pod
	// (held by HoldAndDrain) + the legitimate running spark-exclusive pod remain ->
	// spark-exclusive cleanly re-opens to None without deadlock!
	fc.pods = []PodSummary{
		{
			Namespace:          "compute",
			Name:               "kueue-gated-residual",
			NodeName:           "",
			Phase:              "Pending",
			HasSchedulingGates: true,
			SchedulingGates:    []string{KueueAdmissionGateName},
			Labels: map[string]string{
				KueueQueueNameLabel: "spark",
			},
		},
		{
			Namespace: "compute",
			Name:      "legit-exclusive-0",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				KueueLocalQueueNameLabel:   "spark-exclusive",
				KueueClusterQueueNameLabel: "spark-exclusive",
			},
		},
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 4: %v", err)
	}
	if fc.queues["spark-exclusive"] != StopPolicyNone {
		t.Fatalf("expected spark-exclusive re-opened to None once active residual drained, got %q", fc.queues["spark-exclusive"])
	}
}

// Regression test for Astra High #2: even during partial teardown recovery after
// a controller restart (when Glimmer is already at 0), Draining MUST verify
// spark-memguard freshness on all target Sparks BEFORE scaling GLM down.
func TestPartialTeardownRecoveryChecksMemguardBeforeScalingGLM(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	exp := clk.Now().Add(time.Hour)
	// Glimmer already scaled down to 0 before controller restart; GLM still at 1.
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{1, 1}
	fm.availErr[types.TargetSpark2] = errors.New("spark-memguard on spark-2 is stale (42s old)")

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "partial-teardown-memguard",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:         types.ModeGLMOff,
			Targets:      []string{types.TargetSpark1, types.TargetSpark2},
			TTL:          "1h",
			DrainTimeout: "30s",
			Reason:       "partial teardown memguard check",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseDraining,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
			Conditions: []types.Condition{
				{Type: types.ConditionDrained, Status: types.ConditionFalse, LastTransitionTime: clk.Now(), Reason: "Draining", Message: "draining"},
			},
		},
	})

	// Tick 1: Memguard stale -> MUST NOT scale GLM down to 0!
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("GLM MUST NOT scale to 0 when spark-memguard is stale during partial teardown recovery")
	}
	cr := fc.getReservation("partial-teardown-memguard")
	if cr.Status.Phase != types.PhaseDraining {
		t.Fatalf("phase = %q, want Draining", cr.Status.Phase)
	}
	if cond := cr.Status.FindCondition(types.ConditionDrained); cond == nil || cond.Reason != "MemguardUnavailable" {
		t.Fatalf("expected MemguardUnavailable condition, got %+v", cond)
	}

	// Tick 2: Past drainTimeout while memguard stays stale -> because Glimmer was
	// already scaled down, MUST route through Restoring to recover Glimmer!
	clk.Advance(35 * time.Second)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2 (timeout -> restoring): %v", err)
	}
	cr = fc.getReservation("partial-teardown-memguard")
	if cr.Status.Phase != types.PhaseRestoring {
		t.Fatalf("phase after timeout = %q, want Restoring", cr.Status.Phase)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("GLM must have stayed at 1 throughout")
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 {
		t.Fatal("expected Glimmer scaled back up to 1 via Restoring")
	}
}

// Regression test for Astra High #3: VerifyingRelease MUST enforce
// releaseTimeout BEFORE calling ListPods / memguard APIs so continuous API
// errors cannot trap both models at 0 past 5 minutes.
func TestVerifyingReleaseEnforcesTimeoutBeforeListPodsErrors(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	cfg.ReleaseTimeout = 5 * time.Minute
	r, fc, _, _, _, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	exp := clk.Now().Add(8 * time.Hour)
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
	fc.listPodsErrFn = func(_ []string) error {
		return errors.New("apiserver 503: pod list temporarily unavailable")
	}

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "listpods-timeout",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGLMOff,
			Targets: []string{types.TargetSpark1, types.TargetSpark2},
			TTL:     "8h",
			Reason:  "continuous ListPods error past releaseTimeout",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseVerifyingRelease,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
			Conditions: []types.Condition{
				{Type: types.ConditionReleased, Status: types.ConditionFalse, LastTransitionTime: clk.Now(), Reason: "VerifyingRelease", Message: "waiting"},
			},
		},
	})

	// Before releaseTimeout: ListPods error surfaces and reservation stays VerifyingRelease.
	clk.Advance(4 * time.Minute)
	if err := r.ReconcileOnce(ctx); err == nil {
		t.Fatal("expected ListPods error before releaseTimeout")
	}
	if fc.getReservation("listpods-timeout").Status.Phase != types.PhaseVerifyingRelease {
		t.Fatal("expected VerifyingRelease before releaseTimeout")
	}

	// Past releaseTimeout with continuous ListPods errors: MUST transition cleanly
	// to Restoring BEFORE returning on ListPods error!
	clk.Advance(2 * time.Minute)
	_ = r.ReconcileOnce(ctx)
	cr := fc.getReservation("listpods-timeout")
	if cr.Status.Phase != types.PhaseRestoring {
		t.Fatalf("phase past releaseTimeout = %q, want Restoring even while ListPods errors persist", cr.Status.Phase)
	}
	if cond := cr.Status.FindCondition(types.ConditionReleased); cond == nil || cond.Reason != "ReleaseTimeout" {
		t.Fatalf("expected Released Reason=ReleaseTimeout, got %+v", cond)
	}

	// Once ListPods recovers, Restoring scales GLM and Glimmer back up and finishes Failed.
	fc.listPodsErrFn = nil
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("restore tick 1: %v", err)
	}
	if fc.lws["inference/glm53-native-tp2"][0] != 1 {
		t.Fatal("expected GLM scaled back to 1")
	}
	fc.lws["inference/glm53-native-tp2"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("restore tick 2: %v", err)
	}
	fc.deployments["inference/glimmer15-mia"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("restore tick 3: %v", err)
	}
	cr = fc.getReservation("listpods-timeout")
	if cr.Status.Phase != types.PhaseFailed || cr.HasFinalizer(types.FinalizerName) {
		t.Fatalf("expected Failed without finalizer, got phase=%q finalizers=%v", cr.Status.Phase, cr.Metadata.Finalizers)
	}
}

// Regression test for Astra High #4 + Opus Low #4: nil savedReplicas MUST NEVER
// default to 1 (e.g. Glimmer initially at 0 + early cancel before replica
// capture must restore 0 workloads and claim 0 smoke probes).
func TestNilSavedReplicasRestoresNothingOnEarlyCancel(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, fp, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	// Glimmer is intentionally disabled (0/0) before the reservation is created.
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "early-cancel-nil-saved",
			Namespace:         "compute",
			CreationTimestamp: clk.Now(),
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGlimmerOff,
			Targets: []string{types.TargetSpark2},
			TTL:     "30m",
			Reason:  "canceled before savedReplicas captured",
		},
	})

	// Tick 1: Admits Pending -> Draining (SavedReplicas is still nil!).
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	cr := fc.getReservation("early-cancel-nil-saved")
	if cr.Status.Phase != types.PhaseDraining || cr.Status.SavedReplicas != nil {
		t.Fatalf("expected Draining with nil SavedReplicas, got phase=%q saved=%+v", cr.Status.Phase, cr.Status.SavedReplicas)
	}

	// User cancels immediately before reconcileDraining runs replica capture.
	cr.Spec.Canceled = true
	fc.putReservation(cr)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2 (early cancel): %v", err)
	}

	if fc.scaleDeployOps != 0 {
		t.Fatalf("MUST NOT scale previously disabled Glimmer up on nil savedReplicas, scaleDeployOps=%d", fc.scaleDeployOps)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 0 {
		t.Fatalf("Glimmer desired replicas = %d, want 0", fc.deployments["inference/glimmer15-mia"][0])
	}
	if len(fp.calls) != 0 {
		t.Fatalf("expected 0 smoke probes on nil savedReplicas, got %v", fp.calls)
	}
	cr = fc.getReservation("early-cancel-nil-saved")
	if cr.Status.Phase != types.PhaseCompleted || cr.HasFinalizer(types.FinalizerName) {
		t.Fatalf("expected Completed without finalizer, got phase=%q finalizers=%v", cr.Status.Phase, cr.Metadata.Finalizers)
	}
	cond := cr.Status.FindCondition(types.ConditionRestored)
	if cond == nil || cond.Status != types.ConditionTrue || strings.Contains(cond.Message, "verified via real-token smoke test") {
		t.Fatalf("unexpected Restored condition: %+v", cond)
	}
	if fh.GetState(types.ModelGlimmer).Mode != handoff.ModePassThrough {
		t.Fatal("expected Glimmer handoff restored to PassThrough")
	}
}

// Regression test for Opus Medium #3: at glimmer-off expiry (now >= expiresAt),
// where spark-residual is NOT HoldAndDrain, delete ONLY pods explicitly labeled
// with compute.home.kelch.io/reservation == res.Name (never unrelated residual
// pods!) so a glimmer-off lease can never outlive its TTL.
func TestGlimmerOffExpiryEvictsOnlyReservationOwnedPods(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	r, fc, _, fp, fh, clk, _ := newTestReconciler(cfg)
	ctx := context.Background()

	one := int32(1)
	exp := clk.Now().Add(-time.Minute)
	fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}

	// Both a Kueue-submitted and a bare borrower pod carry this reservation label,
	// alongside an unrelated spark-residual pod and a pod for a different reservation.
	fc.pods = []PodSummary{
		{
			Namespace: "compute",
			Name:      "glimmer-borrower-kueue",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				ReservationLabelKey:        "glimmer-ttl-expiry",
				KueueLocalQueueNameLabel:   "spark",
				KueueClusterQueueNameLabel: "spark-residual",
			},
		},
		{
			Namespace: "compute",
			Name:      "glimmer-borrower-bare",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				ReservationLabelKey: "glimmer-ttl-expiry",
			},
		},
		{
			Namespace: "build-jobs",
			Name:      "unrelated-residual-0",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				KueueLocalQueueNameLabel:   "spark",
				KueueClusterQueueNameLabel: "spark-residual",
			},
		},
		{
			Namespace: "compute",
			Name:      "other-reservation-pod",
			NodeName:  types.NodeSpark2,
			Phase:     "Running",
			Labels: map[string]string{
				ReservationLabelKey: "some-other-reservation",
			},
		},
	}

	fc.putReservation(&types.ComputeReservation{
		Metadata: types.ObjectMeta{
			Name:              "glimmer-ttl-expiry",
			Namespace:         "compute",
			CreationTimestamp: clk.Now().Add(-time.Hour),
			Finalizers:        []string{types.FinalizerName},
		},
		Spec: types.ComputeReservationSpec{
			Mode:    types.ModeGlimmerOff,
			Targets: []string{types.TargetSpark2},
			TTL:     "30m",
			Reason:  "glimmer-off expiry eviction test",
		},
		Status: types.ComputeReservationStatus{
			Phase:         types.PhaseActive,
			ExpiresAt:     &exp,
			SavedReplicas: &types.SavedReplicas{Glimmer: &one},
		},
	})

	// Tick 1 (at expiry): enters Restoring, deletes ONLY the two explicitly
	// reservation-owned pods, NEVER touches unrelated residual or other-res pods!
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if !slices.Contains(fc.deletedPods, "compute/glimmer-borrower-kueue") ||
		!slices.Contains(fc.deletedPods, "compute/glimmer-borrower-bare") {
		t.Fatalf("expected both explicitly reservation-owned pods deleted, got %v", fc.deletedPods)
	}
	if slices.Contains(fc.deletedPods, "build-jobs/unrelated-residual-0") ||
		slices.Contains(fc.deletedPods, "compute/other-reservation-pod") {
		t.Fatalf("MUST NEVER delete unrelated residual or other-reservation pods, got %v", fc.deletedPods)
	}
	if fc.queues["spark-residual"] != StopPolicyNone {
		t.Fatalf("glimmer-off on spark-2 must not alter spark-residual stopPolicy, got %q", fc.queues["spark-residual"])
	}

	// Tick 2: reservation-owned pods gone -> scales Glimmer back to 1 (unrelated pods still running!).
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if fc.deployments["inference/glimmer15-mia"][0] != 1 {
		t.Fatal("expected Glimmer scaled back to 1")
	}

	// Tick 3: Glimmer Ready -> smoke test passes -> Expired, finalizer removed, PassThrough.
	fc.deployments["inference/glimmer15-mia"] = [2]int32{1, 1}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	cr := fc.getReservation("glimmer-ttl-expiry")
	if cr.Status.Phase != types.PhaseExpired || cr.HasFinalizer(types.FinalizerName) {
		t.Fatalf("expected Expired without finalizer, got phase=%q finalizers=%v", cr.Status.Phase, cr.Metadata.Finalizers)
	}
	if !slices.Contains(fp.calls, types.ModelGlimmer) {
		t.Fatalf("expected Glimmer smoke test executed, calls=%v", fp.calls)
	}
	if fh.GetState(types.ModelGlimmer).Mode != handoff.ModePassThrough {
		t.Fatal("expected Glimmer restored to PassThrough")
	}
}

func TestTargetsSparkBySelector(t *testing.T) {
	bothSparks := []string{types.NodeSpark1, types.NodeSpark2}
	spark1Only := []string{types.NodeSpark1}

	cases := []struct {
		name        string
		sel         map[string]string
		targetNodes []string
		want        bool
	}{
		{
			name:        "nil selector",
			sel:         nil,
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "empty selector",
			sel:         map[string]string{},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "hostname in targetNodes spark-1",
			sel:         map[string]string{"kubernetes.io/hostname": types.NodeSpark1},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "hostname in targetNodes spark-2",
			sel:         map[string]string{"kubernetes.io/hostname": types.NodeSpark2},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "hostname pinned to non-target spark",
			sel:         map[string]string{"kubernetes.io/hostname": types.NodeSpark2, "lab.kelch.io/pool": "compute"},
			targetNodes: spark1Only,
			want:        false,
		},
		{
			name:        "hostname pinned to core node",
			sel:         map[string]string{"kubernetes.io/hostname": "k8s-prod-1"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "live Spark pool label compute",
			sel:         map[string]string{"lab.kelch.io/pool": "compute"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "nvidia gpu present true",
			sel:         map[string]string{"nvidia.com/gpu.present": "true"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "arm64 architecture",
			sel:         map[string]string{"kubernetes.io/arch": "arm64"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "hardware-profile dgx-spark-gb10",
			sel:         map[string]string{"lab.kelch.io/hardware-profile": "dgx-spark-gb10"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "gpu-class gb10",
			sel:         map[string]string{"lab.kelch.io/gpu-class": "gb10"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "gpu nvidia",
			sel:         map[string]string{"lab.kelch.io/gpu": "nvidia"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "page-size 64k",
			sel:         map[string]string{"lab.kelch.io/page-size": "64k"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "memory-model unified",
			sel:         map[string]string{"lab.kelch.io/memory-model": "unified"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "fabric roce-200g-p2p",
			sel:         map[string]string{"lab.kelch.io/fabric": "roce-200g-p2p"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "fabric-domain spark-p2p-a",
			sel:         map[string]string{"lab.kelch.io/fabric-domain": "spark-p2p-a"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "storage-local-nvme true",
			sel:         map[string]string{"lab.kelch.io/storage-local-nvme": "true"},
			targetNodes: bothSparks,
			want:        true,
		},
		{
			name:        "negative control removed dead gpu-family key",
			sel:         map[string]string{"lab.kelch.io/gpu-family": "dgx-spark-gb10"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control core pool",
			sel:         map[string]string{"lab.kelch.io/pool": "core"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control amd64 architecture",
			sel:         map[string]string{"kubernetes.io/arch": "amd64"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control stale pool spark label",
			sel:         map[string]string{"lab.kelch.io/pool": "spark"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control gpu none on core",
			sel:         map[string]string{"lab.kelch.io/gpu": "none"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control core page-size 4k",
			sel:         map[string]string{"lab.kelch.io/page-size": "4k"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control core memory-model host",
			sel:         map[string]string{"lab.kelch.io/memory-model": "host"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control core fabric none",
			sel:         map[string]string{"lab.kelch.io/fabric": "none"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control core hardware-profile hp-705-g4",
			sel:         map[string]string{"lab.kelch.io/hardware-profile": "hp-705-g4"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control contradictory core pool with gpu present",
			sel:         map[string]string{"lab.kelch.io/pool": "core", "nvidia.com/gpu.present": "true"},
			targetNodes: bothSparks,
			want:        false,
		},
		{
			name:        "negative control contradictory amd64 with compute pool",
			sel:         map[string]string{"kubernetes.io/arch": "amd64", "lab.kelch.io/pool": "compute"},
			targetNodes: bothSparks,
			want:        false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := targetsSparkBySelector(tc.sel, tc.targetNodes); got != tc.want {
				t.Fatalf("targetsSparkBySelector(%v, %v) = %v, want %v", tc.sel, tc.targetNodes, got, tc.want)
			}
		})
	}
}

func TestFilterActiveResidualPodsSparkSelectorsAndLabels(t *testing.T) {
	bothSparks := []string{types.NodeSpark1, types.NodeSpark2}
	spark1Only := []string{types.NodeSpark1}

	blockingCases := []struct {
		name string
		pod  PodSummary
	}{
		{
			name: "nodeSelector lab.kelch.io/pool=compute",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-pool-compute",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/pool": "compute"},
			},
		},
		{
			name: "nodeSelector nvidia.com/gpu.present=true",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-gpu-present",
				Phase:        "Pending",
				NodeSelector: map[string]string{"nvidia.com/gpu.present": "true"},
			},
		},
		{
			name: "nodeSelector kubernetes.io/arch=arm64",
			pod: PodSummary{
				Namespace:    "build-jobs",
				Name:         "pending-arm64",
				Phase:        "Pending",
				NodeSelector: map[string]string{"kubernetes.io/arch": "arm64"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/hardware-profile=dgx-spark-gb10",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-hw-profile",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/hardware-profile": "dgx-spark-gb10"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/gpu=nvidia",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-gpu-nvidia",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/gpu": "nvidia"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/gpu-class=gb10",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-gpu-class",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/gpu-class": "gb10"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/page-size=64k",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-page-size-64k",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/page-size": "64k"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/memory-model=unified",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-memory-unified",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/memory-model": "unified"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/fabric=roce-200g-p2p",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-fabric-roce",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/fabric": "roce-200g-p2p"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/fabric-domain=spark-p2p-a",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-fabric-domain",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/fabric-domain": "spark-p2p-a"},
			},
		},
		{
			name: "nodeSelector lab.kelch.io/storage-local-nvme=true",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-local-nvme",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/storage-local-nvme": "true"},
			},
		},
		{
			name: "nodeSelector kubernetes.io/hostname=k8s-prod-spark-1",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-hostname",
				Phase:        "Pending",
				NodeSelector: map[string]string{"kubernetes.io/hostname": types.NodeSpark1},
			},
		},
		{
			name: "pod label compute.home.kelch.io/pool=spark without nodeSelector",
			pod: PodSummary{
				Namespace: "build-jobs",
				Name:      "pending-pool-label",
				Phase:     "Pending",
				Labels:    map[string]string{PoolLabelKey: "spark"},
			},
		},
		{
			name: "runtimeClassName nvidia without nodeSelector",
			pod: PodSummary{
				Namespace:        "compute",
				Name:             "pending-runtime-nvidia",
				Phase:            "Pending",
				RuntimeClassName: "nvidia",
			},
		},
		{
			name: "GPU request without nodeSelector",
			pod: PodSummary{
				Namespace:   "compute",
				Name:        "pending-gpu-request",
				Phase:       "Pending",
				RequestsGPU: true,
			},
		},
		{
			name: "Spark GPU toleration without nodeSelector",
			pod: PodSummary{
				Namespace:         "compute",
				Name:              "pending-gpu-toleration",
				Phase:             "Pending",
				ToleratesSparkGPU: true,
			},
		},
		{
			name: "required nodeAffinity boolean signal without nodeSelector",
			pod: PodSummary{
				Namespace:                        "compute",
				Name:                             "pending-affinity-flag",
				Phase:                            "Pending",
				RequiredNodeAffinityTargetsSpark: true,
			},
		},
		{
			name: "required nodeAffinity term matching arm64",
			pod: PodSummary{
				Namespace:                        "compute",
				Name:                             "pending-affinity-arm64",
				Phase:                            "Pending",
				RequiredNodeAffinityTargetsSpark: true,
				RequiredNodeAffinityTerms: []NodeSelectorTerm{
					{MatchExpressions: []NodeSelectorRequirement{{Key: "kubernetes.io/arch", Operator: "In", Values: []string{"arm64"}}}},
				},
			},
		},
		{
			name: "required nodeAffinity term matching Spark hostname",
			pod: PodSummary{
				Namespace:                        "compute",
				Name:                             "pending-affinity-spark1",
				Phase:                            "Pending",
				RequiredNodeAffinityTargetsSpark: true,
				RequiredNodeAffinityTerms: []NodeSelectorTerm{
					{MatchExpressions: []NodeSelectorRequirement{{Key: "kubernetes.io/hostname", Operator: "In", Values: []string{types.NodeSpark1}}}},
				},
			},
		},
		{
			name: "required nodeAffinity term matching Spark fabric-domain",
			pod: PodSummary{
				Namespace:                        "compute",
				Name:                             "pending-affinity-fabric-domain",
				Phase:                            "Pending",
				RequiredNodeAffinityTargetsSpark: true,
				RequiredNodeAffinityTerms: []NodeSelectorTerm{
					{MatchExpressions: []NodeSelectorRequirement{{Key: "lab.kelch.io/fabric-domain", Operator: "In", Values: []string{"spark-p2p-a"}}}},
				},
			},
		},
	}

	for _, tc := range blockingCases {
		t.Run("blocks_"+tc.name, func(t *testing.T) {
			got := filterActiveResidualPods([]PodSummary{tc.pod}, "compute", "spark-residual", "spark-exclusive", "", bothSparks)
			if len(got) != 1 || got[0].Name != tc.pod.Name {
				t.Fatalf("expected pod %s to be treated as active Spark borrower, got %+v", tc.pod.Name, got)
			}

			// Verify end-to-end VerifyingRelease keeps spark-exclusive Held.
			cfg := DefaultConfig()
			cfg.DryRun = false
			r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
			one := int32(1)
			exp := clk.Now().Add(time.Hour)
			fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
			fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
			fm.availBytes[types.TargetSpark1] = 100 << 30
			fm.availBytes[types.TargetSpark2] = 100 << 30
			fc.pods = []PodSummary{tc.pod}
			fc.putReservation(&types.ComputeReservation{
				Metadata: types.ObjectMeta{
					Name:              "selector-guard",
					Namespace:         "compute",
					CreationTimestamp: clk.Now(),
					Finalizers:        []string{types.FinalizerName},
				},
				Spec: types.ComputeReservationSpec{
					Mode:    types.ModeGLMOff,
					Targets: []string{types.TargetSpark1, types.TargetSpark2},
					TTL:     "1h",
					Reason:  "verify Spark selector detection blocks spark-exclusive",
				},
				Status: types.ComputeReservationStatus{
					Phase:         types.PhaseVerifyingRelease,
					ExpiresAt:     &exp,
					SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
					Conditions: []types.Condition{
						{Type: types.ConditionReleased, Status: types.ConditionFalse, LastTransitionTime: clk.Now(), Reason: "VerifyingRelease", Message: "waiting"},
					},
				},
			})

			if err := r.ReconcileOnce(context.Background()); err != nil {
				t.Fatalf("ReconcileOnce: %v", err)
			}
			if fc.queues["spark-exclusive"] != StopPolicyHold {
				t.Fatalf("spark-exclusive must remain Hold while %s is Pending, got %q", tc.pod.Name, fc.queues["spark-exclusive"])
			}
			if fc.getReservation("selector-guard").Status.Phase != types.PhaseVerifyingRelease {
				t.Fatalf("expected reservation to stay in VerifyingRelease, got %q", fc.getReservation("selector-guard").Status.Phase)
			}
		})
	}

	nonBlockingCases := []struct {
		name        string
		pod         PodSummary
		targetNodes []string
	}{
		{
			name: "core pool nodeSelector",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-core",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/pool": "core"},
			},
			targetNodes: bothSparks,
		},
		{
			name: "amd64 nodeSelector",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-amd64",
				Phase:        "Pending",
				NodeSelector: map[string]string{"kubernetes.io/arch": "amd64"},
			},
			targetNodes: bothSparks,
		},
		{
			name: "core nodeSelector overrides wildcard toleration and spark label",
			pod: PodSummary{
				Namespace:         "compute",
				Name:              "pending-core-with-toleration",
				Phase:             "Pending",
				Labels:            map[string]string{PoolLabelKey: "spark"},
				NodeSelector:      map[string]string{"lab.kelch.io/pool": "core"},
				ToleratesSparkGPU: true,
			},
			targetNodes: bothSparks,
		},
		{
			name: "empty selector and labels",
			pod: PodSummary{
				Namespace: "compute",
				Name:      "pending-untargeted",
				Phase:     "Pending",
			},
			targetNodes: bothSparks,
		},
		{
			name: "removed dead lab.kelch.io/gpu-family selector",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-dead-gpu-family",
				Phase:        "Pending",
				NodeSelector: map[string]string{"lab.kelch.io/gpu-family": "dgx-spark-gb10"},
			},
			targetNodes: bothSparks,
		},
		{
			name: "core pool pod label",
			pod: PodSummary{
				Namespace: "compute",
				Name:      "pending-core-label",
				Phase:     "Pending",
				Labels:    map[string]string{PoolLabelKey: "core"},
			},
			targetNodes: bothSparks,
		},
		{
			name: "spark pool pod label overridden by core nodeSelector",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-spark-label-core-sel",
				Phase:        "Pending",
				Labels:       map[string]string{PoolLabelKey: "spark"},
				NodeSelector: map[string]string{"lab.kelch.io/pool": "core"},
			},
			targetNodes: bothSparks,
		},
		{
			name: "spark pool pod label overridden by non-target hostname",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "pending-spark-label-core-host",
				Phase:        "Pending",
				Labels:       map[string]string{PoolLabelKey: "spark"},
				NodeSelector: map[string]string{"kubernetes.io/hostname": "k8s-prod-1"},
			},
			targetNodes: bothSparks,
		},
		{
			name: "non-target Spark-2 hostname nodeSelector does not block single-Spark spark-1 reservation even with GPU and runtimeClass",
			pod: PodSummary{
				Namespace:                        "compute",
				Name:                             "pending-spark2-pinned-gpu",
				Phase:                            "Pending",
				Labels:                           map[string]string{PoolLabelKey: "spark"},
				NodeSelector:                     map[string]string{"kubernetes.io/hostname": types.NodeSpark2, "lab.kelch.io/pool": "compute"},
				RuntimeClassName:                 "nvidia",
				RequestsGPU:                      true,
				ToleratesSparkGPU:                true,
				RequiredNodeAffinityTargetsSpark: true,
			},
			targetNodes: spark1Only,
		},
		{
			name: "non-target Spark-2 required nodeAffinity does not block single-Spark spark-1 reservation",
			pod: PodSummary{
				Namespace:                        "compute",
				Name:                             "pending-spark2-affinity-gpu",
				Phase:                            "Pending",
				RequestsGPU:                      true,
				RequiredNodeAffinityTargetsSpark: true,
				RequiredNodeAffinityTerms: []NodeSelectorTerm{
					{MatchExpressions: []NodeSelectorRequirement{{Key: "kubernetes.io/hostname", Operator: "In", Values: []string{types.NodeSpark2}}}},
				},
			},
			targetNodes: spark1Only,
		},
		{
			name: "core required nodeAffinity excludes Sparks even with wildcard toleration",
			pod: PodSummary{
				Namespace:         "compute",
				Name:              "pending-core-affinity",
				Phase:             "Pending",
				ToleratesSparkGPU: true,
				RequiredNodeAffinityTerms: []NodeSelectorTerm{
					{MatchExpressions: []NodeSelectorRequirement{{Key: "lab.kelch.io/pool", Operator: "In", Values: []string{"core"}}}},
				},
			},
			targetNodes: bothSparks,
		},
	}

	for _, tc := range nonBlockingCases {
		t.Run("ignores_"+tc.name, func(t *testing.T) {
			got := filterActiveResidualPods([]PodSummary{tc.pod}, "compute", "spark-residual", "spark-exclusive", "", tc.targetNodes)
			if len(got) != 0 {
				t.Fatalf("expected non-target/non-Spark pod %s to be ignored, got %+v", tc.pod.Name, got)
			}
		})
	}
}

func TestControllerSelfExclusionStrictAndSpoofing(t *testing.T) {
	bothSparks := []string{types.NodeSpark1, types.NodeSpark2}

	t.Run("legitimate compute-controller on x86 core node is excluded in both filters", func(t *testing.T) {
		legit := PodSummary{
			Namespace:          "compute",
			Name:               "compute-controller-abc",
			NodeName:           "k8s-prod-1",
			ServiceAccountName: ControllerServiceAccountName,
			Phase:              "Running",
			Labels: map[string]string{
				ControllerAppLabelKey: ControllerAppLabelValue,
				KueueQueueNameLabel:   "spark-exclusive",
				ReservationLabelKey:   "res-1",
			},
		}
		if got := filterActiveResidualPods([]PodSummary{legit}, "compute", "spark-residual", "spark-exclusive", "", bothSparks); len(got) != 0 {
			t.Fatalf("legitimate controller should be excluded from filterActiveResidualPods, got %+v", got)
		}
		if got := filterExclusiveBorrowerPods([]PodSummary{legit}, "compute", types.ModeGLMOff, "spark-exclusive", "res-1", bothSparks); len(got) != 0 {
			t.Fatalf("legitimate controller should be excluded from filterExclusiveBorrowerPods, got %+v", got)
		}
	})

	spoofResidualCases := []struct {
		name string
		pod  PodSummary
	}{
		{
			name: "spoofed label and SA actually scheduled on Spark node",
			pod: PodSummary{
				Namespace:          "compute",
				Name:               "spoof-on-spark",
				NodeName:           types.NodeSpark1,
				ServiceAccountName: ControllerServiceAccountName,
				Phase:              "Running",
				Labels:             map[string]string{ControllerAppLabelKey: ControllerAppLabelValue},
			},
		},
		{
			name: "spoofed label with wrong SA targeting Spark",
			pod: PodSummary{
				Namespace:          "compute",
				Name:               "spoof-wrong-sa",
				Phase:              "Pending",
				ServiceAccountName: "default",
				Labels:             map[string]string{ControllerAppLabelKey: ControllerAppLabelValue},
				NodeSelector:       map[string]string{"lab.kelch.io/pool": "compute"},
			},
		},
		{
			name: "spoofed label with empty SA targeting Spark",
			pod: PodSummary{
				Namespace:    "compute",
				Name:         "spoof-empty-sa",
				Phase:        "Pending",
				Labels:       map[string]string{ControllerAppLabelKey: ControllerAppLabelValue},
				RequestsGPU:  true,
			},
		},
		{
			name: "spoofed label and SA in wrong namespace build-jobs",
			pod: PodSummary{
				Namespace:          "build-jobs",
				Name:               "spoof-wrong-ns",
				Phase:              "Pending",
				ServiceAccountName: ControllerServiceAccountName,
				Labels:             map[string]string{ControllerAppLabelKey: ControllerAppLabelValue},
				NodeSelector:       map[string]string{"lab.kelch.io/pool": "compute"},
			},
		},
	}

	for _, tc := range spoofResidualCases {
		t.Run("residual_blocks_"+tc.name, func(t *testing.T) {
			got := filterActiveResidualPods([]PodSummary{tc.pod}, "compute", "spark-residual", "spark-exclusive", "", bothSparks)
			if len(got) != 1 || got[0].Name != tc.pod.Name {
				t.Fatalf("spoofed pod %s MUST NOT be ignored in filterActiveResidualPods, got %+v", tc.pod.Name, got)
			}

			// Integration check: VerifyingRelease keeps spark-exclusive Held.
			cfg := DefaultConfig()
			cfg.DryRun = false
			r, fc, fm, _, _, clk, _ := newTestReconciler(cfg)
			one := int32(1)
			exp := clk.Now().Add(time.Hour)
			fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
			fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
			fm.availBytes[types.TargetSpark1] = 100 << 30
			fm.availBytes[types.TargetSpark2] = 100 << 30
			fc.pods = []PodSummary{tc.pod}
			fc.putReservation(&types.ComputeReservation{
				Metadata: types.ObjectMeta{
					Name:              "spoof-release-guard",
					Namespace:         "compute",
					CreationTimestamp: clk.Now(),
					Finalizers:        []string{types.FinalizerName},
				},
				Spec: types.ComputeReservationSpec{
					Mode:    types.ModeGLMOff,
					Targets: []string{types.TargetSpark1, types.TargetSpark2},
					TTL:     "1h",
					Reason:  "reject spoofed controller pods",
				},
				Status: types.ComputeReservationStatus{
					Phase:         types.PhaseVerifyingRelease,
					ExpiresAt:     &exp,
					SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
					Conditions: []types.Condition{
						{Type: types.ConditionReleased, Status: types.ConditionFalse, LastTransitionTime: clk.Now(), Reason: "VerifyingRelease", Message: "waiting"},
					},
				},
			})

			if err := r.ReconcileOnce(context.Background()); err != nil {
				t.Fatalf("ReconcileOnce: %v", err)
			}
			if fc.queues["spark-exclusive"] != StopPolicyHold {
				t.Fatalf("spark-exclusive must remain Hold for spoofed pod %s, got %q", tc.pod.Name, fc.queues["spark-exclusive"])
			}
		})
	}

	spoofExclusiveCases := []struct {
		name         string
		pod          PodSummary
		expectDelete bool
	}{
		{
			name: "spoofed label and SA actually scheduled on Spark node with reservation label",
			pod: PodSummary{
				Namespace:          "compute",
				Name:               "spoof-excl-on-spark",
				NodeName:           types.NodeSpark1,
				ServiceAccountName: ControllerServiceAccountName,
				Phase:              "Running",
				Labels: map[string]string{
					ControllerAppLabelKey: ControllerAppLabelValue,
					ReservationLabelKey:   "spoof-restore-guard",
				},
			},
			expectDelete: true,
		},
		{
			name: "spoofed label with wrong SA on spark-exclusive queue",
			pod: PodSummary{
				Namespace:          "compute",
				Name:               "spoof-excl-wrong-sa",
				Phase:              "Pending",
				ServiceAccountName: "default",
				Labels: map[string]string{
					ControllerAppLabelKey: ControllerAppLabelValue,
					KueueQueueNameLabel:   "spark-exclusive",
				},
			},
			expectDelete: false,
		},
		{
			name: "spoofed label and SA in build-jobs on spark-exclusive queue",
			pod: PodSummary{
				Namespace:          "build-jobs",
				Name:               "spoof-excl-wrong-ns",
				Phase:              "Pending",
				ServiceAccountName: ControllerServiceAccountName,
				Labels: map[string]string{
					ControllerAppLabelKey: ControllerAppLabelValue,
					KueueQueueNameLabel:   "spark-exclusive",
				},
			},
			expectDelete: false,
		},
	}

	for _, tc := range spoofExclusiveCases {
		t.Run("exclusive_blocks_"+tc.name, func(t *testing.T) {
			got := filterExclusiveBorrowerPods([]PodSummary{tc.pod}, "compute", types.ModeGLMOff, "spark-exclusive", "spoof-restore-guard", bothSparks)
			if len(got) != 1 || got[0].Name != tc.pod.Name {
				t.Fatalf("spoofed pod %s MUST NOT be ignored in filterExclusiveBorrowerPods, got %+v", tc.pod.Name, got)
			}

			// Integration check: Restoring must wait (not scale GLM back up) and
			// evict expired bare reservation-labeled spoofed pods on Spark.
			cfg := DefaultConfig()
			cfg.DryRun = false
			r, fc, _, _, _, clk, _ := newTestReconciler(cfg)
			one := int32(1)
			exp := clk.Now().Add(-time.Minute)
			fc.deployments["inference/glimmer15-mia"] = [2]int32{0, 0}
			fc.lws["inference/glm53-native-tp2"] = [2]int32{0, 0}
			fc.queues["spark-residual"] = StopPolicyHoldAndDrain
			fc.queues["spark-exclusive"] = StopPolicyNone
			fc.pods = []PodSummary{tc.pod}
			fc.putReservation(&types.ComputeReservation{
				Metadata: types.ObjectMeta{
					Name:              "spoof-restore-guard",
					Namespace:         "compute",
					CreationTimestamp: clk.Now().Add(-time.Hour),
					Finalizers:        []string{types.FinalizerName},
				},
				Spec: types.ComputeReservationSpec{
					Mode:    types.ModeGLMOff,
					Targets: []string{types.TargetSpark1, types.TargetSpark2},
					TTL:     "30m",
					Reason:  "reject spoofed controller pods during restore",
				},
				Status: types.ComputeReservationStatus{
					Phase:         types.PhaseRestoring,
					ExpiresAt:     &exp,
					SavedReplicas: &types.SavedReplicas{Glimmer: &one, GLM: &one},
				},
			})

			if err := r.ReconcileOnce(context.Background()); err != nil {
				t.Fatalf("ReconcileOnce: %v", err)
			}
			if fc.lws["inference/glm53-native-tp2"][0] != 0 {
				t.Fatalf("GLM must NOT restore while spoofed pod %s is active", tc.pod.Name)
			}
			wantDeleted := tc.pod.Namespace + "/" + tc.pod.Name
			if tc.expectDelete && !slices.Contains(fc.deletedPods, wantDeleted) {
				t.Fatalf("expected expired spoofed reservation pod %s to be evicted, deleted=%v", wantDeleted, fc.deletedPods)
			}
		})
	}

	t.Run("custom controllerNamespace does not exclude compute namespace pods", func(t *testing.T) {
		podInCompute := PodSummary{
			Namespace:          "compute",
			Name:               "spoof-in-compute",
			Phase:              "Pending",
			ServiceAccountName: ControllerServiceAccountName,
			Labels:             map[string]string{ControllerAppLabelKey: ControllerAppLabelValue},
			NodeSelector:       map[string]string{"lab.kelch.io/pool": "compute"},
		}
		if got := filterActiveResidualPods([]PodSummary{podInCompute}, "compute-system", "spark-residual", "spark-exclusive", "", bothSparks); len(got) != 1 {
			t.Fatalf("pod in compute must NOT be excluded when controllerNamespace=compute-system, got %+v", got)
		}
	})
}
