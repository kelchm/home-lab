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
)

// Client performs stateless Kubernetes API operations via a mockable Runner.
type Client struct {
	Runner runner.Runner
}

// NewClient wraps a Runner.
func NewClient(r runner.Runner) *Client {
	return &Client{Runner: r}
}

// Create submits a rendered Kubernetes YAML/JSON manifest via `kubectl create -f -`.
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

// Cancel deletes a Job or Pod with background propagation.
func (c *Client) Cancel(ctx context.Context, namespace, name, kind string) (DeleteResult, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case "", "auto":
		_, _, err := c.Runner.Run(ctx, nil, "delete", "job", name, "-n", namespace, "--propagation=background")
		if err == nil {
			return DeleteResult{Kind: "Job", Name: name, Namespace: namespace}, nil
		}
		if !runner.IsNotFound(err) {
			return DeleteResult{}, err
		}
		_, _, err = c.Runner.Run(ctx, nil, "delete", "pod", name, "-n", namespace, "--propagation=background")
		if err != nil {
			return DeleteResult{}, err
		}
		return DeleteResult{Kind: "Pod", Name: name, Namespace: namespace}, nil
	case "job":
		_, _, err := c.Runner.Run(ctx, nil, "delete", "job", name, "-n", namespace, "--propagation=background")
		if err != nil {
			return DeleteResult{}, err
		}
		return DeleteResult{Kind: "Job", Name: name, Namespace: namespace}, nil
	case "pod":
		_, _, err := c.Runner.Run(ctx, nil, "delete", "pod", name, "-n", namespace, "--propagation=background")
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
	_, _, err := c.Runner.Run(ctx, nil, "delete", "pod", name, "-n", namespace, "--ignore-not-found=true", "--propagation=background")
	return err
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
	target := opts.Target
	if !strings.Contains(target, "/") {
		// Check whether a Job with this name exists; otherwise target Pod directly.
		_, _, err := c.Runner.Run(ctx, nil, "get", "job", target, "-n", opts.Namespace, "-o", "name")
		if err == nil {
			target = "job/" + target
		} else if runner.IsNotFound(err) {
			target = "pod/" + target
		} else {
			return err
		}
	}

	args := []string{"logs", "-n", opts.Namespace, target}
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

// WaitJob watches a Job via Kubernetes API streaming (`kubectl get job --watch -o json`,
// zero polling loops) until it reaches Complete or Failed, or until timeout expires.
func (c *Client) WaitJob(ctx context.Context, namespace, name string, timeout time.Duration) (WaitResult, error) {
	watchCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		watchCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	pr, pw := io.Pipe()
	streamErrCh := make(chan error, 1)
	go func() {
		err := c.Runner.Stream(watchCtx, nil, pw, io.Discard,
			"get", "job", name, "-n", namespace, "--watch", "-o", "json")
		_ = pw.CloseWithError(err)
		streamErrCh <- err
	}()

	dec := json.NewDecoder(pr)
	var lastJob *Job
	var terminal *WaitResult
	for {
		var job Job
		if err := dec.Decode(&job); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
				_ = pr.Close()
				<-streamErrCh
				return WaitResult{
					OK:        false,
					Name:      name,
					Namespace: namespace,
					Phase:     "Timeout",
					Reason:    "WaitTimeout",
					Message:   fmt.Sprintf("timed out after %s waiting for job %s/%s", timeout, namespace, name),
					ExitCode:  124,
				}, context.DeadlineExceeded
			}
			_ = pr.Close()
			streamErr := <-streamErrCh
			if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
				return WaitResult{}, streamErr
			}
			return WaitResult{}, fmt.Errorf("decode job watch event: %w", err)
		}
		jobCopy := job
		lastJob = &jobCopy

		if res, done := classifyJobTerminal(namespace, name, &job); done {
			terminal = &res
			cancel()
			_ = pr.Close()
			<-streamErrCh
			break
		}
	}

	if terminal == nil {
		streamErr := <-streamErrCh
		if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
			return WaitResult{
				OK:        false,
				Name:      name,
				Namespace: namespace,
				Phase:     "Timeout",
				Reason:    "WaitTimeout",
				Message:   fmt.Sprintf("timed out after %s waiting for job %s/%s", timeout, namespace, name),
				ExitCode:  124,
			}, context.DeadlineExceeded
		}
		if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
			return WaitResult{}, streamErr
		}
		if lastJob != nil {
			if res, done := classifyJobTerminal(namespace, name, lastJob); done {
				terminal = &res
			}
		}
		if terminal == nil {
			return WaitResult{}, fmt.Errorf("watch stream ended before job %s/%s completed", namespace, name)
		}
	}

	// Enrich terminal result with node placement and container exit code.
	c.enrichWaitResultFromPods(ctx, terminal)
	return *terminal, nil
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
	if job.Status.Succeeded > 0 && job.Status.Active == 0 {
		return WaitResult{
			OK:        true,
			Name:      name,
			Namespace: namespace,
			Phase:     "Succeeded",
			ExitCode:  0,
		}, true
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
		for _, cs := range latest.Status.ContainerStatuses {
			if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
				res.ExitCode = int(cs.State.Terminated.ExitCode)
				if res.Reason == "" {
					res.Reason = cs.State.Terminated.Reason
				}
				if res.Message == "" {
					res.Message = cs.State.Terminated.Message
				}
				break
			}
		}
	}
}

