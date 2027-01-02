package metrics

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/mem"
)

func TestMetricsHealthzAndReadyzEndpoints(t *testing.T) {
	reg := NewRegistry()
	now := time.Unix(1800000000, 500_000_000)
	current := now
	reg.nowFn = func() time.Time { return current }

	handler := reg.Handler()

	// Before any tick, both /healthz and /readyz return 503.
	checkStatus := func(path string, wantCode int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("%s = %d %q, want %d", path, rec.Code, strings.TrimSpace(rec.Body.String()), wantCode)
		}
		return rec.Body.String()
	}

	checkStatus("/healthz", http.StatusServiceUnavailable)
	checkStatus("/readyz", http.StatusServiceUnavailable)

	// After a healthy tick with unsynced cache: /healthz=200, /readyz=503.
	snap := mem.Snapshot{
		MemTotalBytes:       128 << 30,
		MemAvailableBytes:   8 << 30,
		ParkedBytes:         2 << 30,
		EffectiveAvailBytes: 10 << 30,
		PSI: mem.MemoryPSI{
			Some: mem.PSIStat{Avg10: 3.5},
			Full: mem.PSIStat{Avg10: 1.25},
		},
	}
	reg.RecordTick(now, snap, false, 0)
	if body := strings.TrimSpace(checkStatus("/healthz", http.StatusOK)); body != "ok" {
		t.Fatalf("/healthz body = %q, want ok", body)
	}
	checkStatus("/readyz", http.StatusServiceUnavailable)

	// Once pod cache syncs: both /healthz and /readyz return 200.
	reg.RecordTick(now, snap, true, 7)
	reg.IncShed("dry_run", "soft", "compute-batch")
	reg.IncShed("dry_run", "soft", "compute-batch")
	checkStatus("/healthz", http.StatusOK)
	checkStatus("/readyz", http.StatusOK)

	// Check /metrics content.
	body := checkStatus("/metrics", http.StatusOK)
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

	// If last tick becomes stale (> 5s), both /healthz and /readyz return 503.
	current = now.Add(6 * time.Second)
	checkStatus("/healthz", http.StatusServiceUnavailable)
	checkStatus("/readyz", http.StatusServiceUnavailable)

	// Fresh tick restores 200, then memory read error triggers 503 again.
	reg.RecordTick(current, snap, true, 7)
	checkStatus("/healthz", http.StatusOK)
	checkStatus("/readyz", http.StatusOK)

	reg.RecordTickError(current.Add(250*time.Millisecond), errors.New("read /proc/meminfo failed"))
	checkStatus("/healthz", http.StatusServiceUnavailable)
	checkStatus("/readyz", http.StatusServiceUnavailable)
}
