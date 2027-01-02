package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockRunner struct {
	mu       sync.Mutex
	runCalls [][]string
	runFn    func(ctx context.Context, stdin io.Reader, args []string) ([]byte, []byte, error)
	streamFn func(ctx context.Context, stdout, stderr io.Writer, args []string) error
}

func (m *mockRunner) Run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, []byte, error) {
	m.mu.Lock()
	m.runCalls = append(m.runCalls, append([]string(nil), args...))
	fn := m.runFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, stdin, args)
	}
	return nil, nil, nil
}

func (m *mockRunner) Stream(ctx context.Context, _ io.Reader, stdout, stderr io.Writer, args ...string) error {
	m.mu.Lock()
	fn := m.streamFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, stdout, stderr, args)
	}
	return nil
}

func (m *mockRunner) Interactive(context.Context, io.Reader, io.Writer, io.Writer, ...string) error {
	return nil
}

func TestWaitJob_ReconnectsOnWatchEOFAnd410Gone(t *testing.T) {
	attempts := 0
	var streamArgs [][]string
	mr := &mockRunner{
		runFn: func(_ context.Context, _ io.Reader, args []string) ([]byte, []byte, error) {
			return []byte(`{"items":[{"metadata":{"name":"long-job-1"},"spec":{"nodeName":"k8s-prod-spark-1"},"status":{"phase":"Succeeded"}}]}`), nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
			attempts++
			streamArgs = append(streamArgs, append([]string(nil), args...))
			switch attempts {
			case 1:
				// Normal API server watch closure (EOF) after non-terminal watch event.
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"long-job","namespace":"compute"},"status":{"active":1}}}`)
				return nil
			case 2:
				// 410 Gone / expired resourceVersion error.
				return errors.New("Error from server (Expired): too old resource version: 12345 (410 Gone)")
			default:
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"long-job","namespace":"compute"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}}`)
				return nil
			}
		},
	}

	c := NewClient(mr)
	c.WatchRetryDelay = 5 * time.Millisecond

	res, err := c.WaitJob(context.Background(), "compute", "long-job", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitJob failed across watch reconnects: %v", err)
	}
	if attempts != 3 {
		t.Errorf("expected 3 watch stream attempts, got %d", attempts)
	}
	for i, args := range streamArgs {
		got := strings.Join(args, " ")
		want := "get job -n compute --watch --output-watch-events -o json -- long-job"
		if got != want {
			t.Errorf("attempt %d kubectl args = %q, want %q", i+1, got, want)
		}
	}
	if !res.OK || res.Phase != "Succeeded" || res.Node != "k8s-prod-spark-1" {
		t.Errorf("unexpected WaitResult: %+v", res)
	}
}

func TestWaitJob_MultiCompletionDoesNotExitEarly(t *testing.T) {
	mr := &mockRunner{
		runFn: func(_ context.Context, _ io.Reader, _ []string) ([]byte, []byte, error) {
			return []byte(`{"items":[{"metadata":{"name":"multi-job-2"},"spec":{"nodeName":"k8s-prod-1"},"status":{"containerStatuses":[{"name":"main","state":{"terminated":{"exitCode":7,"reason":"Error"}}}]}}]}`), nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
			// Intermediate event: succeeded=1, active=0, NO Complete condition yet!
			fmt.Fprintln(stdout, `{"metadata":{"name":"multi-job","namespace":"compute"},"status":{"succeeded":1,"active":0}}`)
			// Final terminal condition: Failed=True.
			fmt.Fprintln(stdout, `{"metadata":{"name":"multi-job","namespace":"compute"},"status":{"succeeded":1,"failed":1,"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`)
			return nil
		},
	}

	c := NewClient(mr)
	res, err := c.WaitJob(context.Background(), "compute", "multi-job", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitJob failed: %v", err)
	}
	if res.OK || res.Phase != "Failed" || res.ExitCode != 7 {
		t.Errorf("expected Failed with exitCode=7 (not premature Succeeded), got %+v", res)
	}
}

