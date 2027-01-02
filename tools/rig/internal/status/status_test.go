package status

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/k8s"
	"github.com/kelchm/home-lab/tools/rig/internal/spec"
)

func sampleSnapshot(withKueue bool) k8s.ClusterSnapshot {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	suspended := true
	deadline6h := int64(21600)
	deadline2h := int64(7200)

	snap := k8s.ClusterSnapshot{
		Namespace:      "compute",
		KueueInstalled: withKueue,
		Nodes: []k8s.Node{
			{
				Metadata: k8s.ObjectMeta{
					Name: "k8s-prod-1",
					Labels: map[string]string{
						"kubernetes.io/arch": "amd64",
						"lab.kelch.io/pool":  "core",
					},
				},
				Status: k8s.NodeStatus{
					Allocatable: map[string]string{"cpu": "8", "memory": "62Gi"},
					Conditions:  []k8s.Condition{{Type: "Ready", Status: "True"}},
				},
			},
			{
				Metadata: k8s.ObjectMeta{
					Name: "k8s-prod-spark-1",
					Labels: map[string]string{
						"kubernetes.io/arch":     "arm64",
						"lab.kelch.io/pool":      "compute",
						"nvidia.com/gpu.present": "true",
					},
				},
				Status: k8s.NodeStatus{
					Allocatable: map[string]string{"cpu": "20", "memory": "119Gi", "nvidia.com/gpu": "2"},
					Conditions:  []k8s.Condition{{Type: "Ready", Status: "True"}},
				},
			},
			{
				Metadata: k8s.ObjectMeta{
					Name: "k8s-prod-spark-2",
					Labels: map[string]string{
						"kubernetes.io/arch":     "arm64",
						"lab.kelch.io/pool":      "compute",
						"nvidia.com/gpu.present": "true",
					},
				},
				Status: k8s.NodeStatus{
					Allocatable: map[string]string{"cpu": "20", "memory": "119Gi", "nvidia.com/gpu": "2"},
					Conditions:  []k8s.Condition{{Type: "Ready", Status: "True"}},
				},
			},
		},
		InferencePods: []k8s.Pod{
			{
				Metadata: k8s.ObjectMeta{
					Name:      "glm53-native-tp2-0",
					Namespace: "inference",
					Labels:    map[string]string{"inference.model": "GLM-5.3-Flash"},
				},
				Spec: k8s.PodSpec{
					NodeName:          "k8s-prod-spark-1",
					PriorityClassName: "inference-primary",
					Containers:        []k8s.PodContainer{{Name: "glm", Resources: k8s.PodResources{Requests: map[string]string{"memory": "84Gi"}}}},
				},
				Status: k8s.PodStatus{
					Phase:      "Running",
					Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}},
				},
			},
			{
				Metadata: k8s.ObjectMeta{
					Name:      "glimmer15-mia-7d9f8-abc12",
					Namespace: "inference",
					Labels:    map[string]string{"inference.model": "Muse-Glimmer-1.5"},
				},
				Spec: k8s.PodSpec{
					NodeName:          "k8s-prod-spark-2",
					PriorityClassName: "inference-secondary",
				},
				Status: k8s.PodStatus{
					Phase:      "Running",
					Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}},
				},
			},
		},
		ComputeJobs: []k8s.Job{
			{
				Metadata: k8s.ObjectMeta{
					Name:              "atlas-rebuild",
					Namespace:         "compute",
					UID:               "uid-atlas",
					CreationTimestamp: now.Add(-15 * time.Minute),
					Labels: map[string]string{
						spec.LabelKueueQueue: "spark",
						spec.LabelPool:       "spark",
					},
					Annotations: map[string]string{
						spec.AnnotationWhy: "full corpus rebuild",
					},
				},
				Spec: k8s.JobSpec{
					ActiveDeadlineSeconds: &deadline6h,
					Template: k8s.JobTemplateSpec{
						Spec: k8s.PodSpec{PriorityClassName: "compute-interactive"},
					},
				},
				Status: k8s.JobStatus{Active: 1},
			},
			{
				Metadata: k8s.ObjectMeta{
					Name:              "gpu-bench-next",
					Namespace:         "compute",
					UID:               "uid-bench",
					CreationTimestamp: now.Add(-3 * time.Minute),
					Labels: map[string]string{
						spec.LabelKueueQueue: "spark",
						spec.LabelPool:       "spark",
					},
				},
				Spec: k8s.JobSpec{
					Suspend:               &suspended,
					ActiveDeadlineSeconds: &deadline2h,
					Template: k8s.JobTemplateSpec{
						Spec: k8s.PodSpec{PriorityClassName: "compute-batch"},
					},
				},
			},
		},
		ComputePods: []k8s.Pod{
			{
				Metadata: k8s.ObjectMeta{
					Name:              "atlas-rebuild-xyz99",
					Namespace:         "compute",
					CreationTimestamp: now.Add(-15 * time.Minute),
					Labels:            map[string]string{"batch.kubernetes.io/job-name": "atlas-rebuild"},
				},
				Spec: k8s.PodSpec{NodeName: "k8s-prod-spark-1"},
				Status: k8s.PodStatus{
					Phase: "Running",
				},
			},
			{
				Metadata: k8s.ObjectMeta{
					Name:              "cuda-shell-1a2b",
					Namespace:         "compute",
					CreationTimestamp: now.Add(-2 * time.Minute),
					Labels:            map[string]string{spec.LabelPool: "spark", spec.LabelKueueQueue: "spark"},
				},
				Spec: k8s.PodSpec{
					PriorityClassName:     "compute-interactive",
					ActiveDeadlineSeconds: &deadline2h,
				},
				Status: k8s.PodStatus{
					Phase: "Pending",
					Conditions: []k8s.Condition{
						{
							Type:    "PodScheduled",
							Status:  "False",
							Reason:  "Unschedulable",
							Message: "0/5 nodes are available: 2 Insufficient memory",
						},
					},
				},
			},
		},
	}

	if withKueue {
		snap.LocalQueues = []k8s.LocalQueue{
			{
				Metadata: k8s.ObjectMeta{Name: "core", Namespace: "compute"},
				Spec:     k8s.LocalQueueSpec{ClusterQueue: "core-general"},
				Status:   k8s.LocalQueueStatus{AdmittedWorkloads: 0, PendingWorkloads: 0},
			},
			{
				Metadata: k8s.ObjectMeta{Name: "spark", Namespace: "compute"},
				Spec:     k8s.LocalQueueSpec{ClusterQueue: "spark-cq"},
				Status:   k8s.LocalQueueStatus{AdmittedWorkloads: 1, PendingWorkloads: 1, ReservingWorkloads: 1},
			},
		}
		snap.ClusterQueues = []k8s.ClusterQueue{
			{
				Metadata: k8s.ObjectMeta{Name: "spark-cq"},
				Status: k8s.ClusterQueueStatus{
					AdmittedWorkloads:  1,
					PendingWorkloads:   1,
					ReservingWorkloads: 1,
					Conditions:         []k8s.Condition{{Type: "Active", Status: "True"}},
				},
			},
		}
		snap.Workloads = []k8s.Workload{
			{
				Metadata: k8s.ObjectMeta{
					Name:      "job-gpu-bench-next-a1b2c",
					Namespace: "compute",
					OwnerReferences: []k8s.OwnerReference{
						{Kind: "Job", Name: "gpu-bench-next", UID: "uid-bench"},
					},
				},
				Spec: k8s.WorkloadSpec{QueueName: "spark", PriorityClassName: "compute-batch"},
				Status: k8s.WorkloadStatus{
					Conditions: []k8s.Condition{
						{
							Type:    "QuotaReserved",
							Status:  "False",
							Reason:  "Pending",
							Message: "couldn't assign flavors to pod set main: insufficient unused quota for nvidia.com/gpu in flavor spark",
						},
					},
				},
			},
		}
	}

	return snap
}

