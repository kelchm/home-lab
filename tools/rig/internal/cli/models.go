package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/k8s"
	"github.com/kelchm/home-lab/tools/rig/internal/spec"
	"github.com/kelchm/home-lab/tools/rig/internal/status"
)

func (a *App) cmdModels(ctx context.Context, args []string, clientFactory func(string, string) *k8s.Client) int {
	fs := flag.NewFlagSet("rig models", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		namespace   string
		jsonOut     bool
		kubeconfig  string
		kubeContext string
	)
	fs.StringVar(&namespace, "n", spec.DefaultNamespace, "Reservation namespace (default compute)")
	fs.StringVar(&namespace, "namespace", spec.DefaultNamespace, "Reservation namespace (default compute)")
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
		fmt.Fprintf(a.Stderr, "rig models: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return ExitUsageError
	}
	if err := spec.ValidateDNSLabel("namespace", namespace); err != nil {
		fmt.Fprintf(a.Stderr, "rig models: %v\n", err)
		return ExitUsageError
	}
	a.warnNonDefaultReservationNamespace("rig models", namespace)

	client := clientFactory(kubeconfig, kubeContext)
	snap, err := client.SnapshotModels(ctx, namespace)
	if err != nil {
		fmt.Fprintf(a.Stderr, "rig models: %v\n", err)
		return ExitError
	}

	nowFn := a.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	rep := status.BuildModels(snap, nowFn())
	if jsonOut {
		if err := rep.RenderJSON(a.Stdout); err != nil {
			fmt.Fprintf(a.Stderr, "rig models: encode json: %v\n", err)
			return ExitError
		}
		return ExitOK
	}
	if err := rep.RenderTable(a.Stdout); err != nil {
		fmt.Fprintf(a.Stderr, "rig models: render table: %v\n", err)
		return ExitError
	}
	return ExitOK
}
