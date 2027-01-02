package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/spec"
)

func TestCLIReserveCreate_DryRunAndLiveSubmit(t *testing.T) {
	origSuffix := spec.NameSuffixFn
	origHolder := spec.DefaultHolderFn
	spec.NameSuffixFn = func() string { return "beef" }
	spec.DefaultHolderFn = func() string { return "kelchm" }
	defer func() {
		spec.NameSuffixFn = origSuffix
		spec.DefaultHolderFn = origHolder
	}()

	t.Run("bare --dry-run renders YAML without touching kubectl", func(t *testing.T) {
		fr := &fakeRunner{}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create",
			"--mode", "glm-off",
			"--ttl", "3h",
			"--drain-timeout", "90s",
			"--reason", "exclusive 2-spark eval",
			"--dry-run",
		})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		if len(fr.snapshotCalls()) != 0 {
			t.Fatalf("dry-run must not invoke kubectl, got %+v", fr.snapshotCalls())
		}
		out := stdout.String()
		for _, want := range []string{
			"apiVersion: compute.home.kelch.io/v1alpha1",
			"kind: ComputeReservation",
			"name: res-glm-off-20270102-060000-beef",
			"namespace: compute",
			"mode: glm-off",
			"- spark-1",
			"- spark-2",
			"ttl: 3h",
			"drainTimeout: 90s",
			"reason: exclusive 2-spark eval",
			"holder: kelchm",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("dry-run YAML missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("--dry-run --json renders valid JSON without touching kubectl", func(t *testing.T) {
		fr := &fakeRunner{}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create",
			"--mode", "glimmer-off",
			"--reason", "spark-2 headroom",
			"--dry-run", "--json",
		})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		if len(fr.snapshotCalls()) != 0 {
			t.Fatalf("dry-run must not invoke kubectl")
		}
		var obj map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &obj); err != nil {
			t.Fatalf("invalid dry-run JSON: %v\n%s", err, stdout.String())
		}
		if obj["kind"] != "ComputeReservation" || obj["apiVersion"] != "compute.home.kelch.io/v1alpha1" {
			t.Errorf("unexpected dry-run JSON: %+v", obj)
		}
	})

	t.Run("--dry-run=yaml works too", func(t *testing.T) {
		fr := &fakeRunner{}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create",
			"--mode", "quiet",
			"--target", "spark-1,spark-2",
			"--reason", "quiet window",
			"--dry-run=yaml",
		})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "mode: quiet") {
			t.Errorf("expected YAML output, got:\n%s", stdout.String())
		}
	})

	t.Run("live submit sends canonical JSON via kubectl create -f -", func(t *testing.T) {
		fr := &fakeRunner{}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create",
			"--name", "my-lease",
			"--mode", "glimmer-off",
			"--reason", "benchmark",
			"--json",
		})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		calls := fr.snapshotCalls()
		if len(calls) != 1 || strings.Join(calls[0].Args, " ") != "create -f -" {
			t.Fatalf("expected single `create -f -` call, got %+v", calls)
		}
		var submitted map[string]any
		if err := json.Unmarshal([]byte(calls[0].Stdin), &submitted); err != nil {
			t.Fatalf("expected canonical JSON stdin, got %v:\n%s", err, calls[0].Stdin)
		}
		var out map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("invalid output JSON: %v", err)
		}
		if out["ok"] != true || out["name"] != "my-lease" || out["mode"] != "glimmer-off" {
			t.Errorf("unexpected create JSON output: %+v", out)
		}
	})

	t.Run("glm-shrink requires --allow-unqualified-shrink and warns when enabled", func(t *testing.T) {
		fr := &fakeRunner{}
		app, _, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create", "--mode", "glm-shrink", "--reason", "try shrink", "--dry-run",
		})
		if code != ExitUsageError {
			t.Fatalf("expected ExitUsageError without --allow-unqualified-shrink, got %d", code)
		}
		if !strings.Contains(stderr.String(), "--allow-unqualified-shrink") {
			t.Errorf("expected clear opt-in guidance, got: %s", stderr.String())
		}

		app2, stdout2, stderr2 := newTestApp(fr)
		code = app2.Execute(context.Background(), []string{
			"reserve", "create", "--mode", "glm-shrink", "--allow-unqualified-shrink", "--reason", "qualified test", "--dry-run", "--json",
		})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr2.String())
		}
		if !strings.Contains(stderr2.String(), "warning: glm-shrink") {
			t.Errorf("expected unqualified warning on stderr, got: %s", stderr2.String())
		}
		var obj map[string]any
		if err := json.Unmarshal(stdout2.Bytes(), &obj); err != nil {
			t.Fatalf("stdout must remain clean JSON when warning printed to stderr: %v\n%s", err, stdout2.String())
		}
	})

	t.Run("pre-validates --wait-timeout before calling kubectl create", func(t *testing.T) {
		fr := &fakeRunner{}
		app, _, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create", "--mode", "quiet", "--reason", "test", "--wait", "--wait-timeout", "bad",
		})
		if code != ExitUsageError {
			t.Fatalf("exit=%d, want %d; stderr=%s", code, ExitUsageError, stderr.String())
		}
		if len(fr.snapshotCalls()) != 0 {
			t.Fatalf("expected 0 kubectl calls on invalid --wait-timeout, got %+v", fr.snapshotCalls())
		}
	})
}

