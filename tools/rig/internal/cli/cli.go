package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/k8s"
	"github.com/kelchm/home-lab/tools/rig/internal/runner"
	"github.com/kelchm/home-lab/tools/rig/internal/spec"
	"github.com/kelchm/home-lab/tools/rig/internal/status"
)

// Exit codes returned by Execute.
const (
	ExitOK         = 0
	ExitError      = 1
	ExitUsageError = 2
	ExitTimeout    = 124
)

const (
	defaultShellCleanupTimeout   = 45 * time.Second
	defaultShellTerminateTimeout = 15 * time.Second
)

// App holds injectable dependencies for offline testing.
type App struct {
	Version               string
	Stdin                 io.Reader
	Stdout                io.Writer
	Stderr                io.Writer
	Now                   func() time.Time
	ShellCleanupTimeout   time.Duration
	ShellTerminateTimeout time.Duration
	WatchRetryDelay       time.Duration
	NewRunner             func(kubeconfig, kubeContext string) runner.Runner
}

// DefaultApp constructs an App wired to standard OS streams and kubectl.
func DefaultApp(version string) *App {
	return &App{
		Version:   version,
		Stdin:     os.Stdin,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		Now:       time.Now,
		NewRunner: func(kc, ctx string) runner.Runner { return runner.NewExecRunner(kc, ctx) },
	}
}

// Execute parses args and runs the requested rig subcommand, returning an exit code.
func (a *App) Execute(ctx context.Context, args []string) int {
	var kubeconfig, kubeContext string
	rest := args
	for len(rest) > 0 {
		switch {
		case rest[0] == "--kubeconfig" && len(rest) > 1:
			kubeconfig = rest[1]
			rest = rest[2:]
		case strings.HasPrefix(rest[0], "--kubeconfig="):
			kubeconfig = strings.TrimPrefix(rest[0], "--kubeconfig=")
			rest = rest[1:]
		case rest[0] == "--context" && len(rest) > 1:
			kubeContext = rest[1]
			rest = rest[2:]
		case strings.HasPrefix(rest[0], "--context="):
			kubeContext = strings.TrimPrefix(rest[0], "--context=")
			rest = rest[1:]
		case rest[0] == "-h" || rest[0] == "--help" || rest[0] == "help":
			a.printRootUsage()
			return ExitOK
		case rest[0] == "--version" || rest[0] == "version":
			v := a.Version
			if v == "" {
				v = "dev"
			}
			fmt.Fprintf(a.Stdout, "rig %s\n", v)
			return ExitOK
		default:
			goto dispatch
		}
	}

dispatch:
	if len(rest) == 0 {
		a.printRootUsage()
		return ExitUsageError
	}

	subcmd := rest[0]
	subArgs := rest[1:]

	clientFactory := func(kc, kctx string) *k8s.Client {
		if kc == "" {
			kc = kubeconfig
		}
		if kctx == "" {
			kctx = kubeContext
		}
		c := k8s.NewClient(a.NewRunner(kc, kctx))
		if a.WatchRetryDelay > 0 {
			c.WatchRetryDelay = a.WatchRetryDelay
		}
		if a.Now != nil {
			c.Now = a.Now
		}
		return c
	}

	switch subcmd {
	case "run":
		return a.cmdRun(ctx, subArgs, clientFactory)
	case "shell":
		return a.cmdShell(ctx, subArgs, clientFactory)
	case "build":
		return a.cmdBuild(ctx, subArgs, clientFactory)
	case "status":
		return a.cmdStatus(ctx, subArgs, clientFactory)
	case "models":
		return a.cmdModels(ctx, subArgs, clientFactory)
	case "reserve":
		return a.cmdReserve(ctx, subArgs, clientFactory)
	case "logs":
		return a.cmdLogs(ctx, subArgs, clientFactory)
	case "cancel":
		return a.cmdCancel(ctx, subArgs, clientFactory)
	case "wait":
		return a.cmdWait(ctx, subArgs, clientFactory)
	default:
		fmt.Fprintf(a.Stderr, "rig: unknown command %q\n\n", subcmd)
		a.printRootUsage()
		return ExitUsageError
	}
}