func TestBuildStatus_WithKueue(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	rep := Build(sampleSnapshot(true), now)

	if !rep.KueueInstalled {
		t.Fatal("expected KueueInstalled=true")
	}
	if len(rep.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3", len(rep.Nodes))
	}
	if len(rep.Inference) != 2 {
		t.Fatalf("inference pods = %d, want 2", len(rep.Inference))
	}
	if len(rep.Workloads) != 3 {
		t.Fatalf("workloads = %d, want 3 (2 jobs + 1 standalone pod)", len(rep.Workloads))
	}

	// Verify exact Kueue wait reason on queued job.
	var queued *WorkloadSummary
	for i := range rep.Workloads {
		if rep.Workloads[i].Name == "gpu-bench-next" {
			queued = &rep.Workloads[i]
		}
	}
	if queued == nil {
		t.Fatal("gpu-bench-next missing from workloads")
	}
	if queued.State != "Queued" {
		t.Errorf("gpu-bench-next state = %q, want Queued", queued.State)
	}
	if !strings.Contains(queued.WaitReason, "insufficient unused quota for nvidia.com/gpu") {
		t.Errorf("gpu-bench-next waitReason = %q, want Kueue quota message", queued.WaitReason)
	}

	var tableBuf bytes.Buffer
	if err := rep.RenderTable(&tableBuf); err != nil {
		t.Fatalf("RenderTable: %v", err)
	}
	table := tableBuf.String()
	for _, want := range []string{"FLEET", "k8s-prod-spark-1", "GLM-5.3-Flash", "Muse-Glimmer-1.5", "LOCALQUEUE", "spark-cq", "atlas-rebuild", "gpu-bench-next", "Unschedulable"} {
		if !strings.Contains(table, want) {
			t.Errorf("table missing %q:\n%s", want, table)
		}
	}

	// Deterministic JSON round-trip.
	var jsonBuf1, jsonBuf2 bytes.Buffer
	if err := rep.RenderJSON(&jsonBuf1); err != nil {
		t.Fatalf("RenderJSON 1: %v", err)
	}
	if err := rep.RenderJSON(&jsonBuf2); err != nil {
		t.Fatalf("RenderJSON 2: %v", err)
	}
	if jsonBuf1.String() != jsonBuf2.String() {
		t.Errorf("RenderJSON is not deterministic")
	}
	var parsed Report
	if err := json.Unmarshal(jsonBuf1.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal status JSON: %v", err)
	}
}

