package status

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/k8s"
)

func int32Ptr(v int32) *int32 { return &v }

func sampleModelsSnapshot(glmReplicas, glimmerReplicas int32, pods []k8s.Pod, reservations []k8s.ComputeReservation) k8s.ModelsSnapshot {
	return k8s.ModelsSnapshot{
		InferenceNamespace:    "inference",
		ReservationNamespace:  "compute",
		LWSInstalled:          true,
		ReservationsInstalled: true,
		LeaderWorkerSets: []k8s.LeaderWorkerSet{
			{
				Metadata: k8s.ObjectMeta{
					Name:      "glm53-native-tp2",
					Namespace: "inference",
				},
				Spec: k8s.LeaderWorkerSetSpec{
					Replicas: int32Ptr(glmReplicas),
					LeaderWorkerTemplate: k8s.LeaderWorkerTemplate{
						Size: int32Ptr(2),
						LeaderTemplate: &k8s.PodTemplateSpec{
							Metadata: k8s.ObjectMeta{
								Labels: map[string]string{
									"inference.model": "GLM-5.3-Flash",
								},
							},
							Spec: k8s.PodSpec{
								PriorityClassName: "inference-primary",
								NodeSelector:      map[string]string{"kubernetes.io/hostname": "k8s-prod-spark-1"},
							},
						},
						WorkerTemplate: k8s.PodTemplateSpec{
							Metadata: k8s.ObjectMeta{
								Labels: map[string]string{
									"inference.model": "GLM-5.3-Flash",
								},
							},
							Spec: k8s.PodSpec{
								PriorityClassName: "inference-primary",
								NodeSelector:      map[string]string{"kubernetes.io/hostname": "k8s-prod-spark-2"},
							},
						},
					},
				},
			},
		},
		Deployments: []k8s.Deployment{
			{
				Metadata: k8s.ObjectMeta{
					Name:      "glimmer15-mia",
					Namespace: "inference",
					Labels:    map[string]string{"inference.model": "Muse-Glimmer-1.5"},
				},
				Spec: k8s.DeploymentSpec{
					Replicas: int32Ptr(glimmerReplicas),
					Selector: &k8s.LabelSelector{
						MatchLabels: map[string]string{"inference.model": "Muse-Glimmer-1.5"},
					},
					Template: k8s.PodTemplateSpec{
						Spec: k8s.PodSpec{
							PriorityClassName: "inference-secondary",
							NodeSelector:      map[string]string{"kubernetes.io/hostname": "k8s-prod-spark-2"},
							Containers: []k8s.PodContainer{
								{
									Name: "glimmer",
									Env:  []k8s.EnvVar{{Name: "MEMGUARD_OOM_SCORE_ADJ", Value: "1000"}},
								},
							},
						},
					},
				},
			},
		},
		InferencePods: pods,
		Reservations:  reservations,
	}
}