// WaitPodRunning watches an ephemeral shell Pod via streaming watch until it
// reaches Running, or fails early.
func (c *Client) WaitPodRunning(ctx context.Context, namespace, name string, timeout time.Duration) (Pod, error) {
	watchCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		watchCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	pr, pw := io.Pipe()
	streamErrCh := make(chan error, 1)
	go func() {
		err := c.Runner.Stream(watchCtx, nil, pw, io.Discard,
			"get", "pod", name, "-n", namespace, "--watch", "-o", "json")
		_ = pw.CloseWithError(err)
		streamErrCh <- err
	}()

	dec := json.NewDecoder(pr)
	for {
		var pod Pod
		if err := dec.Decode(&pod); err != nil {
			_ = pr.Close()
			streamErr := <-streamErrCh
			if errors.Is(watchCtx.Err(), context.DeadlineExceeded) {
				return Pod{}, fmt.Errorf("timed out after %s waiting for pod %s/%s to start: %w", timeout, namespace, name, context.DeadlineExceeded)
			}
			if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
				return Pod{}, streamErr
			}
			return Pod{}, fmt.Errorf("watch stream ended before pod %s/%s became Running", namespace, name)
		}
		switch pod.Status.Phase {
		case "Running":
			cancel()
			_ = pr.Close()
			<-streamErrCh
			return pod, nil
		case "Succeeded":
			cancel()
			_ = pr.Close()
			<-streamErrCh
			return pod, fmt.Errorf("pod %s/%s exited before attach (phase Succeeded)", namespace, name)
		case "Failed":
			cancel()
			_ = pr.Close()
			<-streamErrCh
			msg := pod.Status.Message
			if msg == "" {
				msg = pod.Status.Reason
			}
			return pod, fmt.Errorf("pod %s/%s failed before attach: %s", namespace, name, msg)
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Waiting != nil {
				switch cs.State.Waiting.Reason {
				case "InvalidImageName", "ErrImagePull", "ImagePullBackOff", "CreateContainerConfigError":
					cancel()
					_ = pr.Close()
					<-streamErrCh
					return pod, fmt.Errorf("pod %s/%s blocked (%s): %s", namespace, name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
				}
			}
		}
	}
}

// AttachPod attaches interactive TTY streams to a running Pod container.
func (c *Client) AttachPod(ctx context.Context, namespace, name, container string, stdin io.Reader, stdout, stderr io.Writer) error {
	args := []string{"attach", "-it", "-n", namespace, name}
	if container != "" {
		args = append(args, "-c", container)
	}
	return c.Runner.Interactive(ctx, stdin, stdout, stderr, args...)
}

// SnapshotStatus queries Nodes, inference Pods, compute Jobs/Pods, and Kueue
// objects. Missing Kueue CRDs are handled gracefully without failing.
func (c *Client) SnapshotStatus(ctx context.Context, namespace string) (ClusterSnapshot, error) {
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