func TestWaitJob_InitContainerFailureSurfaced(t *testing.T) {
	mr := &mockRunner{
		runFn: func(_ context.Context, _ io.Reader, _ []string) ([]byte, []byte, error) {
			return []byte(`{"items":[{"metadata":{"name":"init-fail-1"},"spec":{"nodeName":"k8s-prod-spark-2"},"status":{"initContainerStatuses":[{"name":"download-model","state":{"terminated":{"exitCode":13,"reason":"Error","message":"403 forbidden"}}}],"containerStatuses":[{"name":"main","state":{"waiting":{"reason":"PodInitializing"}}}]}}]}`), nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
			fmt.Fprintln(stdout, `{"metadata":{"name":"init-fail","namespace":"compute"},"status":{"failed":1,"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`)
			return nil
		},
	}

	c := NewClient(mr)
	res, err := c.WaitJob(context.Background(), "compute", "init-fail", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitJob failed: %v", err)
	}
	if res.ExitCode != 13 {
		t.Errorf("exitCode = %d, want 13 from initContainerStatuses", res.ExitCode)
	}
	if !strings.Contains(res.Reason, "init/download-model") {
		t.Errorf("reason = %q, want init/download-model", res.Reason)
	}
	if res.Message != "403 forbidden" {
		t.Errorf("message = %q, want 403 forbidden", res.Message)
	}
}

func TestCancel_ExactCascadeBackgroundArgsAndRejectsInjection(t *testing.T) {
	mr := &mockRunner{}
	c := NewClient(mr)

	if _, err := c.Cancel(context.Background(), "compute", "--all", "auto"); err == nil {
		t.Fatal("expected error for --all, got nil")
	}
	if len(mr.runCalls) != 0 {
		t.Fatalf("expected 0 kubectl calls on invalid name, got %v", mr.runCalls)
	}

	res, err := c.Cancel(context.Background(), "compute", "my-job", "job")
	if err != nil {
		t.Fatalf("Cancel failed: %v", err)
	}
	if res.Kind != "Job" || res.Name != "my-job" {
		t.Errorf("unexpected result: %+v", res)
	}
	if len(mr.runCalls) != 1 {
		t.Fatalf("expected 1 kubectl call, got %d", len(mr.runCalls))
	}
	got := strings.Join(mr.runCalls[0], " ")
	want := "delete job -n compute --cascade=background -- my-job"
	if got != want {
		t.Errorf("kubectl args = %q, want %q", got, want)
	}
}

func TestWaitJob_Handles410StatusObjectOnStdout(t *testing.T) {
	attempts := 0
	mr := &mockRunner{
		runFn: func(_ context.Context, _ io.Reader, _ []string) ([]byte, []byte, error) {
			return []byte(`{"items":[]}`), nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
			attempts++
			if attempts == 1 {
				fmt.Fprintln(stdout, `{"apiVersion":"v1","kind":"Status","status":"Failure","message":"too old resource version: 100 (200)","reason":"Expired","code":410}`)
				return nil
			}
			fmt.Fprintln(stdout, `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"status-410-job","namespace":"compute"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}`)
			return nil
		},
	}

	c := NewClient(mr)
	c.WatchRetryDelay = 5 * time.Millisecond
	res, err := c.WaitJob(context.Background(), "compute", "status-410-job", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitJob failed on stdout 410 Status: %v", err)
	}
	if attempts != 2 || !res.OK || res.Phase != "Succeeded" {
		t.Errorf("attempts=%d res=%+v, want attempts=2 Succeeded", attempts, res)
	}
}

func TestWaitJob_RetriesTransientErrorsUntilSuccess(t *testing.T) {
	attempts := 0
	mr := &mockRunner{
		runFn: func(_ context.Context, _ io.Reader, _ []string) ([]byte, []byte, error) {
			return []byte(`{"items":[]}`), nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
			attempts++
			if attempts == 1 {
				return errors.New("Unable to connect to the server: read tcp: connection reset by peer")
			}
			fmt.Fprintln(stdout, `{"metadata":{"name":"retry-job","namespace":"compute"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}`)
			return nil
		},
	}

	c := NewClient(mr)
	c.WatchRetryDelay = 5 * time.Millisecond
	res, err := c.WaitJob(context.Background(), "compute", "retry-job", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitJob failed after transient error: %v", err)
	}
	if attempts != 2 || !res.OK {
		t.Errorf("attempts=%d res=%+v", attempts, res)
	}
}