func (a *App) printRootUsage() {
	fmt.Fprint(a.Stdout, `rig - stateless compute CLI for k8s-prod

Usage:
  rig [--kubeconfig PATH] [--context CTX] <command> [flags]

Commands:
  run      Submit an arbitrary OCI workload as a guardrail-compliant batch/v1 Job
  shell    Start an ephemeral TTL-bounded interactive Pod and delete it on exit
  build    Run a Kueue-queued rootless BuildKit batch/v1 Job in build-jobs
  status   Show fleet, inference (GLM/Glimmer), reservations, Kueue queues, and workloads
  models   Show live inference models (GLM-5.3-Flash, Muse-Glimmer-1.5) and active reservations
  reserve  Create, list, release, or wait on ComputeReservation leases
  logs     Stream logs from a compute Job or Pod
  cancel   Delete a compute Job or Pod cleanly (--cascade=background)
  wait     Event-driven watch for Job completion with exit code and JSON summary
  version  Print rig version
`)
}

type kvFlag map[string]string

func (k *kvFlag) String() string {
	if k == nil || len(*k) == 0 {
		return ""
	}
	return fmt.Sprintf("%v", map[string]string(*k))
}

func (k *kvFlag) Set(val string) error {
	name, value, ok := strings.Cut(val, "=")
	if !ok || strings.TrimSpace(name) == "" {
		return fmt.Errorf("expected KEY=VAL, got %q", val)
	}
	if *k == nil {
		*k = make(map[string]string)
	}
	(*k)[strings.TrimSpace(name)] = value
	return nil
}

func (a *App) cmdRun(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig run", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		filePath     string
		namespace    string
		name         string
		image        string
		cpu          string
		mem          string
		memLimit     string
		gpu          int
		scratch      string
		scratchMount string
		forDur       string
		ttlDur       string
		pool         string
		queue        string
		priority     string
		vlan25       bool
		kata         bool
		owner        string
		why          string
		dryRun       string
		waitFlag     bool
		waitTimeout  string
		jsonOut      bool
		kubeconfig   string
		kubeContext  string
		envVars      kvFlag
	)

	fs.StringVar(&filePath, "f", "", "Load declarative workload spec from a rig.yaml file")
	fs.StringVar(&filePath, "file", "", "Load declarative workload spec from a rig.yaml file")
	fs.StringVar(&namespace, "n", "", "Target namespace (default compute)")
	fs.StringVar(&namespace, "namespace", "", "Target namespace (default compute)")
	fs.StringVar(&name, "name", "", "Workload name (DNS-1123 label; auto-generated if omitted)")
	fs.StringVar(&image, "image", "", "Container OCI image (required unless set in -f)")
	fs.StringVar(&cpu, "cpu", "", "CPU request (default 2; limits.cpu is never set)")
	fs.StringVar(&mem, "mem", "", "Memory request & default limit (default 8Gi, 64Mi..112Gi)")
	fs.StringVar(&memLimit, "mem-limit", "", "Optional memory limit >= --mem (max 112Gi)")
	fs.IntVar(&gpu, "gpu", 0, "Number of NVIDIA GPUs (>=1 sets runtimeClassName=nvidia and Spark pool)")
	fs.StringVar(&scratch, "scratch", "", "Spark NVMe scratch volume size (e.g. 200Gi)")
	fs.StringVar(&scratchMount, "scratch-mount", "", "Mount path for --scratch volume (default /scratch)")
	fs.StringVar(&forDur, "for", "", "Maximum active deadline duration (default 4h)")
	fs.StringVar(&ttlDur, "ttl", "", "TTL after job completion (default 24h)")
	fs.StringVar(&pool, "pool", "", "Target pool: auto, core, or spark")
	fs.StringVar(&queue, "queue", "", "Kueue LocalQueue name (default spark for Spark/GPU/scratch else core)")
	fs.StringVar(&priority, "priority", "", "Priority tier: interactive, default, or batch")
	fs.BoolVar(&vlan25, "vlan25", false, "Enable VLAN 25 direct S3 storage label (storage.home.kelch.io/s3-direct=true)")
	fs.BoolVar(&kata, "kata", false, "Run inside a Kata microVM (runtimeClassName: kata)")
	fs.StringVar(&owner, "owner", "", "Owner label (compute.home.kelch.io/owner)")
	fs.StringVar(&why, "why", "", "Reason annotation (compute.home.kelch.io/why)")
	fs.Var(&envVars, "env", "Environment variable KEY=VAL (repeatable)")
	fs.StringVar(&dryRun, "dry-run", "", "Render manifest without submitting (yaml or json)")
	fs.BoolVar(&waitFlag, "wait", false, "Wait for Job completion using event-driven watch")
	fs.StringVar(&waitTimeout, "wait-timeout", "", "Optional client-side timeout for --wait")
	fs.BoolVar(&jsonOut, "json", false, "Output structured JSON")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	var waitTimeoutDur time.Duration
	if waitTimeout != "" {
		d, err := spec.ParseDuration(waitTimeout)
		if err != nil {
			fmt.Fprintf(a.Stderr, "rig run: invalid --wait-timeout: %v\n", err)
			return ExitUsageError
		}
		waitTimeoutDur = d
	}

	rs := spec.RunSpec{
		Name:         name,
		Namespace:    namespace,
		Image:        image,
		CPU:          cpu,
		Mem:          mem,
		MemLimit:     memLimit,
		GPU:          gpu,
		Scratch:      scratch,
		ScratchMount: scratchMount,
		For:          forDur,
		TTL:          ttlDur,
		Pool:         pool,
		Queue:        queue,
		Priority:     priority,
		VLAN25:       vlan25,
		Kata:         kata,
		Owner:        owner,
		Why:          why,
		Env:          map[string]string(envVars),
		Command:      fs.Args(),
	}

	if filePath != "" {
		raw, err := os.ReadFile(filePath)
		if err != nil {
			fmt.Fprintf(a.Stderr, "rig run: read %s: %v\n", filePath, err)
			return ExitUsageError
		}
		rf, err := spec.ParseRigFile(raw)
		if err != nil {
			fmt.Fprintf(a.Stderr, "rig run: %v\n", err)
			return ExitUsageError
		}
		spec.MergeRunFile(rf, &rs, explicit)
	}

	job, err := spec.CompileRunJob(rs)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig run: %v\n", err)
		return ExitUsageError
	}

	if dryRun != "" {
		return a.renderDryRun(job, dryRun)
	}

	payload, err := json.Marshal(job)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig run: marshal manifest: %v\n", err)
		return ExitError
	}

	client := clientFactory(kubeconfig, kubeContext)
	if err := client.Create(ctx, payload); err != nil {
		fmt.Fprintf(a.Stderr, "rig run: submit job: %v\n", err)
		return ExitError
	}

	if waitFlag {
		return a.finishWait(ctx, client, job.Metadata.Namespace, job.Metadata.Name, waitTimeoutDur, jsonOut)
	}

	if jsonOut {
		_ = writeJSON(a.Stdout, map[string]any{
			"ok":            true,
			"action":        "run",
			"kind":          job.Kind,
			"name":          job.Metadata.Name,
			"namespace":     job.Metadata.Namespace,
			"queue":         job.Metadata.Labels[spec.LabelKueueQueue],
			"pool":          job.Metadata.Labels[spec.LabelPool],
			"priorityClass": job.Spec.Template.Spec.PriorityClassName,
			"deadlineSec":   job.Spec.ActiveDeadlineSeconds,
		})
		return ExitOK
	}

	fmt.Fprintf(a.Stdout, "submitted job/%s in namespace %s (queue=%s pool=%s priority=%s)\n",
		job.Metadata.Name,
		job.Metadata.Namespace,
		job.Metadata.Labels[spec.LabelKueueQueue],
		job.Metadata.Labels[spec.LabelPool],
		job.Spec.Template.Spec.PriorityClassName,
	)
	return ExitOK
}

