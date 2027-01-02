package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/k8s"
	"github.com/kelchm/home-lab/tools/rig/internal/spec"
	"github.com/kelchm/home-lab/tools/rig/internal/status"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	if s == nil {
		return ""
	}
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

// dryRunFlag supports bare `--dry-run` (boolean) as well as `--dry-run=yaml`,
// `--dry-run=json`, `--dry-run=true`, and `--dry-run=false`.
type dryRunFlag struct {
	enabled bool
	format  string
}

func (d *dryRunFlag) String() string {
	if !d.enabled {
		return ""
	}
	if d.format != "" {
		return d.format
	}
	return "true"
}

func (d *dryRunFlag) IsBoolFlag() bool { return true }

func (d *dryRunFlag) Set(val string) error {
	v := strings.ToLower(strings.TrimSpace(val))
	switch v {
	case "", "true", "1":
		d.enabled = true
		d.format = ""
		return nil
	case "false", "0":
		d.enabled = false
		d.format = ""
		return nil
	case "yaml", "json":
		d.enabled = true
		d.format = v
		return nil
	default:
		return fmt.Errorf("invalid --dry-run %q (allowed: true, false, yaml, json)", val)
	}
}

func (a *App) cmdReserve(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	if len(args) == 0 {
		a.printReserveUsage()
		return ExitUsageError
	}
	switch args[0] {
	case "-h", "--help", "help":
		a.printReserveUsage()
		return ExitOK
	case "create":
		return a.cmdReserveCreate(ctx, args[1:], clientFactory)
	case "list", "ls":
		return a.cmdReserveList(ctx, args[1:], clientFactory)
	case "release", "delete":
		return a.cmdReserveRelease(ctx, args[1:], clientFactory)
	case "wait":
		return a.cmdReserveWait(ctx, args[1:], clientFactory)
	default:
		fmt.Fprintf(a.Stderr, "rig reserve: unknown subcommand %q\n\n", args[0])
		a.printReserveUsage()
		return ExitUsageError
	}
}

func (a *App) warnNonDefaultReservationNamespace(cmd, namespace string) {
	if namespace != "" && namespace != spec.DefaultNamespace {
		fmt.Fprintf(a.Stderr, "%s: warning: namespace %q differs from %q; compute-controller reconciles ComputeReservations in %q only\n",
			cmd, namespace, spec.DefaultNamespace, spec.DefaultNamespace)
	}
}

func (a *App) printReserveUsage() {
	fmt.Fprint(a.Stdout, `rig reserve - manage ComputeReservation leases (compute.home.kelch.io/v1alpha1)

Usage:
  rig reserve <subcommand> [flags]

Subcommands:
  create   Compile and create a ComputeReservation lease
  list     List ComputeReservation objects in a namespace
  release  Request ComputeReservation deletion (--cascade=background --wait=false)
  wait     Event-driven watch until Active (or --for restored/completed/deleted)
`)
}

