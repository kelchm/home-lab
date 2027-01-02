package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/runner"
	"github.com/kelchm/home-lab/tools/rig/internal/spec"
)

type recordedCall struct {
	Kind  string
	Args  []string
	Stdin string
}

type fakeRunner struct {
	mu       sync.Mutex
	calls    []recordedCall
	runFn    func(ctx context.Context, stdin string, args []string) ([]byte, []byte, error)
	streamFn func(ctx context.Context, stdout, stderr io.Writer, args []string) error
	interFn  func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args []string) error
}

func (f *fakeRunner) Run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, []byte, error) {
	var inStr string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		inStr = string(b)
	}
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{Kind: "run", Args: append([]string(nil), args...), Stdin: inStr})
	fn := f.runFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, inStr, args)
	}
	return nil, nil, nil
}

func (f *fakeRunner) Stream(ctx context.Context, _ io.Reader, stdout, stderr io.Writer, args ...string) error {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{Kind: "stream", Args: append([]string(nil), args...)})
	fn := f.streamFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, stdout, stderr, args)
	}
	return nil
}

func (f *fakeRunner) Interactive(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{Kind: "interactive", Args: append([]string(nil), args...)})
	fn := f.interFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, stdin, stdout, stderr, args)
	}
	return nil
}

func (f *fakeRunner) snapshotCalls() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func newTestApp(r runner.Runner) (*App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := &App{
		Version:   "test",
		Stdin:     strings.NewReader(""),
		Stdout:    &stdout,
		Stderr:    &stderr,
		Now:       func() time.Time { return time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC) },
		NewRunner: func(_, _ string) runner.Runner { return r },
	}
	return app, &stdout, &stderr
}

