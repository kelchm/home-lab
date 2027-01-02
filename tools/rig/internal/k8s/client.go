package k8s

import (
	"bytes"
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

const defaultWatchRetryDelay = 50 * time.Millisecond

// Client performs stateless Kubernetes API operations via a mockable Runner.
type Client struct {
	Runner          runner.Runner
	WatchRetryDelay time.Duration
	Now             func() time.Time
}

// NewClient wraps a Runner.
func NewClient(r runner.Runner) *Client {
	return &Client{Runner: r}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) retryDelay() time.Duration {
	if c.WatchRetryDelay > 0 {
		return c.WatchRetryDelay
	}
	return defaultWatchRetryDelay
}

// Create submits a rendered Kubernetes JSON/YAML manifest via `kubectl create -f -`.
func (c *Client) Create(ctx context.Context, manifest []byte) error {
	_, _, err := c.Runner.Run(ctx, bytes.NewReader(manifest), "create", "-f", "-")
	return err
}

// DeleteResult describes the resource deleted by Cancel.
type DeleteResult struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// Cancel deletes a Job or Pod with background cascading deletion (`--cascade=background`).
func (c *Client) Cancel(ctx context.Context, namespace, name, kind string) (DeleteResult, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return DeleteResult{}, err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return DeleteResult{}, err
	}
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case "", "auto":
		_, _, err := c.Runner.Run(ctx, nil, "delete", "job", "-n", namespace, "--cascade=background", "--", name)
		if err == nil {
			return DeleteResult{Kind: "Job", Name: name, Namespace: namespace}, nil
		}
		if !runner.IsNotFound(err) {
			return DeleteResult{}, err
		}
		_, _, err = c.Runner.Run(ctx, nil, "delete", "pod", "-n", namespace, "--cascade=background", "--", name)
		if err != nil {
			return DeleteResult{}, err
		}
		return DeleteResult{Kind: "Pod", Name: name, Namespace: namespace}, nil
	case "job":
		_, _, err := c.Runner.Run(ctx, nil, "delete", "job", "-n", namespace, "--cascade=background", "--", name)
		if err != nil {
			return DeleteResult{}, err
		}
		return DeleteResult{Kind: "Job", Name: name, Namespace: namespace}, nil
	case "pod":
		_, _, err := c.Runner.Run(ctx, nil, "delete", "pod", "-n", namespace, "--cascade=background", "--", name)
		if err != nil {
			return DeleteResult{}, err
		}
		return DeleteResult{Kind: "Pod", Name: name, Namespace: namespace}, nil
	default:
		return DeleteResult{}, fmt.Errorf("invalid --kind %q (allowed: auto, job, pod)", kind)
	}
}

// DeletePodIgnoreNotFound cleans up an ephemeral shell pod without failing if it already vanished.
func (c *Client) DeletePodIgnoreNotFound(ctx context.Context, namespace, name string) error {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return err
	}
	_, _, err := c.Runner.Run(ctx, nil, "delete", "pod", "-n", namespace, "--ignore-not-found=true", "--cascade=background", "--", name)
	return err
}

// ValidateLogTarget validates a `rig logs` target, which must be either a
// strict DNS-1123 resource name or `job/<dns-label>` / `pod/<dns-label>`.
func ValidateLogTarget(raw string) (kind string, name string, err error) {
	if strings.Contains(raw, "/") {
		k, n, _ := strings.Cut(raw, "/")
		k = strings.ToLower(k)
		if k != "job" && k != "pod" {
			return "", "", fmt.Errorf("invalid log target %q: kind must be job or pod", raw)
		}
		if err := spec.ValidateDNSLabel("name", n); err != nil {
			return "", "", err
		}
		return k, n, nil
	}
	if err := spec.ValidateDNSLabel("name", raw); err != nil {
		return "", "", err
	}
	return "", raw, nil
}