func TestCLIReserveCreate_WaitLifecycle(t *testing.T) {
	t.Run("waits until Active and exits 0", func(t *testing.T) {
		fr := &fakeRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
				if got := strings.Join(args, " "); !strings.Contains(got, "--output-watch-events") {
					return fmt.Errorf("missing --output-watch-events in %q", got)
				}
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"lease-1","namespace":"compute"},"spec":{"mode":"glimmer-off","targets":["spark-2"]},"status":{"phase":"Draining"}}}`)
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"lease-1","namespace":"compute"},"spec":{"mode":"glimmer-off","targets":["spark-2"]},"status":{"phase":"Active"}}}`)
				return nil
			},
		}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create", "--name", "lease-1", "--mode", "glimmer-off", "--reason", "wait test", "--wait", "--json",
		})
		if code != ExitOK {
			t.Fatalf("exit=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
		}
		var out map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if out["ok"] != true || out["phase"] != "Active" {
			t.Errorf("unexpected wait output: %+v", out)
		}
	})

	t.Run("returns non-zero when reservation fails during wait", func(t *testing.T) {
		fr := &fakeRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"lease-fail","namespace":"compute"},"status":{"phase":"Failed","message":"pod stuck","conditions":[{"type":"Ready","status":"False","reason":"DrainTimeout","message":"pod stuck"}]}}}`)
				return nil
			},
		}
		app, stdout, _ := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create", "--name", "lease-fail", "--mode", "glm-off", "--reason", "fail test", "--wait", "--json",
		})
		if code == ExitOK {
			t.Fatalf("expected non-zero exit on Failed reservation, got 0: %s", stdout.String())
		}
		var out map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if out["reason"] != "DrainTimeout" {
			t.Errorf("expected condition reason DrainTimeout preserved, got %+v", out)
		}
	})
}

func TestCLIReserveList_GracefulMissingCRDAndPopulated(t *testing.T) {
	t.Run("CRD not installed returns clean human message and crdInstalled=false JSON", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, _ []string) ([]byte, []byte, error) {
				return nil, nil, errors.New(`error: the server doesn't have a resource type "computereservations"`)
			},
		}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"reserve", "list"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "not installed") {
			t.Errorf("expected graceful CRD-absent message, got: %s", stdout.String())
		}

		app2, stdout2, stderr2 := newTestApp(fr)
		code = app2.Execute(context.Background(), []string{"reserve", "list", "--json"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr2.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout2.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, stdout2.String())
		}
		if payload["crdInstalled"] != false {
			t.Errorf("expected crdInstalled=false, got %v", payload["crdInstalled"])
		}
		items, ok := payload["items"].([]any)
		if !ok || len(items) != 0 {
			t.Errorf("expected empty items array [], got %#v", payload["items"])
		}
	})

	t.Run("lists active reservations in table and JSON", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, _ []string) ([]byte, []byte, error) {
				return []byte(`{"items":[{"metadata":{"name":"res-1","namespace":"compute","creationTimestamp":"2027-01-02T05:45:00Z"},"spec":{"mode":"glimmer-off","targets":["spark-2"],"ttl":"2h","holder":"kelchm","reason":"bench"},"status":{"phase":"Active","expiresAt":"2027-01-02T07:45:00Z"}}]}`), nil, nil
			},
		}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"reserve", "list"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		for _, want := range []string{"NAME", "res-1", "glimmer-off", "spark-2", "Active", "kelchm", "bench"} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("list table missing %q:\n%s", want, stdout.String())
			}
		}
	})
}

