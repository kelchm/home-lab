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
		return wrapExecErr(args, "", err)
	}
	return nil
}

// ExecError captures a failed kubectl invocation with command arguments kept
// separate from stderr/process error text so API error classifiers never match
// user-supplied resource names or flags in command arguments.
type ExecError struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *ExecError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg != "" {
		return fmt.Sprintf("kubectl %s: %s: %v", strings.Join(e.Args, " "), msg, e.Err)
	}
	return fmt.Sprintf("kubectl %s: %v", strings.Join(e.Args, " "), e.Err)
}

func (e *ExecError) Unwrap() error {
	return e.Err
}

func wrapExecErr(args []string, stderr string, err error) error {
	return &ExecError{
		Args:   append([]string(nil), args...),
		Stderr: strings.TrimSpace(stderr),
		Err:    err,
	}
}

func errorClassificationText(err error) string {
	if err == nil {
		return ""
	}
	var execErr *ExecError
	if errors.As(err, &execErr) {
		var parts []string
		if s := strings.TrimSpace(execErr.Stderr); s != "" {
			parts = append(parts, s)
		}
		if execErr.Err != nil {
			parts = append(parts, execErr.Err.Error())
		}
		return strings.ToLower(strings.Join(parts, "\n"))
	}
	return strings.ToLower(err.Error())
}

// IsCRDNotInstalled reports whether a kubectl error indicates the requested
// API resource or CRD is not installed on the cluster.
func IsCRDNotInstalled(err error) bool {
	if err == nil {
		return false
	}
	if IsForbidden(err) {
		return false
	}
	s := errorClassificationText(err)
	return strings.Contains(s, "doesn't have a resource type") ||
		strings.Contains(s, "no matches for kind") ||
		strings.Contains(s, "could not find the requested resource")
}

// IsNotFound reports whether a kubectl error indicates a missing object or CRD.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if IsForbidden(err) {
		return false
	}
	if IsCRDNotInstalled(err) {
		return true
	}
	s := errorClassificationText(err)
	return strings.Contains(s, "notfound") ||
		strings.Contains(s, "not found")
}

// IsForbidden reports whether a kubectl/API error indicates an authorization
// or authentication rejection (403 Forbidden / 401 Unauthorized).
func IsForbidden(err error) bool {
	if err == nil {
		return false
	}
	s := errorClassificationText(err)
	return strings.Contains(s, "error from server (forbidden)") ||
		strings.Contains(s, "error from server (unauthorized)") ||
		strings.Contains(s, " is forbidden") ||
		strings.Contains(s, "forbidden:") ||
		strings.Contains(s, "(unauthorized)") ||
		strings.Contains(s, "unauthorized:") ||
		strings.Contains(s, "403 forbidden") ||
		strings.Contains(s, "401 unauthorized") ||
		strings.Contains(s, "the server has asked for the client to provide credentials")
}

// IsWatchExpired reports whether an API error indicates an expired watch
// stream (EOF, 410 Gone, or too-old resourceVersion).
func IsWatchExpired(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if IsForbidden(err) || IsNotFound(err) {
		return false
	}
	s := errorClassificationText(err)
	return strings.Contains(s, "too old resource version") ||
		strings.Contains(s, "the resourceversion for the provided watch is too old") ||
		strings.Contains(s, "error from server (expired)") ||
		strings.Contains(s, "error from server (gone)") ||
		strings.Contains(s, "410 gone") ||
		strings.Contains(s, "http 410") ||
		strings.Contains(s, "status 410") ||
		strings.Contains(s, "status code 410") ||
		strings.Contains(s, "unexpected eof") ||
		strings.Contains(s, "response body closed")
}

// IsTransient reports whether a kubectl/API error is likely transient and safe
// to retry while watching a workload.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if IsForbidden(err) || IsNotFound(err) {
		return false
	}
	if IsWatchExpired(err) {
		return true
	}
	s := errorClassificationText(err)
	return strings.Contains(s, "connection refused") ||
		strings.Contains(s, "connection reset") ||
		strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "i/o timeout") ||
		strings.Contains(s, "tls handshake timeout") ||
		strings.Contains(s, "server is currently unable to handle the request") ||
		strings.Contains(s, "service unavailable") ||
		strings.Contains(s, "too many requests") ||
		strings.Contains(s, "internal server error") ||
		strings.Contains(s, "bad gateway") ||
		strings.Contains(s, "gateway timeout") ||
		strings.Contains(s, "temporary failure") ||
		strings.Contains(s, "dial tcp") ||
		strings.Contains(s, "http2: client connection lost") ||
		strings.Contains(s, "stream error:") ||
		strings.Contains(s, "eof")
}
