package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/runner"
	"github.com/kelchm/home-lab/tools/rig/internal/spec"
)

const (
	// WaitReservationForActive waits until status.phase == "Active".
	WaitReservationForActive = "active"
	// WaitReservationForRestored waits until restoration finishes (Completed, Restored, or DELETED).
	WaitReservationForRestored = "restored"
	// WaitReservationForCompleted waits until Completed, Restored, or DELETED.
	WaitReservationForCompleted = "completed"
	// WaitReservationForDeleted waits until the reservation object is deleted.
	WaitReservationForDeleted = "deleted"
)

// NormalizeReservationWaitTarget validates and normalizes the --for target of
// `rig reserve wait`.
func NormalizeReservationWaitTarget(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", WaitReservationForActive:
		return WaitReservationForActive, nil
	case WaitReservationForRestored:
		return WaitReservationForRestored, nil
	case WaitReservationForCompleted:
		return WaitReservationForCompleted, nil
	case WaitReservationForDeleted:
		return WaitReservationForDeleted, nil
	default:
		return "", fmt.Errorf("invalid --for %q (allowed: active, restored, completed, deleted)", raw)
	}
}

// ReservationWaitResult reports the outcome of watching a ComputeReservation.
type ReservationWaitResult struct {
	OK        bool     `json:"ok"`
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Mode      string   `json:"mode,omitempty"`
	Targets   []string `json:"targets,omitempty"`
	Holder    string   `json:"holder,omitempty"`
	Phase     string   `json:"phase"`
	WaitFor   string   `json:"waitFor"`
	Reason    string   `json:"reason,omitempty"`
	Message   string   `json:"message,omitempty"`
	ExitCode  int      `json:"exitCode"`
}

func timeoutReservationWaitResult(namespace, name, waitFor string, timeout time.Duration) ReservationWaitResult {
	return ReservationWaitResult{
		OK:        false,
		Name:      name,
		Namespace: namespace,
		Phase:     "Timeout",
		WaitFor:   waitFor,
		Reason:    "WaitTimeout",
		Message:   fmt.Sprintf("timed out after %s waiting for reservation %s/%s (%s)", timeout, namespace, name, waitFor),
		ExitCode:  124,
	}
}

// ListReservations lists ComputeReservation objects in namespace. If the
// ComputeReservation CRD is not yet installed on the cluster, it returns
// (nil, false, nil) so callers can degrade cleanly.
func (c *Client) ListReservations(ctx context.Context, namespace string) ([]ComputeReservation, bool, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return nil, false, err
	}
	var list ComputeReservationList
	err := c.getJSON(ctx, &list, "get", spec.ComputeReservationResource, "-n", namespace, "-o", "json")
	if err != nil {
		if runner.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("list compute reservations in %s: %w", namespace, err)
	}
	return list.Items, true, nil
}

// ReleaseReservation requests deletion of a ComputeReservation cleanly with
// `--cascade=background --wait=false` and strict `--` positional argument
// separation so the command returns immediately while compute-controller holds
// its restoration finalizer.
func (c *Client) ReleaseReservation(ctx context.Context, namespace, name string) error {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return err
	}
	_, _, err := c.Runner.Run(ctx, nil, "delete", "computereservation", "--cascade=background", "--wait=false", "-n", namespace, "--", name)
	return err
}