func (a *App) cmdShell(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig shell", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace    string
		name         string
		image        string
		cpu          string
		mem          string
		memLimit     string
		gpu          int
		scratch      string
		scratchMount string
		forDur       string
		pool         string
		queue        string
		priority     string
		vlan25       bool
		kata         bool
		owner        string
		why          string
		dryRun       string
		startTimeout string
		kubeconfig   string
		kubeContext  string
		envVars      kvFlag
	)

	fs.StringVar(&namespace, "n", "", "Target namespace (default compute)")
	fs.StringVar(&namespace, "namespace", "", "Target namespace (default compute)")
	fs.StringVar(&name, "name", "", "Pod name (DNS-1123 label; auto-generated if omitted)")
	fs.StringVar(&image, "image", "", "Container OCI image (required)")
	fs.StringVar(&cpu, "cpu", "", "CPU request (default 2; limits.cpu is never set)")
	fs.StringVar(&mem, "mem", "", "Memory request & default limit (default 8Gi, 64Mi..112Gi)")
	fs.StringVar(&memLimit, "mem-limit", "", "Optional memory limit >= --mem (max 112Gi)")
	fs.IntVar(&gpu, "gpu", 0, "Number of NVIDIA GPUs")
	fs.StringVar(&scratch, "scratch", "", "Spark NVMe scratch volume size (e.g. 100Gi)")
	fs.StringVar(&scratchMount, "scratch-mount", "", "Mount path for --scratch volume (default /scratch)")
	fs.StringVar(&forDur, "for", "", "Maximum session deadline duration (default 2h)")
	fs.StringVar(&pool, "pool", "", "Target pool: auto, core, or spark")
	fs.StringVar(&queue, "queue", "", "Kueue LocalQueue name")
	fs.StringVar(&priority, "priority", "", "Priority tier: interactive, default, or batch (default interactive)")
	fs.BoolVar(&vlan25, "vlan25", false, "Enable VLAN 25 direct S3 storage label")
	fs.BoolVar(&kata, "kata", false, "Run inside a Kata microVM (runtimeClassName: kata)")
	fs.StringVar(&owner, "owner", "", "Owner label (compute.home.kelch.io/owner)")
	fs.StringVar(&why, "why", "", "Reason annotation (compute.home.kelch.io/why)")
	fs.Var(&envVars, "env", "Environment variable KEY=VAL (repeatable)")
	fs.StringVar(&dryRun, "dry-run", "", "Render manifest without submitting (yaml or json)")
	fs.StringVar(&startTimeout, "start-timeout", "10m", "Maximum time to wait for Pod to become Running")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}

	pod, err := spec.CompileShellPod(spec.ShellSpec{
		Name:         name,
		Namespace:    namespace,
		Image:        image,
		CPU:          cpu,
		Mem:          mem,
		MemLimit:     memLimit,
		GPU:          gpu,
		Scratch:      scratch,
		ScratchMount: scratchMount,
		For:          forDur,
		Pool:         pool,
		Queue:        queue,
		Priority:     priority,
		VLAN25:       vlan25,
		Kata:         kata,
		Owner:        owner,
		Why:          why,
		Env:          map[string]string(envVars),
		Command:      fs.Args(),
	})
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig shell: %v\n", err)
		return ExitUsageError
	}

	timeout, err := spec.ParseDuration(startTimeout)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig shell: invalid --start-timeout: %v\n", err)
		return ExitUsageError
	}

	if dryRun != "" {
		return a.renderDryRun(pod, dryRun)
	}

	payload, err := json.Marshal(pod)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig shell: marshal manifest: %v\n", err)
		return ExitError
	}

	client := clientFactory(kubeconfig, kubeContext)
	if err := client.Create(ctx, payload); err != nil {
		fmt.Fprintf(a.Stderr, "rig shell: create pod: %v\n", err)
		return ExitError
	}

	cleanupTimeout := a.ShellCleanupTimeout
	if cleanupTimeout <= 0 {
		cleanupTimeout = defaultShellCleanupTimeout
	}

	// Always clean up the ephemeral shell pod on exit, even on interrupt or error.
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		if delErr := client.DeletePodIgnoreNotFound(cleanCtx, pod.Metadata.Namespace, pod.Metadata.Name); delErr != nil {
			fmt.Fprintf(a.Stderr, "rig shell: warning: failed to delete pod %s/%s: %v\n", pod.Metadata.Namespace, pod.Metadata.Name, delErr)
		}
	}()

	fmt.Fprintf(a.Stderr, "waiting for pod/%s in %s...\n", pod.Metadata.Name, pod.Metadata.Namespace)
	if _, err := client.WaitPodRunning(ctx, pod.Metadata.Namespace, pod.Metadata.Name, timeout); err != nil {
		fmt.Fprintf(a.Stderr, "rig shell: %v\n", err)
		if errors.Is(err, context.DeadlineExceeded) {
			return ExitTimeout
		}
		return ExitError
	}

	attachErr := client.AttachPod(ctx, pod.Metadata.Namespace, pod.Metadata.Name, "main", a.Stdin, a.Stdout, a.Stderr)

	// Poll boundedly for the remote Pod's termination status because kubectl
	// attach exits 0 even when the container process exited non-zero or hit
	// activeDeadlineSeconds, and kubelet may take a moment to flush
	// state.terminated after the stream closes.
	terminateTimeout := a.ShellTerminateTimeout
	if terminateTimeout <= 0 {
		terminateTimeout = defaultShellTerminateTimeout
	}
	podObj, found, waitErr := client.WaitPodTerminated(ctx, pod.Metadata.Namespace, pod.Metadata.Name, "main", terminateTimeout)
	if waitErr != nil {
		if attachErr != nil {
			fmt.Fprintf(a.Stderr, "rig shell: attach: %v\n", attachErr)
		}
		if errors.Is(waitErr, context.DeadlineExceeded) {
			fmt.Fprintf(a.Stderr, "rig shell: pod %s/%s did not report termination within %s\n", pod.Metadata.Namespace, pod.Metadata.Name, terminateTimeout)
		} else {
			fmt.Fprintf(a.Stderr, "rig shell: inspect pod %s/%s termination status: %v\n", pod.Metadata.Namespace, pod.Metadata.Name, waitErr)
		}
		return ExitError
	}
	if !found {
		if attachErr != nil {
			fmt.Fprintf(a.Stderr, "rig shell: attach: %v\n", attachErr)
		} else {
			fmt.Fprintf(a.Stderr, "rig shell: pod %s/%s disappeared before termination status was reported\n", pod.Metadata.Namespace, pod.Metadata.Name)
		}
		return ExitError
	}

	if podObj.Status.Reason == "DeadlineExceeded" {
		fmt.Fprintf(a.Stderr, "rig shell: pod %s/%s reached activeDeadlineSeconds (DeadlineExceeded)\n", pod.Metadata.Namespace, pod.Metadata.Name)
		return ExitTimeout
	}
	for _, cs := range podObj.Status.ContainerStatuses {
		if cs.Name == "main" && cs.State.Terminated != nil {
			if cs.State.Terminated.ExitCode != 0 {
				return int(cs.State.Terminated.ExitCode)
			}
			if attachErr != nil {
				fmt.Fprintf(a.Stderr, "rig shell: attach: %v\n", attachErr)
				return ExitError
			}
			return ExitOK
		}
	}
	for _, cs := range podObj.Status.InitContainerStatuses {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			return int(cs.State.Terminated.ExitCode)
		}
	}
	if podObj.Status.Phase == "Failed" {
		if attachErr != nil {
			fmt.Fprintf(a.Stderr, "rig shell: attach: %v\n", attachErr)
		} else {
			fmt.Fprintf(a.Stderr, "rig shell: pod %s/%s failed (%s)\n", pod.Metadata.Namespace, pod.Metadata.Name, podObj.Status.Reason)
		}
		return ExitError
	}
	if podObj.Status.Phase == "Succeeded" {
		if attachErr != nil {
			fmt.Fprintf(a.Stderr, "rig shell: attach: %v\n", attachErr)
			return ExitError
		}
		return ExitOK
	}

	if attachErr != nil {
		fmt.Fprintf(a.Stderr, "rig shell: attach: %v\n", attachErr)
	} else {
		fmt.Fprintf(a.Stderr, "rig shell: pod %s/%s did not reach a terminal phase (phase=%s)\n", pod.Metadata.Namespace, pod.Metadata.Name, podObj.Status.Phase)
	}
	return ExitError
}