func TestBuildModels_ServingScaledToZeroDrainingDegraded(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	expires := now.Add(90 * time.Minute)
	delTS := now.Add(-10 * time.Second)

	glmPodsHealthy := []k8s.Pod{
		{
			Metadata: k8s.ObjectMeta{
				Name:      "glm53-native-tp2-0",
				Namespace: "inference",
				Labels: map[string]string{
					"leaderworkerset.sigs.k8s.io/name": "glm53-native-tp2",
					"inference.model":                  "GLM-5.3-Flash",
				},
			},
			Spec: k8s.PodSpec{
				NodeName:          "k8s-prod-spark-1",
				PriorityClassName: "inference-primary",
				Containers:        []k8s.PodContainer{{Name: "tensorfold", Env: []k8s.EnvVar{{Name: "MEMGUARD_OOM_SCORE_ADJ", Value: "400"}}}},
			},
			Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
		},
		{
			Metadata: k8s.ObjectMeta{
				Name:      "glm53-native-tp2-0-1",
				Namespace: "inference",
				Labels: map[string]string{
					"leaderworkerset.sigs.k8s.io/name": "glm53-native-tp2",
					"inference.model":                  "GLM-5.3-Flash",
				},
			},
			Spec: k8s.PodSpec{
				NodeName:          "k8s-prod-spark-2",
				PriorityClassName: "inference-primary",
				Containers:        []k8s.PodContainer{{Name: "tensorfold", Env: []k8s.EnvVar{{Name: "MEMGUARD_OOM_SCORE_ADJ", Value: "400"}}}},
			},
			Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
		},
	}
	glimmerPodHealthy := k8s.Pod{
		Metadata: k8s.ObjectMeta{
			Name:      "glimmer15-mia-abc12",
			Namespace: "inference",
			Labels:    map[string]string{"inference.model": "Muse-Glimmer-1.5"},
		},
		Spec: k8s.PodSpec{
			NodeName:          "k8s-prod-spark-2",
			PriorityClassName: "inference-secondary",
			Containers:        []k8s.PodContainer{{Name: "glimmer", Env: []k8s.EnvVar{{Name: "MEMGUARD_OOM_SCORE_ADJ", Value: "1000"}}}},
		},
		Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
	}

	t.Run("both Serving with quiet reservation non-blocking", func(t *testing.T) {
		snap := sampleModelsSnapshot(1, 1, append(append([]k8s.Pod{}, glmPodsHealthy...), glimmerPodHealthy), []k8s.ComputeReservation{
			{
				Metadata: k8s.ObjectMeta{Name: "res-quiet-1", Namespace: "compute", CreationTimestamp: now.Add(-5 * time.Minute)},
				Spec:     k8s.ComputeReservationSpec{Mode: "quiet", Targets: []string{"spark-1"}, TTL: "2h", Holder: "kelchm", Reason: "quiet run"},
				Status:   k8s.ComputeReservationStatus{Phase: "Active", ExpiresAt: &expires},
			},
			{
				Metadata: k8s.ObjectMeta{Name: "res-old", Namespace: "compute", CreationTimestamp: now.Add(-3 * time.Hour)},
				Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, TTL: "1h", Reason: "finished"},
				Status:   k8s.ComputeReservationStatus{Phase: "Completed"},
			},
		})
		rep := BuildModels(snap, now)
		if len(rep.Models) != 2 {
			t.Fatalf("models = %d, want 2", len(rep.Models))
		}
		if len(rep.ActiveReservations) != 1 || rep.ActiveReservations[0].Name != "res-quiet-1" {
			t.Fatalf("unexpected active reservations: %+v", rep.ActiveReservations)
		}
		glm, glimmer := rep.Models[0], rep.Models[1]
		if glm.Model != "GLM-5.3-Flash" || glm.State != "Serving" || glm.ReadyPods != 2 || glm.DesiredPods != 2 || glm.OOMScoreAdj != "400" || glm.Reservation != "" {
			t.Errorf("unexpected GLM summary: %+v", glm)
		}
		if glimmer.Model != "Muse-Glimmer-1.5" || glimmer.State != "Serving" || glimmer.ReadyPods != 1 || glimmer.DesiredPods != 1 || glimmer.OOMScoreAdj != "1000" || glimmer.Reservation != "" {
			t.Errorf("unexpected Glimmer summary: %+v", glimmer)
		}

		var tbl bytes.Buffer
		if err := rep.RenderTable(&tbl); err != nil {
			t.Fatalf("RenderTable: %v", err)
		}
		for _, want := range []string{"GLM-5.3-Flash", "glm53-native-tp2", "LeaderWorkerSet", "2/2", "Serving", "Muse-Glimmer-1.5", "glimmer15-mia", "Deployment", "1/1", "1000", "res-quiet-1"} {
			if !strings.Contains(tbl.String(), want) {
				t.Errorf("table missing %q:\n%s", want, tbl.String())
			}
		}
	})

	t.Run("glimmer-off scales Glimmer to zero while GLM keeps serving", func(t *testing.T) {
		snap := sampleModelsSnapshot(1, 0, glmPodsHealthy, []k8s.ComputeReservation{
			{
				Metadata: k8s.ObjectMeta{Name: "res-glimmer-off-1", Namespace: "compute"},
				Spec:     k8s.ComputeReservationSpec{Mode: "glimmer-off", Targets: []string{"spark-2"}, TTL: "2h", Holder: "kelchm", Reason: "spark-2 headroom"},
				Status:   k8s.ComputeReservationStatus{Phase: "Active", ExpiresAt: &expires},
			},
		})
		rep := BuildModels(snap, now)
		glm, glimmer := rep.Models[0], rep.Models[1]
		if glm.State != "Serving" || glm.Reservation != "" {
			t.Errorf("GLM should stay Serving and unblocked under glimmer-off: %+v", glm)
		}
		if glimmer.State != "ScaledToZero" || glimmer.DesiredPods != 0 || glimmer.ReadyPods != 0 || glimmer.Reservation != "res-glimmer-off-1" || glimmer.OOMScoreAdj != "1000" {
			t.Errorf("Glimmer should be ScaledToZero held by res-glimmer-off-1: %+v", glimmer)
		}
	})

	t.Run("glm-off draining marks both models Draining", func(t *testing.T) {
		terminatingGLM := append([]k8s.Pod{}, glmPodsHealthy...)
		terminatingGLM[0].Metadata.DeletionTimestamp = &delTS
		snap := sampleModelsSnapshot(0, 0, append(terminatingGLM, glimmerPodHealthy), []k8s.ComputeReservation{
			{
				Metadata: k8s.ObjectMeta{Name: "res-glm-off-1", Namespace: "compute"},
				Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, TTL: "4h", Reason: "training"},
				Status:   k8s.ComputeReservationStatus{Phase: "Draining"},
			},
		})
		rep := BuildModels(snap, now)
		for _, m := range rep.Models {
			if m.State != "Draining" || m.Reservation != "res-glm-off-1" {
				t.Errorf("model %s expected Draining with res-glm-off-1, got %+v", m.Model, m)
			}
		}
	})

	t.Run("Degraded when pod Running but NotReady", func(t *testing.T) {
		degradedGLM := append([]k8s.Pod{}, glmPodsHealthy...)
		degradedGLM[1].Status.Conditions = []k8s.Condition{{Type: "Ready", Status: "False"}}
		notReadyGlimmer := glimmerPodHealthy
		notReadyGlimmer.Status.Conditions = []k8s.Condition{{Type: "Ready", Status: "False"}}

		snap := sampleModelsSnapshot(1, 1, append(degradedGLM, notReadyGlimmer), nil)
		rep := BuildModels(snap, now)
		if rep.Models[0].State != "Degraded" || rep.Models[0].ReadyPods != 1 || rep.Models[0].DesiredPods != 2 {
			t.Errorf("expected GLM Degraded 1/2, got %+v", rep.Models[0])
		}
		if rep.Models[1].State != "Degraded" || rep.Models[1].ReadyPods != 0 || rep.Models[1].DesiredPods != 1 {
			t.Errorf("expected Glimmer Degraded 0/1, got %+v", rep.Models[1])
		}
	})
}

