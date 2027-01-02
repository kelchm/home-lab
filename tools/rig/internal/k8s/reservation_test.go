package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestListReservations_GracefulMissingCRDAndRBACError(t *testing.T) {
	t.Run("missing CRD returns crdInstalled=false with nil error", func(t *testing.T) {
		mr := &mockRunner{
			runFn: func(_ context.Context, _ io.Reader, args []string) ([]byte, []byte, error) {
				return nil, nil, errors.New(`error: the server doesn't have a resource type "computereservations"`)
			},
		}
		c := NewClient(mr)
		items, installed, err := c.ListReservations(context.Background(), "compute")
		if err != nil {
			t.Fatalf("unexpected error when CRD absent: %v", err)
		}
		if installed {
			t.Errorf("expected crdInstalled=false, got true")
		}
		if len(items) != 0 {
			t.Errorf("expected 0 items, got %d", len(items))
		}
	})

	t.Run("forbidden propagates error", func(t *testing.T) {
		mr := &mockRunner{
			runFn: func(_ context.Context, _ io.Reader, _ []string) ([]byte, []byte, error) {
				return nil, nil, errors.New(`Error from server (Forbidden): computereservations.compute.home.kelch.io is forbidden`)
			},
		}
		c := NewClient(mr)
		_, _, err := c.ListReservations(context.Background(), "compute")
		if err == nil || !strings.Contains(err.Error(), "Forbidden") {
			t.Fatalf("expected Forbidden error, got %v", err)
		}
	})

	t.Run("invalid namespace rejected before kubectl", func(t *testing.T) {
		mr := &mockRunner{}
		c := NewClient(mr)
		if _, _, err := c.ListReservations(context.Background(), "--all"); err == nil {
			t.Fatal("expected DNS-1123 error")
		}
		if len(mr.runCalls) != 0 {
			t.Fatalf("expected 0 kubectl calls, got %v", mr.runCalls)
		}
	})
}

func TestReleaseReservation_ExactArgsAndInjectionGuard(t *testing.T) {
	mr := &mockRunner{}
	c := NewClient(mr)

	if err := c.ReleaseReservation(context.Background(), "compute", "--all"); err == nil {
		t.Fatal("expected error for --all name")
	}
	if err := c.ReleaseReservation(context.Background(), "--all", "res-1"); err == nil {
		t.Fatal("expected error for --all namespace")
	}
	if len(mr.runCalls) != 0 {
		t.Fatalf("expected 0 kubectl calls on invalid inputs, got %v", mr.runCalls)
	}

	if err := c.ReleaseReservation(context.Background(), "compute", "res-glm-off-1"); err != nil {
		t.Fatalf("ReleaseReservation failed: %v", err)
	}
	if len(mr.runCalls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(mr.runCalls))
	}
	got := strings.Join(mr.runCalls[0], " ")
	want := "delete computereservation --cascade=background -n compute -- res-glm-off-1"
	if got != want {
		t.Errorf("kubectl args = %q, want %q", got, want)
	}
}