func (a *App) cmdBuild(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig build", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace      string
		name           string
		image          string
		cpu            string
		mem            string
		memLimit       string
		forDur         string
		ttlDur         string
		pool           string
		queue          string
		priority       string
		cacheLock      string
		cachePVC       string
		scratch        string
		buildCtx       string
		dockerfile     string
		tag            string
		platform       string
		push           bool
		registrySecret string
		vlan25         bool
		owner          string
		why            string
		dryRun         string
		waitFlag       bool
		waitTimeout    string
		jsonOut        bool
		kubeconfig     string
		kubeContext    string
		envVars        kvFlag
		buildArgs      kvFlag
	)

	fs.StringVar(&namespace, "n", "", "Target namespace (default build-jobs)")
	fs.StringVar(&namespace, "namespace", "", "Target namespace (default build-jobs)")
	fs.StringVar(&name, "name", "", "Job name (DNS-1123 label; auto-generated if omitted)")
	fs.StringVar(&image, "image", "", "BuildKit rootless image (defaults to repo-pinned moby/buildkit rootless)")
	fs.StringVar(&cpu, "cpu", "", "CPU request (default 4; limits.cpu is never set)")
	fs.StringVar(&mem, "mem", "", "Memory request & default limit (default 24Gi)")
	fs.StringVar(&memLimit, "mem-limit", "", "Optional memory limit >= --mem (max 112Gi)")
	fs.StringVar(&forDur, "for", "", "Maximum active deadline duration (default 2h)")
	fs.StringVar(&ttlDur, "ttl", "", "TTL after job completion (default 24h)")
	fs.StringVar(&pool, "pool", "", "Target pool (default spark)")
	fs.StringVar(&queue, "queue", "", "Kueue LocalQueue name (default spark)")
	fs.StringVar(&priority, "priority", "", "Priority tier (default interactive -> compute-interactive)")
	fs.StringVar(&cacheLock, "cache-lock", "", "Cache lock anti-affinity group label (default spark-1-buildkit)")
	fs.StringVar(&cachePVC, "cache-pvc", "", "Optional existing PVC for BuildKit cache instead of Spark hostPath")
	fs.StringVar(&scratch, "scratch", "", "Optional Spark NVMe CSI cache size (e.g. 150Gi) or 'none' for emptyDir; defaults to hostPath /var/mnt/spark-data/buildkit")
	fs.StringVar(&buildCtx, "context", "", "Remote Git build context URL (https://... or git://...)")
	fs.StringVar(&dockerfile, "dockerfile", "", "Dockerfile filename inside context")
	fs.StringVar(&tag, "tag", "", "Output OCI image reference (e.g. ghcr.io/kelchm/app:v1)")
	fs.StringVar(&platform, "platform", "", "Target OCI platform (default linux/arm64)")
	fs.BoolVar(&push, "push", false, "Push built image when --tag is set")
	fs.StringVar(&registrySecret, "registry-secret", "", "Optional dockerconfigjson Secret mounted at /home/user/.docker for --push")
	fs.Var(&buildArgs, "build-arg", "Build argument KEY=VAL (repeatable)")
	fs.BoolVar(&vlan25, "vlan25", false, "Enable VLAN 25 direct S3 storage label")
	fs.StringVar(&owner, "owner", "", "Owner label (compute.home.kelch.io/owner)")
	fs.StringVar(&why, "why", "", "Reason annotation (compute.home.kelch.io/why)")
	fs.Var(&envVars, "env", "Environment variable KEY=VAL (repeatable)")
	fs.StringVar(&dryRun, "dry-run", "", "Render manifest without submitting (yaml or json)")
	fs.BoolVar(&waitFlag, "wait", false, "Wait for build Job completion using event-driven watch")
	fs.StringVar(&waitTimeout, "wait-timeout", "", "Optional client-side timeout for --wait")
	fs.BoolVar(&jsonOut, "json", false, "Output structured JSON")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}

	var waitTimeoutDur time.Duration
	if waitTimeout != "" {
		d, err := spec.ParseDuration(waitTimeout)
		if err != nil {
			fmt.Fprintf(a.Stderr, "rig build: invalid --wait-timeout: %v\n", err)
			return ExitUsageError
		}
		waitTimeoutDur = d
	}

	job, err := spec.CompileBuildJob(spec.BuildSpec{
		Name:           name,
		Namespace:      namespace,
		Image:          image,
		CPU:            cpu,
		Mem:            mem,
		MemLimit:       memLimit,
		For:            forDur,
		TTL:            ttlDur,
		Pool:           pool,
		Queue:          queue,
		Priority:       priority,
		CacheLock:      cacheLock,
		CachePVC:       cachePVC,
		Scratch:        scratch,
		Context:        buildCtx,
		Dockerfile:     dockerfile,
		Tag:            tag,
		Platform:       platform,
		Push:           push,
		RegistrySecret: registrySecret,
		BuildArgs:      map[string]string(buildArgs),
		VLAN25:         vlan25,
		Owner:          owner,
		Why:            why,
		Env:            map[string]string(envVars),
		Command:        fs.Args(),
	})
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig build: %v\n", err)
		return ExitUsageError
	}

	if dryRun != "" {
		return a.renderDryRun(job, dryRun)
	}

	payload, err := json.Marshal(job)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig build: marshal manifest: %v\n", err)
		return ExitError
	}

	client := clientFactory(kubeconfig, kubeContext)
	if err := client.Create(ctx, payload); err != nil {
		fmt.Fprintf(a.Stderr, "rig build: submit job: %v\n", err)
		return ExitError
	}

	if waitFlag {
		return a.finishWait(ctx, client, job.Metadata.Namespace, job.Metadata.Name, waitTimeoutDur, jsonOut)
	}

	if jsonOut {
		_ = writeJSON(a.Stdout, map[string]any{
			"ok":            true,
			"action":        "build",
			"kind":          job.Kind,
			"name":          job.Metadata.Name,
			"namespace":     job.Metadata.Namespace,
			"queue":         job.Metadata.Labels[spec.LabelKueueQueue],
			"pool":          job.Metadata.Labels[spec.LabelPool],
			"priorityClass": job.Spec.Template.Spec.PriorityClassName,
			"cacheLock":     job.Spec.Template.Metadata.Labels[spec.LabelBuildCache],
		})
		return ExitOK
	}

	fmt.Fprintf(a.Stdout, "submitted build job/%s in namespace %s (queue=%s priority=%s cache-lock=%s)\n",
		job.Metadata.Name,
		job.Metadata.Namespace,
		job.Metadata.Labels[spec.LabelKueueQueue],
		job.Spec.Template.Spec.PriorityClassName,
		job.Spec.Template.Metadata.Labels[spec.LabelBuildCache],
	)
	return ExitOK
}