func TestBuildStatus_IntegratesReservationsSummary(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)

	t.Run("CRD installed with active and completed reservations", func(t *testing.T) {
		snap := sampleSnapshot(true)
		snap.ReservationsInstalled = true
		snap.Reservations = []k8s.ComputeReservation{
			{
				Metadata: k8s.ObjectMeta{Name: "res-active", Namespace: "compute", CreationTimestamp: now.Add(-10 * time.Minute)},
				Spec:     k8s.ComputeReservationSpec{Mode: "glimmer-off", Targets: []string{"spark-2"}, TTL: "2h", Holder: "kelchm", Reason: "bench"},
				Status:   k8s.ComputeReservationStatus{Phase: "Active"},
			},
			{
				Metadata: k8s.ObjectMeta{Name: "res-done", Namespace: "compute", CreationTimestamp: now.Add(-2 * time.Hour)},
				Spec:     k8s.ComputeReservationSpec{Mode: "quiet", Targets: []string{"spark-1"}, TTL: "1h", Holder: "kelchm", Reason: "done"},
				Status:   k8s.ComputeReservationStatus{Phase: "Completed"},
			},
		}

		rep := Build(snap, now)
		if !rep.ReservationsInstalled || rep.ActiveReservations != 1 || len(rep.Reservations) != 2 {
			t.Fatalf("unexpected reservation summary in status: installed=%v active=%d len=%d", rep.ReservationsInstalled, rep.ActiveReservations, len(rep.Reservations))
		}
		var tbl bytes.Buffer
		if err := rep.RenderTable(&tbl); err != nil {
			t.Fatalf("RenderTable: %v", err)
		}
		if !strings.Contains(tbl.String(), "RESERVATIONS (namespace: compute, active: 1)") || !strings.Contains(tbl.String(), "res-active") {
			t.Errorf("status table missing reservation summary:\n%s", tbl.String())
		}

		var js bytes.Buffer
		if err := rep.RenderJSON(&js); err != nil {
			t.Fatalf("RenderJSON: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(js.Bytes(), &decoded); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if decoded["reservationsInstalled"] != true || decoded["activeReservations"] != float64(1) {
			t.Errorf("unexpected JSON reservation fields: %+v", decoded)
		}
	})

	t.Run("CRD not installed degrades cleanly", func(t *testing.T) {
		snap := sampleSnapshot(false)
		snap.ReservationsInstalled = false
		rep := Build(snap, now)
		var tbl bytes.Buffer
		if err := rep.RenderTable(&tbl); err != nil {
			t.Fatalf("RenderTable: %v", err)
		}
		if !strings.Contains(tbl.String(), "RESERVATIONS (ComputeReservation CRD: not installed)") {
			t.Errorf("expected graceful CRD-absent message in table:\n%s", tbl.String())
		}
	})
}

