package k8s

import (
	"context"
	"encoding/json"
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
	want := "delete computereservation --cascade=background --wait=false -n compute -- res-glm-off-1"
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
		t.Run("active fails on "+phase+" without masking condition reason", func(t *testing.T) {
			mr := &mockRunner{
				streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
					fmt.Fprintf(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-x","namespace":"compute"},"status":{"phase":%q,"message":"ended","conditions":[{"type":"Ready","status":"False","observedGeneration":2,"lastTransitionTime":"2027-01-02T06:00:00Z","reason":"LeaseEnded","message":"ended"}]}}}`, phase)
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
			if res.Reason != "LeaseEnded" || res.Message != "ended" {
				t.Errorf("expected condition reason LeaseEnded preserved alongside status.message, got reason=%q message=%q", res.Reason, res.Message)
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

func TestWaitReservation_AllTargetsExpiredAndActiveGuards(t *testing.T) {
	fixedNow := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)

	for _, target := range []string{WaitReservationForRestored, WaitReservationForCompleted} {
		t.Run(target+" succeeds on Expired with Restored=True", func(t *testing.T) {
			mr := &mockRunner{
				streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
					fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-exp-ok","namespace":"compute"},"spec":{"mode":"glm-off","targets":["spark-1","spark-2"]},"status":{"phase":"Restoring"}}}`)
					fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-exp-ok","namespace":"compute"},"spec":{"mode":"glm-off","targets":["spark-1","spark-2"]},"status":{"phase":"Expired","restoredAt":"2027-01-02T06:00:00Z","message":"inference restored and verified via real-token smoke test","conditions":[{"type":"Restored","status":"True","observedGeneration":1,"lastTransitionTime":"2027-01-02T06:00:00Z","reason":"Restored","message":"inference restored"},{"type":"Ready","status":"False","observedGeneration":1,"lastTransitionTime":"2027-01-02T06:00:00Z","reason":"Expired","message":"lease expired"}]}}}`)
					return nil
				},
			}
			c := NewClient(mr)
			c.Now = func() time.Time { return fixedNow }
			res, err := c.WaitReservation(context.Background(), "compute", "res-exp-ok", target, 5*time.Second)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !res.OK || res.ExitCode != 0 || res.Phase != "Expired" || res.Reason != "Restored" {
				t.Errorf("expected OK Expired+Restored=True for target=%s, got %+v", target, res)
			}
		})

		t.Run(target+" fails on Expired with Restored=False", func(t *testing.T) {
			mr := &mockRunner{
				streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
					fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-exp-fail","namespace":"compute"},"status":{"phase":"Expired","message":"smoke test failed","conditions":[{"type":"Restored","status":"False","observedGeneration":1,"lastTransitionTime":"2027-01-02T06:00:00Z","reason":"SmokeTestFailed","message":"smoke test failed"}]}}}`)
					return nil
				},
			}
			c := NewClient(mr)
			res, err := c.WaitReservation(context.Background(), "compute", "res-exp-fail", target, 5*time.Second)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.OK || res.ExitCode != 1 || res.Phase != "Expired" || res.Reason != "SmokeTestFailed" {
				t.Errorf("expected failure for Expired+Restored=False (target=%s), got %+v", target, res)
			}
		})

		t.Run(target+" fails on Expired without Restored condition (ExpiredWhilePending)", func(t *testing.T) {
			mr := &mockRunner{
				streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
					fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-exp-pend","namespace":"compute"},"status":{"phase":"Expired","message":"reservation TTL expired before admission","conditions":[{"type":"Ready","status":"False","observedGeneration":1,"lastTransitionTime":"2027-01-02T06:00:00Z","reason":"ExpiredWhilePending","message":"reservation TTL expired before admission"}]}}}`)
					return nil
				},
			}
			c := NewClient(mr)
			res, err := c.WaitReservation(context.Background(), "compute", "res-exp-pend", target, 5*time.Second)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.OK || res.ExitCode != 1 || res.Phase != "Expired" || res.Reason != "ExpiredWhilePending" {
				t.Errorf("expected failure for ExpiredWhilePending (target=%s), got %+v", target, res)
			}
		})

		t.Run(target+" fails on Completed with Restored=False", func(t *testing.T) {
			mr := &mockRunner{
				streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
					fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-comp-bad","namespace":"compute"},"status":{"phase":"Completed","conditions":[{"type":"Restored","status":"False","reason":"SmokeTestFailed","message":"failed"}]}}}`)
					return nil
				},
			}
			c := NewClient(mr)
			res, err := c.WaitReservation(context.Background(), "compute", "res-comp-bad", target, 5*time.Second)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.OK || res.ExitCode != 1 {
				t.Errorf("expected failure for Completed+Restored=False (target=%s), got %+v", target, res)
			}
		})
	}

	t.Run("active rejects Active reservation with deletionTimestamp", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"res-del-ts","namespace":"compute","deletionTimestamp":"2027-01-02T05:59:55Z"},"spec":{"mode":"glimmer-off","targets":["spark-2"]},"status":{"phase":"Active","expiresAt":"2027-01-02T08:00:00Z","conditions":[{"type":"Ready","status":"True","reason":"ReservationActive","message":"active"}]}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		c.Now = func() time.Time { return fixedNow }
		res, err := c.WaitReservation(context.Background(), "compute", "res-del-ts", WaitReservationForActive, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK || res.ExitCode != 1 || res.Reason != "Deleting" {
			t.Errorf("expected Active+deletionTimestamp to fail with Reason=Deleting, got %+v", res)
		}
	})

	t.Run("active rejects Active reservation with spec.canceled=true", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"ADDED","object":{"metadata":{"name":"res-canceled","namespace":"compute"},"spec":{"mode":"glimmer-off","targets":["spark-2"],"canceled":true},"status":{"phase":"Active","expiresAt":"2027-01-02T08:00:00Z"}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		c.Now = func() time.Time { return fixedNow }
		res, err := c.WaitReservation(context.Background(), "compute", "res-canceled", WaitReservationForActive, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK || res.ExitCode != 1 || res.Reason != "Canceled" {
			t.Errorf("expected Active+canceled to fail with Reason=Canceled, got %+v", res)
		}
	})

	t.Run("active rejects Active reservation with expiresAt <= now", func(t *testing.T) {
		for _, exp := range []string{"2027-01-02T05:59:59Z", "2027-01-02T06:00:00Z"} {
			mr := &mockRunner{
				streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
					fmt.Fprintf(stdout, `{"type":"ADDED","object":{"metadata":{"name":"res-exp","namespace":"compute"},"spec":{"mode":"quiet","targets":["spark-1"]},"status":{"phase":"Active","expiresAt":%q}}}`, exp)
					fmt.Fprintln(stdout)
					return nil
				},
			}
			c := NewClient(mr)
			c.Now = func() time.Time { return fixedNow }
			res, err := c.WaitReservation(context.Background(), "compute", "res-exp", WaitReservationForActive, 5*time.Second)
			if err != nil {
				t.Fatalf("expiresAt=%s unexpected error: %v", exp, err)
			}
			if res.OK || res.ExitCode != 1 || res.Reason != "Expired" {
				t.Errorf("expiresAt=%s expected Active+expired to fail with Reason=Expired, got %+v", exp, res)
			}
		}
	})

	t.Run("active succeeds across VerifyingRelease when Active is unexpired and live", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-ok","namespace":"compute"},"spec":{"mode":"glm-off","targets":["spark-1","spark-2"]},"status":{"phase":"VerifyingRelease","releasedBytes":0}}}`)
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-ok","namespace":"compute"},"spec":{"mode":"glm-off","targets":["spark-1","spark-2"]},"status":{"phase":"Active","activeSince":"2027-01-02T05:59:50Z","expiresAt":"2027-01-02T08:00:00Z","releasedBytes":103079215104,"conditions":[{"type":"Ready","status":"True","observedGeneration":1,"lastTransitionTime":"2027-01-02T05:59:50Z","reason":"ReservationActive","message":"reservation active"}]}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		c.Now = func() time.Time { return fixedNow }
		res, err := c.WaitReservation(context.Background(), "compute", "res-ok", WaitReservationForActive, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.OK || res.ExitCode != 0 || res.Phase != "Active" || res.Reason != "ReservationActive" {
			t.Errorf("expected Active success with Reason=ReservationActive, got %+v", res)
		}
	})

	t.Run("deleted waits past Completed and Expired until DELETED event", func(t *testing.T) {
		mr := &mockRunner{
			streamFn: func(_ context.Context, stdout, _ io.Writer, _ []string) error {
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-wait-del","namespace":"compute"},"status":{"phase":"Completed"}}}`)
				fmt.Fprintln(stdout, `{"type":"MODIFIED","object":{"metadata":{"name":"res-wait-del","namespace":"compute"},"status":{"phase":"Expired","conditions":[{"type":"Restored","status":"True","reason":"Restored","message":"ok"}]}}}`)
				fmt.Fprintln(stdout, `{"type":"DELETED","object":{"metadata":{"name":"res-wait-del","namespace":"compute"},"spec":{"mode":"glimmer-off","targets":["spark-2"]}}}`)
				return nil
			},
		}
		c := NewClient(mr)
		res, err := c.WaitReservation(context.Background(), "compute", "res-wait-del", WaitReservationForDeleted, 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.OK || res.ExitCode != 0 || res.Phase != "Deleted" {
			t.Errorf("expected OK Deleted for --for deleted, got %+v", res)
		}
	})
}

func TestComputeReservation_CRDJSONAlignment(t *testing.T) {
	raw := `{
		"apiVersion": "compute.home.kelch.io/v1alpha1",
		"kind": "ComputeReservation",
		"metadata": {"name": "res-crd-1", "namespace": "compute"},
		"spec": {
			"mode": "glm-off",
			"targets": ["spark-1", "spark-2"],
			"ttl": "2h",
			"drainTimeout": "120s",
			"reason": "training",
			"holder": "kelchm",
			"minAvailableBytes": 103079215104,
			"canceled": true
		},
		"status": {
			"phase": "Active",
			"observedGeneration": 3,
			"activeSince": "2027-01-02T05:00:00Z",
			"expiresAt": "2027-01-02T07:00:00Z",
			"restoredAt": "2027-01-02T06:30:00Z",
			"releasedBytes": 105000000000,
			"message": "physical memory release verified",
			"savedReplicas": {"glimmer": 1, "glm": 1},
			"conditions": [{
				"type": "Ready",
				"status": "True",
				"observedGeneration": 3,
				"lastTransitionTime": "2027-01-02T05:00:00Z",
				"reason": "ReservationActive",
				"message": "active"
			}]
		}
	}`
	var cr ComputeReservation
	if err := json.Unmarshal([]byte(raw), &cr); err != nil {
		t.Fatalf("unmarshal ComputeReservation: %v", err)
	}
	if cr.Spec.MinAvailableBytes != 103079215104 || !cr.Spec.Canceled {
		t.Errorf("spec mismatch: %+v", cr.Spec)
	}
	if cr.Status.ActiveSince == nil || cr.Status.RestoredAt == nil || cr.Status.ReleasedBytes != 105000000000 {
		t.Errorf("status timestamps/bytes mismatch: %+v", cr.Status)
	}
	if cr.Status.SavedReplicas == nil || cr.Status.SavedReplicas.Glimmer == nil || *cr.Status.SavedReplicas.Glimmer != 1 || cr.Status.SavedReplicas.GLM == nil || *cr.Status.SavedReplicas.GLM != 1 {
		t.Errorf("savedReplicas mismatch: %+v", cr.Status.SavedReplicas)
	}
	if len(cr.Status.Conditions) != 1 || cr.Status.Conditions[0].ObservedGeneration != 3 || cr.Status.Conditions[0].LastTransitionTime.IsZero() {
		t.Errorf("conditions mismatch: %+v", cr.Status.Conditions)
	}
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
