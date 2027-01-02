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