func (a *App) cmdStatus(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig status", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		jsonOut     bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Compute namespace")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Compute namespace")
	fs.BoolVar(&jsonOut, "json", false, "Output deterministic JSON")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(reorderFlagsBeforeArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig status: %v\n", err)
		return ExitUsageError
	}

	client := clientFactory(kubeconfig, kubeContext)
	snap, err := client.SnapshotStatus(ctx, namespace)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig status: %v\n", err)
		return ExitError
	}

	nowFn := a.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	rep := status.Build(snap, nowFn())
	if jsonOut {
		if err := rep.RenderJSON(a.Stdout); err != nil {
			fmt.Fprintf(a.Stderr, "rig status: encode json: %v\n", err)
			return ExitError
		}
		return ExitOK
	}
	if err := rep.RenderTable(a.Stdout); err != nil {
		fmt.Fprintf(a.Stderr, "rig status: render table: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func (a *App) cmdLogs(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig logs", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		container   string
		follow      bool
		since       string
		tail        int
		previous    bool
		timestamps  bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Target namespace")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Target namespace")
	fs.StringVar(&container, "c", "", "Container name")
	fs.StringVar(&container, "container", "", "Container name")
	fs.BoolVar(&follow, "f", false, "Stream logs continuously")
	fs.BoolVar(&follow, "follow", false, "Stream logs continuously")
	fs.StringVar(&since, "since", "", "Only return logs newer than a relative duration (e.g. 5m, 1h)")
	fs.IntVar(&tail, "tail", -1, "Number of recent log lines to display")
	fs.BoolVar(&previous, "previous", false, "Print logs for previous container instance")
	fs.BoolVar(&timestamps, "timestamps", false, "Include timestamps on each line")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(reorderFlagsBeforeArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(a.Stderr, "rig logs: usage: rig logs <job|pod> [-n compute] [-f] [--since 5m]")
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig logs: %v\n", err)
		return ExitUsageError
	}
	if container != "" {
		if err := spec.ValidateDNSLabel("container", container); err != nil {
			fmt.Fprintf(a.Stderr, "rig logs: %v\n", err)
			return ExitUsageError
		}
	}
	if _, _, err := k8s.ValidateLogTarget(fs.Arg(0)); err != nil {
		fmt.Fprintf(a.Stderr, "rig logs: %v\n", err)
		return ExitUsageError
	}
	if since != "" {
		if _, err := spec.ParseDuration(since); err != nil {
			fmt.Fprintf(a.Stderr, "rig logs: invalid --since %q: %v\n", since, err)
			return ExitUsageError
		}
	}

	client := clientFactory(kubeconfig, kubeContext)
	err := client.Logs(ctx, k8s.LogOptions{
		Namespace:  namespace,
		Target:     fs.Arg(0),
		Container:  container,
		Follow:     follow,
		Since:      since,
		Tail:       tail,
		Previous:   previous,
		Timestamps: timestamps,
	}, a.Stdout, a.Stderr)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig logs: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func (a *App) cmdCancel(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig cancel", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		kind        string
		jsonOut     bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Target namespace")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Target namespace")
	fs.StringVar(&kind, "kind", "auto", "Resource kind: auto, job, or pod")
	fs.BoolVar(&jsonOut, "json", false, "Output structured JSON")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(reorderFlagsBeforeArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(a.Stderr, "rig cancel: usage: rig cancel <job|pod> [-n compute] [--kind auto|job|pod]")
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig cancel: %v\n", err)
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("name", fs.Arg(0)); err != nil {
		fmt.Fprintf(a.Stderr, "rig cancel: %v\n", err)
		return ExitUsageError
	}

	client := clientFactory(kubeconfig, kubeContext)
	res, err := client.Cancel(ctx, namespace, fs.Arg(0), kind)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig cancel: %v\n", err)
		return ExitError
	}

	if jsonOut {
		_ = writeJSON(a.Stdout, map[string]any{
			"ok":          true,
			"action":      "cancel",
			"kind":        res.Kind,
			"name":        res.Name,
			"namespace":   res.Namespace,
			"cascade":     "background",
			"propagation": "Background",
		})
		return ExitOK
	}

	fmt.Fprintf(a.Stdout, "cancelled %s/%s in namespace %s\n", strings.ToLower(res.Kind), res.Name, res.Namespace)
	return ExitOK
}