func TestCLIRun_DryRunYAMLAndRigFile(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "rig.yaml")
	if err := os.WriteFile(specPath, []byte(`
name: atlas-job
image: ghcr.io/kelchm/ritornel/atlas:v1
resources: { cpu: 12, mem: 28Gi, scratch: 200Gi }
timeout: 6h
vlan25: true
pool: spark
command: [atlas-worker, --shard, all]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	fr := &fakeRunner{}
	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{"run", "-f", specPath, "--dry-run=yaml"})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	if len(fr.snapshotCalls()) != 0 {
		t.Fatalf("dry-run must not invoke kubectl, got %d calls", len(fr.snapshotCalls()))
	}
	yamlOut := stdout.String()
	for _, want := range []string{
		"apiVersion: batch/v1",
		"kind: Job",
		"name: atlas-job",
		"storage.home.kelch.io/s3-direct: \"true\"",
		"storageClassName: spark-nvme-scratch",
		"kueue.x-k8s.io/queue-name: spark",
		"activeDeadlineSeconds: 21600",
	} {
		if !strings.Contains(yamlOut, want) {
			t.Errorf("dry-run YAML missing %q:\n%s", want, yamlOut)
		}
	}
}

func TestCLIRun_SubmitAndWait(t *testing.T) {
	fr := &fakeRunner{
		runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "get" && args[1] == "pods" {
				return []byte(`{"items":[{"metadata":{"name":"demo-job-12345"},"spec":{"nodeName":"k8s-prod-spark-1"},"status":{"phase":"Succeeded"}}]}`), nil, nil
			}
			return nil, nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
			// Emit two streaming watch objects: active -> complete.
			fmt.Fprintln(stdout, `{"metadata":{"name":"demo-job","namespace":"compute"},"status":{"active":1}}`)
			fmt.Fprintln(stdout, `{"metadata":{"name":"demo-job","namespace":"compute"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}`)
			return nil
		},
	}

	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{
		"run", "--name", "demo-job", "--image", "alpine:3.21", "--wait", "--json", "--", "echo", "hi",
	})
	if code != ExitOK {
		t.Fatalf("exit=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
	}
	var res map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if res["ok"] != true || res["phase"] != "Succeeded" || res["node"] != "k8s-prod-spark-1" {
		t.Errorf("unexpected wait json result: %+v", res)
	}
}

func TestCLIShell_LifecycleAndCleanup(t *testing.T) {
	origSuffix := spec.NameSuffixFn
	spec.NameSuffixFn = func() string { return "abcd" }
	defer func() { spec.NameSuffixFn = origSuffix }()

	var deletedArgs []string
	var attached bool
	fr := &fakeRunner{
		runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "delete" && args[1] == "pod" {
				deletedArgs = append([]string(nil), args...)
			}
			if len(args) >= 2 && args[0] == "get" && args[1] == "pod" {
				return []byte(`{"metadata":{"name":"rig-shell-alpine-abcd"},"status":{"phase":"Succeeded","containerStatuses":[{"name":"main","state":{"terminated":{"exitCode":0}}}]}}`), nil, nil
			}
			return nil, nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
			fmt.Fprintln(stdout, `{"metadata":{"name":"rig-shell-alpine-abcd","namespace":"compute"},"status":{"phase":"Pending"}}`)
			fmt.Fprintln(stdout, `{"metadata":{"name":"rig-shell-alpine-abcd","namespace":"compute"},"status":{"phase":"Running"}}`)
			return nil
		},
		interFn: func(_ context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
			attached = true
			if strings.Join(args, " ") != "attach -it -n compute -c main -- rig-shell-alpine-abcd" {
				return fmt.Errorf("unexpected attach args: %v", args)
			}
			fmt.Fprintln(stdout, "interactive-ok")
			return nil
		},
	}

	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{"shell", "--image", "alpine:3.21", "--for", "30m"})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	if !attached {
		t.Errorf("expected interactive attach to run")
	}
	if got := strings.Join(deletedArgs, " "); got != "delete pod -n compute --ignore-not-found=true --cascade=background -- rig-shell-alpine-abcd" {
		t.Errorf("unexpected shell cleanup delete args: %q", got)
	}
	if !strings.Contains(stdout.String(), "interactive-ok") {
		t.Errorf("unexpected stdout: %s", stdout.String())
	}
}

func TestCLIBuild_DryRunAndSubmit(t *testing.T) {
	fr := &fakeRunner{}
	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{
		"build", "--name", "build-test",
		"--context", "https://github.com/kelchm/home-lab.git#main",
		"--tag", "ghcr.io/kelchm/demo:v1",
		"--registry-secret", "ghcr-push",
		"--push",
		"--dry-run=yaml",
	})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"namespace: build-jobs",
		"priorityClassName: compute-interactive",
		"kueue.x-k8s.io/queue-name: spark",
		"memory: 24Gi",
		"podAntiAffinity:",
		"build.home.kelch.io/cache-lock: spark-1-buildkit",
		"app.kubernetes.io/name: spark-builder",
		"kubernetes.io/hostname: k8s-prod-spark-1",
		"name: buildkit-cache-owner",
		"name: init-buildkit-config",
		"--config /etc/buildkit/buildkitd.toml --oci-worker-no-process-sandbox",
		"appArmorProfile:",
		"seccompProfile:",
		"path: /var/mnt/spark-data/buildkit",
		"secretName: ghcr-push",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rig build YAML missing %q:\n%s", want, out)
		}
	}

	// Verify live submit sends canonical JSON and returns build-jobs in --json output.
	app2, stdout2, stderr2 := newTestApp(fr)
	code = app2.Execute(context.Background(), []string{
		"build", "--name", "build-live", "--context", "https://github.com/kelchm/home-lab.git#main", "--tag", "ghcr.io/kelchm/demo:v1", "--json",
	})
	if code != ExitOK {
		t.Fatalf("submit exit=%d, stderr=%s", code, stderr2.String())
	}
	calls := fr.snapshotCalls()
	if len(calls) != 1 || calls[0].Args[0] != "create" {
		t.Fatalf("expected 1 create call, got %+v", calls)
	}
	var submitted map[string]any
	if err := json.Unmarshal([]byte(calls[0].Stdin), &submitted); err != nil {
		t.Fatalf("expected canonical JSON sent to kubectl create -f -, got error %v:\n%s", err, calls[0].Stdin)
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout2.Bytes(), &payload); err != nil {
		t.Fatalf("invalid build JSON: %v", err)
	}
	if payload["ok"] != true || payload["namespace"] != "build-jobs" || payload["queue"] != "spark" || payload["cacheLock"] != "spark-1-buildkit" {
		t.Errorf("unexpected build submit payload: %+v", payload)
	}
}

func TestCLIStatus_ToleratesMissingKueueCRDs(t *testing.T) {
	fr := &fakeRunner{
		runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "kueue.x-k8s.io"):
				return nil, nil, errors.New(`kubectl get: error: the server doesn't have a resource type "localqueues"`)
			case strings.HasPrefix(joined, "get nodes"):
				return []byte(`{"items":[{"metadata":{"name":"k8s-prod-spark-1","labels":{"kubernetes.io/arch":"arm64","nvidia.com/gpu.present":"true"}},"status":{"allocatable":{"cpu":"20","memory":"119Gi","nvidia.com/gpu":"2"},"conditions":[{"type":"Ready","status":"True"}]}}]}`), nil, nil
			case strings.HasPrefix(joined, "get pods -n inference"):
				return []byte(`{"items":[{"metadata":{"name":"glm53-native-tp2-0","labels":{"inference.model":"GLM-5.3-Flash"}},"spec":{"nodeName":"k8s-prod-spark-1","priorityClassName":"inference-primary"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`), nil, nil
			default:
				return []byte(`{"items":[]}`), nil, nil
			}
		},
	}

	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{"status", "--json"})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, stdout.String())
	}
	if payload["kueueInstalled"] != false {
		t.Errorf("expected kueueInstalled=false, got %v", payload["kueueInstalled"])
	}
}

