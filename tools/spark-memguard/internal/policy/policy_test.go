package policy

import (
	"testing"
	"time"
)

const giB = uint64(1) << 30
const miB = uint64(1) << 20

func testCandidates(base time.Time) []Candidate {
	return []Candidate{
		{
			UID:               "uid-node-crit",
			Name:              "cilium-agent",
			Namespace:         "kube-system",
			PriorityClassName: "system-node-critical",
			Priority:          2000001000,
			CreationTimestamp: base,
			WorkingSetBytes:   512 * miB,
			ContainerPIDs:     []int{100},
		},
		{
			UID:               "uid-kube-sys-other",
			Name:              "coredns",
			Namespace:         "kube-system",
			PriorityClassName: "system-cluster-critical",
			Priority:          2000000000,
			CreationTimestamp: base,
			WorkingSetBytes:   256 * miB,
			ContainerPIDs:     []int{101},
		},
		{
			UID:               "uid-kube-sys-unprio",
			Name:              "local-helper",
			Namespace:         "kube-system",
			PriorityClassName: "",
			Priority:          0,
			CreationTimestamp: base,
			WorkingSetBytes:   1 * giB,
			ContainerPIDs:     []int{102},
		},
		{
			UID:               "uid-self",
			Name:              "spark-memguard-abc",
			Namespace:         "monitoring-test",
			PriorityClassName: "",
			Priority:          0,
			CreationTimestamp: base,
			WorkingSetBytes:   64 * miB,
			ContainerPIDs:     []int{103},
		},
		{
			UID:               "uid-glm",
			Name:              "glm-53-rank-0",
			Namespace:         "inference",
			PriorityClassName: "inference-primary",
			Priority:          1000000,
			CreationTimestamp: base,
			WorkingSetBytes:   6 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{200},
		},
		{
			UID:               "uid-glimmer",
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "inference-secondary",
			Priority:          200000,
			CreationTimestamp: base.Add(1 * time.Minute),
			WorkingSetBytes:   4 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{300},
		},
		{
			UID:               "uid-interactive",
			Name:              "dev-shell",
			Namespace:         "compute",
			PriorityClassName: "compute-interactive",
			Priority:          100000,
			CreationTimestamp: base.Add(2 * time.Minute),
			WorkingSetBytes:   4 * giB,
			ContainerPIDs:     []int{400},
		},
		{
			UID:               "uid-default",
			Name:              "app-default",
			Namespace:         "default",
			PriorityClassName: "workload-default",
			Priority:          0,
			CreationTimestamp: base.Add(3 * time.Minute),
			WorkingSetBytes:   2 * giB,
			ContainerPIDs:     []int{500},
		},
		{
			UID:               "uid-batch",
			Name:              "ci-build",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          -10000,
			CreationTimestamp: base.Add(4 * time.Minute),
			WorkingSetBytes:   8 * giB,
			ContainerPIDs:     []int{600},
		},
	}
}

func TestStrictPriorityOrderingAndProtection(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.SelfUID = "uid-self"
	cfg.SoftCooldown = 0
	cfg.HardCooldown = 0
	eval := NewEvaluator(cfg)

	cands := testCandidates(base)

	// Verify Tier 1 (Soft) eligibility and exact ordering:
	// compute-batch < workload-default < compute-interactive (never inference-secondary or protected).
	var softEligible []Candidate
	for _, c := range cands {
		if eval.Eligible(c, TierSoft) {
			softEligible = append(softEligible, c)
		}
	}
	softRanked := RankCandidates(softEligible, false)
	wantSoft := []string{"compute-batch", "workload-default", "compute-interactive"}
	if len(softRanked) != len(wantSoft) {
		t.Fatalf("softRanked len = %d, want %d (%+v)", len(softRanked), len(wantSoft), softRanked)
	}
	for i, want := range wantSoft {
		if softRanked[i].PriorityClassName != want {
			t.Errorf("softRanked[%d] = %q, want %q", i, softRanked[i].PriorityClassName, want)
		}
	}

	// Verify Tier 2 (Hard) adds inference-secondary strictly after compute-interactive,
	// and STILL never touches inference-primary, kube-system, system-*-critical, or self.
	var hardEligible []Candidate
	for _, c := range cands {
		if eval.Eligible(c, TierHard) {
			hardEligible = append(hardEligible, c)
		}
	}
	hardRanked := RankCandidates(hardEligible, false)
	wantHard := []string{"compute-batch", "workload-default", "compute-interactive", "inference-secondary"}
	if len(hardRanked) != len(wantHard) {
		t.Fatalf("hardRanked len = %d, want %d", len(hardRanked), len(wantHard))
	}
	for i, want := range wantHard {
		if hardRanked[i].PriorityClassName != want {
			t.Errorf("hardRanked[%d] = %q, want %q", i, hardRanked[i].PriorityClassName, want)
		}
	}

	// Verify when only protected pods remain, Tier 2 refuses to shed anything.
	onlyProtected := cands[:5] // system-node-critical, system-cluster-critical, kube-system, self, inference-primary
	eval.Evaluate(base, 5*giB, 10*giB, onlyProtected)
	dec := eval.Evaluate(base.Add(600*time.Millisecond), 5*giB, 10*giB, onlyProtected)
	if dec.Action {
		t.Fatalf("expected no action when only protected pods remain, got victim %s/%s (%s)",
			dec.Victim.Namespace, dec.Victim.Name, dec.Victim.PriorityClassName)
	}
	if !dec.NoEligibleVictim {
		t.Error("expected NoEligibleVictim = true")
	}
}