func (a *App) cmdWait(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig wait", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		timeoutStr  string
		jsonOut     bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Target namespace")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Target namespace")
	fs.StringVar(&timeoutStr, "timeout", "", "Maximum time to wait (e.g. 30m, 2h)")
	fs.BoolVar(&jsonOut, "json", false, "Output structured JSON summary")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(reorderFlagsBeforeArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(a.Stderr, "rig wait: usage: rig wait <job> [-n compute] [--timeout 30m] [--json]")
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig wait: %v\n", err)
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("name", fs.Arg(0)); err != nil {
		fmt.Fprintf(a.Stderr, "rig wait: %v\n", err)
		return ExitUsageError
	}

	var timeout time.Duration
	if timeoutStr != "" {
		d, err := spec.ParseDuration(timeoutStr)
		if err != nil {
			fmt.Fprintf(a.Stderr, "rig wait: invalid --timeout %q: %v\n", timeoutStr, err)
			return ExitUsageError
		}
		timeout = d
	}

	client := clientFactory(kubeconfig, kubeContext)
	return a.finishWait(ctx, client, namespace, fs.Arg(0), timeout, jsonOut)
}

func (a *App) finishWait(ctx context.Context, client *k8s.Client, namespace, name string, timeout time.Duration, jsonOut bool) int {
	res, err := client.WaitJob(ctx, namespace, name, timeout)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		if jsonOut {
			_ = writeJSON(a.Stdout, map[string]any{
				"ok":        false,
				"name":      name,
				"namespace": namespace,
				"phase":     "Error",
				"message":   err.Error(),
				"exitCode":  ExitError,
			})
		} else {
			fmt.Fprintf(a.Stderr, "rig wait: %v\n", err)
		}
		return ExitError
	}

	if jsonOut {
		_ = writeJSON(a.Stdout, res)
	} else {
		detail := res.Reason
		if res.Message != "" {
			if detail != "" {
				detail += ": " + res.Message
			} else {
				detail = res.Message
			}
		}
		if detail != "" {
			fmt.Fprintf(a.Stdout, "job/%s (%s): %s (exit=%d) - %s\n", res.Name, res.Namespace, res.Phase, res.ExitCode, detail)
		} else {
			fmt.Fprintf(a.Stdout, "job/%s (%s): %s (exit=%d)\n", res.Name, res.Namespace, res.Phase, res.ExitCode)
		}
	}

	if res.ExitCode != 0 {
		return res.ExitCode
	}
	if !res.OK {
		return ExitError
	}
	return ExitOK
}

