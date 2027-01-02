package spec

import (
	"strings"
	"testing"
)

// assertGuardrailCompliantPodSpec enforces every validation rule from
// kubernetes/apps/compute/guardrails/app/validating-admission-policies.yaml and
// limitrange.yaml so any drift immediately fails unit tests.
func assertGuardrailCompliantPodSpec(t *testing.T, namespace string, podSpec PodSpec, podLabels map[string]string, isBarePod bool) {
	t.Helper()

	if len(podSpec.Containers) == 0 {
		t.Fatal("pod must have at least one container")
	}

	restrictedPriorities := map[string]bool{
		"inference-primary":           true,
		"inference-secondary":         true,
		"compute-reservation-control": true,
		"system-node-critical":        true,
		"system-cluster-critical":     true,
	}
	if restrictedPriorities[podSpec.PriorityClassName] {
		t.Errorf("guardrail 3a-3c violation: restricted priorityClassName %q in namespace %q", podSpec.PriorityClassName, namespace)
	}

	if isBarePod {
		if podSpec.ActiveDeadlineSeconds == nil || *podSpec.ActiveDeadlineSeconds <= 0 {
			t.Errorf("guardrail 5a violation: bare pod must set activeDeadlineSeconds > 0")
		}
		if podSpec.RestartPolicy != "Never" {
			t.Errorf("mutating-policy violation: bare shell pod should set restartPolicy: Never, got %q", podSpec.RestartPolicy)
		}
	}

	requestsGPU := false
	for _, c := range podSpec.Containers {
		// 1a & 1b & LimitRange: 64Mi <= requests.memory <= limits.memory <= 112Gi
		reqMemStr := c.Resources.Requests["memory"]
		limMemStr := c.Resources.Limits["memory"]
		if reqMemStr == "" || limMemStr == "" {
			t.Errorf("guardrail 1a/1b violation: container %q must declare both requests.memory and limits.memory", c.Name)
		} else {
			reqB, err := ParseMemoryBytes(reqMemStr)
			if err != nil {
				t.Errorf("invalid requests.memory %q: %v", reqMemStr, err)
			}
			limB, err := ParseMemoryBytes(limMemStr)
			if err != nil {
				t.Errorf("invalid limits.memory %q: %v", limMemStr, err)
			}
			if reqB < MinMemoryBytes {
				t.Errorf("guardrail 1a violation: requests.memory %q < 64Mi", reqMemStr)
			}
			if limB > MaxMemoryBytes {
				t.Errorf("guardrail 1b violation: limits.memory %q > 112Gi", limMemStr)
			}
			if limB < reqB {
				t.Errorf("invalid resources: limits.memory %q < requests.memory %q", limMemStr, reqMemStr)
			}
		}

		// 2. Never set limits.cpu -> never Guaranteed QoS (-997)
		if _, hasCPULimit := c.Resources.Limits["cpu"]; hasCPULimit {
			t.Errorf("guardrail 2 violation: container %q must NOT set limits.cpu (risks Guaranteed QoS -997)", c.Name)
		}
		if c.Resources.Requests["cpu"] == "" {
			t.Errorf("container %q must declare requests.cpu", c.Name)
		}

		// 4. GPU / NVIDIA_VISIBLE_DEVICES
		if g := c.Resources.Limits["nvidia.com/gpu"]; g != "" && g != "0" {
			requestsGPU = true
		}
		for _, env := range c.Env {
			if env.Name == "NVIDIA_VISIBLE_DEVICES" {
				lower := strings.ToLower(env.Value)
				if lower != "" && lower != "void" && lower != "none" && !requestsGPU {
					t.Errorf("guardrail 4 violation: NVIDIA_VISIBLE_DEVICES=%q without nvidia.com/gpu >= 1", env.Value)
				}
			}
		}

		// 5b. No privileged containers
		if c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
			t.Errorf("guardrail 5b violation: privileged container %q is blocked", c.Name)
		}

		// 5d. No devic.es/infiniband
		if _, ok := c.Resources.Limits["devic.es/infiniband"]; ok {
			t.Errorf("guardrail 5d violation: devic.es/infiniband is restricted")
		}
		if _, ok := c.Resources.Requests["devic.es/infiniband"]; ok {
			t.Errorf("guardrail 5d violation: devic.es/infiniband is restricted")
		}
	}

	if podSpec.RuntimeClassName == RuntimeNvidia && !requestsGPU {
		t.Errorf("guardrail 4 violation: runtimeClassName=nvidia without nvidia.com/gpu >= 1")
	}

	// Verify Spark pool consistency.
	if podLabels[LabelPool] == PoolSpark {
		if podSpec.NodeSelector["nvidia.com/gpu.present"] != "true" {
			t.Errorf("spark pool pod missing nodeSelector nvidia.com/gpu.present=true")
		}
		hasTol := false
		for _, tol := range podSpec.Tolerations {
			if tol.Key == "nvidia.com/gpu" && tol.Operator == "Exists" && tol.Effect == "NoSchedule" {
				hasTol = true
			}
		}
		if !hasTol {
			t.Errorf("spark pool pod missing nvidia.com/gpu:NoSchedule toleration")
		}
	}
}

