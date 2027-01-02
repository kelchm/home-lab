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
			Labels:            map[string]string{InferenceModelLabelKey: PrimaryInferenceModelValue},
			PriorityClassName: "inference-primary",
			Priority:          PriorityInferencePrimary,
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
			Priority:          PriorityInferenceSecondary,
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
			Priority:          PriorityComputeInteractive,
			CreationTimestamp: base.Add(2 * time.Minute),
			WorkingSetBytes:   4 * giB,
			ContainerPIDs:     []int{400},
		},
		{
			UID:               "uid-default",
			Name:              "app-default",
			Namespace:         "default",
			PriorityClassName: "workload-default",
			Priority:          PriorityWorkloadDefault,
			CreationTimestamp: base.Add(3 * time.Minute),
			WorkingSetBytes:   2 * giB,
			ContainerPIDs:     []int{500},
		},
		{
			UID:               "uid-batch",
			Name:              "ci-build",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          PriorityComputeBatch,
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

	onlyProtected := cands[:5]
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

func TestUnclassedInferenceAndGLMLabelAlwaysProtected(t *testing.T) {
	eval := NewEvaluator(DefaultConfig())

	protectedCases := []Candidate{
		{
			UID:               "uid-unmigrated-glm",
			Name:              "glm-53-flash-0",
			Namespace:         "inference",
			Labels:            map[string]string{InferenceModelLabelKey: PrimaryInferenceModelValue},
			PriorityClassName: "",
			Priority:          0,
			WorkingSetBytes:   80 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{1001},
		},
		{
			UID:               "uid-unmigrated-glm-wrong-pc",
			Name:              "glm-53-flash-1",
			Namespace:         "inference",
			Labels:            map[string]string{InferenceModelLabelKey: PrimaryInferenceModelValue},
			PriorityClassName: "workload-default",
			Priority:          0,
			WorkingSetBytes:   80 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{1002},
		},
		{
			UID:               "uid-unclassed-inference",
			Name:              "glimmer-unmigrated",
			Namespace:         "inference",
			PriorityClassName: "",
			Priority:          0,
			WorkingSetBytes:   20 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{1003},
		},
		{
			UID:               "uid-defaulted-glimmer",
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "workload-default",
			Priority:          PriorityWorkloadDefault,
			WorkingSetBytes:   20 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{1006},
		},
		{
			UID:               "uid-primary-inference",
			Name:              "glm-migrated",
			Namespace:         "inference",
			PriorityClassName: "inference-primary",
			Priority:          PriorityInferencePrimary,
			WorkingSetBytes:   80 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{1004},
		},
	}

	for _, c := range protectedCases {
		if !eval.IsProtected(c) {
			t.Errorf("expected %s (%s/%s pc=%q) to be protected", c.UID, c.Namespace, c.Name, c.PriorityClassName)
		}
		if eval.Eligible(c, TierSoft) || eval.Eligible(c, TierHard) {
			t.Errorf("expected %s to be ineligible in both soft and hard tiers", c.UID)
		}
	}

	// Verify an unmigrated Glimmer pod defaulted to workload-default (priority 0)
	// in namespace inference is never shed during full soft- or hard-tier evaluation.
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	defaultedGlimmer := []Candidate{protectedCases[3]}
	softEval := NewEvaluator(DefaultConfig())
	softEval.Evaluate(base, 8*giB, 20*giB, defaultedGlimmer)
	softDec := softEval.Evaluate(base.Add(1*time.Second), 8*giB, 20*giB, defaultedGlimmer)
	if softDec.Action || !softDec.NoEligibleVictim {
		t.Fatalf("expected defaulted Glimmer pod to be protected in soft tier, got %+v", softDec)
	}
	hardEval := NewEvaluator(DefaultConfig())
	hardEval.Evaluate(base, 5*giB, 20*giB, defaultedGlimmer)
	hardDec := hardEval.Evaluate(base.Add(500*time.Millisecond), 5*giB, 20*giB, defaultedGlimmer)
	if hardDec.Action || !hardDec.NoEligibleVictim {
		t.Fatalf("expected defaulted Glimmer pod to be protected in hard tier, got %+v", hardDec)
	}

	// Explicitly classified inference-secondary IS eligible in TierHard (not TierSoft).
	secondary := Candidate{
		UID:               "uid-secondary",
		Name:              "glimmer-15",
		Namespace:         "inference",
		PriorityClassName: "inference-secondary",
		Priority:          PriorityInferenceSecondary,
		WorkingSetBytes:   16 * giB,
		HasGPU:            true,
		ContainerPIDs:     []int{1005},
	}
	if eval.Eligible(secondary, TierSoft) {
		t.Error("inference-secondary must not be eligible in TierSoft")
	}
	if !eval.Eligible(secondary, TierHard) {
		t.Error("inference-secondary must be eligible in TierHard")
	}
}

func TestPlatformNamespacesProtectedByDefault(t *testing.T) {
	eval := NewEvaluator(DefaultConfig())
	for _, ns := range []string{
		"kube-system",
		"observability",
		"flux-system",
		"longhorn-system",
		"cert-manager",
		"cnpg-system",
		"network",
	} {
		c := Candidate{
			UID:               "uid-" + ns,
			Name:              "platform-agent",
			Namespace:         ns,
			PriorityClassName: "workload-default",
			Priority:          0,
			WorkingSetBytes:   2 * giB,
			ContainerPIDs:     []int{1234},
		}
		if !eval.IsProtected(c) {
			t.Errorf("expected default platform namespace %q to be protected", ns)
		}
	}
}

func TestMinReclaimableWorkingSetSkipsTinyNonGPUPodsButAllowsGPUHolders(t *testing.T) {
	eval := NewEvaluator(DefaultConfig())

	tinyCPU := Candidate{
		UID:               "uid-tiny-exporter",
		Name:              "tiny-helper",
		Namespace:         "build",
		PriorityClassName: "compute-batch",
		Priority:          PriorityComputeBatch,
		WorkingSetBytes:   64 * miB, // < 256 MiB
		HasGPU:            false,
		ContainerPIDs:     []int{2001},
	}
	tinyGPU := Candidate{
		UID:               "uid-tiny-gpu",
		Name:              "cuda-alloc-pod",
		Namespace:         "build",
		PriorityClassName: "compute-batch",
		Priority:          PriorityComputeBatch,
		WorkingSetBytes:   48 * miB, // < 256 MiB host RSS, but holds GPU FD
		HasGPU:            true,
		ContainerPIDs:     []int{2002},
	}
	largeCPU := Candidate{
		UID:               "uid-large-cpu",
		Name:              "build-job",
		Namespace:         "build",
		PriorityClassName: "compute-batch",
		Priority:          PriorityComputeBatch,
		WorkingSetBytes:   256 * miB, // == 256 MiB threshold
		HasGPU:            false,
		ContainerPIDs:     []int{2003},
	}

	if eval.Eligible(tinyCPU, TierSoft) || eval.Eligible(tinyCPU, TierHard) {
		t.Error("expected tiny non-GPU pod (< 256 MiB) to be skipped in both tiers")
	}
	if !eval.Eligible(tinyGPU, TierSoft) || !eval.Eligible(tinyGPU, TierHard) {
		t.Error("expected GPU holder with small host RSS to remain eligible")
	}
	if !eval.Eligible(largeCPU, TierSoft) || !eval.Eligible(largeCPU, TierHard) {
		t.Error("expected non-GPU pod at 256 MiB WorkingSet to be eligible")
	}
}

func TestStuckSoftVictimWaitsDuringGraceThenAdvancesToNextCandidate(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())

	cands := []Candidate{
		{
			UID:               "uid-stuck",
			Name:              "ignores-sigterm",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          PriorityComputeBatch,
			WorkingSetBytes:   8 * giB,
			ContainerPIDs:     []int{6001},
		},
		{
			UID:               "uid-next",
			Name:              "second-batch",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          PriorityComputeBatch,
			WorkingSetBytes:   4 * giB,
			ContainerPIDs:     []int{6002},
		},
	}

	// Sustain 1s below 10 GiB -> Tier 1 selects uid-stuck.
	eval.Evaluate(base, 8*giB, 12*giB, cands)
	dec := eval.Evaluate(base.Add(1*time.Second), 8*giB, 12*giB, cands)
	if !dec.Action || dec.Tier != TierSoft || dec.Signal != SignalTerm || dec.Victim.UID != "uid-stuck" {
		t.Fatalf("first soft decision = %+v, want TierSoft SIGTERM on uid-stuck", dec)
	}
	eval.CommitShed(base.Add(1*time.Second), dec)

	// While within 5s SoftTermGrace (e.g., at t=4.5s, 3.5s after SIGTERM), uid-stuck
	// is still alive -> evaluator waits instead of looping or killing uid-next early.
	eval.Evaluate(base.Add(2*time.Second), 8*giB, 12*giB, cands)
	dec = eval.Evaluate(base.Add(4500*time.Millisecond), 8*giB, 12*giB, cands)
	if dec.Action {
		t.Fatalf("expected wait during SoftTermGrace, got action on %s", dec.Victim.UID)
	}
	if !dec.WaitingForExit || dec.WaitingVictimUID != "uid-stuck" {
		t.Fatalf("expected WaitingForExit on uid-stuck, got %+v", dec)
	}

	// Past 5s SoftTermGrace (t=6.25s, 5.25s after SIGTERM): uid-stuck ignored SIGTERM,
	// so Tier 1 skips uid-stuck and advances to uid-next!
	dec = eval.Evaluate(base.Add(6250*time.Millisecond), 8*giB, 12*giB, cands)
	if !dec.Action || dec.Tier != TierSoft || dec.Signal != SignalTerm || dec.Victim.UID != "uid-next" {
		t.Fatalf("expected Tier 1 to advance to uid-next after SoftTermGrace, got %+v", dec)
	}
	eval.CommitShed(base.Add(6250*time.Millisecond), dec)

	// If pressure escalates to Tier 2 (< 6 GiB), uid-stuck IS immediately eligible
	// for SIGKILL escalation even though it was skipped in Tier 1.
	eval.Evaluate(base.Add(6500*time.Millisecond), 5*giB, 12*giB, cands)
	dec = eval.Evaluate(base.Add(7000*time.Millisecond), 5*giB, 12*giB, cands)
	if !dec.Action || dec.Tier != TierHard || dec.Signal != SignalKill || dec.Victim.UID != "uid-stuck" {
		t.Fatalf("expected Tier 2 SIGKILL escalation on uid-stuck, got %+v", dec)
	}
}

