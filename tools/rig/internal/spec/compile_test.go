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

	allContainers := make([]Container, 0, len(podSpec.InitContainers)+len(podSpec.Containers))
	allContainers = append(allContainers, podSpec.InitContainers...)
	allContainers = append(allContainers, podSpec.Containers...)

	requestsGPU := false
	for _, c := range allContainers {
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
		CPU: "14", // CLI override
		Env: map[string]string{"EXTRA": "1"},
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
	if c.Resources.Requests["cpu"] != "14" || c.Resources.Requests["memory"] != "28Gi" || c.Resources.Limits["memory"] != "28Gi" {
		t.Errorf("expected cpu=14, mem=28Gi, memLimit=28Gi, got %+v", c.Resources)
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
	ps := job.Spec.Template.Spec
	if ps.NodeSelector["kubernetes.io/hostname"] != DefaultBuildHostNode {
		t.Errorf("nodeSelector hostname = %q, want %q", ps.NodeSelector["kubernetes.io/hostname"], DefaultBuildHostNode)
	}
	if ps.NodeSelector["kubernetes.io/arch"] != "arm64" {
		t.Errorf("nodeSelector arch = %q, want arm64", ps.NodeSelector["kubernetes.io/arch"])
	}

	// Verify initContainers: buildkit-cache-owner (chown) + init-buildkit-config (3-tier GC toml).
	if len(ps.InitContainers) != 2 {
		t.Fatalf("expected 2 initContainers (buildkit-cache-owner + init-buildkit-config), got %+v", ps.InitContainers)
	}
	chownInit := ps.InitContainers[0]
	if chownInit.Name != "buildkit-cache-owner" || chownInit.Image != DefaultBuildImage {
		t.Errorf("unexpected chown initContainer: %+v", chownInit)
	}
	if strings.Join(chownInit.Command, " ") != "chown 1000:1000 /cache" {
		t.Errorf("chown command = %v, want [chown 1000:1000 /cache]", chownInit.Command)
	}
	if chownInit.SecurityContext == nil || chownInit.SecurityContext.RunAsUser == nil || *chownInit.SecurityContext.RunAsUser != 0 ||
		chownInit.SecurityContext.Privileged == nil || *chownInit.SecurityContext.Privileged ||
		chownInit.SecurityContext.AllowPrivilegeEscalation == nil || *chownInit.SecurityContext.AllowPrivilegeEscalation {
		t.Errorf("unexpected chown initContainer securityContext: %+v", chownInit.SecurityContext)
	}
	if len(chownInit.VolumeMounts) != 1 || chownInit.VolumeMounts[0].Name != "buildkit-cache" || chownInit.VolumeMounts[0].MountPath != "/cache" {
		t.Errorf("unexpected chown initContainer volumeMounts: %+v", chownInit.VolumeMounts)
	}

	cfgInit := ps.InitContainers[1]
	if cfgInit.Name != "init-buildkit-config" || cfgInit.Image != DefaultBuildImage {
		t.Errorf("unexpected config initContainer: %+v", cfgInit)
	}
	if len(cfgInit.VolumeMounts) != 1 || cfgInit.VolumeMounts[0].Name != "buildkit-config" || cfgInit.VolumeMounts[0].MountPath != DefaultBuildKitConfigDir {
		t.Errorf("unexpected config initContainer volumeMounts: %+v", cfgInit.VolumeMounts)
	}
	var gotTOML string
	for _, e := range cfgInit.Env {
		if e.Name == "BUILDKITD_TOML" {
			gotTOML = e.Value
		}
	}
	wantTOML := `[worker.oci]
  gc = true
  maxUsedSpace = "150GB"

# Replace BuildKit's default GC rules, whose first rule prunes stale cache
# mounts and source checkouts after 48 hours whenever total cache exceeds
# 512 MB, regardless of worker maxUsedSpace.
[[worker.oci.gcpolicy]]
  keepDuration = "1440h"
  maxUsedSpace = "150GB"

[[worker.oci.gcpolicy]]
  maxUsedSpace = "150GB"

[[worker.oci.gcpolicy]]
  all = true
  maxUsedSpace = "150GB"
`
	if gotTOML != wantTOML {
		t.Errorf("rendered buildkitd.toml mismatch against #2196:\ngot:\n%q\nwant:\n%q", gotTOML, wantTOML)
	}

	c := ps.Containers[0]
	if c.Resources.Requests["memory"] != "24Gi" || c.Resources.Limits["memory"] != "24Gi" {
		t.Errorf("expected 24Gi memory, got %+v", c.Resources)
	}
	var gotFlags, gotXDG string
	for _, e := range c.Env {
		if e.Name == "BUILDKITD_FLAGS" {
			gotFlags = e.Value
		}
		if e.Name == "XDG_RUNTIME_DIR" {
			gotXDG = e.Value
		}
	}
	if gotFlags != "--config /etc/buildkit/buildkitd.toml --oci-worker-no-process-sandbox" {
		t.Errorf("BUILDKITD_FLAGS = %q, want --config /etc/buildkit/buildkitd.toml --oci-worker-no-process-sandbox", gotFlags)
	}
	if gotXDG != "/run/user/1000" {
		t.Errorf("XDG_RUNTIME_DIR = %q, want /run/user/1000", gotXDG)
	}
	if c.SecurityContext == nil || c.SecurityContext.SeccompProfile == nil || c.SecurityContext.SeccompProfile.Type != "Unconfined" {
		t.Errorf("expected seccompProfile: Unconfined, got %+v", c.SecurityContext)
	}
	if c.SecurityContext == nil || c.SecurityContext.AppArmorProfile == nil || c.SecurityContext.AppArmorProfile.Type != "Unconfined" {
		t.Errorf("expected appArmorProfile: Unconfined, got %+v", c.SecurityContext)
	}
	aff := ps.Affinity
	if aff == nil || aff.PodAntiAffinity == nil || len(aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 2 {
		t.Fatalf("expected 2 required podAntiAffinity terms (cache-lock + legacy spark-builder), got %+v", aff)
	}
	term0 := aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]
	if term0.LabelSelector.MatchLabels["build.home.kelch.io/cache-lock"] != "spark-1-buildkit" {
		t.Errorf("unexpected cache-lock anti-affinity selector: %+v", term0.LabelSelector.MatchLabels)
	}
	if term0.NamespaceSelector == nil || term0.TopologyKey != "kubernetes.io/hostname" {
		t.Errorf("expected cross-namespace namespaceSelector: {} and hostname topologyKey on cache-lock term: %+v", term0)
	}
	term1 := aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[1]
	if term1.LabelSelector.MatchLabels["app.kubernetes.io/name"] != "spark-builder" {
		t.Errorf("unexpected legacy spark-builder anti-affinity selector: %+v", term1.LabelSelector.MatchLabels)
	}
	if len(term1.Namespaces) != 1 || term1.Namespaces[0] != "build" || term1.TopologyKey != "kubernetes.io/hostname" {
		t.Errorf("expected namespaces:[build] and hostname topologyKey on legacy spark-builder term: %+v", term1)
	}
	if job.Spec.Template.Metadata.Labels["build.home.kelch.io/cache-lock"] != "spark-1-buildkit" {
		t.Errorf("pod missing build.home.kelch.io/cache-lock=spark-1-buildkit label, got %+v", job.Spec.Template.Metadata.Labels)
	}
	if len(ps.Volumes) != 3 {
		t.Fatalf("expected 3 volumes (hostPath cache + emptyDir config + registry secret), got %+v", ps.Volumes)
	}
	hp := ps.Volumes[0].HostPath
	if hp == nil || hp.Path != DefaultBuildHostCachePath || hp.Type != "DirectoryOrCreate" {
		t.Errorf("expected hostPath %s DirectoryOrCreate, got %+v", DefaultBuildHostCachePath, hp)
	}
	if ps.Volumes[1].Name != "buildkit-config" || ps.Volumes[1].EmptyDir == nil {
		t.Errorf("expected buildkit-config emptyDir volume, got %+v", ps.Volumes[1])
	}
	sec := ps.Volumes[2].Secret
	if sec == nil || sec.SecretName != "ghcr-push" || len(sec.Items) != 1 || sec.Items[0].Key != ".dockerconfigjson" || sec.Items[0].Path != "config.json" {
		t.Errorf("unexpected registry secret volume: %+v", sec)
	}
	if len(c.VolumeMounts) != 3 ||
		c.VolumeMounts[1].Name != "buildkit-config" || c.VolumeMounts[1].MountPath != DefaultBuildKitConfigDir || !c.VolumeMounts[1].ReadOnly ||
		c.VolumeMounts[2].MountPath != DefaultBuildDockerMount || !c.VolumeMounts[2].ReadOnly {
		t.Errorf("unexpected volume mounts: %+v", c.VolumeMounts)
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
	assertGuardrailCompliantJob(t, job)
	ps := job.Spec.Template.Spec
	if ps.SecurityContext == nil || ps.SecurityContext.FSGroup == nil || *ps.SecurityContext.FSGroup != 1000 {
		t.Errorf("expected pod securityContext.fsGroup=1000 for CSI cache, got %+v", ps.SecurityContext)
	}
	if len(ps.Volumes) != 2 || ps.Volumes[0].Ephemeral == nil || ps.Volumes[1].Name != "buildkit-config" {
		t.Errorf("expected ephemeral spark-nvme-scratch + buildkit-config volumes, got %+v", ps.Volumes)
	}
	if len(ps.InitContainers) != 1 || ps.InitContainers[0].Name != "init-buildkit-config" {
		t.Errorf("expected only init-buildkit-config for CSI cache, got %+v", ps.InitContainers)
	}
	if _, pinned := ps.NodeSelector["kubernetes.io/hostname"]; pinned {
		t.Errorf("CSI cache build should not hard-pin kubernetes.io/hostname, got %+v", ps.NodeSelector)
	}

	for _, badCtx := range []string{
		"",
		".",
		"./subdir",
		"/tmp/build",
		"http://insecure.local/repo.git",
		"https://#main",
		"https://github.com#main",
		"https://github.com/#main",
		"https://:443/repo.git",
		"git://example.com",
		"git://example.com/",
		"https://github.com/org/repo.git with-space",
	} {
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
	trimmedJob, err := CompileBuildJob(BuildSpec{
		Name:    "build-trimmed-ctx",
		Context: "  https://github.com/kelchm/home-lab.git#main  ",
	})
	if err != nil {
		t.Fatalf("CompileBuildJob with padded context failed: %v", err)
	}
	assertGuardrailCompliantJob(t, trimmedJob)
	foundTrimmedCtx := false
	for _, arg := range trimmedJob.Spec.Template.Spec.Containers[0].Args {
		if arg == "context=https://github.com/kelchm/home-lab.git#main" {
			foundTrimmedCtx = true
		}
	}
	if !foundTrimmedCtx {
		t.Errorf("expected trimmed context opt in buildkit args, got %v", trimmedJob.Spec.Template.Spec.Containers[0].Args)
	}
}

func TestCompileBuildJob_CacheLockOnDefaultHostPath(t *testing.T) {
	// Default shared hostPath rejects any custom --cache-lock other than "" or "spark-1-buildkit".
	if _, err := CompileBuildJob(BuildSpec{
		Name:      "build-bad-lock",
		Context:   "https://github.com/kelchm/home-lab.git#main",
		CacheLock: "custom-lock",
	}); err == nil {
		t.Fatal("expected error when overriding --cache-lock on default shared Spark hostPath cache, got nil")
	}

	// Explicit "spark-1-buildkit" is allowed on the default shared hostPath cache.
	if _, err := CompileBuildJob(BuildSpec{
		Name:      "build-default-lock",
		Context:   "https://github.com/kelchm/home-lab.git#main",
		CacheLock: DefaultBuildCacheLock,
	}); err != nil {
		t.Fatalf("expected explicit %q --cache-lock to succeed on default hostPath, got: %v", DefaultBuildCacheLock, err)
	}

	// Custom --cache-lock is allowed when cache is overridden via --cache-pvc or --scratch.
	for _, tc := range []struct {
		name string
		spec BuildSpec
	}{
		{
			name: "cache-pvc",
			spec: BuildSpec{
				Name:      "build-pvc-lock",
				Context:   "https://github.com/kelchm/home-lab.git#main",
				CachePVC:  "my-build-cache",
				CacheLock: "custom-lock",
			},
		},
		{
			name: "scratch-csi",
			spec: BuildSpec{
				Name:      "build-csi-lock",
				Context:   "https://github.com/kelchm/home-lab.git#main",
				Scratch:   "150Gi",
				CacheLock: "custom-lock",
			},
		},
		{
			name: "scratch-none",
			spec: BuildSpec{
				Name:      "build-empty-lock",
				Context:   "https://github.com/kelchm/home-lab.git#main",
				Scratch:   "none",
				CacheLock: "custom-lock",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, err := CompileBuildJob(tc.spec)
			if err != nil {
				t.Fatalf("expected custom --cache-lock to succeed with %s, got: %v", tc.name, err)
			}
			if got := j.Spec.Template.Metadata.Labels[LabelBuildCache]; got != "custom-lock" {
				t.Errorf("cache-lock label = %q, want custom-lock", got)
			}
		})
	}
}

func TestPoolQueueCompatibility(t *testing.T) {
	t.Run("run rejects pool/queue mismatches", func(t *testing.T) {
		cases := []struct {
			name string
			spec RunSpec
		}{
			{
				name: "spark pool with core queue and 32Gi",
				spec: RunSpec{Image: "alpine:3.21", Pool: "spark", Queue: "core", Mem: "32Gi"},
			},
			{
				name: "spark pool with core-general queue",
				spec: RunSpec{Image: "alpine:3.21", Pool: "spark", Queue: "core-general"},
			},
			{
				name: "gpu workload (spark pool) with core queue",
				spec: RunSpec{Image: "alpine:3.21", GPU: 1, Queue: "core"},
			},
			{
				name: "core pool with spark queue",
				spec: RunSpec{Image: "alpine:3.21", Pool: "core", Queue: "spark"},
			},
			{
				name: "core pool with spark-exclusive queue",
				spec: RunSpec{Image: "alpine:3.21", Pool: "core", Queue: "spark-exclusive"},
			},
			{
				name: "kata workload (core pool) with spark queue",
				spec: RunSpec{Image: "alpine:3.21", Kata: true, Queue: "spark"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := CompileRunJob(tc.spec); err == nil {
					t.Fatalf("expected pool/queue mismatch error for %+v, got nil", tc.spec)
				}
			})
		}
	})

	t.Run("shell rejects pool/queue mismatches", func(t *testing.T) {
		if _, err := CompileShellPod(ShellSpec{Image: "alpine:3.21", Pool: "spark", Queue: "core", Mem: "32Gi"}); err == nil {
			t.Fatal("expected error for shell --pool spark --queue core")
		}
		if _, err := CompileShellPod(ShellSpec{Image: "alpine:3.21", Pool: "core", Queue: "spark"}); err == nil {
			t.Fatal("expected error for shell --pool core --queue spark")
		}
	})

	t.Run("build rejects pool/queue mismatches and defaults core queue on core pool", func(t *testing.T) {
		if _, err := CompileBuildJob(BuildSpec{
			Context: "https://github.com/kelchm/home-lab.git#main",
			Pool:    "spark",
			Queue:   "core",
			Mem:     "32Gi",
		}); err == nil {
			t.Fatal("expected error for build --pool spark --queue core")
		}
		if _, err := CompileBuildJob(BuildSpec{
			Context: "https://github.com/kelchm/home-lab.git#main",
			Pool:    "core",
			Queue:   "spark",
			Scratch: "none",
		}); err == nil {
			t.Fatal("expected error for build --pool core --queue spark")
		}
		job, err := CompileBuildJob(BuildSpec{
			Name:    "core-build",
			Context: "https://github.com/kelchm/home-lab.git#main",
			Pool:    "core",
			Scratch: "none",
		})
		if err != nil {
			t.Fatalf("expected core build with default queue to succeed, got: %v", err)
		}
		if job.Metadata.Labels[LabelKueueQueue] != QueueCore {
			t.Errorf("core build queue = %q, want core", job.Metadata.Labels[LabelKueueQueue])
		}
	})
}

func TestParseRigYAML_MidScalarQuotes(t *testing.T) {
	rf, err := ParseRigFile([]byte(`
name: quote-test
image: alpine:3.21
why: rock 'n roll # note
env:
  SINGLE: echo don't fail # comment after plain scalar with apostrophe
  LEADING_QUOTE_WORD: rock 'n roll # note
  DOUBLE: foo"bar # comment after plain scalar with double quote
  SPACED_DOUBLE: rock "n" roll # note
  QUOTED: 'it''s # not a comment' # real trailing comment
command: [sh, -c, echo don't fail, rock 'n roll, foo"bar] # comment after flow seq
`))
	if err != nil {
		t.Fatalf("ParseRigFile failed: %v", err)
	}
	if rf.Why != "rock 'n roll" {
		t.Errorf("why = %q, want %q", rf.Why, "rock 'n roll")
	}
	if rf.Env["SINGLE"] != "echo don't fail" {
		t.Errorf("env SINGLE = %q, want %q", rf.Env["SINGLE"], "echo don't fail")
	}
	if rf.Env["LEADING_QUOTE_WORD"] != "rock 'n roll" {
		t.Errorf("env LEADING_QUOTE_WORD = %q, want %q", rf.Env["LEADING_QUOTE_WORD"], "rock 'n roll")
	}
	if rf.Env["DOUBLE"] != `foo"bar` {
		t.Errorf("env DOUBLE = %q, want %q", rf.Env["DOUBLE"], `foo"bar`)
	}
	if rf.Env["SPACED_DOUBLE"] != `rock "n" roll` {
		t.Errorf("env SPACED_DOUBLE = %q, want %q", rf.Env["SPACED_DOUBLE"], `rock "n" roll`)
	}
	if rf.Env["QUOTED"] != "it's # not a comment" {
		t.Errorf("env QUOTED = %q, want %q", rf.Env["QUOTED"], "it's # not a comment")
	}
	wantCmd := []string{"sh", "-c", "echo don't fail", "rock 'n roll", `foo"bar`}
	if len(rf.Command) != len(wantCmd) {
		t.Fatalf("command = %#v, want %#v", rf.Command, wantCmd)
	}
	for i := range wantCmd {
		if rf.Command[i] != wantCmd[i] {
			t.Errorf("command[%d] = %q, want %q", i, rf.Command[i], wantCmd[i])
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
		{
			name:    "mem-limit above mem on spark queue",
			spec:    RunSpec{Image: "alpine:3.21", Pool: "spark", Mem: "16Gi", MemLimit: "24Gi"},
			wantErr: "cannot exceed --mem",
		},
		{
			name:    "mem-limit above mem on spark-exclusive queue",
			spec:    RunSpec{Image: "alpine:3.21", Pool: "spark", Queue: QueueSparkExclusive, Mem: "32Gi", MemLimit: "48Gi"},
			wantErr: "cannot exceed --mem",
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

	// Shell and Build also reject --mem-limit > --mem on Spark queues.
	if _, err := CompileShellPod(ShellSpec{Image: "alpine:3.21", Pool: "spark", Mem: "16Gi", MemLimit: "24Gi"}); err == nil || !strings.Contains(err.Error(), "cannot exceed --mem") {
		t.Fatalf("expected shell --mem-limit > --mem rejection on spark queue, got: %v", err)
	}
	if _, err := CompileBuildJob(BuildSpec{Context: "https://github.com/kelchm/home-lab.git#main", Mem: "24Gi", MemLimit: "28Gi"}); err == nil || !strings.Contains(err.Error(), "cannot exceed --mem") {
		t.Fatalf("expected build --mem-limit > --mem rejection on spark queue, got: %v", err)
	}

	// Core queue still allows --mem-limit > --mem (within 112Gi guardrail).
	coreJob, err := CompileRunJob(RunSpec{
		Name:     "core-burstable",
		Image:    "alpine:3.21",
		Pool:     "core",
		Mem:      "4Gi",
		MemLimit: "8Gi",
	})
	if err != nil {
		t.Fatalf("expected core queue --mem-limit > --mem to succeed, got: %v", err)
	}
	assertGuardrailCompliantJob(t, coreJob)

	// Equal --mem-limit == --mem is allowed on Spark queues.
	sparkEqual, err := CompileRunJob(RunSpec{
		Name:     "spark-equal",
		Image:    "alpine:3.21",
		Pool:     "spark",
		Mem:      "16Gi",
		MemLimit: "16Gi",
	})
	if err != nil {
		t.Fatalf("expected spark queue --mem-limit == --mem to succeed, got: %v", err)
	}
	assertGuardrailCompliantJob(t, sparkEqual)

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