// WaitReservation watches a ComputeReservation via Kubernetes API streaming
// (`kubectl get computereservations.compute.home.kelch.io --watch --output-watch-events -o json`),
// reconnecting transparently across watch EOF / 410 Gone / transient API errors
// while failing fast on Forbidden, missing CRD, or terminal failure phases.
func (c *Client) WaitReservation(ctx context.Context, namespace, name, waitFor string, timeout time.Duration) (ReservationWaitResult, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return ReservationWaitResult{}, err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return ReservationWaitResult{}, err
	}
	target, err := NormalizeReservationWaitTarget(waitFor)
	if err != nil {
		return ReservationWaitResult{}, err
	}

	watchCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		watchCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	backoff := c.retryDelay()
	for {
		if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
			return timeoutReservationWaitResult(namespace, name, target, timeout), context.DeadlineExceeded
		}
		if watchCtx.Err() != nil {
			return ReservationWaitResult{}, watchCtx.Err()
		}

		attemptCtx, attemptCancel := context.WithCancel(watchCtx)
		pr, pw := io.Pipe()
		streamErrCh := make(chan error, 1)
		go func() {
			err := c.Runner.Stream(attemptCtx, nil, pw, io.Discard,
				"get", spec.ComputeReservationResource, "-n", namespace, "--watch", "--output-watch-events", "-o", "json", "--", name)
			_ = pw.CloseWithError(err)
			streamErrCh <- err
		}()

		dec := json.NewDecoder(pr)
		var (
			decodeErr     error
			fatalErr      error
			watchExpired  bool
			transientStat bool
			gotEvent      bool
		)
		for {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				decodeErr = err
				break
			}
			ev := unwrapWatchEventRaw("reservation", namespace, name, raw)
			if ev.skip {
				continue
			}
			if ev.deleted {
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				var last ComputeReservation
				if len(ev.objBytes) > 0 {
					_ = json.Unmarshal(ev.objBytes, &last)
				}
				return classifyReservationDeleted(namespace, name, target, &last), nil
			}
			if ev.notFound {
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				if targetWaitsForRemoval(target) {
					return classifyReservationDeleted(namespace, name, target, nil), nil
				}
				return ReservationWaitResult{}, ev.fatalErr
			}
			if ev.decodeErr != nil || ev.fatalErr != nil || ev.watchExpired || ev.transientStat {
				decodeErr = ev.decodeErr
				fatalErr = ev.fatalErr
				watchExpired = ev.watchExpired
				transientStat = ev.transientStat
				break
			}

			var res ComputeReservation
			if err := json.Unmarshal(ev.objBytes, &res); err != nil {
				decodeErr = err
				break
			}
			gotEvent = true
			if out, done := classifyReservationWait(namespace, name, target, &res, c.now()); done {
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				return out, nil
			}
		}

		attemptCancel()
		_ = pr.Close()
		streamErr := <-streamErrCh

		if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
			return timeoutReservationWaitResult(namespace, name, target, timeout), context.DeadlineExceeded
		}
		if watchCtx.Err() != nil {
			return ReservationWaitResult{}, watchCtx.Err()
		}
		// Check Forbidden BEFORE WatchExpired / CRD / NotFound so RBAC errors
		// with digits like "410" in the resource name fail immediately.
		if runner.IsForbidden(streamErr) {
			return ReservationWaitResult{}, streamErr
		}
		if runner.IsCRDNotInstalled(streamErr) {
			return ReservationWaitResult{}, fmt.Errorf("ComputeReservation CRD (%s) is not installed on this cluster: %w", spec.ComputeReservationAPIVersion, streamErr)
		}
		if fatalErr != nil {
			return ReservationWaitResult{}, fatalErr
		}
		if runner.IsNotFound(streamErr) {
			if targetWaitsForRemoval(target) {
				return classifyReservationDeleted(namespace, name, target, nil), nil
			}
			return ReservationWaitResult{}, fmt.Errorf("reservation %s/%s not found (deleted): %w", namespace, name, streamErr)
		}

		if watchExpired || transientStat || isRecoverableWatchEnd(decodeErr, streamErr) {
			if gotEvent && !transientStat {
				backoff = c.retryDelay()
			}
			if err := sleepWithContext(watchCtx, backoff); err != nil {
				if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
					return timeoutReservationWaitResult(namespace, name, target, timeout), context.DeadlineExceeded
				}
				return ReservationWaitResult{}, err
			}
			if backoff < time.Second {
				backoff *= 2
				if backoff > time.Second {
					backoff = time.Second
				}
			}
			continue
		}

		if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
			return ReservationWaitResult{}, streamErr
		}
		return ReservationWaitResult{}, fmt.Errorf("decode reservation watch event: %w", decodeErr)
	}
}

func targetWaitsForRemoval(target string) bool {
	return target == WaitReservationForRestored || target == WaitReservationForCompleted || target == WaitReservationForDeleted
}