func TestCLILogs_ResolvesJobAndForwardsFlags(t *testing.T) {
	var logArgs []string
	fr := &fakeRunner{
		runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			if len(args) >= 3 && args[0] == "get" && args[1] == "job" {
				return []byte("job.batch/atlas-job\n"), nil, nil
			}
			return nil, nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
			logArgs = append([]string(nil), args...)
			fmt.Fprintln(stdout, "hello from atlas")
			return nil
		},
	}

	app, stdout, stderr := newTestApp(fr)
	// Positional argument before flags must also work cleanly.
	code := app.Execute(context.Background(), []string{"logs", "atlas-job", "--since", "10m", "--follow"})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	got := strings.Join(logArgs, " ")
	if got != "logs -n compute -f --since=10m -- job/atlas-job" {
		t.Errorf("unexpected kubectl logs args: %q", got)
	}
	if !strings.Contains(stdout.String(), "hello from atlas") {
		t.Errorf("unexpected stdout: %s", stdout.String())
	}
}

func TestCLICancel_FallbackToPodAndJSON(t *testing.T) {
	fr := &fakeRunner{
		runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "delete" && args[1] == "job" {
				return nil, nil, errors.New(`Error from server (NotFound): jobs.batch "cuda-shell" not found`)
			}
			return []byte(`pod "cuda-shell" deleted`), nil, nil
		},
	}

	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{"cancel", "cuda-shell", "--json"})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	calls := fr.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 delete calls (job then pod), got %+v", calls)
	}
	if got := strings.Join(calls[0].Args, " "); got != "delete job -n compute --cascade=background -- cuda-shell" {
		t.Errorf("job delete args = %q, want --cascade=background", got)
	}
	if got := strings.Join(calls[1].Args, " "); got != "delete pod -n compute --cascade=background -- cuda-shell" {
		t.Errorf("pod delete args = %q, want --cascade=background", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if payload["kind"] != "Pod" || payload["cascade"] != "background" {
		t.Errorf("unexpected cancel payload: %+v", payload)
	}
}

func TestCLICancelAndVerbs_RejectArgumentInjection(t *testing.T) {
	cases := [][]string{
		{"cancel", "--", "--all"},
		{"cancel", "-n", "--all", "demo"},
		{"logs", "--", "--all"},
		{"logs", "job/--all"},
		{"logs", "secret/foo"},
		{"wait", "--", "--all"},
		{"status", "-n", "--all"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			fr := &fakeRunner{}
			app, _, stderr := newTestApp(fr)
			code := app.Execute(context.Background(), args)
			if code != ExitUsageError {
				t.Fatalf("args=%v: exit=%d, want %d; stderr=%s", args, code, ExitUsageError, stderr.String())
			}
			if len(fr.snapshotCalls()) != 0 {
				t.Fatalf("args=%v: expected 0 kubectl calls, got %+v", args, fr.snapshotCalls())
			}
		})
	}
}

func TestCLIRun_ExplicitGPUZeroOverridesRigYAML(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "rig.yaml")
	if err := os.WriteFile(specPath, []byte(`
name: gpu-override
image: ghcr.io/kelchm/cuda-dev:12.8
resources: { cpu: 4, mem: 16Gi, gpu: 1 }
vlan25: true
`), 0o600); err != nil {
		t.Fatal(err)
	}

	fr := &fakeRunner{}
	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{
		"run", "-f", specPath, "--gpu=0", "--vlan25=false", "--dry-run=json",
	})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "nvidia.com/gpu") {
		t.Errorf("expected --gpu=0 to override rig.yaml gpu:1, got:\n%s", out)
	}
	if strings.Contains(out, "storage.home.kelch.io/s3-direct") {
		t.Errorf("expected --vlan25=false to override rig.yaml vlan25:true, got:\n%s", out)
	}
	if !strings.Contains(out, `"kueue.x-k8s.io/queue-name": "core"`) {
		t.Errorf("expected core queue after --gpu=0 override, got:\n%s", out)
	}
}