// LogOptions configures `rig logs`.
type LogOptions struct {
	Namespace  string
	Target     string
	Container  string
	Follow     bool
	Since      string
	Tail       int
	Previous   bool
	Timestamps bool
}

// Logs streams Pod or Job logs to stdout/stderr.
func (c *Client) Logs(ctx context.Context, opts LogOptions, stdout, stderr io.Writer) error {
	if err := spec.ValidateDNSLabel("namespace", opts.Namespace); err != nil {
		return err
	}
	if opts.Container != "" {
		if err := spec.ValidateDNSLabel("container", opts.Container); err != nil {
			return err
		}
	}
	kind, resName, err := ValidateLogTarget(opts.Target)
	if err != nil {
		return err
	}

	var target string
	if kind != "" {
		target = kind + "/" + resName
	} else {
		// Check whether a Job with this name exists; otherwise target Pod directly.
		_, _, err := c.Runner.Run(ctx, nil, "get", "job", "-n", opts.Namespace, "-o", "name", "--", resName)
		if err == nil {
			target = "job/" + resName
		} else if runner.IsNotFound(err) {
			target = "pod/" + resName
		} else {
			return err
		}
	}

	args := []string{"logs", "-n", opts.Namespace}
	if opts.Container != "" {
		args = append(args, "-c", opts.Container)
	}
	if opts.Follow {
		args = append(args, "-f")
	}
	if opts.Since != "" {
		args = append(args, "--since="+opts.Since)
	}
	if opts.Tail >= 0 {
		args = append(args, fmt.Sprintf("--tail=%d", opts.Tail))
	}
	if opts.Previous {
		args = append(args, "--previous")
	}
	if opts.Timestamps {
		args = append(args, "--timestamps")
	}
	args = append(args, "--", target)
	return c.Runner.Stream(ctx, nil, stdout, stderr, args...)
}

// WaitResult reports the terminal outcome of an event-driven Job watch.
type WaitResult struct {
	OK        bool   `json:"ok"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Phase     string `json:"phase"`
	Reason    string `json:"reason,omitempty"`
	Message   string `json:"message,omitempty"`
	Node      string `json:"node,omitempty"`
	ExitCode  int    `json:"exitCode"`
}

func timeoutWaitResult(namespace, name string, timeout time.Duration) WaitResult {
	return WaitResult{
		OK:        false,
		Name:      name,
		Namespace: namespace,
		Phase:     "Timeout",
		Reason:    "WaitTimeout",
		Message:   fmt.Sprintf("timed out after %s waiting for job %s/%s", timeout, namespace, name),
		ExitCode:  124,
	}
}

type watchEnvelope struct {
	Kind    string          `json:"kind"`
	Type    string          `json:"type"`
	Code    int             `json:"code"`
	Reason  string          `json:"reason"`
	Message string          `json:"message"`
	Object  json.RawMessage `json:"object"`
}

type apiStatusObject struct {
	Kind    string `json:"kind"`
	Code    int    `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type watchEventOutcome struct {
	objBytes      json.RawMessage
	deleted       bool
	notFound      bool
	skip          bool
	watchExpired  bool
	transientStat bool
	fatalErr      error
	decodeErr     error
}

func unwrapWatchEventRaw(kind, namespace, name string, raw json.RawMessage) watchEventOutcome {
	var env watchEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return watchEventOutcome{decodeErr: err}
	}
	if env.Kind == "Status" {
		if env.Code == 403 || env.Code == 401 || strings.EqualFold(env.Reason, "Forbidden") || strings.EqualFold(env.Reason, "Unauthorized") {
			return watchEventOutcome{fatalErr: fmt.Errorf("watch %s %s/%s forbidden (code=%d reason=%s): %s", kind, namespace, name, env.Code, env.Reason, env.Message)}
		}
		if env.Code == 410 || strings.EqualFold(env.Reason, "Expired") {
			return watchEventOutcome{watchExpired: true}
		}
		if env.Code == 404 || strings.EqualFold(env.Reason, "NotFound") {
			return watchEventOutcome{notFound: true, fatalErr: fmt.Errorf("%s %s/%s not found: %s", kind, namespace, name, env.Message)}
		}
		if env.Code >= 500 || env.Code == 429 {
			return watchEventOutcome{transientStat: true}
		}
		return watchEventOutcome{fatalErr: fmt.Errorf("watch %s %s/%s failed (code=%d reason=%s): %s", kind, namespace, name, env.Code, env.Reason, env.Message)}
	}
	if env.Type == "" {
		return watchEventOutcome{objBytes: raw}
	}
	switch strings.ToUpper(env.Type) {
	case "DELETED":
		return watchEventOutcome{deleted: true, objBytes: env.Object}
	case "BOOKMARK":
		return watchEventOutcome{skip: true}
	case "ERROR":
		var st apiStatusObject
		if err := json.Unmarshal(env.Object, &st); err != nil {
			return watchEventOutcome{decodeErr: err}
		}
		if st.Code == 403 || st.Code == 401 || strings.EqualFold(st.Reason, "Forbidden") || strings.EqualFold(st.Reason, "Unauthorized") {
			return watchEventOutcome{fatalErr: fmt.Errorf("watch %s %s/%s forbidden (code=%d reason=%s): %s", kind, namespace, name, st.Code, st.Reason, st.Message)}
		}
		if st.Code == 410 || strings.EqualFold(st.Reason, "Expired") {
			return watchEventOutcome{watchExpired: true}
		}
		if st.Code == 404 || strings.EqualFold(st.Reason, "NotFound") {
			return watchEventOutcome{notFound: true, fatalErr: fmt.Errorf("%s %s/%s not found: %s", kind, namespace, name, st.Message)}
		}
		if st.Code >= 500 || st.Code == 429 {
			return watchEventOutcome{transientStat: true}
		}
		return watchEventOutcome{fatalErr: fmt.Errorf("watch %s %s/%s error (code=%d reason=%s): %s", kind, namespace, name, st.Code, st.Reason, st.Message)}
	default:
		return watchEventOutcome{objBytes: env.Object}
	}
}