func (a *App) cmdReserveCreate(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig reserve create", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		mode                   string
		targets                stringSliceFlag
		ttl                    string
		drainTimeout           string
		reason                 string
		holder                 string
		allowUnqualifiedShrink bool
		name                   string
		namespace              string
		waitFlag               bool
		waitTimeout            string
		dryRun                 dryRunFlag
		jsonOut                bool
		kubeconfig             string
		kubeContext            string
	)

	fs.StringVar(&mode, "mode", "", "Reservation mode: quiet, glimmer-off, glm-shrink, or glm-off (required)")
	fs.Var(&targets, "target", "Target Spark node(s): spark-1, spark-2, or spark-1,spark-2 (repeatable)")
	fs.StringVar(&ttl, "ttl", spec.DefaultReservationTTL, "Reservation TTL Go duration (1m..8h, default 2h)")
	fs.StringVar(&drainTimeout, "drain-timeout", spec.DefaultReservationDrainTimeout, "Graceful drain timeout Go duration (10s..10m, default 120s)")
	fs.StringVar(&reason, "reason", "", "Reason for reservation (required, <= 256 chars)")
	fs.StringVar(&holder, "holder", "", "Reservation holder identifier (<= 128 chars, defaults to $USER or rig)")
	fs.BoolVar(&allowUnqualifiedShrink, "allow-unqualified-shrink", false, "Explicitly opt in to unqualified 1-Spark glm-shrink mode")
	fs.StringVar(&name, "name", "", "Reservation name (DNS-1123 label; auto-generated if omitted)")
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Target namespace (default compute)")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Target namespace (default compute)")
	fs.BoolVar(&waitFlag, "wait", false, "Wait for reservation to reach Active via streaming watch")
	fs.StringVar(&waitTimeout, "wait-timeout", spec.DefaultReservationWaitTimeout, "Maximum time to wait when --wait is set (default 10m)")
	fs.Var(&dryRun, "dry-run", "Render manifest without submitting (default yaml, or json with --json / --dry-run=json)")
	fs.BoolVar(&jsonOut, "json", false, "Output structured JSON")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(reorderFlagsBeforeArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.Stderr, "rig reserve create: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return ExitUsageError
	}

	waitTimeoutDur, err := spec.ParseDuration(waitTimeout)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve create: invalid --wait-timeout %q: %v\n", waitTimeout, err)
		return ExitUsageError
	}

	nowFn := a.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	res, err := spec.CompileComputeReservation(spec.ReserveSpec{
		Name:                   name,
		Namespace:              namespace,
		Mode:                   mode,
		Targets:                []string(targets),
		TTL:                    ttl,
		DrainTimeout:           drainTimeout,
		Reason:                 reason,
		Holder:                 holder,
		AllowUnqualifiedShrink: allowUnqualifiedShrink,
	}, nowFn())
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve create: %v\n", err)
		return ExitUsageError
	}

	if res.Spec.Mode == spec.ReservationModeGLMShrink {
		fmt.Fprintln(a.Stderr, "rig reserve create: warning: glm-shrink (1-Spark standby GLM) is not yet hardware-qualified")
	}
	a.warnNonDefaultReservationNamespace("rig reserve create", res.Metadata.Namespace)

	if dryRun.enabled {
		format := dryRun.format
		if format == "" {
			if jsonOut {
				format = "json"
			} else {
				format = "yaml"
			}
		}
		return a.renderDryRun(res, format)
	}

	payload, err := json.Marshal(res)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve create: marshal manifest: %v\n", err)
		return ExitError
	}

	client := clientFactory(kubeconfig, kubeContext)
	if err := client.Create(ctx, payload); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve create: submit reservation: %v\n", err)
		return ExitError
	}

	if waitFlag {
		return a.finishReserveWait(ctx, client, res.Metadata.Namespace, res.Metadata.Name, k8s.WaitReservationForActive, waitTimeoutDur, jsonOut)
	}

	if jsonOut {
		_ = writeJSON(a.Stdout, map[string]any{
			"ok":           true,
			"action":       "reserve-create",
			"kind":         res.Kind,
			"name":         res.Metadata.Name,
			"namespace":    res.Metadata.Namespace,
			"mode":         res.Spec.Mode,
			"targets":      res.Spec.Targets,
			"ttl":          res.Spec.TTL,
			"drainTimeout": res.Spec.DrainTimeout,
			"holder":       res.Spec.Holder,
			"reason":       res.Spec.Reason,
		})
		return ExitOK
	}

	fmt.Fprintf(a.Stdout, "created computereservation/%s in namespace %s (mode=%s targets=%s ttl=%s holder=%s)\n",
		res.Metadata.Name,
		res.Metadata.Namespace,
		res.Spec.Mode,
		strings.Join(res.Spec.Targets, ","),
		res.Spec.TTL,
		res.Spec.Holder,
	)
	return ExitOK
}

