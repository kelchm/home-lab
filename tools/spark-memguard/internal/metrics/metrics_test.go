package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/mem"
)

func TestMetricsAndHealthzEndpoints(t *testing.T) {
	reg := NewRegistry()
	now := time.Unix(1800000000, 500_000_000)
	reg.RecordTick(now, mem.Snapshot{
		MemTotalBytes:       128 << 30,
		MemAvailableBytes:   8 << 30,
		ParkedBytes:         2 << 30,
		EffectiveAvailBytes: 10 << 30,
		PSI: mem.MemoryPSI{
			Some: mem.PSIStat{Avg10: 3.5},
			Full: mem.PSIStat{Avg10: 1.25},
		},
	}, true, 7)
	reg.IncShed("dry_run", "soft", "compute-batch")
	reg.IncShed("dry_run", "soft", "compute-batch")

	handler := reg.Handler()

	// Check /healthz
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRec := httptest.NewRecorder()
	handler.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK || strings.TrimSpace(healthRec.Body.String()) != "ok" {
		t.Fatalf("/healthz = %d %q, want 200 ok", healthRec.Code, healthRec.Body.String())
	}

	// Check /metrics
	metReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metRec := httptest.NewRecorder()
	handler.ServeHTTP(metRec, metReq)
	if metRec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", metRec.Code)
	}
	body := metRec.Body.String()
	wantLines := []string{
		"spark_memguard_effective_available_bytes 10737418240",
		"spark_memguard_mem_available_bytes 8589934592",
		"spark_memguard_parked_bytes 2147483648",
		`spark_memguard_shed_total{mode="dry_run",tier="soft",priority_class="compute-batch"} 2`,
		"spark_memguard_last_tick_timestamp_seconds 1800000000.500",
		"spark_memguard_pod_cache_synced 1",
		"spark_memguard_pod_cache_entries 7",
	}
	for _, want := range wantLines {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q\nfull body:\n%s", want, body)
		}
	}
}
