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

	var deletedPod bool
	var attached bool
	fr := &fakeRunner{
		runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			if len(args) >= 3 && args[0] == "delete" && args[1] == "pod" && args[2] == "rig-shell-alpine-abcd" {
				deletedPod = true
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
			if strings.Join(args, " ") != "attach -it -n compute rig-shell-alpine-abcd -c main" {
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
	if !deletedPod {
		t.Errorf("expected ephemeral shell pod to be deleted cleanly on exit")
	}
	if !strings.Contains(stdout.String(), "interactive-ok") {
		t.Errorf("unexpected stdout: %s", stdout.String())
	}
}

func TestCLIBuild_DryRunAndSubmit(t *testing.T) {
	fr := &fakeRunner{}
	app, stdout, stderr := newTestApp(fr)
	code := app.Execute(context.Background(), []string{
		"build", "--name", "build-test", "--tag", "ghcr.io/kelchm/demo:v1", "--dry-run=yaml",
	})
	if code != ExitOK {
		t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"priorityClassName: compute-interactive",
		"kueue.x-k8s.io/queue-name: spark",
		"memory: 24Gi",
		"podAntiAffinity:",
		"compute.home.kelch.io/build-cache: buildkit",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rig build YAML missing %q:\n%s", want, out)
		}
	}

	// Verify live submit + --json output.
	app2, stdout2, stderr2 := newTestApp(fr)
	code = app2.Execute(context.Background(), []string{
		"build", "--name", "build-live", "--context", "https://github.com/kelchm/home-lab.git#main", "--tag", "ghcr.io/kelchm/demo:v1", "--json",
	})
	if code != ExitOK {
		t.Fatalf("submit exit=%d, stderr=%s", code, stderr2.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(stdout2.Bytes(), &payload); err != nil {
		t.Fatalf("invalid build JSON: %v", err)
	}
	if payload["ok"] != true || payload["queue"] != "spark" || payload["cacheLock"] != "buildkit" {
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
	if got != "logs -n compute job/atlas-job -f --since=10m" {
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
	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if payload["kind"] != "Pod" || payload["propagation"] != "Background" {
		t.Errorf("unexpected cancel payload: %+v", payload)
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