func TestWaitJob_DeletedJobFailsImmediately(t *testing.T) {
	t.Run("NotFound on reconnect", func(t *testing.T) {
		attempts := 0
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				attempts++
				if attempts == 1 {
					fmt.Fprintln(stdout, `{"metadata":{"name":"gone-job","namespace":"compute"},"status":{"active":1}}`)
					return nil
				}
				return errors.New(`Error from server (NotFound): jobs.batch "gone-job" not found`)
			},
		}
		c := NewClient(mr)
		c.WatchRetryDelay = 5 * time.Millisecond
		start := time.Now()
		_, err := c.WaitJob(context.Background(), "compute", "gone-job", 5*time.Second)
		if err == nil {
			t.Fatal("expected immediate error when Job disappears, got nil")
		}
		if time.Since(start) > time.Second {
			t.Errorf("expected immediate failure on NotFound, took %s", time.Since(start))
		}
		if !strings.Contains(err.Error(), "not found") {
			t.Errorf("error = %q, want not found", err.Error())
		}
	})

	t.Run("DELETED watch event", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"DELETED","object":{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"del-job","namespace":"compute"}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		c.WatchRetryDelay = 5 * time.Millisecond
		start := time.Now()
		_, err := c.WaitJob(context.Background(), "compute", "del-job", 5*time.Second)
		if err == nil {
			t.Fatal("expected immediate error on DELETED event, got nil")
		}
		if time.Since(start) > time.Second {
			t.Errorf("expected immediate failure on DELETED event, took %s", time.Since(start))
		}
		if !strings.Contains(err.Error(), "deleted") {
			t.Errorf("error = %q, want deleted", err.Error())
		}
	})
}

func TestWaitJob_EnrichmentBoundedByWaitDeadline(t *testing.T) {
	var enrichHadDeadline bool
	var remaining time.Duration
	mr := &mockRunner{
		runFn: func(ctx context.Context, _ io.Reader, _ []string) ([]byte, []byte, error) {
			if dl, ok := ctx.Deadline(); ok {
				enrichHadDeadline = true
				remaining = time.Until(dl)
			}
			return []byte(`{"items":[]}`), nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
			fmt.Fprintln(stdout, `{"metadata":{"name":"dl-job","namespace":"compute"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}`)
			return nil
		},
	}

	c := NewClient(mr)
	_, err := c.WaitJob(context.Background(), "compute", "dl-job", 2*time.Second)
	if err != nil {
		t.Fatalf("WaitJob failed: %v", err)
	}
	if !enrichHadDeadline || remaining <= 0 || remaining > 2*time.Second {
		t.Errorf("expected enrichment ctx bounded by 2s wait deadline, got hasDeadline=%v remaining=%s", enrichHadDeadline, remaining)
	}
}

func TestWaitJob_ForbiddenFailsImmediatelyEvenWith410InName(t *testing.T) {
	attempts := 0
	mr := &mockRunner{
		streamFn: func(_ context.Context, _, _ io.Writer, _ []string) error {
			attempts++
			return errors.New(`Error from server (Forbidden): jobs.batch "train-410" is forbidden`)
		},
	}
	c := NewClient(mr)
	c.WatchRetryDelay = 5 * time.Millisecond
	_, err := c.WaitJob(context.Background(), "compute", "train-410", 5*time.Second)
	if err == nil {
		t.Fatal("expected immediate Forbidden error, got nil")
	}
	if attempts != 1 {
		t.Errorf("expected 1 attempt on Forbidden error, got %d", attempts)
	}
}

func TestWaitPodRunning_UsesOutputWatchEventsAndHandlesDeleted(t *testing.T) {
	t.Run("watch events reach Running", func(t *testing.T) {
		var gotArgs []string
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
				gotArgs = append([]string(nil), args...)
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"shell-1","namespace":"compute"},"status":{"phase":"Pending"}}}`)
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"shell-1","namespace":"compute"},"status":{"phase":"Running"}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		pod, err := c.WaitPodRunning(context.Background(), "compute", "shell-1", 5*time.Second)
		if err != nil {
			t.Fatalf("WaitPodRunning failed: %v", err)
		}
		if pod.Status.Phase != "Running" {
			t.Errorf("phase = %q, want Running", pod.Status.Phase)
		}
		got := strings.Join(gotArgs, " ")
		want := "get pod -n compute --watch --output-watch-events -o json -- shell-1"
		if got != want {
			t.Errorf("kubectl args = %q, want %q", got, want)
		}
	})

	t.Run("DELETED watch event fails immediately", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"DELETED","object":{"metadata":{"name":"shell-del","namespace":"compute"}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		c.WatchRetryDelay = 5 * time.Millisecond
		_, err := c.WaitPodRunning(context.Background(), "compute", "shell-del", 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "deleted") {
			t.Fatalf("expected deleted error, got %v", err)
		}
	})
}
