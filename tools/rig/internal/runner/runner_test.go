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

func TestIsWatchExpired_StrictDiagnosticsAndForbiddenPrecedence(t *testing.T) {
	shouldExpire := []error{
		&ExecError{
			Args:   []string{"get", "job", "--watch", "--", "demo"},
			Stderr: `Error from server (Expired): too old resource version: 123 (456)`,
			Err:    errors.New("exit status 1"),
		},
		&ExecError{
			Args:   []string{"get", "job", "--watch", "--", "demo"},
			Stderr: `the resourceVersion for the provided watch is too old`,
			Err:    errors.New("exit status 1"),
		},
		&ExecError{
			Args:   []string{"get", "job", "--watch", "--", "demo"},
			Stderr: `Error from server (Gone): watch closed (410 Gone)`,
			Err:    errors.New("exit status 1"),
		},
		&ExecError{
			Args:   []string{"get", "job", "--watch", "--", "demo"},
			Stderr: `server returned HTTP 410`,
			Err:    errors.New("exit status 1"),
		},
	}
	for _, err := range shouldExpire {
		if !IsWatchExpired(err) {
			t.Errorf("expected IsWatchExpired=true for %v", err)
		}
		if IsForbidden(err) {
			t.Errorf("expected IsForbidden=false for %v", err)
		}
	}

	mustNotExpire := []struct {
		name          string
		err           error
		wantForbidden bool
	}{
		{
			name: "forbidden job named train-410",
			err: &ExecError{
				Args:   []string{"get", "job", "--watch", "--", "train-410"},
				Stderr: `Error from server (Forbidden): jobs.batch "train-410" is forbidden: User "alice" cannot watch resource "jobs"`,
				Err:    errors.New("exit status 1"),
			},
			wantForbidden: true,
		},
		{
			name: "bad request mentioning job named train-410",
			err: &ExecError{
				Args:   []string{"get", "job", "--watch", "--", "train-410"},
				Stderr: `Error from server (BadRequest): jobs.batch "train-410" is invalid`,
				Err:    errors.New("exit status 1"),
			},
		},
		{
			name: "bad request mentioning job named gone-job",
			err: &ExecError{
				Args:   []string{"get", "job", "--watch", "--", "gone-job"},
				Stderr: `Error from server (BadRequest): jobs.batch "gone-job" is invalid`,
				Err:    errors.New("exit status 1"),
			},
		},
		{
			name: "expired TLS certificate",
			err: &ExecError{
				Args:   []string{"get", "job", "--watch", "--", "demo"},
				Stderr: `Unable to connect to the server: tls: failed to verify certificate: x509: certificate has expired or is not yet valid`,
				Err:    errors.New("exit status 1"),
			},
		},
		{
			name: "unauthorized expired token",
			err: &ExecError{
				Args:   []string{"get", "job", "--watch", "--", "demo"},
				Stderr: `Error from server (Unauthorized): bearer token has expired`,
				Err:    errors.New("exit status 1"),
			},
			wantForbidden: true,
		},
	}
	for _, tc := range mustNotExpire {
		t.Run(tc.name, func(t *testing.T) {
			if IsForbidden(tc.err) != tc.wantForbidden {
				t.Errorf("IsForbidden(%v) = %v, want %v", tc.err, IsForbidden(tc.err), tc.wantForbidden)
			}
			if IsWatchExpired(tc.err) {
				t.Errorf("IsWatchExpired must be false for %v", tc.err)
			}
			if IsTransient(tc.err) {
				t.Errorf("IsTransient must be false for %v", tc.err)
			}
		})
	}
}

func TestIsCRDNotInstalled_DistinguishesMissingCRDFromObjectNotFound(t *testing.T) {
	crdMissing := []error{
		&ExecError{
			Args:   []string{"get", "computereservations.compute.home.kelch.io"},
			Stderr: `error: the server doesn't have a resource type "computereservations"`,
			Err:    errors.New("exit status 1"),
		},
		&ExecError{
			Args:   []string{"get", "computereservations.compute.home.kelch.io"},
			Stderr: `no matches for kind "ComputeReservation" in version "compute.home.kelch.io/v1alpha1"`,
			Err:    errors.New("exit status 1"),
		},
		&ExecError{
			Args:   []string{"get", "computereservations.compute.home.kelch.io"},
			Stderr: `Error from server (NotFound): the server could not find the requested resource`,
			Err:    errors.New("exit status 1"),
		},
	}
	for _, err := range crdMissing {
		if !IsCRDNotInstalled(err) {
			t.Errorf("expected IsCRDNotInstalled=true for %v", err)
		}
		if !IsNotFound(err) {
			t.Errorf("expected IsNotFound=true for %v", err)
		}
	}

	objNotFound := &ExecError{
		Args:   []string{"get", "computereservations.compute.home.kelch.io", "--", "res-demo"},
		Stderr: `Error from server (NotFound): computereservations.compute.home.kelch.io "res-demo" not found`,
		Err:    errors.New("exit status 1"),
	}
	if IsCRDNotInstalled(objNotFound) {
		t.Errorf("expected IsCRDNotInstalled=false for object NotFound: %v", objNotFound)
	}
	if !IsNotFound(objNotFound) {
		t.Errorf("expected IsNotFound=true for object NotFound: %v", objNotFound)
	}

	forbiddenWithNotFoundName := &ExecError{
		Args:   []string{"get", "computereservations.compute.home.kelch.io", "--", "not-found-res"},
		Stderr: `Error from server (Forbidden): computereservations.compute.home.kelch.io "not-found-res" is forbidden`,
		Err:    errors.New("exit status 1"),
	}
	if IsCRDNotInstalled(forbiddenWithNotFoundName) || IsNotFound(forbiddenWithNotFoundName) {
		t.Errorf("Forbidden must never classify as NotFound or CRDNotInstalled: %v", forbiddenWithNotFoundName)
	}
}