func TestReservations_AllCRDPhasesAndPendingSeparation(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	expires := now.Add(90 * time.Minute)

	// Verify exact liveness and pending classification for every phase in #2206's CRD.
	phaseExpectations := []struct {
		phase   string
		live    bool
		pending bool
	}{
		{phase: "Pending", live: false, pending: true},
		{phase: "", live: false, pending: true},
		{phase: "Draining", live: true, pending: false},
		{phase: "VerifyingRelease", live: true, pending: false},
		{phase: "Active", live: true, pending: false},
		{phase: "Restoring", live: true, pending: false},
		{phase: "Completed", live: false, pending: false},
		{phase: "Failed", live: false, pending: false},
		{phase: "Expired", live: false, pending: false},
	}
	for _, tc := range phaseExpectations {
		if got := IsReservationLive(tc.phase); got != tc.live {
			t.Errorf("IsReservationLive(%q) = %v, want %v", tc.phase, got, tc.live)
		}
		if got := IsReservationPending(tc.phase); got != tc.pending {
			t.Errorf("IsReservationPending(%q) = %v, want %v", tc.phase, got, tc.pending)
		}
	}

	// Build a snapshot containing all 8 CRD phases in reverse order to verify
	// deterministic phase ranking, occupancy counting, and condition reason preservation.
	allPhases := []k8s.ComputeReservation{
		{
			Metadata: k8s.ObjectMeta{Name: "res-failed", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, Reason: "failed"},
			Status: k8s.ComputeReservationStatus{
				Phase:   "Failed",
				Message: "drain timed out",
				Conditions: []k8s.Condition{
					{Type: "Ready", Status: "False", Reason: "DrainTimeout", Message: "drain timed out"},
				},
			},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "res-expired", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glimmer-off", Targets: []string{"spark-2"}, Reason: "expired"},
			Status:   k8s.ComputeReservationStatus{Phase: "Expired"},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "res-completed", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "quiet", Targets: []string{"spark-1"}, Reason: "completed"},
			Status:   k8s.ComputeReservationStatus{Phase: "Completed"},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "aaa-pending", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, Reason: "queued"},
			Status:   k8s.ComputeReservationStatus{Phase: "Pending"},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "res-restoring", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glimmer-off", Targets: []string{"spark-2"}, Reason: "restoring"},
			Status:   k8s.ComputeReservationStatus{Phase: "Restoring", ExpiresAt: &expires},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "res-draining", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glimmer-off", Targets: []string{"spark-2"}, Reason: "draining"},
			Status:   k8s.ComputeReservationStatus{Phase: "Draining", ExpiresAt: &expires},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "res-verifying", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, Reason: "verifying"},
			Status:   k8s.ComputeReservationStatus{Phase: "VerifyingRelease", ExpiresAt: &expires},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "res-active", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "quiet", Targets: []string{"spark-1"}, Reason: "active"},
			Status:   k8s.ComputeReservationStatus{Phase: "Active", ExpiresAt: &expires},
		},
	}

	summaries, activeCount := SummarizeReservations(allPhases, now)
	if activeCount != 4 {
		t.Fatalf("activeCount = %d, want 4 (Active, VerifyingRelease, Draining, Restoring; Pending excluded)", activeCount)
	}
	if pendingCount := CountPendingReservations(summaries); pendingCount != 1 {
		t.Fatalf("pendingCount = %d, want 1", pendingCount)
	}

	wantOrder := []string{
		"res-active",
		"res-verifying",
		"res-draining",
		"res-restoring",
		"aaa-pending",
		"res-completed",
		"res-expired",
		"res-failed",
	}
	for i, want := range wantOrder {
		if summaries[i].Name != want {
			t.Errorf("summaries[%d].Name = %q (phase=%s), want %q", i, summaries[i].Name, summaries[i].Phase, want)
		}
	}
	if summaries[7].ConditionReason != "DrainTimeout" {
		t.Errorf("failed summary ConditionReason = %q, want DrainTimeout (must not be masked by status.message)", summaries[7].ConditionReason)
	}

	// Verify `rig status` integrates active vs pending counts cleanly.
	statusSnap := sampleSnapshot(true)
	statusSnap.ReservationsInstalled = true
	statusSnap.Reservations = allPhases
	statusRep := Build(statusSnap, now)
	if statusRep.ActiveReservations != 4 || statusRep.PendingReservations != 1 {
		t.Fatalf("status active=%d pending=%d, want 4 / 1", statusRep.ActiveReservations, statusRep.PendingReservations)
	}
	var statusTbl bytes.Buffer
	if err := statusRep.RenderTable(&statusTbl); err != nil {
		t.Fatalf("status RenderTable: %v", err)
	}
	if !strings.Contains(statusTbl.String(), "RESERVATIONS (namespace: compute, active: 4, pending: 1)") {
		t.Errorf("status table missing active/pending counts:\n%s", statusTbl.String())
	}

	// Verify `rig models` tracks VerifyingRelease when GLM is scaled to 0 AND never
	// lets an alphabetically-earlier Pending lease outrank or attach to models.
	modelsSnap := sampleModelsSnapshot(0, 0, nil, []k8s.ComputeReservation{
		{
			Metadata: k8s.ObjectMeta{Name: "aaa-pending", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, TTL: "2h", Reason: "queued behind verifying"},
			Status:   k8s.ComputeReservationStatus{Phase: "Pending"},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "zzz-verifying", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, TTL: "2h", Reason: "verifying physical release"},
			Status:   k8s.ComputeReservationStatus{Phase: "VerifyingRelease", ExpiresAt: &expires},
		},
	})
	modelsRep := BuildModels(modelsSnap, now)
	if len(modelsRep.ActiveReservations) != 1 || modelsRep.ActiveReservations[0].Name != "zzz-verifying" {
		t.Fatalf("ActiveReservations = %+v, want only zzz-verifying", modelsRep.ActiveReservations)
	}
	if len(modelsRep.PendingReservations) != 1 || modelsRep.PendingReservations[0].Name != "aaa-pending" {
		t.Fatalf("PendingReservations = %+v, want only aaa-pending", modelsRep.PendingReservations)
	}
	for _, m := range modelsRep.Models {
		if m.Reservation != "zzz-verifying" || m.ReservationPhase != "VerifyingRelease" {
			t.Errorf("model %s should be held by zzz-verifying (VerifyingRelease), not aaa-pending: %+v", m.Model, m)
		}
	}

	// Also verify a lone Pending reservation does NOT attach to models or inflate ActiveReservations.
	pendingOnlySnap := sampleModelsSnapshot(1, 1, nil, []k8s.ComputeReservation{
		{
			Metadata: k8s.ObjectMeta{Name: "res-queued", Namespace: "compute"},
			Spec:     k8s.ComputeReservationSpec{Mode: "glm-off", Targets: []string{"spark-1", "spark-2"}, TTL: "2h", Reason: "queued"},
			Status:   k8s.ComputeReservationStatus{Phase: "Pending"},
		},
	})
	pendingOnlyRep := BuildModels(pendingOnlySnap, now)
	if len(pendingOnlyRep.ActiveReservations) != 0 {
		t.Errorf("Pending reservation must not appear in ActiveReservations: %+v", pendingOnlyRep.ActiveReservations)
	}
	if len(pendingOnlyRep.PendingReservations) != 1 {
		t.Errorf("expected 1 PendingReservation, got %+v", pendingOnlyRep.PendingReservations)
	}
	for _, m := range pendingOnlyRep.Models {
		if m.Reservation != "" {
			t.Errorf("Pending reservation must not attach to model %s: %+v", m.Model, m)
		}
	}
	var modelsTbl bytes.Buffer
	if err := pendingOnlyRep.RenderTable(&modelsTbl); err != nil {
		t.Fatalf("models RenderTable: %v", err)
	}
	if !strings.Contains(modelsTbl.String(), "PENDING RESERVATIONS (namespace: compute)") || !strings.Contains(modelsTbl.String(), "res-queued") {
		t.Errorf("models table should render PENDING RESERVATIONS section separately:\n%s", modelsTbl.String())
	}
}