func (a *App) cmdReserveList(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig reserve list", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		jsonOut     bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Target namespace (default compute)")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Target namespace (default compute)")
	fs.BoolVar(&jsonOut, "json", false, "Output structured JSON")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	fs.StringVar(&kubeContext, "kube-context", "", "Kubeconfig context")

	if err := fs.Parse(reorderFlagsBeforeArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsageError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.Stderr, "rig reserve list: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve list: %v\n", err)
		return ExitUsageError
	}
	a.warnNonDefaultReservationNamespace("rig reserve list", namespace)

	client := clientFactory(kubeconfig, kubeContext)
	items, crdInstalled, err := client.ListReservations(ctx, namespace)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve list: %v\n", err)
		return ExitError
	}

	nowFn := a.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	summaries, activeCount := status.SummarizeReservations(items, nowFn())
	pendingCount := status.CountPendingReservations(summaries)

	if jsonOut {
		if err := writeJSON(a.Stdout, map[string]any{
			"namespace":           namespace,
			"crdInstalled":        crdInstalled,
			"activeReservations":  activeCount,
			"pendingReservations": pendingCount,
			"items":               summaries,
		}); err != nil {
			fmt.Fprintf(a.Stderr, "rig reserve list: encode json: %v\n", err)
			return ExitError
		}
		return ExitOK
	}

	if !crdInstalled {
		fmt.Fprintf(a.Stdout, "ComputeReservation CRD (%s) is not installed on this cluster.\n", spec.ComputeReservationAPIVersion)
		return ExitOK
	}
	if len(summaries) == 0 {
		fmt.Fprintf(a.Stdout, "No compute reservations in namespace %s.\n", namespace)
		return ExitOK
	}
	if err := status.RenderReservationsTable(a.Stdout, summaries); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve list: render table: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func (a *App) cmdReserveRelease(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig reserve release", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		jsonOut     bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Target namespace (default compute)")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Target namespace (default compute)")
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
		fmt.Fprintln(a.Stderr, "rig reserve release: usage: rig reserve release <name> [-n compute] [--json]")
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve release: %v\n", err)
		return ExitUsageError
	}
	name := fs.Arg(0)
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve release: %v\n", err)
		return ExitUsageError
	}
	a.warnNonDefaultReservationNamespace("rig reserve release", namespace)

	client := clientFactory(kubeconfig, kubeContext)
	if err := client.ReleaseReservation(ctx, namespace, name); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve release: %v\n", err)
		return ExitError
	}

	if jsonOut {
		_ = writeJSON(a.Stdout, map[string]any{
			"ok":          true,
			"action":      "reserve-release",
			"status":      "release-requested",
			"kind":        spec.ComputeReservationKind,
			"name":        name,
			"namespace":   namespace,
			"cascade":     "background",
			"propagation": "Background",
			"wait":        false,
		})
		return ExitOK
	}

	waitHint := fmt.Sprintf("rig reserve wait %s --for restored", name)
	if namespace != spec.DefaultNamespace {
		waitHint = fmt.Sprintf("rig reserve wait %s -n %s --for restored", name, namespace)
	}
	fmt.Fprintf(a.Stdout, "release requested for computereservation/%s in namespace %s (run `%s` to wait for inference restoration)\n", name, namespace, waitHint)
	return ExitOK
}

func (a *App) cmdReserveWait(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig reserve wait", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		timeoutStr  string
		waitFor     string
		jsonOut     bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Target namespace (default compute)")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Target namespace (default compute)")
	fs.StringVar(&timeoutStr, "timeout", spec.DefaultReservationWaitTimeout, "Maximum time to wait (default 10m)")
	fs.StringVar(&waitFor, "for", k8s.WaitReservationForActive, "Target state: active, restored, completed, or deleted")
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
		fmt.Fprintln(a.Stderr, "rig reserve wait: usage: rig reserve wait <name> [-n compute] [--for active|restored] [--timeout 10m] [--json]")
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve wait: %v\n", err)
		return ExitUsageError
	}
	name := fs.Arg(0)
	if err := spec.ValidateDNSLabel("name", name); err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve wait: %v\n", err)
		return ExitUsageError
	}
	target, err := k8s.NormalizeReservationWaitTarget(waitFor)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig reserve wait: %v\n", err)
		return ExitUsageError
	}

	var timeout time.Duration
	if timeoutStr != "" {
		d, err := spec.ParseDuration(timeoutStr)
		if err != nil {
			fmt.Fprintf(a.Stderr, "rig reserve wait: invalid --timeout %q: %v\n", timeoutStr, err)
			return ExitUsageError
		}
		timeout = d
	}
	a.warnNonDefaultReservationNamespace("rig reserve wait", namespace)

	client := clientFactory(kubeconfig, kubeContext)
	return a.finishReserveWait(ctx, client, namespace, name, target, timeout, jsonOut)
}

func (a *App) finishReserveWait(ctx context.Context, client *k8s.Client, namespace, name, waitFor string, timeout time.Duration, jsonOut bool) int {
	res, err := client.WaitReservation(ctx, namespace, name, waitFor, timeout)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		if jsonOut {
			_ = writeJSON(a.Stdout, map[string]any{
				"ok":        false,
				"name":      name,
				"namespace": namespace,
				"phase":     "Error",
				"waitFor":   waitFor,
				"message":   err.Error(),
				"exitCode":  ExitError,
			})
		} else {
			fmt.Fprintf(a.Stderr, "rig reserve wait: %v\n", err)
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
			fmt.Fprintf(a.Stdout, "computereservation/%s (%s): %s - %s\n", res.Name, res.Namespace, res.Phase, detail)
		} else {
			fmt.Fprintf(a.Stdout, "computereservation/%s (%s): %s\n", res.Name, res.Namespace, res.Phase)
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