func TestCLIShell_PropagatesRemoteExitCodeAnd45sCleanup(t *testing.T) {
	origSuffix := spec.NameSuffixFn
	spec.NameSuffixFn = func() string { return "ef01" }
	defer func() { spec.NameSuffixFn = origSuffix }()

	var cleanupDeadline time.Duration
	fr := &fakeRunner{
		runFn: func(ctx context.Context, _ string, args []string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "get" && args[1] == "pod" {
				return []byte(`{"metadata":{"name":"rig-shell-alpine-ef01"},"status":{"phase":"Failed","containerStatuses":[{"name":"main","state":{"terminated":{"exitCode":42,"reason":"Error"}}}]}}`), nil, nil
			}
			if len(args) >= 2 && args[0] == "delete" && args[1] == "pod" {
				if dl, ok := ctx.Deadline(); ok {
					cleanupDeadline = time.Until(dl)
				}
			}
			return nil, nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
			fmt.Fprintln(stdout, `{"metadata":{"name":"rig-shell-alpine-ef01","namespace":"compute"},"status":{"phase":"Running"}}`)
			return nil
		},
		interFn: func(_ context.Context, _ io.Reader, _, _ io.Writer, _ []string) error {
			// kubectl attach returns 0 even when remote process exits 42.
			return nil
		},
	}

	app, _, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{"shell", "--image", "alpine:3.21"})
	if code != 42 {
		t.Fatalf("exit=%d, want 42; stderr=%s", code, stderr.String())
	}
	if cleanupDeadline < 40*time.Second || cleanupDeadline > 46*time.Second {
		t.Errorf("expected ~45s cleanup timeout, got %s", cleanupDeadline)
	}
}