func classifyReservationDeleted(namespace, name, target string, last *ComputeReservation) ReservationWaitResult {
	out := ReservationWaitResult{
		Name:      name,
		Namespace: namespace,
		Phase:     "Deleted",
		WaitFor:   target,
		Reason:    "Deleted",
	}
	if last != nil {
		out.Mode = last.Spec.Mode
		out.Targets = append([]string(nil), last.Spec.Targets...)
		out.Holder = last.Spec.Holder
	}
	if targetWaitsForRemoval(target) {
		out.OK = true
		out.ExitCode = 0
		out.Message = fmt.Sprintf("reservation %s/%s deleted", namespace, name)
		return out
	}
	out.OK = false
	out.ExitCode = 1
	out.Message = fmt.Sprintf("reservation %s/%s was deleted while waiting for Active", namespace, name)
	return out
}

func classifyReservationWait(namespace, name, target string, res *ComputeReservation, now time.Time) (ReservationWaitResult, bool) {
	phase := strings.TrimSpace(res.Status.Phase)
	reason, msg := reservationStatusDetail(res)
	base := ReservationWaitResult{
		Name:      name,
		Namespace: namespace,
		Mode:      res.Spec.Mode,
		Targets:   append([]string(nil), res.Spec.Targets...),
		Holder:    res.Spec.Holder,
		Phase:     phase,
		WaitFor:   target,
		Reason:    reason,
		Message:   msg,
	}

	switch target {
	case WaitReservationForActive:
		switch {
		case strings.EqualFold(phase, "Active"):
			if res.Metadata.DeletionTimestamp != nil && !res.Metadata.DeletionTimestamp.IsZero() {
				base.OK = false
				base.ExitCode = 1
				base.Reason = "Deleting"
				base.Message = fmt.Sprintf("reservation %s/%s is terminating (deletionTimestamp set) while Active", namespace, name)
				return base, true
			}
			if res.Spec.Canceled {
				base.OK = false
				base.ExitCode = 1
				base.Reason = "Canceled"
				base.Message = fmt.Sprintf("reservation %s/%s is canceled (spec.canceled=true) while Active", namespace, name)
				return base, true
			}
			if res.Status.ExpiresAt != nil && !res.Status.ExpiresAt.IsZero() && !res.Status.ExpiresAt.After(now) {
				base.OK = false
				base.ExitCode = 1
				base.Reason = "Expired"
				base.Message = fmt.Sprintf("reservation %s/%s already expired at %s while Active", namespace, name, res.Status.ExpiresAt.UTC().Format(time.RFC3339))
				return base, true
			}
			base.OK = true
			base.ExitCode = 0
			return base, true
		case strings.EqualFold(phase, "Failed"),
			strings.EqualFold(phase, "Expired"),
			strings.EqualFold(phase, "Completed"),
			strings.EqualFold(phase, "Restored"):
			base.OK = false
			base.ExitCode = 1
			if base.Message == "" {
				base.Message = fmt.Sprintf("reservation %s/%s entered terminal phase %s before becoming Active", namespace, name, phase)
			}
			return base, true
		default:
			return ReservationWaitResult{}, false
		}

	case WaitReservationForRestored, WaitReservationForCompleted:
		switch {
		case strings.EqualFold(phase, "Completed"), strings.EqualFold(phase, "Restored"):
			if reservationConditionStatus(res, "Restored") == "False" {
				base.OK = false
				base.ExitCode = 1
				if base.Message == "" {
					base.Message = fmt.Sprintf("reservation %s/%s reported Restored=False", namespace, name)
				}
				return base, true
			}
			base.OK = true
			base.ExitCode = 0
			return base, true
		case strings.EqualFold(phase, "Expired"):
			if reservationConditionStatus(res, "Restored") == "True" {
				base.OK = true
				base.ExitCode = 0
				return base, true
			}
			base.OK = false
			base.ExitCode = 1
			if base.Message == "" {
				base.Message = fmt.Sprintf("reservation %s/%s expired without verified restoration (Restored!=True)", namespace, name)
			}
			return base, true
		case strings.EqualFold(phase, "Failed"):
			base.OK = false
			base.ExitCode = 1
			if base.Message == "" {
				base.Message = fmt.Sprintf("reservation %s/%s failed during restoration", namespace, name)
			}
			return base, true
		default:
			return ReservationWaitResult{}, false
		}

	case WaitReservationForDeleted:
		return ReservationWaitResult{}, false
	}
	return ReservationWaitResult{}, false
}

func reservationConditionStatus(res *ComputeReservation, condType string) string {
	if res == nil {
		return ""
	}
	for i := len(res.Status.Conditions) - 1; i >= 0; i-- {
		if strings.EqualFold(res.Status.Conditions[i].Type, condType) {
			return strings.TrimSpace(res.Status.Conditions[i].Status)
		}
	}
	return ""
}