func TestBuildStatus_WithoutKueue(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	rep := Build(sampleSnapshot(false), now)

	if rep.KueueInstalled {
		t.Fatal("expected KueueInstalled=false")
	}
	var tableBuf bytes.Buffer
	if err := rep.RenderTable(&tableBuf); err != nil {
		t.Fatalf("RenderTable: %v", err)
	}
	if !strings.Contains(tableBuf.String(), "Kueue: not installed") {
		t.Errorf("expected graceful Kueue absence banner:\n%s", tableBuf.String())
	}
}

func TestBuildStatus_InferenceReadyClusterQueueActiveAndInitContainers(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	snap := k8s.ClusterSnapshot{
		Namespace:      "compute",
		KueueInstalled: true,
		Nodes: []k8s.Node{
			{
				Metadata: k8s.ObjectMeta{
					Name: "k8s-prod-spark-1",
					Labels: map[string]string{
						"kubernetes.io/arch":     "arm64",
						"nvidia.com/gpu.present": "true",
					},
				},
				Status: k8s.NodeStatus{
					Allocatable: map[string]string{"cpu": "20", "memory": "119Gi", "nvidia.com/gpu": "1"},
					Conditions:  []k8s.Condition{{Type: "Ready", Status: "True"}},
				},
			},
		},
		InferencePods: []k8s.Pod{
			{
				Metadata: k8s.ObjectMeta{Name: "glm-ready"},
				Spec:     k8s.PodSpec{NodeName: "k8s-prod-spark-1"},
				Status:   k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "True"}}},
			},
			{
				Metadata: k8s.ObjectMeta{Name: "glm-not-ready"},
				Spec:     k8s.PodSpec{NodeName: "k8s-prod-spark-1"},
				Status:   k8s.PodStatus{Phase: "Running", Conditions: []k8s.Condition{{Type: "Ready", Status: "False"}}},
			},
			{
				Metadata: k8s.ObjectMeta{Name: "glm-pending"},
				Spec:     k8s.PodSpec{NodeName: "k8s-prod-spark-1"},
				Status:   k8s.PodStatus{Phase: "Pending"},
			},
		},
		ClusterQueues: []k8s.ClusterQueue{
			{
				Metadata: k8s.ObjectMeta{Name: "cq-active"},
				Status:   k8s.ClusterQueueStatus{Conditions: []k8s.Condition{{Type: "Active", Status: "True"}}},
			},
			{
				Metadata: k8s.ObjectMeta{Name: "cq-inactive"},
				Status:   k8s.ClusterQueueStatus{Conditions: []k8s.Condition{{Type: "Active", Status: "False"}}},
			},
			{
				Metadata: k8s.ObjectMeta{Name: "cq-no-cond"},
			},
		},
		ComputeJobs: []k8s.Job{
			{
				Metadata: k8s.ObjectMeta{Name: "init-blocked-job", Namespace: "compute"},
			},
		},
		ComputePods: []k8s.Pod{
			{
				Metadata: k8s.ObjectMeta{
					Name:      "init-blocked-job-abc",
					Namespace: "compute",
					Labels:    map[string]string{"batch.kubernetes.io/job-name": "init-blocked-job"},
				},
				Status: k8s.PodStatus{
					Phase: "Pending",
					InitContainerStatuses: []k8s.ContainerStatus{
						{
							Name: "fetch-weights",
							State: k8s.ContainerState{
								Waiting: &k8s.ContainerStateWaiting{
									Reason:  "ImagePullBackOff",
									Message: "pull access denied",
								},
							},
						},
					},
					ContainerStatuses: []k8s.ContainerStatus{
						{
							Name:  "main",
							State: k8s.ContainerState{Waiting: &k8s.ContainerStateWaiting{Reason: "PodInitializing"}},
						},
					},
				},
			},
		},
	}

	rep := Build(snap, now)
	if len(rep.Nodes) != 1 || rep.Nodes[0].InferenceUp != 1 {
		t.Fatalf("expected InferenceUp=1 (only Running+Ready=True), got %+v", rep.Nodes)
	}

	cqByName := make(map[string]ClusterQueueInfo)
	for _, cq := range rep.ClusterQueues {
		cqByName[cq.Name] = cq
	}
	if !cqByName["cq-active"].Active || cqByName["cq-active"].Status != "Active" {
		t.Errorf("cq-active = %+v, want Active=true Status=Active", cqByName["cq-active"])
	}
	if cqByName["cq-inactive"].Active || cqByName["cq-inactive"].Status != "Inactive" {
		t.Errorf("cq-inactive = %+v, want Active=false Status=Inactive", cqByName["cq-inactive"])
	}
	if cqByName["cq-no-cond"].Active || cqByName["cq-no-cond"].Status != "Unknown" {
		t.Errorf("cq-no-cond = %+v, want Active=false Status=Unknown", cqByName["cq-no-cond"])
	}

	if len(rep.Workloads) != 1 || !strings.Contains(rep.Workloads[0].WaitReason, "init/fetch-weights ImagePullBackOff") {
		t.Errorf("expected initContainerStatuses wait reason, got %+v", rep.Workloads)
	}
}