func TestWaitReservation_ReconnectsAcrossEOF410AndBookmarks(t *testing.T) {
	attempts := 0
	var streamArgs [][]string
	mr := &mockRunner{
		streamFn: func(_ context.Context, stdout, _ io.Writer, args []string) error {
			attempts++
			streamArgs = append(streamArgs, append([]string(nil), args...))
			switch attempts {
			case 1:
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"res-demo","namespace":"compute"},"spec":{"mode":"glimmer-off","targets":["spark-2"]},"status":{"phase":"Pending"}}}`)
				fmt.Fprintln(stdout, `{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"42"}}}`)
				return nil // normal EOF
			case 2:
				return errors.New("Error from server (Expired): too old resource version: 42 (410 Gone)")
			case 3:
				fmt.Fprintln(stdout, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Expired","code":410,"message":"too old resource version"}`)
				return nil
			default:
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-demo","namespace":"compute"},"spec":{"mode":"glimmer-off","targets":["spark-2"],"holder":"kelchm"},"status":{"phase":"Draining"}}}`)
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-demo","namespace":"compute"},"spec":{"mode":"glimmer-off","targets":["spark-2"],"holder":"kelchm"},"status":{"phase":"Active"}}}`)
				return nil
			}
		},
	}

	c := NewClient(mr)
	c.WatchRetryDelay = 5 * time.Millisecond
	res, err := c.WaitReservation(context.Background(), "compute", "res-demo", WaitReservationForActive, 5*time.Second)
	if err != nil {
		t.Fatalf("WaitReservation failed: %v", err)
	}
	if attempts != 4 {
		t.Errorf("attempts = %d, want 4", attempts)
	}
	for i, args := range streamArgs {
		got := strings.Join(args, " ")
		want := "get computereservations.compute.home.kelch.io -n compute --watch --output-watch-events -o json -- res-demo"
		if got != want {
			t.Errorf("attempt %d args = %q, want %q", i+1, got, want)
		}
	}
	if !res.OK || res.Phase != "Active" || res.ExitCode != 0 || res.Mode != "glimmer-off" {
		t.Errorf("unexpected WaitReservation result: %+v", res)
	}
}

func TestWaitReservation_ForbiddenBeforeWatchExpiredAndMissingCRD(t *testing.T) {
	t.Run("Forbidden with 410 in name fails on first attempt", func(t *testing.T) {
		attempts := 0
		mr := &mockRunner{
			streamFn: func(_ context.Context, _, _ io.Writer, _ []string) error {
				attempts++
				return errors.New(`Error from server (Forbidden): computereservations.compute.home.kelch.io "res-410" is forbidden`)
			},
		}
		c := NewClient(mr)
		c.WatchRetryDelay = 5 * time.Millisecond
		_, err := c.WaitReservation(context.Background(), "compute", "res-410", WaitReservationForActive, 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "Forbidden") {
			t.Fatalf("expected Forbidden error, got %v", err)
		}
		if attempts != 1 {
			t.Errorf("expected 1 attempt on Forbidden, got %d", attempts)
		}
	})

	t.Run("Missing CRD fails even when waiting for restored", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, _, _ io.Writer, _ []string) error {
				return errors.New(`error: the server doesn't have a resource type "computereservations"`)
			},
		}
		c := NewClient(mr)
		_, err := c.WaitReservation(context.Background(), "compute", "res-1", WaitReservationForRestored, 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "not installed") {
			t.Fatalf("expected CRD not installed error, got %v", err)
		}
	})
}

