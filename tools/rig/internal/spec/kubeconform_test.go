package spec

import (
	"bytes"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func kubeconformArgs(schemaDir string) []string {
	args := []string{"-strict", "-kubernetes-version", "1.36.0", "-summary"}
	schemaDir = strings.TrimSpace(schemaDir)
	if schemaDir != "" {
		if info, err := os.Stat(schemaDir); err == nil && info.IsDir() {
			args = append(args, "-schema-location", schemaDir)
		}
	}
	return args
}

func TestKubeconformArgsLocalSchemaDir(t *testing.T) {
	base := []string{"-strict", "-kubernetes-version", "1.36.0", "-summary"}
	if got := kubeconformArgs(""); !reflect.DeepEqual(got, base) {
		t.Fatalf("empty schema dir: got %v, want %v", got, base)
	}
	if got := kubeconformArgs("/nonexistent-kubeconform-schema-dir"); !reflect.DeepEqual(got, base) {
		t.Fatalf("missing schema dir: got %v, want %v", got, base)
	}
	dir := t.TempDir()
	want := append(append([]string{}, base...), "-schema-location", dir)
	if got := kubeconformArgs(" " + dir + " "); !reflect.DeepEqual(got, want) {
		t.Fatalf("existing schema dir: got %v, want %v", got, want)
	}
}

// TestRenderedYAMLPassesKubeconformStrict pipes every workload archetype compiled
// by rig through `kubeconform -strict -kubernetes-version 1.36.0` when available.
func TestRenderedYAMLPassesKubeconformStrict(t *testing.T) {
	bin, err := exec.LookPath("kubeconform")
	if err != nil {
		t.Skip("kubeconform not found in PATH; skipping strict Kubernetes 1.36.0 schema test")
	}

	manifests := []struct {
		name string
		obj  any
	}{
		{
			name: "run-atlas-spark-nvme-vlan25",
			obj: mustCompileJob(t, RunSpec{
				Name:    "atlas-rebuild",
				Image:   "ghcr.io/kelchm/ritornel/atlas:v1",
				CPU:     "12",
				Mem:     "28Gi",
				Scratch: "200Gi",
				For:     "6h",
				VLAN25:  true,
				Pool:    "spark",
				Why:     "atlas full corpus rebuild",
				Command: []string{"atlas-worker", "--shard", "all"},
			}),
		},
		{
			name: "run-gpu-experiment",
			obj: mustCompileJob(t, RunSpec{
				Name:     "gpu-exp",
				Image:    "ghcr.io/kelchm/cuda-dev:12.8",
				GPU:      1,
				Mem:      "24Gi",
				For:      "2h",
				Priority: "interactive",
			}),
		},
		{
			name: "run-x86-batch",
			obj: mustCompileJob(t, RunSpec{
				Name:     "x86-batch",
				Image:    "alpine:3.21",
				Mem:      "4Gi",
				MemLimit: "8Gi",
				Priority: "batch",
				Pool:     "core",
				Command:  []string{"sh", "-c", "echo done"},
			}),
		},
		{
			name: "run-kata-sandbox",
			obj: mustCompileJob(t, RunSpec{
				Name:    "kata-sandbox",
				Image:   "python:3.13-slim",
				Kata:    true,
				Command: []string{"python3", "-c", "print('isolated')"},
			}),
		},
		{
			name: "shell-gpu",
			obj: mustCompilePod(t, ShellSpec{
				Name:  "cuda-shell",
				Image: "ghcr.io/kelchm/cuda-dev:12.8",
				GPU:   1,
				Mem:   "24Gi",
				For:   "2h",
			}),
		},
		{
			name: "shell-core",
			obj: mustCompilePod(t, ShellSpec{
				Name:  "core-shell",
				Image: "alpine:3.21",
				Pool:  "core",
			}),
		},
		{
			name: "build-spark-hostpath-push",
			obj: mustCompileBuild(t, BuildSpec{
				Name:           "build-cuda",
				Context:        "https://github.com/kelchm/home-lab.git#main",
				Tag:            "ghcr.io/kelchm/cuda-dev:test",
				Push:           true,
				RegistrySecret: "ghcr-push",
			}),
		},
		{
			name: "build-spark-csi-scratch",
			obj: mustCompileBuild(t, BuildSpec{
				Name:    "build-csi",
				Context: "https://github.com/kelchm/home-lab.git#main",
				Scratch: "150Gi",
				Tag:     "ghcr.io/kelchm/cuda-dev:csi",
			}),
		},
		{
			name: "build-pvc-cache",
			obj: mustCompileBuild(t, BuildSpec{
				Name:     "build-pvc",
				CachePVC: "buildkit-cache",
				Command:  []string{"buildctl-daemonless.sh", "debug", "workers"},
			}),
		},
	}

	var combined bytes.Buffer
	for _, m := range manifests {
		raw, err := MarshalYAML(m.obj)
		if err != nil {
			t.Fatalf("%s: MarshalYAML failed: %v", m.name, err)
		}
		combined.WriteString("---\n")
		combined.Write(raw)
	}

	cmd := exec.Command(bin, kubeconformArgs(os.Getenv("KUBECONFORM_SCHEMA_DIR"))...)
	cmd.Stdin = &combined
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("kubeconform validation failed: %v\noutput:\n%s\nyaml:\n%s", err, string(out), combined.String())
	}
}

func mustCompileJob(t *testing.T, s RunSpec) *Job {
	t.Helper()
	j, err := CompileRunJob(s)
	if err != nil {
		t.Fatalf("CompileRunJob: %v", err)
	}
	return j
}

func mustCompilePod(t *testing.T, s ShellSpec) *Pod {
	t.Helper()
	p, err := CompileShellPod(s)
	if err != nil {
		t.Fatalf("CompileShellPod: %v", err)
	}
	return p
}

func mustCompileBuild(t *testing.T, s BuildSpec) *Job {
	t.Helper()
	j, err := CompileBuildJob(s)
	if err != nil {
		t.Fatalf("CompileBuildJob: %v", err)
	}
	return j
}