func unwrapWatchEvent(kind, namespace, name string, raw json.RawMessage) watchEventOutcome {
	ev := unwrapWatchEventRaw(kind, namespace, name, raw)
	if ev.deleted {
		ev.fatalErr = fmt.Errorf("%s %s/%s was deleted while waiting", kind, namespace, name)
	}
	return ev
}

// WaitJob watches a Job via Kubernetes API streaming
// (`kubectl get job --watch --output-watch-events -o json`, zero polling loops),
// reconnecting transparently across normal API server watch closures (EOF),
// 410 Gone Status objects, or transient API/network errors until the Job
// reaches Complete=True or Failed=True, is deleted, or timeout expires.
func (c *Client) WaitJob(ctx context.Context, namespace, name string, timeout time.Duration) (WaitResult, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return WaitResult{}, err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return WaitResult{}, err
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
			return timeoutWaitResult(namespace, name, timeout), context.DeadlineExceeded
		}
		if watchCtx.Err() != nil {
			return WaitResult{}, watchCtx.Err()
		}

		attemptCtx, attemptCancel := context.WithCancel(watchCtx)
		pr, pw := io.Pipe()
		streamErrCh := make(chan error, 1)
		go func() {
			err := c.Runner.Stream(attemptCtx, nil, pw, io.Discard,
				"get", "job", "-n", namespace, "--watch", "--output-watch-events", "-o", "json", "--", name)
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
			ev := unwrapWatchEvent("job", namespace, name, raw)
			if ev.skip {
				continue
			}
			if ev.decodeErr != nil || ev.fatalErr != nil || ev.watchExpired || ev.transientStat {
				decodeErr = ev.decodeErr
				fatalErr = ev.fatalErr
				watchExpired = ev.watchExpired
				transientStat = ev.transientStat
				break
			}

			var job Job
			if err := json.Unmarshal(ev.objBytes, &job); err != nil {
				decodeErr = err
				break
			}
			gotEvent = true
			if res, done := classifyJobTerminal(namespace, name, &job); done {
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				enrichCtx := watchCtx
				var enrichCancel context.CancelFunc
				if _, hasDeadline := watchCtx.Deadline(); !hasDeadline {
					enrichCtx, enrichCancel = context.WithTimeout(watchCtx, 10*time.Second)
					defer enrichCancel()
				}
				c.enrichWaitResultFromPods(enrichCtx, &res)
				return res, nil
			}
		}

		attemptCancel()
		_ = pr.Close()
		streamErr := <-streamErrCh

		if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
			return timeoutWaitResult(namespace, name, timeout), context.DeadlineExceeded
		}
		if watchCtx.Err() != nil {
			return WaitResult{}, watchCtx.Err()
		}
		if fatalErr != nil {
			return WaitResult{}, fatalErr
		}
		if runner.IsNotFound(streamErr) {
			return WaitResult{}, fmt.Errorf("job %s/%s not found (deleted): %w", namespace, name, streamErr)
		}
		if runner.IsForbidden(streamErr) {
			return WaitResult{}, streamErr
		}

		if watchExpired || transientStat || isRecoverableWatchEnd(decodeErr, streamErr) {
			if gotEvent && !transientStat {
				backoff = c.retryDelay()
			}
			if err := sleepWithContext(watchCtx, backoff); err != nil {
				if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
					return timeoutWaitResult(namespace, name, timeout), context.DeadlineExceeded
				}
				return WaitResult{}, err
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
			return WaitResult{}, streamErr
		}
		return WaitResult{}, fmt.Errorf("decode job watch event: %w", decodeErr)
	}
}