func preferredConditionTypesForPhase(phase string) []string {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "restoring", "completed", "restored", "expired":
		return []string{"Restored", "Ready"}
	case "verifyingrelease":
		return []string{"Released", "Ready"}
	case "draining":
		return []string{"Drained", "Ready"}
	case "active":
		return []string{"Ready"}
	default:
		return []string{"Ready"}
	}
}

func reservationStatusDetail(res *ComputeReservation) (string, string) {
	if res == nil {
		return "", ""
	}
	msg := strings.TrimSpace(res.Status.Message)
	reason := ""
	condMsg := ""

	// Always inspect conditions for Reason so status.message never masks a
	// structured condition reason.
	for _, wantType := range preferredConditionTypesForPhase(res.Status.Phase) {
		for i := len(res.Status.Conditions) - 1; i >= 0; i-- {
			c := res.Status.Conditions[i]
			if !strings.EqualFold(c.Type, wantType) {
				continue
			}
			if r := strings.TrimSpace(c.Reason); r != "" {
				reason = r
				condMsg = strings.TrimSpace(c.Message)
				break
			}
			if condMsg == "" {
				condMsg = strings.TrimSpace(c.Message)
			}
		}
		if reason != "" {
			break
		}
	}

	if reason == "" {
		// Fallback to the most recently transitioned condition (or last entry).
		var bestIdx = -1
		for i, c := range res.Status.Conditions {
			if strings.TrimSpace(c.Reason) == "" && strings.TrimSpace(c.Message) == "" {
				continue
			}
			if bestIdx < 0 {
				bestIdx = i
				continue
			}
			bestTime := res.Status.Conditions[bestIdx].LastTransitionTime
			if !c.LastTransitionTime.IsZero() && (bestTime.IsZero() || !c.LastTransitionTime.Before(bestTime)) {
				bestIdx = i
			} else if c.LastTransitionTime.IsZero() && bestTime.IsZero() {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			reason = strings.TrimSpace(res.Status.Conditions[bestIdx].Reason)
			if condMsg == "" {
				condMsg = strings.TrimSpace(res.Status.Conditions[bestIdx].Message)
			}
		}
	}

	if msg == "" {
		msg = condMsg
	}
	return reason, msg
}

// SnapshotModels queries LeaderWorkerSets, Deployments, and Pods in the
// inference namespace alongside ComputeReservations in reservationNamespace.
// Missing optional CRDs (LeaderWorkerSet, ComputeReservation) degrade cleanly.
func (c *Client) SnapshotModels(ctx context.Context, reservationNamespace string) (ModelsSnapshot, error) {
	if strings.TrimSpace(reservationNamespace) == "" {
		reservationNamespace = spec.DefaultNamespace
	}
	if err := spec.ValidateDNSLabel("namespace", reservationNamespace); err != nil {
		return ModelsSnapshot{}, err
	}

	snap := ModelsSnapshot{
		InferenceNamespace:   "inference",
		ReservationNamespace: reservationNamespace,
	}

	var lwsList LeaderWorkerSetList
	if err := c.getJSON(ctx, &lwsList, "get", "leaderworkersets.leaderworkerset.x-k8s.io", "-n", snap.InferenceNamespace, "-o", "json"); err == nil {
		snap.LWSInstalled = true
		snap.LeaderWorkerSets = lwsList.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query inference leaderworkersets: %w", err)
	}

	var depList DeploymentList
	if err := c.getJSON(ctx, &depList, "get", "deployments", "-n", snap.InferenceNamespace, "-o", "json"); err == nil {
		snap.Deployments = depList.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query inference deployments: %w", err)
	}

	var podList PodList
	if err := c.getJSON(ctx, &podList, "get", "pods", "-n", snap.InferenceNamespace, "-o", "json"); err == nil {
		snap.InferencePods = podList.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query inference pods: %w", err)
	}

	var resList ComputeReservationList
	if err := c.getJSON(ctx, &resList, "get", spec.ComputeReservationResource, "-n", reservationNamespace, "-o", "json"); err == nil {
		snap.ReservationsInstalled = true
		snap.Reservations = resList.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query compute reservations: %w", err)
	}

	return snap, nil
}