func TestHardTierWaitsForSignaledPIDsToExitAndResetsSustainTimer(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())

	podA := Candidate{
		UID:               "uid-a",
		Name:              "batch-a",
		Namespace:         "build",
		PriorityClassName: "compute-batch",
		Priority:          PriorityComputeBatch,
		WorkingSetBytes:   8 * giB,
		ContainerPIDs:     []int{7001},
	}
	podB := Candidate{
		UID:               "uid-b",
		Name:              "batch-b",
		Namespace:         "build",
		PriorityClassName: "compute-batch",
		Priority:          PriorityComputeBatch,
		WorkingSetBytes:   4 * giB,
		ContainerPIDs:     []int{7002},
	}

	// Sustain 500ms below 6 GiB -> Tier 2 SIGKILLs podA.
	eval.Evaluate(base, 5*giB, 12*giB, []Candidate{podA, podB})
	dec := eval.Evaluate(base.Add(500*time.Millisecond), 5*giB, 12*giB, []Candidate{podA, podB})
	if !dec.Action || dec.Tier != TierHard || dec.Signal != SignalKill || dec.Victim.UID != "uid-a" {
		t.Fatalf("expected TierHard SIGKILL on uid-a, got %+v", dec)
	}
	eval.CommitShed(base.Add(500*time.Millisecond), dec)

	// For the next 2s while podA's PID 7001 is still tearing down, Tier 2 MUST wait
	// and never over-kill podB even though HardCooldown (1s) has passed.
	for _, offset := range []time.Duration{1000 * time.Millisecond, 1500 * time.Millisecond, 2000 * time.Millisecond} {
		dec = eval.Evaluate(base.Add(offset), 5*giB, 12*giB, []Candidate{podA, podB})
		if dec.Action {
			t.Fatalf("over-killed %s at %s while uid-a PID 7001 was still exiting", dec.Victim.UID, offset)
		}
		if !dec.WaitingForExit || dec.WaitingVictimUID != "uid-a" {
			t.Fatalf("expected WaitingForExit on uid-a at %s, got %+v", offset, dec)
		}
	}

	// At t=2.25s, podA's PID exits! Sustain timer was reset, so podB is NOT killed on
	// the very first tick after podA exits (gives reclaimed memory time to settle).
	dec = eval.Evaluate(base.Add(2250*time.Millisecond), 5*giB, 4*giB, []Candidate{podB})
	if dec.Action {
		t.Fatalf("expected fresh HardSustain window after uid-a exited, got immediate shed on %s", dec.Victim.UID)
	}
	dec = eval.Evaluate(base.Add(2500*time.Millisecond), 5*giB, 4*giB, []Candidate{podB})
	if dec.Action {
		t.Fatalf("expected podB to wait full 500ms HardSustain after uid-a exit, got shed at 250ms")
	}

	// After 500ms of continued pressure post-exit (t=2.75s), Tier 2 sheds podB.
	dec = eval.Evaluate(base.Add(2750*time.Millisecond), 5*giB, 4*giB, []Candidate{podB})
	if !dec.Action || dec.Tier != TierHard || dec.Signal != SignalKill || dec.Victim.UID != "uid-b" {
		t.Fatalf("expected TierHard SIGKILL on uid-b after fresh sustain window, got %+v", dec)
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
			Priority:          PriorityComputeBatch,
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
			Priority:          PriorityComputeBatch,
			CreationTimestamp: base,
			WorkingSetBytes:   300 * miB,
			HasGPU:            true,
			ContainerPIDs:     []int{2002},
		},
	}

	eval.Evaluate(base, 20*giB, 12*giB+300*miB, cands)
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
			Priority:          PriorityComputeBatch,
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
			Priority:          PriorityComputeBatch,
			CreationTimestamp: base.Add(1 * time.Minute),
			WorkingSetBytes:   500 * miB,
			HasGPU:            true,
			ContainerPIDs:     []int{3002},
		},
	}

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
			Priority:          PriorityComputeBatch,
			WorkingSetBytes:   4 * giB,
			ContainerPIDs:     []int{4001},
		},
	}

	for _, offset := range []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond, 750 * time.Millisecond} {
		dec := eval.Evaluate(base.Add(offset), 8*giB, 4*giB, cands)
		if dec.Action {
			t.Fatalf("unexpected shed during brief blip at %s", offset)
		}
	}

	dec := eval.Evaluate(base.Add(1000*time.Millisecond), 12*giB, 4*giB, cands)
	if dec.Action {
		t.Fatal("unexpected shed on recovery")
	}

	eval.Evaluate(base.Add(1250*time.Millisecond), 8*giB, 4*giB, cands)
	dec = eval.Evaluate(base.Add(2000*time.Millisecond), 8*giB, 4*giB, cands)
	if dec.Action {
		t.Fatal("expected sustain timer to have reset after recovery")
	}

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
			Priority:          PriorityComputeBatch,
			WorkingSetBytes:   512 * miB,
			ContainerPIDs:     nil,
			PausePIDs:         []int{5001},
		},
		{
			UID:               "uid-glimmer",
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "inference-secondary",
			Priority:          PriorityInferenceSecondary,
			WorkingSetBytes:   2 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{5002},
		},
	}

	dec := eval.Evaluate(base, 5*giB, 2*giB, cands)
	if dec.Action {
		t.Fatal("unexpected shed before 500ms hard sustain")
	}
	dec = eval.Evaluate(base.Add(250*time.Millisecond), 5*giB, 2*giB, cands)
	if dec.Action {
		t.Fatal("unexpected shed at 250ms hard sustain")
	}

	dec = eval.Evaluate(base.Add(500*time.Millisecond), 5*giB, 2*giB, cands)
	if !dec.Action || dec.Tier != TierHard || dec.Signal != SignalKill {
		t.Fatalf("expected TierHard SIGKILL, got %+v", dec)
	}
	if dec.Victim.UID != "uid-glimmer" {
		t.Fatalf("expected uid-glimmer victim, got %s", dec.Victim.UID)
	}
}