func TestCLIReserveReleaseAndWait_AndInjectionGuards(t *testing.T) {
	t.Run("release runs exact delete args with --wait=false and prints release requested hint", func(t *testing.T) {
		fr := &fakeRunner{}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"reserve", "release", "res-1", "--json", "-n", "compute"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		calls := fr.snapshotCalls()
		if len(calls) != 1 {
			t.Fatalf("expected 1 call, got %+v", calls)
		}
		want := "delete computereservation --cascade=background --wait=false -n compute -- res-1"
		if got := strings.Join(calls[0].Args, " "); got != want {
			t.Errorf("args = %q, want %q", got, want)
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if payload["ok"] != true || payload["cascade"] != "background" || payload["wait"] != false || payload["status"] != "release-requested" {
			t.Errorf("unexpected release payload: %+v", payload)
		}

		frHuman := &fakeRunner{}
		appHuman, stdoutHuman, stderrHuman := newTestApp(frHuman)
		code = appHuman.Execute(context.Background(), []string{"reserve", "release", "res-1"})
		if code != ExitOK {
			t.Fatalf("human release exit=%d, stderr=%s", code, stderrHuman.String())
		}
		if !strings.Contains(stdoutHuman.String(), "release requested") || !strings.Contains(stdoutHuman.String(), "rig reserve wait res-1 --for restored") {
			t.Errorf("expected release requested message with wait hint, got: %q", stdoutHuman.String())
		}
	})

	t.Run("warns on stderr when reservation namespace differs from compute", func(t *testing.T) {
		fr := &fakeRunner{}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{
			"reserve", "create", "-n", "other-ns", "--mode", "quiet", "--reason", "ns check", "--dry-run", "--json",
		})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "compute-controller reconciles ComputeReservations in \"compute\" only") {
			t.Errorf("expected non-compute namespace warning on stderr, got: %q", stderr.String())
		}
		var obj map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &obj); err != nil {
			t.Fatalf("stdout must remain valid JSON when namespace warning emitted to stderr: %v\n%s", err, stdout.String())
		}

		frModels := &fakeRunner{
			runFn: func(_ context.Context, _ string, _ []string) ([]byte, []byte, error) {
				return []byte(`{"items":[]}`), nil, nil
			},
		}
		appModels, stdoutModels, stderrModels := newTestApp(frModels)
		code = appModels.Execute(context.Background(), []string{"models", "-n", "other-ns", "--json"})
		if code != ExitOK {
			t.Fatalf("models exit=%d, stderr=%s", code, stderrModels.String())
		}
		if !strings.Contains(stderrModels.String(), "compute-controller reconciles ComputeReservations in \"compute\" only") {
			t.Errorf("expected non-compute namespace warning on models stderr, got: %q", stderrModels.String())
		}
		var mObj map[string]any
		if err := json.Unmarshal(stdoutModels.Bytes(), &mObj); err != nil {
			t.Fatalf("models stdout must remain valid JSON: %v", err)
		}
	})

	t.Run("wait --for restored succeeds on DELETED and timeout returns 124", func(t *testing.T) {
		fr := &fakeRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"DELETED","object":{"metadata":{"name":"res-1","namespace":"compute"}}}`)
				return nil
			},
		}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"reserve", "wait", "res-1", "--for", "restored", "--json"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
		}

		frTimeout := &fakeRunner{
			streamFn: func(ctx context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"res-hang","namespace":"compute"},"status":{"phase":"Pending"}}}`)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		app2, stdout2, _ := newTestApp(frTimeout)
		code = app2.Execute(context.Background(), []string{"reserve", "wait", "res-hang", "--timeout", "40ms", "--json"})
		if code != ExitTimeout {
			t.Fatalf("exit=%d, want %d; stdout=%s", code, ExitTimeout, stdout2.String())
		}
	})

	t.Run("rejects argument injection and bad inputs before kubectl", func(t *testing.T) {
		badCases := [][]string{
			{"reserve", "release", "--", "--all"},
			{"reserve", "release", "-n", "--all", "res-1"},
			{"reserve", "wait", "--", "--all"},
			{"reserve", "wait", "res-1", "--for", "bogus"},
			{"reserve", "list", "-n", "--all"},
			{"reserve", "create", "--mode", "glm-off", "--target", "spark-1", "--reason", "invalid"},
			{"models", "-n", "--all"},
		}
		for _, args := range badCases {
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
	})
}