func isRecoverableWatchEnd(decodeErr, streamErr error) bool {
	if streamErr == nil && (errors.Is(decodeErr, io.EOF) || errors.Is(decodeErr, io.ErrUnexpectedEOF)) {
		return true
	}
	if streamErr != nil && !runner.IsForbidden(streamErr) && !runner.IsNotFound(streamErr) && (runner.IsWatchExpired(streamErr) || runner.IsTransient(streamErr)) {
		return true
	}
	return false
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func classifyJobTerminal(namespace, name string, job *Job) (WaitResult, bool) {
	for _, cond := range job.Status.Conditions {
		if cond.Status != "True" {
			continue
		}
		switch cond.Type {
		case "Complete":
			return WaitResult{
				OK:        true,
				Name:      name,
				Namespace: namespace,
				Phase:     "Succeeded",
				Reason:    cond.Reason,
				Message:   cond.Message,
				ExitCode:  0,
			}, true
		case "Failed":
			code := 1
			if cond.Reason == "DeadlineExceeded" {
				code = 124
			}
			return WaitResult{
				OK:        false,
				Name:      name,
				Namespace: namespace,
				Phase:     "Failed",
				Reason:    cond.Reason,
				Message:   cond.Message,
				ExitCode:  code,
			}, true
		}
	}
	return WaitResult{}, false
}

func (c *Client) enrichWaitResultFromPods(ctx context.Context, res *WaitResult) {
	out, _, err := c.Runner.Run(ctx, nil, "get", "pods", "-n", res.Namespace, "-l", "batch.kubernetes.io/job-name="+res.Name, "-o", "json")
	if err != nil {
		return
	}
	var list PodList
	if err := json.Unmarshal(out, &list); err != nil || len(list.Items) == 0 {
		return
	}
	// Pick the most recent pod.
	latest := list.Items[0]
	for _, p := range list.Items[1:] {
		if p.Metadata.CreationTimestamp.After(latest.Metadata.CreationTimestamp) {
			latest = p
		}
	}
	res.Node = latest.Spec.NodeName
	if res.Phase == "Failed" && res.Reason != "DeadlineExceeded" {
		// Check initContainerStatuses first, then containerStatuses.
		if applyContainerFailure(res, latest.Status.InitContainerStatuses, true) {
			return
		}
		applyContainerFailure(res, latest.Status.ContainerStatuses, false)
	}
}

func applyContainerFailure(res *WaitResult, statuses []ContainerStatus, isInit bool) bool {
	for _, cs := range statuses {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			res.ExitCode = int(cs.State.Terminated.ExitCode)
			reason := cs.State.Terminated.Reason
			if isInit && cs.Name != "" {
				if reason != "" {
					reason = fmt.Sprintf("init/%s %s", cs.Name, reason)
				} else {
					reason = fmt.Sprintf("init/%s", cs.Name)
				}
			}
			if res.Reason == "" || res.Reason == "BackoffLimitExceeded" {
				if reason != "" {
					res.Reason = reason
				}
			}
			if res.Message == "" && cs.State.Terminated.Message != "" {
				res.Message = cs.State.Terminated.Message
			}
			return true
		}
	}
	return false
}