func TestWaitReservation_TerminalFailuresAndRestoredDeleted(t *testing.T) {
	for _, phase := range []string{"Failed", "Expired", "Completed"} {
		t.Run("active fails on "+phase, func(t *testing.T) {
			mr := &mockRunner{
				streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
					fmt.Fprintf(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-x","namespace":"compute"},"status":{"phase":%q,"reason":"LeaseEnded","message":"ended"}}}`, phase)
					fmt.Fprintln(stdout)
					return nil
				},
			}
			c := NewClient(mr)
			res, err := c.WaitReservation(context.Background(), "compute", "res-x", WaitReservationForActive, 5*time.Second)
			if err != nil {
				t.Fatalf("unexpected transport error: %v", err)
			}
			if res.OK || res.ExitCode == 0 || res.Phase != phase {
				t.Errorf("expected non-OK result for phase %s, got %+v", phase, res)
			}
		})
	}

	t.Run("DELETED fails when waiting for active", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"DELETED","object":{"metadata":{"name":"res-del","namespace":"compute"},"spec":{"mode":"quiet"}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		res, err := c.WaitReservation(context.Background(), "compute", "res-del", WaitReservationForActive, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK || res.ExitCode == 0 || res.Phase != "Deleted" {
			t.Errorf("expected non-OK Deleted result, got %+v", res)
		}
	})

	t.Run("DELETED succeeds when waiting for restored", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-rel","namespace":"compute"},"status":{"phase":"Restoring"}}}`)
				fmt.Fprintln(stdout, `{"type":"DELETED","object":{"metadata":{"name":"res-rel","namespace":"compute"},"spec":{"mode":"glm-off","targets":["spark-1","spark-2"]}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		res, err := c.WaitReservation(context.Background(), "compute", "res-rel", WaitReservationForRestored, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.OK || res.ExitCode != 0 || res.Phase != "Deleted" {
			t.Errorf("expected OK Deleted result, got %+v", res)
		}
	})

	t.Run("Completed succeeds when waiting for restored", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-done","namespace":"compute"},"status":{"phase":"Completed"}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		res, err := c.WaitReservation(context.Background(), "compute", "res-done", WaitReservationForRestored, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.OK || res.ExitCode != 0 || res.Phase != "Completed" {
			t.Errorf("expected OK Completed result, got %+v", res)
		}
	})

	t.Run("NotFound succeeds when waiting for restored", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, _, _ io.Writer, _ []string) error {
				return errors.New(`Error from server (NotFound): computereservations.compute.home.kelch.io "res-gone" not found`)
			},
		}
		c := NewClient(mr)
		res, err := c.WaitReservation(context.Background(), "compute", "res-gone", WaitReservationForRestored, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.OK || res.ExitCode != 0 || res.Phase != "Deleted" {
			t.Errorf("expected OK Deleted result, got %+v", res)
		}
	})

	t.Run("timeout returns 124 and DeadlineExceeded", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(ctx context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"res-hang","namespace":"compute"},"status":{"phase":"Draining"}}}`)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		c := NewClient(mr)
		res, err := c.WaitReservation(context.Background(), "compute", "res-hang", WaitReservationForActive, 40*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if res.OK || res.ExitCode != 124 || res.Phase != "Timeout" {
			t.Errorf("expected timeout result with exitCode=124, got %+v", res)
		}
	})
}

func TestSnapshotModels_GracefulAbsentCRDs(t *testing.T) {
	mr := &mockRunner{
		runFn: func(_ context.Context, _ io.Reader, args []string) ([]byte, []byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "leaderworkersets.leaderworkerset.x-k8s.io"):
				return nil, nil, errors.New(`error: the server doesn't have a resource type "leaderworkersets"`)
			case strings.Contains(joined, "computereservations.compute.home.kelch.io"):
				return nil, nil, errors.New(`error: the server doesn't have a resource type "computereservations"`)
			case strings.HasPrefix(joined, "get deployments -n inference"):
				return []byte(`{"items":[{"metadata":{"name":"glimmer15-mia","namespace":"inference","labels":{"inference.model":"Muse-Glimmer-1.5"}},"spec":{"replicas":1}}]}`), nil, nil
			case strings.HasPrefix(joined, "get pods -n inference"):
				return []byte(`{"items":[{"metadata":{"name":"glimmer15-mia-abc","namespace":"inference","labels":{"inference.model":"Muse-Glimmer-1.5"}},"spec":{"nodeName":"k8s-prod-spark-2"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`), nil, nil
			default:
				return []byte(`{"items":[]}`), nil, nil
			}
		},
	}

	c := NewClient(mr)
	snap, err := c.SnapshotModels(context.Background(), "compute")
	if err != nil {
		t.Fatalf("SnapshotModels failed: %v", err)
	}
	if snap.LWSInstalled {
		t.Errorf("expected LWSInstalled=false")
	}
	if snap.ReservationsInstalled {
		t.Errorf("expected ReservationsInstalled=false")
	}
	if len(snap.Deployments) != 1 || len(snap.InferencePods) != 1 {
		t.Errorf("expected 1 deployment and 1 pod, got %d / %d", len(snap.Deployments), len(snap.InferencePods))
	}
}
