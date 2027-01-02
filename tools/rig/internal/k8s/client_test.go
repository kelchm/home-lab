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
	mr := &mockRunner{
		runFn: func(_ context.Context, _ io.Reader, args []string) ([]byte, []byte, error) {
			return []byte(`{"items":[{"metadata":{"name":"long-job-1"},"spec":{"nodeName":"k8s-prod-spark-1"},"status":{"phase":"Succeeded"}}]}`), nil, nil
		},
		streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
			attempts++
			switch attempts {
			case 1:
				// Normal API server watch closure (EOF) after non-terminal event.
				fmt.Fprintln(stdout, `{"metadata":{"name":"long-job","namespace":"compute"},"status":{"active":1}}`)
				return nil
			case 2:
				// 410 Gone / expired resourceVersion error.
				return errors.New("Error from server (Expired): too old resource version: 12345 (410 Gone)")
			default:
				fmt.Fprintln(stdout, `{"metadata":{"name":"long-job","namespace":"compute"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}`)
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