func TestUnchargedGPUHolderBeatsLargerCPUBuildInSameTier(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())

	cands := []Candidate{
		{
			UID:               "uid-cpu-build",
			Name:              "innocent-llvm-build",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          -10000,
			CreationTimestamp: base.Add(1 * time.Minute),
			WorkingSetBytes:   12 * giB,
			HasGPU:            false,
			ContainerPIDs:     []int{2001},
		},
		{
			UID:               "uid-gpu-leaker",
			Name:              "runaway-cuda-job",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          -10000,
			CreationTimestamp: base,
			WorkingSetBytes:   300 * miB,
			HasGPU:            true,
			ContainerPIDs:     []int{2002},
		},
	}

	// Healthy baseline: 20 GiB EffectiveAvail, 12.3 GiB kubepods WorkingSet.
	eval.Evaluate(base, 20*giB, 12*giB+300*miB, cands)

	// Uncharged cudaMalloc drains 11 GiB of EffectiveAvail while kubepods WS barely moves (+100 MiB).
	eval.Evaluate(base.Add(250*time.Millisecond), 9*giB, 12*giB+400*miB, cands)
	eval.Evaluate(base.Add(750*time.Millisecond), 9*giB, 12*giB+400*miB, cands)
	dec := eval.Evaluate(base.Add(1300*time.Millisecond), 9*giB, 12*giB+400*miB, cands)

	if !dec.Action || dec.Tier != TierSoft || dec.Signal != SignalTerm {
		t.Fatalf("expected TierSoft SIGTERM decision, got %+v", dec)
	}
	if !dec.UnchargedGPUPressure {
		t.Fatalf("expected UnchargedGPUPressure = true, got %+v", dec)
	}
	if dec.Victim.UID != "uid-gpu-leaker" {
		t.Fatalf("expected GPU leaker victim, got %s (%s)", dec.Victim.UID, dec.Victim.Name)
	}
}

func TestCPUDrivenPressurePicksLargestWorkingSetNotIdleGPUHolder(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())

	cands := []Candidate{
		{
			UID:               "uid-cpu-hog",
			Name:              "cpu-compile",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          -10000,
			CreationTimestamp: base,
			WorkingSetBytes:   12 * giB,
			HasGPU:            false,
			ContainerPIDs:     []int{3001},
		},
		{
			UID:               "uid-idle-gpu",
			Name:              "small-gpu-pod",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          -10000,
			CreationTimestamp: base.Add(1 * time.Minute),
			WorkingSetBytes:   500 * miB,
			HasGPU:            true,
			ContainerPIDs:     []int{3002},
		},
	}

	// EffectiveAvail drops 11 GiB AND kubepods WorkingSet rises 11 GiB -> pure CPU growth.
	eval.Evaluate(base, 20*giB, 1*giB, cands)
	eval.Evaluate(base.Add(250*time.Millisecond), 9*giB, 12*giB, cands)
	dec := eval.Evaluate(base.Add(1300*time.Millisecond), 9*giB, 12*giB, cands)

	if !dec.Action {
		t.Fatalf("expected shedding action, got %+v", dec)
	}
	if dec.UnchargedGPUPressure {
		t.Fatalf("expected UnchargedGPUPressure = false for CPU-accounted growth, got %+v", dec)
	}
	if dec.Victim.UID != "uid-cpu-hog" {
		t.Fatalf("expected CPU hog victim, got %s", dec.Victim.UID)
	}
}