// WaitPodRunning watches an ephemeral shell Pod via streaming watch
// (`kubectl get pod --watch --output-watch-events -o json`) until it
// reaches Running, is deleted, or fails early. Reconnects across normal watch
// EOF / 410 Gone.
func (c *Client) WaitPodRunning(ctx context.Context, namespace, name string, timeout time.Duration) (Pod, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return Pod{}, err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return Pod{}, err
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
			return Pod{}, fmt.Errorf("timed out after %s waiting for pod %s/%s to start: %w", timeout, namespace, name, context.DeadlineExceeded)
		}
		if watchCtx.Err() != nil {
			return Pod{}, watchCtx.Err()
		}

		attemptCtx, attemptCancel := context.WithCancel(watchCtx)
		pr, pw := io.Pipe()
		streamErrCh := make(chan error, 1)
		go func() {
			err := c.Runner.Stream(attemptCtx, nil, pw, io.Discard,
				"get", "pod", "-n", namespace, "--watch", "--output-watch-events", "-o", "json", "--", name)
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
			ev := unwrapWatchEvent("pod", namespace, name, raw)
			if ev.skip {
				continue
			}
			if ev.decodeErr != nil || ev.fatalErr != nil || ev.watchExpired || ev.transientStat {
				decodeErr = ev.decodeErr
				fatalErr = ev.fatalErr
				watchExpired = ev.watchExpired
				transientStat = ev.transientStat
				break
			}

			var pod Pod
			if err := json.Unmarshal(ev.objBytes, &pod); err != nil {
				decodeErr = err
				break
			}
			gotEvent = true
			switch pod.Status.Phase {
			case "Running":
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				return pod, nil
			case "Succeeded":
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				return pod, fmt.Errorf("pod %s/%s exited before attach (phase Succeeded)", namespace, name)
			case "Failed":
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				msg := pod.Status.Message
				if msg == "" {
					msg = pod.Status.Reason
				}
				return pod, fmt.Errorf("pod %s/%s failed before attach: %s", namespace, name, msg)
			}
			if err := checkPodStartupBlock(namespace, name, pod.Status.InitContainerStatuses, true); err != nil {
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				return pod, err
			}
			if err := checkPodStartupBlock(namespace, name, pod.Status.ContainerStatuses, false); err != nil {
				attemptCancel()
				_ = pr.Close()
				<-streamErrCh
				return pod, err
			}
		}

		attemptCancel()
		_ = pr.Close()
		streamErr := <-streamErrCh

		if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
			return Pod{}, fmt.Errorf("timed out after %s waiting for pod %s/%s to start: %w", timeout, namespace, name, context.DeadlineExceeded)
		}
		if watchCtx.Err() != nil {
			return Pod{}, watchCtx.Err()
		}
		if fatalErr != nil {
			return Pod{}, fatalErr
		}
		if runner.IsNotFound(streamErr) {
			return Pod{}, fmt.Errorf("pod %s/%s not found (deleted): %w", namespace, name, streamErr)
		}
		if runner.IsForbidden(streamErr) {
			return Pod{}, streamErr
		}
		if watchExpired || transientStat || isRecoverableWatchEnd(decodeErr, streamErr) {
			if gotEvent && !transientStat {
				backoff = c.retryDelay()
			}
			if err := sleepWithContext(watchCtx, backoff); err != nil {
				if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
					return Pod{}, fmt.Errorf("timed out after %s waiting for pod %s/%s to start: %w", timeout, namespace, name, context.DeadlineExceeded)
				}
				return Pod{}, err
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
			return Pod{}, streamErr
		}
		return Pod{}, fmt.Errorf("decode pod watch event: %w", decodeErr)
	}
}