func TestHardVictimExitWaitSuppressesSoftTierUntilExit(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())

	podA := Candidate{
		UID:               "uid-a",
		Name:              "batch-a",
		Namespace:         "build",
		PriorityClassName: "compute-batch",
		Priority:          PriorityComputeBatch,
		WorkingSetBytes:   8 * giB,
		ContainerPIDs:     []int{8001},
	}
	podB := Candidate{
		UID:               "uid-b",
		Name:              "batch-b",
		Namespace:         "build",
		PriorityClassName: "compute-batch",
		Priority:          PriorityComputeBatch,
		WorkingSetBytes:   4 * giB,
		ContainerPIDs:     []int{8002},
	}

	// Sustain 500ms at 5 GiB -> Tier 2 SIGKILLs podA.
	eval.Evaluate(base, 5*giB, 12*giB, []Candidate{podA, podB})
	dec := eval.Evaluate(base.Add(500*time.Millisecond), 5*giB, 12*giB, []Candidate{podA, podB})
	if !dec.Action || dec.Tier != TierHard || dec.Signal != SignalKill || dec.Victim.UID != "uid-a" {
		t.Fatalf("expected TierHard SIGKILL on uid-a, got %+v", dec)
	}
	eval.CommitShed(base.Add(500*time.Millisecond), dec)

	// Recover to 7.5 GiB (soft-tier band: >= 6 GiB and < 10 GiB) while podA's
	// SIGKILLed PID 8001 is still exiting. Soft-tier SIGTERM on podB MUST be
	// suppressed for the entire exit wait, even past SoftSustain (1s) and
	// HardCooldown (1s).
	for _, offset := range []time.Duration{
		750 * time.Millisecond,
		1500 * time.Millisecond,
		2000 * time.Millisecond,
		2500 * time.Millisecond,
	} {
		dec = eval.Evaluate(base.Add(offset), 7*giB+512*miB, 12*giB, []Candidate{podA, podB})
		if dec.Action {
			t.Fatalf("unexpected shed on %s (%s) at %s while SIGKILLed uid-a was still exiting",
				dec.Victim.UID, dec.Signal, offset)
		}
		if !dec.WaitingForExit || dec.WaitingVictimUID != "uid-a" {
			t.Fatalf("expected WaitingForExit on uid-a at %s, got %+v", offset, dec)
		}
	}

	// At t=2.75s, podA finishes exiting while EffectiveAvail remains at 7.5 GiB.
	// Soft sustain timer must start fresh after podA exits.
	dec = eval.Evaluate(base.Add(2750*time.Millisecond), 7*giB+512*miB, 4*giB, []Candidate{podB})
	if dec.Action {
		t.Fatalf("expected fresh SoftSustain window after uid-a exited, got immediate shed on %s", dec.Victim.UID)
	}
	dec = eval.Evaluate(base.Add(3500*time.Millisecond), 7*giB+512*miB, 4*giB, []Candidate{podB})
	if dec.Action {
		t.Fatalf("expected podB to wait full 1s SoftSustain after uid-a exited, got shed at 750ms")
	}

	// After full 1s SoftSustain post-exit (t=3.75s), Tier 1 may now SIGTERM podB.
	dec = eval.Evaluate(base.Add(3750*time.Millisecond), 7*giB+512*miB, 4*giB, []Candidate{podB})
	if !dec.Action || dec.Tier != TierSoft || dec.Signal != SignalTerm || dec.Victim.UID != "uid-b" {
		t.Fatalf("expected TierSoft SIGTERM on uid-b after uid-a exited and SoftSustain elapsed, got %+v", dec)
	}
}