func TestNewestPodTieBreaker(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	ranked := RankCandidates([]Candidate{
		{UID: "uid-older", Priority: 0, WorkingSetBytes: 4 * giB, CreationTimestamp: base},
		{UID: "uid-newer", Priority: 0, WorkingSetBytes: 4 * giB, CreationTimestamp: base.Add(30 * time.Second)},
	}, false)
	if ranked[0].UID != "uid-newer" {
		t.Fatalf("expected newest pod first, got %s", ranked[0].UID)
	}
}

func TestSustainWindowHysteresisResetsOnBriefBlip(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())
	cands := []Candidate{
		{
			UID:               "uid-batch",
			Name:              "batch-1",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          -10000,
			WorkingSetBytes:   4 * giB,
			ContainerPIDs:     []int{4001},
		},
	}

	// Dip below 10 GiB for 750ms (< 1s soft sustain), then recover above 10 GiB.
	for _, offset := range []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond, 750 * time.Millisecond} {
		dec := eval.Evaluate(base.Add(offset), 8*giB, 4*giB, cands)
		if dec.Action {
			t.Fatalf("unexpected shed during brief blip at %s", offset)
		}
	}

	// Recovery resets the sustain timer.
	dec := eval.Evaluate(base.Add(1000*time.Millisecond), 12*giB, 4*giB, cands)
	if dec.Action {
		t.Fatal("unexpected shed on recovery")
	}

	// New dip starts a fresh 1s sustain window: 750ms later must still NOT shed.
	eval.Evaluate(base.Add(1250*time.Millisecond), 8*giB, 4*giB, cands)
	dec = eval.Evaluate(base.Add(2000*time.Millisecond), 8*giB, 4*giB, cands)
	if dec.Action {
		t.Fatal("expected sustain timer to have reset after recovery")
	}

	// At +1000ms from the second dip (2250ms), Tier 1 fires.
	dec = eval.Evaluate(base.Add(2250*time.Millisecond), 8*giB, 4*giB, cands)
	if !dec.Action || dec.Tier != TierSoft || dec.Signal != SignalTerm {
		t.Fatalf("expected TierSoft SIGTERM once sustained 1s, got %+v", dec)
	}
}

func TestTier2EscalatesToSigkillAndExcludesPauseOnlyPods(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())

	cands := []Candidate{
		{
			UID:               "uid-pause-only",
			Name:              "terminating-batch",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          -10000,
			WorkingSetBytes:   10 * miB,
			ContainerPIDs:     nil, // pause-only sandbox
			PausePIDs:         []int{5001},
		},
		{
			UID:               "uid-glimmer",
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "inference-secondary",
			Priority:          200000,
			WorkingSetBytes:   2 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{5002},
		},
	}

	// Below 6 GiB for 250ms -> not yet sustained 500ms.
	dec := eval.Evaluate(base, 5*giB, 2*giB, cands)
	if dec.Action {
		t.Fatal("unexpected shed before 500ms hard sustain")
	}
	dec = eval.Evaluate(base.Add(250*time.Millisecond), 5*giB, 2*giB, cands)
	if dec.Action {
		t.Fatal("unexpected shed at 250ms hard sustain")
	}

	// At 500ms sustained below 6 GiB, Tier 2 escalates to SIGKILL on inference-secondary,
	// skipping the pause-only batch pod.
	dec = eval.Evaluate(base.Add(500*time.Millisecond), 5*giB, 2*giB, cands)
	if !dec.Action || dec.Tier != TierHard || dec.Signal != SignalKill {
		t.Fatalf("expected TierHard SIGKILL, got %+v", dec)
	}
	if dec.Victim.UID != "uid-glimmer" {
		t.Fatalf("expected uid-glimmer victim, got %s", dec.Victim.UID)
	}
}