func assertGuardrailCompliantJob(t *testing.T, job *Job) {
	t.Helper()
	if job.APIVersion != "batch/v1" || job.Kind != "Job" {
		t.Errorf("unexpected GVK %s/%s", job.APIVersion, job.Kind)
	}
	if job.Spec.ActiveDeadlineSeconds <= 0 {
		t.Errorf("guardrail 5e violation: Job must set activeDeadlineSeconds > 0")
	}
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished <= 0 {
		t.Errorf("Job should set ttlSecondsAfterFinished > 0")
	}
	if job.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Errorf("Job pod template restartPolicy should be Never, got %q", job.Spec.Template.Spec.RestartPolicy)
	}
	assertGuardrailCompliantPodSpec(t, job.Metadata.Namespace, job.Spec.Template.Spec, job.Spec.Template.Metadata.Labels, false)
}

func TestCompileRunJob_RitornelAtlas(t *testing.T) {
	job, err := CompileRunJob(RunSpec{
		Name:    "atlas-rebuild",
		Image:   "ghcr.io/kelchm/ritornel/atlas@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		CPU:     "12",
		Mem:     "28Gi",
		Scratch: "200Gi",
		For:     "6h",
		VLAN25:  true,
		Pool:    "spark",
		Env:     map[string]string{"HANGAR_URL": "https://s3-storage.home.kelch.io:9000"},
		Command: []string{"atlas-worker", "--shard", "all"},
	})
	if err != nil {
		t.Fatalf("CompileRunJob failed: %v", err)
	}
	assertGuardrailCompliantJob(t, job)

	if job.Metadata.Namespace != "compute" {
		t.Errorf("namespace = %q, want compute", job.Metadata.Namespace)
	}
	if job.Spec.ActiveDeadlineSeconds != 21600 {
		t.Errorf("activeDeadlineSeconds = %d, want 21600", job.Spec.ActiveDeadlineSeconds)
	}
	if *job.Spec.TTLSecondsAfterFinished != 86400 {
		t.Errorf("ttlSecondsAfterFinished = %d, want 86400", *job.Spec.TTLSecondsAfterFinished)
	}
	if job.Metadata.Labels[LabelKueueQueue] != "spark" {
		t.Errorf("queue = %q, want spark", job.Metadata.Labels[LabelKueueQueue])
	}
	if job.Metadata.Labels[LabelVLAN25] != "true" {
		t.Errorf("vlan25 label missing on Job")
	}
	if job.Spec.Template.Metadata.Labels[LabelVLAN25] != "true" {
		t.Errorf("vlan25 label missing on Pod template")
	}
	if job.Spec.Template.Spec.PriorityClassName != PriorityDefault {
		t.Errorf("priorityClassName = %q, want %q", job.Spec.Template.Spec.PriorityClassName, PriorityDefault)
	}
	if len(job.Spec.Template.Spec.Volumes) != 1 || job.Spec.Template.Spec.Volumes[0].Ephemeral == nil {
		t.Fatalf("expected 1 ephemeral scratch volume, got %+v", job.Spec.Template.Spec.Volumes)
	}
	pvcSpec := job.Spec.Template.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate.Spec
	if pvcSpec.StorageClassName != ScratchStorageClassName {
		t.Errorf("storageClassName = %q, want %q", pvcSpec.StorageClassName, ScratchStorageClassName)
	}
	if pvcSpec.Resources.Requests["storage"] != "200Gi" {
		t.Errorf("scratch storage = %q, want 200Gi", pvcSpec.Resources.Requests["storage"])
	}
	c := job.Spec.Template.Spec.Containers[0]
	if c.Resources.Requests["cpu"] != "12" || c.Resources.Requests["memory"] != "28Gi" || c.Resources.Limits["memory"] != "28Gi" {
		t.Errorf("unexpected container resources: %+v", c.Resources)
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != "/scratch" {
		t.Errorf("unexpected volume mounts: %+v", c.VolumeMounts)
	}
	foundScratchEnv := false
	for _, e := range c.Env {
		if e.Name == "SCRATCH_DIR" && e.Value == "/scratch" {
			foundScratchEnv = true
		}
	}
	if !foundScratchEnv {
		t.Errorf("expected SCRATCH_DIR=/scratch env var, got %+v", c.Env)
	}
}

func TestCompileRunJob_GPUExperiment(t *testing.T) {
	job, err := CompileRunJob(RunSpec{
		Name:  "gpu-exp",
		Image: "ghcr.io/kelchm/cuda-dev:12.8",
		GPU:   1,
		Mem:   "24Gi",
		For:   "2h",
	})
	if err != nil {
		t.Fatalf("CompileRunJob GPU failed: %v", err)
	}
	assertGuardrailCompliantJob(t, job)

	ps := job.Spec.Template.Spec
	if ps.RuntimeClassName != RuntimeNvidia {
		t.Errorf("runtimeClassName = %q, want nvidia", ps.RuntimeClassName)
	}
	if job.Metadata.Labels[LabelPool] != PoolSpark {
		t.Errorf("pool = %q, want spark", job.Metadata.Labels[LabelPool])
	}
	if job.Metadata.Labels[LabelKueueQueue] != QueueSpark {
		t.Errorf("queue = %q, want spark", job.Metadata.Labels[LabelKueueQueue])
	}
	c := ps.Containers[0]
	if c.Resources.Requests["nvidia.com/gpu"] != "1" || c.Resources.Limits["nvidia.com/gpu"] != "1" {
		t.Errorf("expected nvidia.com/gpu=1 in requests and limits, got %+v", c.Resources)
	}
}

func TestCompileRunJob_LightweightX86Batch(t *testing.T) {
	job, err := CompileRunJob(RunSpec{
		Name:     "nightly-index",
		Image:    "alpine:3.21",
		Priority: "batch",
		Pool:     "core",
		Command:  []string{"sh", "-c", "echo ok"},
	})
	if err != nil {
		t.Fatalf("CompileRunJob batch failed: %v", err)
	}
	assertGuardrailCompliantJob(t, job)

	if job.Metadata.Labels[LabelKueueQueue] != QueueCore {
		t.Errorf("queue = %q, want core", job.Metadata.Labels[LabelKueueQueue])
	}
	if job.Spec.Template.Spec.PriorityClassName != PriorityBatch {
		t.Errorf("priority = %q, want compute-batch", job.Spec.Template.Spec.PriorityClassName)
	}
	if job.Spec.Template.Spec.NodeSelector["kubernetes.io/arch"] != "amd64" {
		t.Errorf("expected amd64 nodeSelector for core pool, got %+v", job.Spec.Template.Spec.NodeSelector)
	}
	if len(job.Spec.Template.Spec.Tolerations) != 0 {
		t.Errorf("core pool should not tolerate GPU taint, got %+v", job.Spec.Template.Spec.Tolerations)
	}
}

func TestCompileRunJob_KataSandbox(t *testing.T) {
	job, err := CompileRunJob(RunSpec{
		Name:    "untrusted-eval",
		Image:   "python:3.13-slim",
		Kata:    true,
		Command: []string{"python3", "-c", "print(42)"},
	})
	if err != nil {
		t.Fatalf("CompileRunJob kata failed: %v", err)
	}
	assertGuardrailCompliantJob(t, job)

	ps := job.Spec.Template.Spec
	if ps.RuntimeClassName != RuntimeKata {
		t.Errorf("runtimeClassName = %q, want kata", ps.RuntimeClassName)
	}
	if job.Metadata.Labels[LabelPool] != PoolCore {
		t.Errorf("pool = %q, want core", job.Metadata.Labels[LabelPool])
	}
	if job.Metadata.Labels[LabelKueueQueue] != QueueCore {
		t.Errorf("queue = %q, want core", job.Metadata.Labels[LabelKueueQueue])
	}
}

func TestParseAndMergeRigYAML(t *testing.T) {
	yamlSpec := `
# Declarative 10-line workload spec
apiVersion: rig/v1
kind: Task
name: atlas-rebuild
image: ghcr.io/kelchm/ritornel/atlas:v1
resources: { cpu: 12, mem: 28Gi, scratch: 200Gi }
timeout: 6h
network: storage-vlan25
priority: interactive
why: "atlas full corpus rebuild"
env:
  HANGAR_URL: https://s3-storage.home.kelch.io:9000
command: [atlas-worker, --shard, all]
`
	rf, err := ParseRigFile([]byte(yamlSpec))
	if err != nil {
		t.Fatalf("ParseRigFile failed: %v", err)
	}
	rs := RunSpec{
		MemLimit: "36Gi", // CLI override
		Env:      map[string]string{"EXTRA": "1"},
	}
	MergeRunFile(rf, &rs, nil)

	job, err := CompileRunJob(rs)
	if err != nil {
		t.Fatalf("CompileRunJob from rig.yaml failed: %v", err)
	}
	assertGuardrailCompliantJob(t, job)

	if job.Metadata.Name != "atlas-rebuild" {
		t.Errorf("name = %q, want atlas-rebuild", job.Metadata.Name)
	}
	if job.Metadata.Labels[LabelVLAN25] != "true" {
		t.Errorf("expected vlan25 label from network: storage-vlan25")
	}
	if job.Spec.Template.Spec.PriorityClassName != PriorityInteractive {
		t.Errorf("priority = %q, want compute-interactive", job.Spec.Template.Spec.PriorityClassName)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if c.Resources.Requests["memory"] != "28Gi" || c.Resources.Limits["memory"] != "36Gi" {
		t.Errorf("expected mem=28Gi, memLimit=36Gi, got %+v", c.Resources)
	}
	if len(c.Command) != 3 || c.Command[0] != "atlas-worker" {
		t.Errorf("unexpected command: %+v", c.Command)
	}
	if job.Metadata.Annotations[AnnotationWhy] != "atlas full corpus rebuild" {
		t.Errorf("why annotation = %q", job.Metadata.Annotations[AnnotationWhy])
	}
}

func TestParseRigYAML_BlockStyle(t *testing.T) {
	yamlSpec := `
name: block-job
image: alpine:3.21
resources:
  cpu: 4
  mem: 16Gi
  gpu: 1
for: 90m
queue: spark-exclusive
env:
  - FOO=bar
  - BAZ=qux=1
command:
  - sh
  - -c
  - "echo hello: world"
`
	rf, err := ParseRigFile([]byte(yamlSpec))
	if err != nil {
		t.Fatalf("ParseRigFile block style failed: %v", err)
	}
	var rs RunSpec
	MergeRunFile(rf, &rs, nil)
	job, err := CompileRunJob(rs)
	if err != nil {
		t.Fatalf("CompileRunJob failed: %v", err)
	}
	assertGuardrailCompliantJob(t, job)
	if job.Metadata.Labels[LabelKueueQueue] != QueueSparkExclusive {
		t.Errorf("queue = %q, want spark-exclusive", job.Metadata.Labels[LabelKueueQueue])
	}
	if job.Spec.ActiveDeadlineSeconds != 5400 {
		t.Errorf("deadline = %d, want 5400", job.Spec.ActiveDeadlineSeconds)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if len(c.Command) != 3 || c.Command[2] != "echo hello: world" {
		t.Errorf("unexpected command: %+v", c.Command)
	}
}

func TestCompileShellPod(t *testing.T) {
	pod, err := CompileShellPod(ShellSpec{
		Name:  "cuda-debug",
		Image: "ghcr.io/kelchm/cuda-dev:12.8",
		GPU:   1,
		Mem:   "24Gi",
		Why:   "debug kernel",
	})
	if err != nil {
		t.Fatalf("CompileShellPod failed: %v", err)
	}
	assertGuardrailCompliantPodSpec(t, pod.Metadata.Namespace, pod.Spec, pod.Metadata.Labels, true)

	if pod.APIVersion != "v1" || pod.Kind != "Pod" {
		t.Errorf("unexpected GVK %s/%s", pod.APIVersion, pod.Kind)
	}
	if *pod.Spec.ActiveDeadlineSeconds != 7200 {
		t.Errorf("default shell deadline = %d, want 7200", *pod.Spec.ActiveDeadlineSeconds)
	}
	if pod.Spec.PriorityClassName != PriorityInteractive {
		t.Errorf("priority = %q, want compute-interactive", pod.Spec.PriorityClassName)
	}
	if pod.Spec.RuntimeClassName != RuntimeNvidia {
		t.Errorf("runtimeClassName = %q, want nvidia", pod.Spec.RuntimeClassName)
	}
	c := pod.Spec.Containers[0]
	if !c.Stdin || !c.StdinOnce || !c.TTY {
		t.Errorf("expected interactive stdin/tty flags, got %+v", c)
	}
}

func TestCompileBuildJob(t *testing.T) {
	job, err := CompileBuildJob(BuildSpec{
		Name:           "build-kernel",
		Context:        "https://github.com/kelchm/home-lab.git#main",
		Tag:            "ghcr.io/kelchm/talos-kernel:test",
		Push:           true,
		RegistrySecret: "ghcr-push",
		BuildArgs: map[string]string{
			"KERNEL_VER": "6.18",
		},
	})
	if err != nil {
		t.Fatalf("CompileBuildJob failed: %v", err)
	}
	assertGuardrailCompliantJob(t, job)

	if job.Metadata.Namespace != DefaultBuildNamespace {
		t.Errorf("namespace = %q, want %q", job.Metadata.Namespace, DefaultBuildNamespace)
	}
	if job.Metadata.Labels[LabelKueueQueue] != QueueSpark {
		t.Errorf("queue = %q, want spark", job.Metadata.Labels[LabelKueueQueue])
	}
	if job.Spec.Template.Spec.PriorityClassName != PriorityInteractive {
		t.Errorf("priority = %q, want compute-interactive", job.Spec.Template.Spec.PriorityClassName)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if c.Resources.Requests["memory"] != "24Gi" || c.Resources.Limits["memory"] != "24Gi" {
		t.Errorf("expected 24Gi memory, got %+v", c.Resources)
	}
	if c.SecurityContext == nil || c.SecurityContext.SeccompProfile == nil || c.SecurityContext.SeccompProfile.Type != "Unconfined" {
		t.Errorf("expected seccompProfile: Unconfined, got %+v", c.SecurityContext)
	}
	if c.SecurityContext == nil || c.SecurityContext.AppArmorProfile == nil || c.SecurityContext.AppArmorProfile.Type != "Unconfined" {
		t.Errorf("expected appArmorProfile: Unconfined, got %+v", c.SecurityContext)
	}
	aff := job.Spec.Template.Spec.Affinity
	if aff == nil || aff.PodAntiAffinity == nil || len(aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("expected required podAntiAffinity for build cache lock, got %+v", aff)
	}
	term := aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]
	if term.LabelSelector.MatchLabels[LabelBuildCache] != DefaultBuildCacheLock {
		t.Errorf("unexpected cache anti-affinity selector: %+v", term.LabelSelector.MatchLabels)
	}
	if term.NamespaceSelector == nil {
		t.Errorf("expected cross-namespace namespaceSelector: {} on cache anti-affinity")
	}
	if job.Spec.Template.Metadata.Labels[LabelBuildCache] != DefaultBuildCacheLock {
		t.Errorf("pod missing %s=%s label", LabelBuildCache, DefaultBuildCacheLock)
	}
	if len(job.Spec.Template.Spec.Volumes) != 2 {
		t.Fatalf("expected 2 volumes (hostPath + registry secret), got %+v", job.Spec.Template.Spec.Volumes)
	}
	hp := job.Spec.Template.Spec.Volumes[0].HostPath
	if hp == nil || hp.Path != DefaultBuildHostCachePath || hp.Type != "DirectoryOrCreate" {
		t.Errorf("expected hostPath %s DirectoryOrCreate, got %+v", DefaultBuildHostCachePath, hp)
	}
	sec := job.Spec.Template.Spec.Volumes[1].Secret
	if sec == nil || sec.SecretName != "ghcr-push" || len(sec.Items) != 1 || sec.Items[0].Key != ".dockerconfigjson" || sec.Items[0].Path != "config.json" {
		t.Errorf("unexpected registry secret volume: %+v", sec)
	}
	if len(c.VolumeMounts) != 2 || c.VolumeMounts[1].MountPath != DefaultBuildDockerMount || !c.VolumeMounts[1].ReadOnly {
		t.Errorf("unexpected registry secret mount: %+v", c.VolumeMounts)
	}
}

func TestCompileBuildJob_CSICacheSetsFSGroupAndRejectsLocalContext(t *testing.T) {
	job, err := CompileBuildJob(BuildSpec{
		Name:    "build-csi",
		Context: "git://example.com/repo.git#main",
		Scratch: "150Gi",
	})
	if err != nil {
		t.Fatalf("CompileBuildJob CSI failed: %v", err)
	}
	if job.Spec.Template.Spec.SecurityContext == nil || job.Spec.Template.Spec.SecurityContext.FSGroup == nil || *job.Spec.Template.Spec.SecurityContext.FSGroup != 1000 {
		t.Errorf("expected pod securityContext.fsGroup=1000 for CSI cache, got %+v", job.Spec.Template.Spec.SecurityContext)
	}
	if len(job.Spec.Template.Spec.Volumes) != 1 || job.Spec.Template.Spec.Volumes[0].Ephemeral == nil {
		t.Errorf("expected ephemeral spark-nvme-scratch volume, got %+v", job.Spec.Template.Spec.Volumes)
	}

	for _, badCtx := range []string{"", ".", "./subdir", "/tmp/build", "http://insecure.local/repo.git"} {
		_, err := CompileBuildJob(BuildSpec{
			Name:    "build-bad-ctx",
			Context: badCtx,
		})
		if err == nil {
			t.Fatalf("expected error for --context %q, got nil", badCtx)
		}
		if !strings.Contains(err.Error(), "scripts/build/spark-buildkit-session.sh") {
			t.Errorf("error for --context %q should point to spark-buildkit-session.sh, got: %v", badCtx, err)
		}
	}
}

func TestSparkResidualQueueBounds(t *testing.T) {
	cases := []struct {
		name    string
		spec    RunSpec
		wantErr string
	}{
		{
			name:    "mem above 28Gi on spark queue",
			spec:    RunSpec{Image: "alpine:3.21", Pool: "spark", Mem: "32Gi"},
			wantErr: "use --queue spark-exclusive",
		},
		{
			name:    "cpu above 16 on spark queue",
			spec:    RunSpec{Image: "alpine:3.21", Pool: "spark", CPU: "18", Mem: "16Gi"},
			wantErr: "use --queue spark-exclusive",
		},
		{
			name:    "gpu above 1 on spark queue",
			spec:    RunSpec{Image: "alpine:3.21", GPU: 2, Mem: "16Gi"},
			wantErr: "use --queue spark-exclusive",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileRunJob(tc.spec)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	// Explicit --queue spark-exclusive allows larger Spark allocations (within 112Gi guardrail).
	job, err := CompileRunJob(RunSpec{
		Name:  "big-spark",
		Image: "ghcr.io/kelchm/cuda-dev:12.8",
		Pool:  "spark",
		Queue: QueueSparkExclusive,
		CPU:   "18",
		Mem:   "64Gi",
		GPU:   1,
	})
	if err != nil {
		t.Fatalf("expected spark-exclusive 64Gi job to succeed, got: %v", err)
	}
	assertGuardrailCompliantJob(t, job)
}

func TestParseRigYAML_StrictEdgeCases(t *testing.T) {
	t.Run("flow sequence with ints, bools, and octal-looking strings", func(t *testing.T) {
		rf, err := ParseRigFile([]byte(`
name: flow-test
image: alpine:3.21
vlan25: true
kata: false
env:
  CODE: "007"
  RAW_CODE: 007
  PORT: 8080
  DEBUG: true
command: [sleep, 300]
args: ["007", true]
`))
		if err != nil {
			t.Fatalf("ParseRigFile failed: %v", err)
		}
		if len(rf.Command) != 2 || rf.Command[0] != "sleep" || rf.Command[1] != "300" {
			t.Errorf("command = %#v, want [sleep 300]", rf.Command)
		}
		if len(rf.Args) != 2 || rf.Args[0] != "007" || rf.Args[1] != "true" {
			t.Errorf("args = %#v, want [007 true]", rf.Args)
		}
		if rf.Env["CODE"] != "007" || rf.Env["RAW_CODE"] != "007" || rf.Env["PORT"] != "8080" || rf.Env["DEBUG"] != "true" {
			t.Errorf("unexpected env: %#v", rf.Env)
		}
		if !rf.VLAN25 || rf.Kata {
			t.Errorf("unexpected bools: vlan25=%v kata=%v", rf.VLAN25, rf.Kata)
		}
	})

	t.Run("unindented list items under mapping key", func(t *testing.T) {
		rf, err := ParseRigFile([]byte(`
name: unindented-list
image: alpine:3.21
command:
- sleep
- 300
`))
		if err != nil {
			t.Fatalf("ParseRigFile unindented list failed: %v", err)
		}
		if len(rf.Command) != 2 || rf.Command[0] != "sleep" || rf.Command[1] != "300" {
			t.Errorf("command = %#v, want [sleep 300]", rf.Command)
		}
	})

	t.Run("single leading document marker allowed", func(t *testing.T) {
		rf, err := ParseRigFile([]byte("---\nname: doc1\nimage: alpine:3.21\n...\n"))
		if err != nil {
			t.Fatalf("expected single YAML doc with ---/... to succeed, got: %v", err)
		}
		if rf.Name != "doc1" {
			t.Errorf("name = %q, want doc1", rf.Name)
		}
	})

	rejectCases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "multi-document YAML",
			yaml:    "name: a\nimage: alpine:3.21\n---\nname: b\nimage: alpine:3.21\n",
			wantErr: "multi-document",
		},
		{
			name:    "duplicate top-level key",
			yaml:    "name: a\nname: b\nimage: alpine:3.21\n",
			wantErr: "duplicate key",
		},
		{
			name:    "duplicate flow map key",
			yaml:    "name: a\nimage: alpine:3.21\nresources: { cpu: 2, cpu: 4 }\n",
			wantErr: "duplicate key",
		},
		{
			name:    "unknown misspelled key memLimt",
			yaml:    "name: a\nimage: alpine:3.21\nresources:\n  memLimt: 16Gi\n",
			wantErr: "unknown field",
		},
		{
			name:    "unread outdented line",
			yaml:    "  name: a\nimage: alpine:3.21\n",
			wantErr: "unexpected indentation",
		},
		{
			name:    "duplicate JSON key",
			yaml:    `{"name":"a","name":"b","image":"alpine:3.21"}`,
			wantErr: "duplicate key",
		},
		{
			name:    "unknown JSON field",
			yaml:    `{"name":"a","image":"alpine:3.21","memLimt":"16Gi"}`,
			wantErr: "unknown field",
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRigFile([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestYAMLQuotingSpecialTokensAndLineSeparators(t *testing.T) {
	for _, s := range []string{".inf", "-.inf", "+.inf", ".nan", ".NaN", "007", "a\u0085b", "a\u2028b", "a\u2029b"} {
		if !needsYAMLQuoting(s) {
			t.Errorf("needsYAMLQuoting(%q) = false, want true", s)
		}
		quoted := formatYAMLScalarString(s)
		if !strings.HasPrefix(quoted, `"`) || !strings.HasSuffix(quoted, `"`) {
			t.Errorf("formatYAMLScalarString(%q) = %q, want double-quoted string", s, quoted)
		}
	}
}

func TestGuardrailRejections(t *testing.T) {
	cases := []struct {
		name    string
		spec    RunSpec
		wantErr string
	}{
		{
			name:    "missing image",
			spec:    RunSpec{},
			wantErr: "--image is required",
		},
		{
			name:    "memory below 64Mi",
			spec:    RunSpec{Image: "alpine:3.21", Mem: "32Mi"},
			wantErr: "64Mi",
		},
		{
			name:    "memory above 112Gi",
			spec:    RunSpec{Image: "alpine:3.21", Mem: "120Gi"},
			wantErr: "112Gi",
		},
		{
			name:    "mem-limit below mem",
			spec:    RunSpec{Image: "alpine:3.21", Mem: "16Gi", MemLimit: "8Gi"},
			wantErr: "must be >=",
		},
		{
			name:    "restricted priority inference-primary",
			spec:    RunSpec{Image: "alpine:3.21", Priority: "inference-primary"},
			wantErr: "restricted",
		},
		{
			name:    "restricted priority system-node-critical",
			spec:    RunSpec{Image: "alpine:3.21", Priority: "system-node-critical"},
			wantErr: "restricted",
		},
		{
			name:    "NVIDIA_VISIBLE_DEVICES without gpu",
			spec:    RunSpec{Image: "alpine:3.21", Env: map[string]string{"NVIDIA_VISIBLE_DEVICES": "all"}},
			wantErr: "NVIDIA_VISIBLE_DEVICES",
		},
		{
			name:    "kata with gpu",
			spec:    RunSpec{Image: "alpine:3.21", Kata: true, GPU: 1},
			wantErr: "--kata cannot be combined with --gpu",
		},
		{
			name:    "kata with spark pool",
			spec:    RunSpec{Image: "alpine:3.21", Kata: true, Pool: "spark"},
			wantErr: "--kata",
		},
		{
			name:    "gpu with core pool",
			spec:    RunSpec{Image: "alpine:3.21", GPU: 1, Pool: "core"},
			wantErr: "--gpu requires Spark",
		},
		{
			name:    "scratch with core pool",
			spec:    RunSpec{Image: "alpine:3.21", Scratch: "50Gi", Pool: "core"},
			wantErr: "spark-nvme-scratch",
		},
		{
			name:    "invalid name",
			spec:    RunSpec{Name: "Bad_Name", Image: "alpine:3.21"},
			wantErr: "DNS-1123",
		},
		{
			name:    "negative duration",
			spec:    RunSpec{Image: "alpine:3.21", For: "-1h"},
			wantErr: "must be positive",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileRunJob(tc.spec)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestNVIDIAVisibleDevicesVoidAllowedWithoutGPU(t *testing.T) {
	job, err := CompileRunJob(RunSpec{
		Name:  "cpu-with-void",
		Image: "alpine:3.21",
		Env:   map[string]string{"NVIDIA_VISIBLE_DEVICES": "void"},
	})
	if err != nil {
		t.Fatalf("expected NVIDIA_VISIBLE_DEVICES=void to be allowed, got: %v", err)
	}
	assertGuardrailCompliantJob(t, job)
}
