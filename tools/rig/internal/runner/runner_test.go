package runner

import (
	"errors"
	"testing"
)

func TestErrorClassifiers_IgnoreCommandArguments(t *testing.T) {
	err := &ExecError{
		Args:   []string{"get", "job", "-n", "compute", "--", "notfound-410-gone-timeout"},
		Stderr: `Error from server (Forbidden): jobs.batch "notfound-410-gone-timeout" is forbidden`,
		Err:    errors.New("exit status 1"),
	}

	// Note: stderr itself still contains the quoted job name from the API server,
	// so test a stderr that does NOT contain those tokens while args DO.
	forbiddenOnly := &ExecError{
		Args:   []string{"get", "job", "-n", "compute", "--", "notfound-410-gone-connection-reset"},
		Stderr: `Error from server (Forbidden): User "system:anonymous" cannot get resource "jobs"`,
		Err:    errors.New("exit status 1"),
	}
	if IsNotFound(forbiddenOnly) {
		t.Errorf("IsNotFound must not match command args: %v", forbiddenOnly)
	}
	if IsWatchExpired(forbiddenOnly) {
		t.Errorf("IsWatchExpired must not match command args: %v", forbiddenOnly)
	}
	if IsTransient(forbiddenOnly) {
		t.Errorf("IsTransient must not match command args: %v", forbiddenOnly)
	}

	// Even when the resource name appears in stderr, Forbidden is not transient.
	if IsTransient(err) {
		t.Errorf("IsTransient must return false for Forbidden errors: %v", err)
	}

	// Genuine server errors in stderr are classified accurately.
	notFoundErr := &ExecError{
		Args:   []string{"get", "job", "--", "demo"},
		Stderr: `Error from server (NotFound): jobs.batch "demo" not found`,
		Err:    errors.New("exit status 1"),
	}
	if !IsNotFound(notFoundErr) {
		t.Errorf("expected IsNotFound=true for %v", notFoundErr)
	}
	if IsWatchExpired(notFoundErr) || IsTransient(notFoundErr) {
		t.Errorf("NotFound must not be treated as watch expired or transient")
	}

	expiredErr := &ExecError{
		Args:   []string{"get", "job", "--watch", "--", "demo"},
		Stderr: `Error from server (Expired): too old resource version: 123 (410 Gone)`,
		Err:    errors.New("exit status 1"),
	}
	if !IsWatchExpired(expiredErr) || !IsTransient(expiredErr) {
		t.Errorf("expected 410 Expired to be watch expired & transient: %v", expiredErr)
	}

	transientErr := &ExecError{
		Args:   []string{"get", "job", "--watch", "--", "demo"},
		Stderr: `Unable to connect to the server: read tcp: connection reset by peer`,
		Err:    errors.New("exit status 1"),
	}
	if !IsTransient(transientErr) {
		t.Errorf("expected connection reset to be transient: %v", transientErr)
	}
}