func TestEvaluateWithoutCommitDoesNotRecordHistory(t *testing.T) {
	base := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	eval := NewEvaluator(DefaultConfig())

	cands := []Candidate{
		{
			UID:               "uid-batch",
			Name:              "batch-worker",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          PriorityComputeBatch,
			WorkingSetBytes:   4 * giB,
			ContainerPIDs:     []int{9001},
		},
		{
			UID:               "uid-glimmer",
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "inference-secondary",
			Priority:          PriorityInferenceSecondary,
			WorkingSetBytes:   8 * giB,
			HasGPU:            true,
			ContainerPIDs:     []int{9002},
		},
	}

	eval.Evaluate(base, 5*giB, 12*giB, cands)
	dec := eval.Evaluate(base.Add(500*time.Millisecond), 5*giB, 12*giB, cands)
	if !dec.Action || dec.Victim.UID != "uid-batch" {
		t.Fatalf("expected initial decision on uid-batch, got %+v", dec)
	}

	// Without calling CommitShed (e.g., blocked by migration gate or failed signal),
	// later ticks past HardKillWait must NOT wait on uid-batch or skip to uid-glimmer.
	dec = eval.Evaluate(base.Add(6*time.Second), 5*giB, 12*giB, cands)
	if dec.WaitingForExit {
		t.Fatalf("uncommitted decision must not enter WaitingForExit, got %+v", dec)
	}
	if !dec.Action || dec.Victim.UID != "uid-batch" {
		t.Fatalf("uncommitted decision must still select uid-batch, got %+v", dec)
	}
}