func TestCLIModels_TableJSONAndAbsentCRDs(t *testing.T) {
	t.Run("renders live GLM and Glimmer with active reservation", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "leaderworkersets.leaderworkerset.x-k8s.io"):
					return []byte(`{"items":[{"metadata":{"name":"glm53-native-tp2","namespace":"inference"},"spec":{"replicas":1,"leaderWorkerTemplate":{"size":2,"leaderTemplate":{"metadata":{"labels":{"inference.model":"GLM-5.3-Flash"}},"spec":{"priorityClassName":"inference-primary","nodeSelector":{"kubernetes.io/hostname":"k8s-prod-spark-1"}}},"workerTemplate":{"metadata":{"labels":{"inference.model":"GLM-5.3-Flash"}},"spec":{"priorityClassName":"inference-primary","nodeSelector":{"kubernetes.io/hostname":"k8s-prod-spark-2"}}}}}}]}`), nil, nil
				case strings.HasPrefix(joined, "get deployments -n inference"):
					return []byte(`{"items":[{"metadata":{"name":"glimmer15-mia","namespace":"inference","labels":{"inference.model":"Muse-Glimmer-1.5"}},"spec":{"replicas":0,"selector":{"matchLabels":{"inference.model":"Muse-Glimmer-1.5"}},"template":{"spec":{"priorityClassName":"inference-secondary","nodeSelector":{"kubernetes.io/hostname":"k8s-prod-spark-2"},"containers":[{"name":"glimmer","env":[{"name":"MEMGUARD_OOM_SCORE_ADJ","value":"1000"}]}]}}}}]}`), nil, nil
				case strings.HasPrefix(joined, "get pods -n inference"):
					return []byte(`{"items":[{"metadata":{"name":"glm53-native-tp2-0","namespace":"inference","labels":{"leaderworkerset.sigs.k8s.io/name":"glm53-native-tp2","inference.model":"GLM-5.3-Flash"}},"spec":{"nodeName":"k8s-prod-spark-1","priorityClassName":"inference-primary","containers":[{"name":"tensorfold","env":[{"name":"MEMGUARD_OOM_SCORE_ADJ","value":"400"}]}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}},{"metadata":{"name":"glm53-native-tp2-0-1","namespace":"inference","labels":{"leaderworkerset.sigs.k8s.io/name":"glm53-native-tp2","inference.model":"GLM-5.3-Flash"}},"spec":{"nodeName":"k8s-prod-spark-2","priorityClassName":"inference-primary","containers":[{"name":"tensorfold","env":[{"name":"MEMGUARD_OOM_SCORE_ADJ","value":"400"}]}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`), nil, nil
				case strings.Contains(joined, "computereservations.compute.home.kelch.io"):
					return []byte(`{"items":[{"metadata":{"name":"res-glimmer-off-1","namespace":"compute","creationTimestamp":"2027-01-02T05:30:00Z"},"spec":{"mode":"glimmer-off","targets":["spark-2"],"ttl":"2h","holder":"kelchm","reason":"spark-2 headroom"},"status":{"phase":"Active","expiresAt":"2027-01-02T07:30:00Z"}}]}`), nil, nil
				default:
					return []byte(`{"items":[]}`), nil, nil
				}
			},
		}

		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"models"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		for _, want := range []string{
			"GLM-5.3-Flash", "glm53-native-tp2", "2/2", "Serving", "400",
			"Muse-Glimmer-1.5", "glimmer15-mia", "0/0", "ScaledToZero", "1000", "res-glimmer-off-1 (glimmer-off/Active)",
		} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("models table missing %q:\n%s", want, stdout.String())
			}
		}

		app2, stdout2, stderr2 := newTestApp(fr)
		code = app2.Execute(context.Background(), []string{"models", "--json"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr2.String())
		}
		var rep map[string]any
		if err := json.Unmarshal(stdout2.Bytes(), &rep); err != nil {
			t.Fatalf("invalid models json: %v\n%s", err, stdout2.String())
		}
		if rep["lwsInstalled"] != true || rep["reservationsInstalled"] != true {
			t.Errorf("unexpected installed flags: %+v", rep)
		}
	})

	t.Run("tolerates absent LWS and ComputeReservation CRDs cleanly", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "leaderworkersets.leaderworkerset.x-k8s.io"):
					return nil, nil, errors.New(`error: the server doesn't have a resource type "leaderworkersets"`)
				case strings.Contains(joined, "computereservations.compute.home.kelch.io"):
					return nil, nil, errors.New(`error: the server doesn't have a resource type "computereservations"`)
				default:
					return []byte(`{"items":[]}`), nil, nil
				}
			},
		}
		app, stdout, stderr := newTestApp(fr)
		code := app.Execute(context.Background(), []string{"models", "--json"})
		if code != ExitOK {
			t.Fatalf("exit=%d, stderr=%s", code, stderr.String())
		}
		var rep map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if rep["lwsInstalled"] != false || rep["reservationsInstalled"] != false {
			t.Errorf("expected both CRD flags false, got %+v", rep)
		}
	})

	t.Run("rig status tolerates missing ComputeReservation CRD cleanly", func(t *testing.T) {
		fr := &fakeRunner{
			runFn: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "computereservations.compute.home.kelch.io"):
					return nil, nil, errors.New(`error: the server doesn't have a resource type "computereservations"`)
				case strings.HasPrefix(joined, "get nodes"):
					return []byte(`{"items":[{"metadata":{"name":"k8s-prod-spark-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`), nil, nil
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
		var rep map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if rep["reservationsInstalled"] != false || rep["activeReservations"] != float64(0) {
			t.Errorf("unexpected status reservation fields: %+v", rep)
		}
	})
}

func TestCLIReserve_WatchTimeoutPropagation(t *testing.T) {
	fr := &fakeRunner{
		streamFn: func(ctx context.Context, stdout, _ io.Writer, _ []string) error {
			fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"lease-slow","namespace":"compute"},"status":{"phase":"Pending"}}}`)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	app, stdout, _ := newTestApp(fr)
	app.WatchRetryDelay = 5 * time.Millisecond
	code := app.Execute(context.Background(), []string{
		"reserve", "create", "--name", "lease-slow", "--mode", "quiet", "--reason", "timeout check", "--wait", "--wait-timeout", "40ms", "--json",
	})
	if code != ExitTimeout {
		t.Fatalf("exit=%d, want %d; stdout=%s", code, ExitTimeout, stdout.String())
	}
}
