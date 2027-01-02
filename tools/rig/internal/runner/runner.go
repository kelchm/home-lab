package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// Runner abstracts kubectl execution so all cluster operations can be tested
// cleanly offline without contacting a live cluster.
type Runner interface {
	// Run executes kubectl with the given arguments and optional stdin,
	// returning captured stdout and stderr.
	Run(ctx context.Context, stdin io.Reader, args ...string) (stdout []byte, stderr []byte, err error)

	// Stream executes kubectl and streams stdout/stderr incrementally to the
	// provided writers. Used for logs and event-driven watch streams.
	Stream(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error

	// Interactive executes kubectl attached directly to interactive streams
	// (such as kubectl attach -it).
	Interactive(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error
}

// ExecRunner invokes the local kubectl binary.
type ExecRunner struct {
	Binary     string
	Kubeconfig string
	Context    string
}

// NewExecRunner constructs an ExecRunner with optional kubeconfig and context overrides.
func NewExecRunner(kubeconfig, kubeContext string) *ExecRunner {
	return &ExecRunner{
		Binary:     "kubectl",
		Kubeconfig: kubeconfig,
		Context:    kubeContext,
	}
}

func (r *ExecRunner) fullArgs(args []string) []string {
	prefix := make([]string, 0, len(args)+4)
	if r.Kubeconfig != "" {
		prefix = append(prefix, "--kubeconfig", r.Kubeconfig)
	}
	if r.Context != "" {
		prefix = append(prefix, "--context", r.Context)
	}
	return append(prefix, args...)
}

func (r *ExecRunner) binary() string {
	if r.Binary != "" {
		return r.Binary
	}
	return "kubectl"
}

// Run executes kubectl and captures stdout and stderr.
func (r *ExecRunner) Run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, r.binary(), r.fullArgs(args)...)
	cmd.Stdin = stdin
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		return outBuf.Bytes(), errBuf.Bytes(), wrapExecErr(args, errBuf.String(), err)
	}
	return outBuf.Bytes(), errBuf.Bytes(), nil
}

// Stream executes kubectl and forwards stdout and stderr as data arrives.
func (r *ExecRunner) Stream(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, r.binary(), r.fullArgs(args)...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var errCapture bytes.Buffer
	if stderr != nil {
		cmd.Stderr = io.MultiWriter(stderr, &errCapture)
	} else {
		cmd.Stderr = &errCapture
	}
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ctx.Err()
		}
		return wrapExecErr(args, errCapture.String(), err)
	}
	return nil
}

// Interactive runs kubectl with stdin, stdout, and stderr attached directly.
func (r *ExecRunner) Interactive(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, r.binary(), r.fullArgs(args)...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ctx.Err()
		}
		return fmt.Errorf("kubectl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func wrapExecErr(args []string, stderr string, err error) error {
	msg := strings.TrimSpace(stderr)
	if msg != "" {
		return fmt.Errorf("kubectl %s: %s: %w", strings.Join(args, " "), msg, err)
	}
	return fmt.Errorf("kubectl %s: %w", strings.Join(args, " "), err)
}

// IsNotFound reports whether a kubectl error indicates a missing object or CRD.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "notfound") ||
		strings.Contains(s, "not found") ||
		strings.Contains(s, "doesn't have a resource type") ||
		strings.Contains(s, "no matches for kind") ||
		strings.Contains(s, "could not find the requested resource")
}