func (a *App) renderDryRun(obj any, mode string) int {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "yaml":
		out, err := spec.MarshalYAML(obj)
		if err != nil {
			fmt.Fprintf(a.Stderr, "rig: marshal yaml: %v\n", err)
			return ExitError
		}
		_, _ = a.Stdout.Write(out)
		return ExitOK
	case "json":
		if err := writeJSON(a.Stdout, obj); err != nil {
			fmt.Fprintf(a.Stderr, "rig: marshal json: %v\n", err)
			return ExitError
		}
		return ExitOK
	default:
		fmt.Fprintf(a.Stderr, "rig: invalid --dry-run %q (allowed: yaml, json)\n", mode)
		return ExitUsageError
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// reorderFlagsBeforeArgs moves flag arguments ahead of positional arguments
// (stopping at "--") so users can write either `rig logs -f my-job` or
// `rig logs my-job -f`.
func reorderFlagsBeforeArgs(fs *flag.FlagSet, args []string) []string {
	var flagsPart, posPart, afterDoubleDash []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			afterDoubleDash = args[i:]
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flagsPart = append(flagsPart, arg)
			if !strings.Contains(arg, "=") {
				name := strings.TrimLeft(arg, "-")
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							i++
							flagsPart = append(flagsPart, args[i])
						}
					}
				}
			}
			continue
		}
		posPart = append(posPart, arg)
	}
	out := make([]string, 0, len(args))
	out = append(out, flagsPart...)
	out = append(out, posPart...)
	out = append(out, afterDoubleDash...)
	return out
}
