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

	deletedPods []string
	queueOps    []string // "name=policy" in exact call order
	mutations   int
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
	if fc.queues["spark-residual"] != StopPolicyHold {
		t.Fatal("expected spark-residual held during drain")
	}

	// Tick 3 (Gate 3): requests_running == 0 scales both Glimmer and GLM to 0 -> VerifyingRelease.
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

	// Tick 6 (Gate 4 passes): both Sparks >= 96 GiB -> spark-residual Held, spark-exclusive None -> Active.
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
	if fc.queues["spark-residual"] != StopPolicyHold || fc.queues["spark-exclusive"] != StopPolicyNone {
		t.Fatalf("unexpected queue stopPolicies: %+v", fc.queues)
	}

	// Simulate an exclusive borrower pod running on spark-1 plus compute-controller on core (must never be touched).
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "exclusive-train-0", NodeName: types.NodeSpark1, Phase: "Running"},
		{Namespace: "compute", Name: "compute-controller-0", NodeName: types.NodeSpark1, Phase: "Running", Labels: map[string]string{ControllerAppLabelKey: ControllerAppLabelValue}},
	}

	// Tick 7 (Gate 5 triggered by TTL expiry): holds spark-exclusive, evicts expired borrower pod.
	clk.Advance(time.Hour)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("tick 7: %v", err)
	}
	cr = fc.getReservation("full-train")
	if cr.Status.Phase != types.PhaseRestoring {
		t.Fatalf("phase after expiry = %q, want Restoring", cr.Status.Phase)
	}
	if fc.queues["spark-exclusive"] != StopPolicyHold {
		t.Fatal("expected spark-exclusive held immediately on restoration")
	}
	if !slices.Contains(fc.deletedPods, "compute/exclusive-train-0") {
		t.Fatalf("expected expired borrower pod evicted, deleted=%v", fc.deletedPods)
	}
	if slices.Contains(fc.deletedPods, "compute/compute-controller-0") {
		t.Fatal("must never evict compute-controller itself")
	}

	// Tick 8: borrower gone -> scales GLM LWS back to 1.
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
	if restoredCond == nil || restoredCond.Status != types.ConditionTrue {
		t.Fatalf("expected Restored=True, got %+v", restoredCond)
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

	// Verify strict Kueue ordering: spark-residual=Hold BEFORE spark-exclusive=None,
	// and spark-exclusive=Hold BEFORE spark-residual=None (#2195 double-booking guard).
	wantOps := []string{
		"spark-residual=Hold",
		"spark-exclusive=None",
		"spark-exclusive=Hold",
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

func TestGLMShrinkRejectedUnlessExplicitlyAllowed(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = false
	cfg.AllowGLMShrink = false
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

	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	cr := fc.getReservation("shrink-try")
	if cr.Status.Phase != types.PhaseFailed {
		t.Fatalf("phase = %q, want Failed", cr.Status.Phase)
	}
	if !strings.Contains(cr.Status.Message, "1-Spark standby GLM is not yet hardware-qualified") {
		t.Fatalf("unexpected rejection message: %q", cr.Status.Message)
	}
	if cr.HasFinalizer(types.FinalizerName) {
		t.Fatal("rejected glm-shrink must not stamp finalizer")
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

func TestDryRunZeroMutationsGuarantee(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = true
	r, fc, _, _, fh, clk, reg := newTestReconciler(cfg)
	ctx := context.Background()

	expPast := clk.Now().Add(-time.Minute)
	expFuture := clk.Now().Add(time.Hour)
	fc.pods = []PodSummary{
		{Namespace: "compute", Name: "borrower-pod", NodeName: types.NodeSpark1, Phase: "Running"},
	}

	// Seed reservations in every lifecycle phase simultaneously.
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

	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatalf("dry-run reconcile failed: %v", err)
	}
	if fc.mutations != 0 {
		t.Fatalf("dry-run performed %d Kubernetes mutations, want 0", fc.mutations)
	}
	if fh.writes != 0 {
		t.Fatalf("dry-run performed %d gateway state writes, want 0", fh.writes)
	}
	rendered := reg.Render()
	if !strings.Contains(rendered, "compute_controller_dry_run 1") {
		t.Fatalf("expected compute_controller_dry_run 1 in metrics:\n%s", rendered)
	}
}