func checkPodStartupBlock(namespace, name string, statuses []ContainerStatus, isInit bool) error {
	prefix := ""
	if isInit {
		prefix = "init container "
	}
	for _, cs := range statuses {
		if cs.State.Waiting != nil {
			switch cs.State.Waiting.Reason {
			case "InvalidImageName", "ErrImagePull", "ImagePullBackOff", "CreateContainerConfigError", "CrashLoopBackOff":
				return fmt.Errorf("pod %s/%s %s%s blocked (%s): %s", namespace, name, prefix, cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
			}
		}
		if isInit && cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			return fmt.Errorf("pod %s/%s init container %s failed (exit=%d, %s): %s",
				namespace, name, cs.Name, cs.State.Terminated.ExitCode, cs.State.Terminated.Reason, cs.State.Terminated.Message)
		}
	}
	return nil
}

// GetPodIgnoreNotFound fetches a Pod by name, returning found=false if missing.
func (c *Client) GetPodIgnoreNotFound(ctx context.Context, namespace, name string) (Pod, bool, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return Pod{}, false, err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return Pod{}, false, err
	}
	out, _, err := c.Runner.Run(ctx, nil, "get", "pod", "-n", namespace, "-o", "json", "--", name)
	if err != nil {
		if runner.IsNotFound(err) {
			return Pod{}, false, nil
		}
		return Pod{}, false, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return Pod{}, false, nil
	}
	var pod Pod
	if err := json.Unmarshal(out, &pod); err != nil {
		return Pod{}, false, fmt.Errorf("decode pod %s/%s: %w", namespace, name, err)
	}
	return pod, true, nil
}

// WaitPodTerminated polls a Pod boundedly with short exponential backoff until
// the target container's state.terminated is populated, the Pod reaches
// Succeeded/Failed/DeadlineExceeded, the Pod disappears (found=false), or
// timeout/ctx expires.
func (c *Client) WaitPodTerminated(ctx context.Context, namespace, name, container string, timeout time.Duration) (Pod, bool, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return Pod{}, false, err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return Pod{}, false, err
	}
	if container != "" {
		if err := spec.ValidateDNSLabel("container", container); err != nil {
			return Pod{}, false, err
		}
	}

	waitCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		waitCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	backoff := c.retryDelay()
	for {
		if waitCtx.Err() != nil {
			return Pod{}, false, waitCtx.Err()
		}
		pod, found, err := c.GetPodIgnoreNotFound(waitCtx, namespace, name)
		if err != nil {
			if waitCtx.Err() != nil {
				return Pod{}, false, waitCtx.Err()
			}
			return Pod{}, false, err
		}
		if !found {
			return Pod{}, false, nil
		}
		if isPodTerminated(pod, container) {
			return pod, true, nil
		}
		if err := sleepWithContext(waitCtx, backoff); err != nil {
			return pod, true, err
		}
		if backoff < 500*time.Millisecond {
			backoff *= 2
			if backoff > 500*time.Millisecond {
				backoff = 500 * time.Millisecond
			}
		}
	}
}

func isPodTerminated(pod Pod, container string) bool {
	if pod.Status.Reason == "DeadlineExceeded" {
		return true
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if (container == "" || cs.Name == container) && cs.State.Terminated != nil {
			return true
		}
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			return true
		}
	}
	return pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed"
}

