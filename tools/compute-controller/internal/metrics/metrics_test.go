package metrics

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRegistryRenderAndProbes(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	reg := NewRegistry(true)
	if reg.staleThreshold != 90*time.Second {
		t.Fatalf("default staleThreshold = %s, want 90s", reg.staleThreshold)
	}
	reg.SetNowFunc(func() time.Time { return now })
	reg.SetStaleThreshold(90 * time.Second)

	// Before first reconcile: /healthz ok, /readyz 503.
	hRec := httptest.NewRecorder()
	reg.HealthHandler().ServeHTTP(hRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hRec.Code != http.StatusOK {
		t.Fatalf("/healthz before first reconcile = %d, want 200", hRec.Code)
	}
	rRec := httptest.NewRecorder()
	reg.HealthHandler().ServeHTTP(rRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before first reconcile = %d, want 503", rRec.Code)
	}

	reg.RecordReconcile(now, 1, []PhaseInfo{
		{Namespace: "compute", Name: "res-1", Mode: "glm-off", Phase: "Active"},
	}, true)
	reg.IncTransition("glm-off", "Pending", "Draining")
	reg.AddHandoffHeld("Muse-Glimmer-1.5", 2)
	reg.AddHandoffHeld("Muse-Glimmer-1.5", -1)
	reg.IncHandoffRequest("GLM-5.3-Flash", "refuse", "refused")
	reg.SetPreflightStatus("memguard_spark-1", true)
	reg.SetPreflightStatus("inference_metrics_glm", false)

	// /readyz should now be 200.
	rRec = httptest.NewRecorder()
	reg.HealthHandler().ServeHTTP(rRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rRec.Code != http.StatusOK {
		t.Fatalf("/readyz after reconcile = %d, want 200", rRec.Code)
	}

	// Transient reconcile error must increment error counter WITHOUT knocking /readyz off Service endpoints.
	now = now.Add(5 * time.Second)
	reg.RecordReconcileError(now, errors.New("temporary apiserver blip"))
	rRec = httptest.NewRecorder()
	reg.HealthHandler().ServeHTTP(rRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rRec.Code != http.StatusOK {
		t.Fatalf("/readyz after transient reconcile error = %d, want 200", rRec.Code)
	}

	// TouchHeartbeat keeps /healthz alive across long-running probes.
	now = now.Add(60 * time.Second)
	reg.TouchHeartbeat(now)
	now = now.Add(45 * time.Second)
	hRec = httptest.NewRecorder()
	reg.HealthHandler().ServeHTTP(hRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hRec.Code != http.StatusOK {
		t.Fatalf("/healthz after TouchHeartbeat = %d, want 200", hRec.Code)
	}

	mRec := httptest.NewRecorder()
	reg.MetricsHandler().ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if mRec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", mRec.Code)
	}
	body := mRec.Body.String()
	for _, want := range []string{
		"compute_controller_active_reservations 1",
		`compute_controller_phase_info{namespace="compute",name="res-1",mode="glm-off",phase="Active"} 1`,
		`compute_controller_transitions_total{mode="glm-off",from="Pending",to="Draining"} 1`,
		"compute_controller_restoration_blocked 1",
		`compute_controller_handoff_held_requests{model="Muse-Glimmer-1.5"} 1`,
		`compute_controller_handoff_requests_total{model="GLM-5.3-Flash",mode="refuse",outcome="refused"} 1`,
		"compute_controller_dry_run 1",
		"compute_controller_reconcile_errors_total 1",
		`compute_controller_preflight_ok{check="memguard_spark-1"} 1`,
		`compute_controller_preflight_ok{check="inference_metrics_glm"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\nfull output:\n%s", want, body)
		}
	}

	// Advancing past staleThreshold (90s) should fail both /healthz and /readyz.
	now = now.Add(95 * time.Second)
	hRec = httptest.NewRecorder()
	reg.HealthHandler().ServeHTTP(hRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/healthz stale = %d, want 503", hRec.Code)
	}
	rRec = httptest.NewRecorder()
	reg.HealthHandler().ServeHTTP(rRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz stale = %d, want 503", rRec.Code)
	}
}