func TestBuildStatus_NonTerminalJobIgnoresPodTerminalPhaseAndMismatchedOwnerUID(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	snap := k8s.ClusterSnapshot{
		Namespace: "compute",
		ComputeJobs: []k8s.Job{
			{
				Metadata: k8s.ObjectMeta{Name: "retrying-job", Namespace: "compute", UID: "uid-retry"},
				Status:   k8s.JobStatus{Failed: 1}, // No Failed=True condition yet.
			},
			{
				Metadata: k8s.ObjectMeta{Name: "multi-comp-job", Namespace: "compute", UID: "uid-multi"},
				Status:   k8s.JobStatus{Active: 1, Succeeded: 1}, // No Complete=True condition yet.
			},
			{
				Metadata: k8s.ObjectMeta{Name: "recreated-job", Namespace: "compute", UID: "uid-new"},
			},
		},
		ComputePods: []k8s.Pod{
			{
				Metadata: k8s.ObjectMeta{
					Name:      "retrying-job-1",
					Namespace: "compute",
					Labels:    map[string]string{"batch.kubernetes.io/job-name": "retrying-job"},
					OwnerReferences: []k8s.OwnerReference{
						{Kind: "Job", Name: "retrying-job", UID: "uid-retry"},
					},
				},
				Spec: k8s.PodSpec{NodeName: "k8s-prod-1"},
				Status: k8s.PodStatus{
					Phase: "Failed",
					ContainerStatuses: []k8s.ContainerStatus{
						{
							Name: "main",
							State: k8s.ContainerState{
								Terminated: &k8s.ContainerStateTerminated{ExitCode: 1, Reason: "Error"},
							},
						},
					},
				},
			},
			{
				Metadata: k8s.ObjectMeta{
					Name:      "multi-comp-job-1",
					Namespace: "compute",
					Labels:    map[string]string{"batch.kubernetes.io/job-name": "multi-comp-job"},
					OwnerReferences: []k8s.OwnerReference{
						{Kind: "Job", Name: "multi-comp-job", UID: "uid-multi"},
					},
				},
				Spec:   k8s.PodSpec{NodeName: "k8s-prod-1"},
				Status: k8s.PodStatus{Phase: "Succeeded"},
			},
			{
				Metadata: k8s.ObjectMeta{
					Name:      "recreated-job-stale",
					Namespace: "compute",
					Labels:    map[string]string{"batch.kubernetes.io/job-name": "recreated-job"},
					OwnerReferences: []k8s.OwnerReference{
						{Kind: "Job", Name: "recreated-job", UID: "uid-old"},
					},
				},
				Spec:   k8s.PodSpec{NodeName: "k8s-prod-spark-2"},
				Status: k8s.PodStatus{Phase: "Running"},
			},
		},
	}

	rep := Build(snap, now)
	byName := make(map[string]WorkloadSummary)
	for _, w := range rep.Workloads {
		byName[w.Name] = w
	}

	if got := byName["retrying-job"]; got.State != "Pending" || !strings.Contains(got.WaitReason, "Error(exit=1)") {
		t.Errorf("retrying-job should stay non-terminal Pending with pod failure reason, got %+v", got)
	}
	if got := byName["multi-comp-job"]; got.State != "Running" {
		t.Errorf("multi-comp-job with Active=1 and no Complete=True should be Running (not Succeeded), got %+v", got)
	}
	if got := byName["recreated-job"]; got.State != "Pending" || got.Node != "" {
		t.Errorf("recreated-job must reject pod with mismatched ownerReference UID, got %+v", got)
	}
}