// AttachPod attaches interactive TTY streams to a running Pod container.
func (c *Client) AttachPod(ctx context.Context, namespace, name, container string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return err
	}
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		return err
	}
	args := []string{"attach", "-it", "-n", namespace}
	if container != "" {
		if err := spec.ValidateDNSLabel("container", container); err != nil {
			return err
		}
		args = append(args, "-c", container)
	}
	args = append(args, "--", name)
	return c.Runner.Interactive(ctx, stdin, stdout, stderr, args...)
}

// SnapshotStatus queries Nodes, inference Pods, compute Jobs/Pods, and Kueue
// objects. Missing Kueue CRDs are handled gracefully without failing.
func (c *Client) SnapshotStatus(ctx context.Context, namespace string) (ClusterSnapshot, error) {
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		return ClusterSnapshot{}, err
	}
	snap := ClusterSnapshot{
		Namespace: namespace,
	}

	var nodes NodeList
	if err := c.getJSON(ctx, &nodes, "get", "nodes", "-o", "json"); err != nil {
		return snap, fmt.Errorf("query nodes: %w", err)
	}
	snap.Nodes = nodes.Items

	var infPods PodList
	if err := c.getJSON(ctx, &infPods, "get", "pods", "-n", "inference", "-o", "json"); err != nil {
		if !runner.IsNotFound(err) {
			return snap, fmt.Errorf("query inference pods: %w", err)
		}
	} else {
		snap.InferencePods = infPods.Items
	}

	var jobs JobList
	if err := c.getJSON(ctx, &jobs, "get", "jobs", "-n", namespace, "-o", "json"); err != nil {
		if !runner.IsNotFound(err) {
			return snap, fmt.Errorf("query jobs in %s: %w", namespace, err)
		}
	} else {
		snap.ComputeJobs = jobs.Items
	}

	var pods PodList
	if err := c.getJSON(ctx, &pods, "get", "pods", "-n", namespace, "-o", "json"); err != nil {
		if !runner.IsNotFound(err) {
			return snap, fmt.Errorf("query pods in %s: %w", namespace, err)
		}
	} else {
		snap.ComputePods = pods.Items
	}

	// Kueue CRDs are optional; tolerate NotFound / missing resource type gracefully.
	var lqs LocalQueueList
	if err := c.getJSON(ctx, &lqs, "get", "localqueues.kueue.x-k8s.io", "-n", namespace, "-o", "json"); err == nil {
		snap.KueueInstalled = true
		snap.LocalQueues = lqs.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query kueue localqueues: %w", err)
	}

	var cqs ClusterQueueList
	if err := c.getJSON(ctx, &cqs, "get", "clusterqueues.kueue.x-k8s.io", "-o", "json"); err == nil {
		snap.KueueInstalled = true
		snap.ClusterQueues = cqs.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query kueue clusterqueues: %w", err)
	}

	var wls WorkloadList
	if err := c.getJSON(ctx, &wls, "get", "workloads.kueue.x-k8s.io", "-n", namespace, "-o", "json"); err == nil {
		snap.KueueInstalled = true
		snap.Workloads = wls.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query kueue workloads: %w", err)
	}

	// ComputeReservation CRD is optional; degrade cleanly when not installed yet.
	var reservations ComputeReservationList
	if err := c.getJSON(ctx, &reservations, "get", spec.ComputeReservationResource, "-n", namespace, "-o", "json"); err == nil {
		snap.ReservationsInstalled = true
		snap.Reservations = reservations.Items
	} else if !runner.IsNotFound(err) {
		return snap, fmt.Errorf("query compute reservations: %w", err)
	}

	return snap, nil
}

func (c *Client) getJSON(ctx context.Context, dst any, args ...string) error {
	out, _, err := c.Runner.Run(ctx, nil, args...)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil
	}
	if err := json.Unmarshal(out, dst); err != nil {
		return fmt.Errorf("decode json from kubectl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