func TestBuildModels_ExcludesAgentgatewayAndResolvesEnvFromOOM(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)

	snap := sampleModelsSnapshot(1, 1, []k8s.Pod{
		// Real GLM pods using envFrom ConfigMapRef (as in sparks/inference/k8s/glm53-native-tp2.yaml).
		{
			Metadata: k8s.ObjectMeta{
				Name:      "glm53-native-tp2-0",
				Namespace: "inference",
				Labels: map[string]string{
					"leaderworkerset.sigs.k8s.io/name": "glm53-native-tp2",
					"inference.model":                  "GLM-5.3-Flash",
				},
			},
			Spec: k8s.PodSpec{
				NodeName:          "k8s-prod-spark-1",
				PriorityClassName: "inference-primary",
				Containers: []k8s.PodContainer{
					{
						Name: "tensorfold",
						EnvFrom: []k8s.EnvFromSource{
							{ConfigMapRef: &k8s.ConfigMapEnvSource{Name: "glm53-mia-2026-12-18-env"}},
						},
						Env: []k8s.EnvVar{{Name: "RANK", Value: "0"}},
					},
				},
			},
			Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
		},
		{
			Metadata: k8s.ObjectMeta{
				Name:      "glm53-native-tp2-0-1",
				Namespace: "inference",
				Labels: map[string]string{
					"leaderworkerset.sigs.k8s.io/name": "glm53-native-tp2",
					"inference.model":                  "GLM-5.3-Flash",
				},
			},
			Spec: k8s.PodSpec{
				NodeName:          "k8s-prod-spark-2",
				PriorityClassName: "inference-primary",
				Containers: []k8s.PodContainer{
					{
						Name: "tensorfold",
						EnvFrom: []k8s.EnvFromSource{
							{ConfigMapRef: &k8s.ConfigMapEnvSource{Name: "glm53-mia-2026-12-18-env"}},
						},
						Env: []k8s.EnvVar{{Name: "RANK", Value: "1"}},
					},
				},
			},
			Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
		},
		// Glimmer pod with inline MEMGUARD_OOM_SCORE_ADJ.
		{
			Metadata: k8s.ObjectMeta{
				Name:      "glimmer15-mia-abc12",
				Namespace: "inference",
				Labels:    map[string]string{"inference.model": "Muse-Glimmer-1.5"},
			},
			Spec: k8s.PodSpec{
				NodeName:          "k8s-prod-spark-2",
				PriorityClassName: "inference-secondary",
				Containers:        []k8s.PodContainer{{Name: "glimmer", Env: []k8s.EnvVar{{Name: "MEMGUARD_OOM_SCORE_ADJ", Value: "1000"}}}},
			},
			Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
		},
		// Non-model infrastructure pods in inference: agentgateway Deployment pod + standalone pod.
		{
			Metadata: k8s.ObjectMeta{
				Name:      "agentgateway-7f8c9b-11111",
				Namespace: "inference",
				Labels: map[string]string{
					"app.kubernetes.io/name":     "agentgateway",
					"app.kubernetes.io/instance": "agentgateway",
				},
				OwnerReferences: []k8s.OwnerReference{
					{Kind: "ReplicaSet", Name: "agentgateway-7f8c9b"},
				},
			},
			Spec: k8s.PodSpec{
				NodeName: "k8s-prod-1",
				Containers: []k8s.PodContainer{
					{
						Name:  "app",
						Image: "ghcr.io/agentgateway/agentgateway:v1.9.0",
						Resources: k8s.PodResources{
							Requests: map[string]string{"cpu": "50m", "memory": "64Mi"},
						},
					},
				},
			},
			Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
		},
		{
			Metadata: k8s.ObjectMeta{
				Name:      "agentgateway-orphan-pod",
				Namespace: "inference",
				Labels:    map[string]string{"app.kubernetes.io/name": "agentgateway"},
			},
			Spec: k8s.PodSpec{
				NodeName: "k8s-prod-2",
				Containers: []k8s.PodContainer{
					{Name: "app", Image: "ghcr.io/agentgateway/agentgateway:v1.9.0"},
				},
			},
			Status: k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
		},
	}, nil)

	// Add the real agentgateway Deployment in the inference namespace.
	snap.Deployments = append(snap.Deployments, k8s.Deployment{
		Metadata: k8s.ObjectMeta{
			Name:      "agentgateway",
			Namespace: "inference",
			Labels: map[string]string{
				"app.kubernetes.io/name":     "agentgateway",
				"app.kubernetes.io/instance": "agentgateway",
			},
		},
		Spec: k8s.DeploymentSpec{
			Replicas: int32Ptr(2),
			Selector: &k8s.LabelSelector{
				MatchLabels: map[string]string{
					"app.kubernetes.io/name":     "agentgateway",
					"app.kubernetes.io/instance": "agentgateway",
				},
			},
			Template: k8s.PodTemplateSpec{
				Metadata: k8s.ObjectMeta{
					Labels: map[string]string{
						"app.kubernetes.io/name":     "agentgateway",
						"app.kubernetes.io/instance": "agentgateway",
					},
				},
				Spec: k8s.PodSpec{
					Containers: []k8s.PodContainer{
						{
							Name:  "app",
							Image: "ghcr.io/agentgateway/agentgateway:v1.9.0",
							Resources: k8s.PodResources{
								Requests: map[string]string{"cpu": "50m", "memory": "64Mi"},
							},
						},
					},
				},
			},
		},
	})

	// 1. Without ConfigMaps provided, GLM shows envFrom:<configmap> and agentgateway is excluded.
	rep := BuildModels(snap, now)
	if len(rep.Models) != 2 {
		t.Fatalf("expected exactly 2 inference models (agentgateway excluded), got %d: %+v", len(rep.Models), rep.Models)
	}
	for _, m := range rep.Models {
		if strings.Contains(strings.ToLower(m.Model), "agentgateway") || strings.Contains(strings.ToLower(m.Workload), "agentgateway") {
			t.Fatalf("agentgateway must NOT be listed as an LLM model: %+v", m)
		}
	}
	if rep.Models[0].Model != "GLM-5.3-Flash" || rep.Models[0].OOMScoreAdj != "envFrom:glm53-mia-2026-12-18-env" {
		t.Errorf("expected GLM OOMScoreAdj=envFrom:glm53-mia-2026-12-18-env, got %+v", rep.Models[0])
	}
	if rep.Models[1].Model != "Muse-Glimmer-1.5" || rep.Models[1].OOMScoreAdj != "1000" {
		t.Errorf("expected Glimmer OOMScoreAdj=1000, got %+v", rep.Models[1])
	}

	// 2. When InferenceConfigMaps is provided, envFrom resolves to the literal value "400".
	snapWithCM := snap
	snapWithCM.InferenceConfigMaps = []k8s.ConfigMap{
		{
			Metadata: k8s.ObjectMeta{Name: "glm53-mia-2026-12-18-env", Namespace: "inference"},
			Data:     map[string]string{"MEMGUARD_OOM_SCORE_ADJ": "400"},
		},
	}
	repResolved := BuildModels(snapWithCM, now)
	if repResolved.Models[0].OOMScoreAdj != "400" {
		t.Errorf("expected resolved GLM OOMScoreAdj=400 when ConfigMap provided, got %q", repResolved.Models[0].OOMScoreAdj)
	}

	// 3. When neither inline env nor envFrom is present, OOMScoreAdj reports "unknown" (not blank).
	noEnvSnap := sampleModelsSnapshot(1, 0, nil, nil)
	noEnvSnap.Deployments = nil
	repUnknown := BuildModels(noEnvSnap, now)
	if len(repUnknown.Models) != 1 || repUnknown.Models[0].OOMScoreAdj != "unknown" {
		t.Errorf("expected OOMScoreAdj=unknown when no env/envFrom set, got %+v", repUnknown.Models)
	}
}
