package guard

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/k8s"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/mem"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/metrics"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/procscan"
)

type sentSignal struct {
	pid    int
	podUID string
	sig    policy.Signal
}

type fakeSignaller struct {
	mu   sync.Mutex
	sent []sentSignal
}

func (f *fakeSignaller) Send(pid int, expectedPodUID string, sig policy.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentSignal{pid: pid, podUID: expectedPodUID, sig: sig})
	return nil
}

func (f *fakeSignaller) calls() []sentSignal {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sentSignal, len(f.sent))
	copy(out, f.sent)
	return out
}

func writeSyntheticNode(t *testing.T, procRoot, cgRoot string, memAvailKiB uint64, parkedPages64K uint64, batchUID string) {
	t.Helper()
	meminfo := fmt.Sprintf("MemTotal: 134217728 kB\nMemFree: 1048576 kB\nMemAvailable: %d kB\n", memAvailKiB)
	if err := os.WriteFile(filepath.Join(procRoot, "meminfo"), []byte(meminfo), 0o600); err != nil {
		t.Fatal(err)
	}
	zoneinfo := fmt.Sprintf("Node 0, zone Normal\n  pagesets\n    cpu: 0\n      count: %d\n      high_min: 1024\n      high_max: 65536\n  node_unreclaimable: 0\n", parkedPages64K)
	if err := os.WriteFile(filepath.Join(procRoot, "zoneinfo"), []byte(zoneinfo), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "pressure"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "pressure", "memory"), []byte("some avg10=1.0 avg60=0.5 avg300=0.1 total=100\nfull avg10=0.2 avg60=0.1 avg300=0.0 total=20\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pod cgroup: 4 GiB WorkingSet
	podCG := filepath.Join(cgRoot, "burstable", "pod"+batchUID)
	if err := os.MkdirAll(podCG, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(podCG, "memory.current"), []byte(strconv.FormatUint(4<<30, 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(podCG, "memory.stat"), []byte("inactive_file 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pause PID 7001 + workload PID 7002
	addProc := func(pid int, cmdline, comm string, rssKiB uint64) {
		pdir := filepath.Join(procRoot, strconv.Itoa(pid))
		if err := os.MkdirAll(filepath.Join(pdir, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cgroup"), []byte("0::/kubepods/burstable/pod"+batchUID+"/c\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(cmdline), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "comm"), []byte(comm), 0o600); err != nil {
			t.Fatal(err)
		}
		status := fmt.Sprintf("Name:\t%sVmRSS:\t%d kB\n", comm, rssKiB)
		if err := os.WriteFile(filepath.Join(pdir, "status"), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	addProc(7001, "/pause\x00", "pause\n", 512)
	addProc(7002, "/usr/bin/buildkitd\x00", "buildkitd\n", 524288)
}

func TestGuardDryRunSendsZeroSignalsAndRecordsMetricsAndLogs(t *testing.T) {
	procRoot := t.TempDir()
	cgRoot := t.TempDir()
	batchUID := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	// 8 GiB MemAvailable + 0 parked = 8 GiB EffectiveAvail (< 10 GiB soft threshold).
	writeSyntheticNode(t, procRoot, cgRoot, 8*1024*1024, 0, batchUID)

	cache := k8s.NewCache()
	cache.ReplaceAll([]k8s.PodInfo{
		{
			UID:               batchUID,
			Name:              "spark-builder-0",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          policy.PriorityComputeBatch,
			CreationTimestamp: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC),
		},
	})

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	sig := &fakeSignaller{}
	reg := metrics.NewRegistry()

	g := New(
		Config{Interval: 250 * time.Millisecond, DryRun: true},
		mem.NewReader(procRoot, 65536),
		procscan.NewScanner(procRoot, cgRoot, 99999),
		cache,
		policy.NewEvaluator(policy.DefaultConfig()),
		sig,
		reg,
		logger,
	)

	t0 := time.Date(2027, 1, 2, 0, 1, 0, 0, time.UTC)
	for _, offset := range []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond, 750 * time.Millisecond, 1000 * time.Millisecond} {
		if _, err := g.Tick(t0.Add(offset)); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
	}

	if got := sig.calls(); len(got) != 0 {
		t.Fatalf("dry-run sent signals: %+v, want 0", got)
	}
	if got := reg.ShedCount("dry_run", "soft", "compute-batch"); got != 1 {
		t.Fatalf("shed count = %d, want 1", got)
	}
	if !strings.Contains(logBuf.String(), `"event":"WOULD_SHED"`) {
		t.Fatalf("expected WOULD_SHED JSON log entry, got:\n%s", logBuf.String())
	}
}

func TestGuardEnforceSignalsOnlyContainerPIDsNeverPausePID(t *testing.T) {
	procRoot := t.TempDir()
	cgRoot := t.TempDir()
	batchUID := "cccccccc-cccc-cccc-cccc-cccccccccccc"

	// 5 GiB EffectiveAvail (< 6 GiB hard threshold).
	writeSyntheticNode(t, procRoot, cgRoot, 5*1024*1024, 0, batchUID)

	cache := k8s.NewCache()
	cache.ReplaceAll([]k8s.PodInfo{
		{
			UID:               batchUID,
			Name:              "batch-worker",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          policy.PriorityComputeBatch,
			CreationTimestamp: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC),
		},
	})

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	sig := &fakeSignaller{}
	reg := metrics.NewRegistry()

	g := New(
		Config{Interval: 250 * time.Millisecond, DryRun: false},
		mem.NewReader(procRoot, 65536),
		procscan.NewScanner(procRoot, cgRoot, 99999),
		cache,
		policy.NewEvaluator(policy.DefaultConfig()),
		sig,
		reg,
		logger,
	)

	t0 := time.Date(2027, 1, 2, 0, 2, 0, 0, time.UTC)
	if _, err := g.Tick(t0); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Tick(t0.Add(250 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	res, err := g.Tick(t0.Add(500 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if res.SignalsSent != 1 {
		t.Fatalf("SignalsSent = %d, want 1", res.SignalsSent)
	}

	calls := sig.calls()
	if len(calls) != 1 || calls[0].pid != 7002 || calls[0].podUID != batchUID || calls[0].sig != policy.SignalKill {
		t.Fatalf("signals = %+v, want [{pid:7002 podUID:%s sig:SIGKILL}]", calls, batchUID)
	}
	if got := reg.ShedCount("enforce", "hard", "compute-batch"); got != 1 {
		t.Fatalf("enforce hard shed count = %d, want 1", got)
	}
	if !strings.Contains(logBuf.String(), `"event":"SHED"`) {
		t.Fatalf("expected SHED JSON log entry, got:\n%s", logBuf.String())
	}
}

func TestGuardSkipsProcScanAboveScanThreshold(t *testing.T) {
	procRoot := t.TempDir()
	cgRoot := t.TempDir()
	batchUID := "dddddddd-dddd-dddd-dddd-dddddddddddd"

	// 24 GiB EffectiveAvail (>= 16 GiB scan threshold) -> skip /proc scan.
	writeSyntheticNode(t, procRoot, cgRoot, 24*1024*1024, 0, batchUID)

	cache := k8s.NewCache()
	cache.ReplaceAll([]k8s.PodInfo{
		{
			UID:               batchUID,
			Name:              "batch-worker",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          policy.PriorityComputeBatch,
		},
	})

	g := New(
		Config{Interval: 250 * time.Millisecond, DryRun: true, ScanThresholdBytes: 16 << 30},
		mem.NewReader(procRoot, 65536),
		procscan.NewScanner(procRoot, cgRoot, 99999),
		cache,
		policy.NewEvaluator(policy.DefaultConfig()),
		&fakeSignaller{},
		metrics.NewRegistry(),
		slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)),
	)

	res, err := g.Tick(time.Date(2027, 1, 2, 0, 3, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Tick failed: %v", err)
	}
	if !res.ScanSkipped {
		t.Fatal("expected ScanSkipped = true when EffectiveAvail >= 16 GiB")
	}
}

func TestGuardEnforcementRefusesShedWhenGLMUnmigrated(t *testing.T) {
	procRoot := t.TempDir()
	cgRoot := t.TempDir()
	batchUID := "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	glmUID := "ffffffff-ffff-ffff-ffff-ffffffffffff"

	// 5 GiB EffectiveAvail (< 6 GiB hard threshold).
	writeSyntheticNode(t, procRoot, cgRoot, 5*1024*1024, 0, batchUID)

	cache := k8s.NewCache()
	cache.ReplaceAll([]k8s.PodInfo{
		{
			UID:               glmUID,
			Name:              "glm-53-flash-rank-0",
			Namespace:         "inference",
			Labels:            map[string]string{policy.InferenceModelLabelKey: policy.PrimaryInferenceModelValue},
			PriorityClassName: "", // unmigrated!
			Priority:          0,
			Phase:             "Running",
		},
		{
			UID:               batchUID,
			Name:              "batch-worker",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          policy.PriorityComputeBatch,
			Phase:             "Running",
		},
	})

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	sig := &fakeSignaller{}
	reg := metrics.NewRegistry()

	g := New(
		Config{Interval: 250 * time.Millisecond, DryRun: false},
		mem.NewReader(procRoot, 65536),
		procscan.NewScanner(procRoot, cgRoot, 99999),
		cache,
		policy.NewEvaluator(policy.DefaultConfig()),
		sig,
		reg,
		logger,
	)

	t0 := time.Date(2027, 1, 2, 0, 4, 0, 0, time.UTC)
	_, _ = g.Tick(t0)
	res, err := g.Tick(t0.Add(600 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if !res.SafetyBlocked {
		t.Fatal("expected SafetyBlocked = true when GLM-5.3-Flash lacks inference-primary")
	}
	if got := sig.calls(); len(got) != 0 {
		t.Fatalf("safety block must send 0 signals, got %+v", got)
	}
	if !strings.Contains(logBuf.String(), `"event":"ENFORCEMENT_SAFETY_BLOCK"`) {
		t.Fatalf("expected ENFORCEMENT_SAFETY_BLOCK error log, got:\n%s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), `"event":"SHED_BLOCKED_UNMIGRATED_PRIMARY"`) {
		t.Fatalf("expected SHED_BLOCKED_UNMIGRATED_PRIMARY error log, got:\n%s", logBuf.String())
	}
}

func TestGuardMemReadErrorFailsHealthz(t *testing.T) {
	emptyProc := t.TempDir()
	reg := metrics.NewRegistry()
	g := New(
		Config{Interval: 250 * time.Millisecond, DryRun: true},
		mem.NewReader(emptyProc, 65536),
		procscan.NewScanner(emptyProc, t.TempDir(), 99999),
		k8s.NewCache(),
		policy.NewEvaluator(policy.DefaultConfig()),
		&fakeSignaller{},
		reg,
		slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)),
	)

	if _, err := g.Tick(time.Now()); err == nil {
		t.Fatal("expected error reading missing /proc/meminfo")
	}

	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/healthz after mem read error = %d, want 503", rec.Code)
	}
}