func TestCLIShell_PollsTerminationAfterAttach(t *testing.T) {
	origSuffix := spec.NameSuffixFn
	spec.NameSuffixFn = func() string { return "1234" }
	defer func() { spec.NameSuffixFn = origSuffix }()

	t.Run("first GetPod Running, second GetPod Terminated exitCode 42", func(t *testing.T) {
		getCount := 0
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "get" && args[1] == "pod" {
					getCount++
					if getCount == 1 {
						return []byte(`{"metadata":{"name":"rig-shell-alpine-1234"},"status":{"phase":"Running","containerStatuses":[{"name":"main","state":{"running":{}}}]}}`), nil, nil
					}
					return []byte(`{"metadata":{"name":"rig-shell-alpine-1234"},"status":{"phase":"Failed","containerStatuses":[{"name":"main","state":{"terminated":{"exitCode":42,"reason":"Error"}}}]}}`), nil, nil
				}
				return nil, nil, nil
			},
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"metadata":{"name":"rig-shell-alpine-1234","namespace":"compute"},"status":{"phase":"Running"}}`)
				return nil
			},
			interFn: func(_ context.Context, _ io.Reader, _, _ io.Writer, _ []string) error {
				return nil
			},
		}

		app, _, stderr := newTestApp(fr)
		app.ShellTerminateTimeout = 2 * time.Second
		app.WatchRetryDelay = 5 * time.Millisecond
		code := app.Execute(context.Background(), []string{"shell", "--image", "alpine:3.21"})
		if code != 42 {
			t.Fatalf("exit=%d, want 42; stderr=%s", code, stderr.String())
		}
		if getCount != 2 {
			t.Errorf("expected 2 get pod calls before observing termination, got %d", getCount)
		}
	})

	t.Run("never terminates within bounded window returns non-zero", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "get" && args[1] == "pod" {
					return []byte(`{"metadata":{"name":"rig-shell-alpine-1234"},"status":{"phase":"Running"}}`), nil, nil
				}
				return nil, nil, nil
			},
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"metadata":{"name":"rig-shell-alpine-1234","namespace":"compute"},"status":{"phase":"Running"}}`)
				return nil
			},
			interFn: func(_ context.Context, _ io.Reader, _, _ io.Writer, _ []string) error {
				return nil
			},
		}

		app, _, stderr := newTestApp(fr)
		app.ShellTerminateTimeout = 30 * time.Millisecond
		app.WatchRetryDelay = 5 * time.Millisecond
		code := app.Execute(context.Background(), []string{"shell", "--image", "alpine:3.21"})
		if code == ExitOK {
			t.Fatalf("expected non-zero exit when pod never reports termination, got ExitOK")
		}
		if !strings.Contains(stderr.String(), "did not report termination") {
			t.Errorf("expected clear termination timeout error in stderr, got: %s", stderr.String())
		}
	})

	t.Run("GetPod API error returns non-zero", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "get" && args[1] == "pod" {
					return nil, nil, errors.New("Error from server (Forbidden): pods is forbidden")
				}
				return nil, nil, nil
			},
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"metadata":{"name":"rig-shell-alpine-1234","namespace":"compute"},"status":{"phase":"Running"}}`)
				return nil
			},
			interFn: func(_ context.Context, _ io.Reader, _, _ io.Writer, _ []string) error {
				return nil
			},
		}

		app, _, stderr := newTestApp(fr)
		app.ShellTerminateTimeout = 500 * time.Millisecond
		app.WatchRetryDelay = 5 * time.Millisecond
		code := app.Execute(context.Background(), []string{"shell", "--image", "alpine:3.21"})
		if code == ExitOK {
			t.Fatalf("expected non-zero exit when GetPod fails, got ExitOK")
		}
		if !strings.Contains(stderr.String(), "Forbidden") {
			t.Errorf("expected Forbidden error in stderr, got: %s", stderr.String())
		}
	})
}

func TestCLIRunAndBuild_PrevalidateWaitTimeoutBeforeSubmit(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "run invalid wait-timeout",
			args: []string{"run", "--image", "alpine:3.21", "--wait", "--wait-timeout", "not-a-duration"},
		},
		{
			name: "build invalid wait-timeout",
			args: []string{"build", "--context", "https://github.com/kelchm/home-lab.git#main", "--wait", "--wait-timeout", "-5m"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{}
			app, _, stderr := newTestApp(fr)
			code := app.Execute(context.Background(), tc.args)
			if code != ExitUsageError {
				t.Fatalf("exit=%d, want %d; stderr=%s", code, ExitUsageError, stderr.String())
			}
			if len(fr.snapshotCalls()) != 0 {
				t.Fatalf("expected 0 kubectl calls before submit, got %+v", fr.snapshotCalls())
			}
		})
	}
}

func TestCLIWait_FailedExitCodeAndDeadlineExceeded(t *testing.T) {
	t.Run("container exit code 42", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				return []byte(`{"items":[{"metadata":{"name":"bad-job-1"},"spec":{"nodeName":"k8s-prod-1"},"status":{"containerStatuses":[{"name":"main","state":{"terminated":{"exitCode":42,"reason":"Error"}}}]}}]}`), nil, nil
			},
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"metadata":{"name":"bad-job","namespace":"compute"},"status":{"failed":1,"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`)
				return nil
			},
		}
		app, stdout, _ := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"wait", "bad-job", "--json"})
		if code != 42 {
			t.Fatalf("exit=%d, want 42; stdout=%s", code, stdout.String())
		}
	})

	t.Run("DeadlineExceeded returns 124", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, _ []string) ([]byte, []byte, error) {
				return []byte(`{"items":[]}`), nil, nil
			},
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"metadata":{"name":"slow-job","namespace":"compute"},"status":{"failed":1,"conditions":[{"type":"Failed","status":"True","reason":"DeadlineExceeded","message":"Job was active longer than specified deadline"}]}}`)
				return nil
			},
		}
		app, stdout, _ := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"wait", "slow-job", "--json"})
		if code != ExitTimeout {
			t.Fatalf("exit=%d, want 124; stdout=%s", code, stdout.String())
		}
	})

	t.Run("client timeout returns 124", func(t *testing.T) {
		fr := &fakeRunner{
			streamFn: func(ctx context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"metadata":{"name":"hang-job","namespace":"compute"},"status":{"active":1}}`)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		app, stdout, _ := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"wait", "hang-job", "--timeout", "50ms", "--json"})
		if code != ExitTimeout {
			t.Fatalf("exit=%d, want 124; stdout=%s", code, stdout.String())
		}
	})
}
