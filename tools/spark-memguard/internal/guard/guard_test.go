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
	err  error
}

func (f *fakeSignaller) Send(pid int, expectedPodUID string, sig policy.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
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

func writeSyntheticPod(t *testing.T, procRoot, cgRoot, podUID string, wsBytes uint64, pausePID, workPID int, workCmd string) {
	t.Helper()
	podCG := filepath.Join(cgRoot, "burstable", "pod"+podUID)
	if err := os.MkdirAll(podCG, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(podCG, "memory.current"), []byte(strconv.FormatUint(wsBytes, 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(podCG, "memory.stat"), []byte("inactive_file 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	addProc := func(pid int, cmdline, comm string, rssKiB uint64) {
		pdir := filepath.Join(procRoot, strconv.Itoa(pid))
		if err := os.MkdirAll(filepath.Join(pdir, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cgroup"), []byte("0::/kubepods/burstable/pod"+podUID+"/c\n"), 0o600); err != nil {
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
	addProc(pausePID, "/pause\x00", "pause\n", 512)
	addProc(workPID, "/usr/bin/"+workCmd+"\x00", workCmd+"\n", 524288)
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

	// Pod cgroup: 4 GiB WorkingSet, Pause PID 7001 + workload PID 7002
	writeSyntheticPod(t, procRoot, cgRoot, batchUID, 4<<30, 7001, 7002, "buildkitd")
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

func TestGuardBlockedMigrationGateDoesNotRecordHistoryOrSkipBatchPod(t *testing.T) {
	procRoot := t.TempDir()
	cgRoot := t.TempDir()
	batchUID := "11111111-1111-1111-1111-111111111111"
	secondaryUID := "22222222-2222-2222-2222-222222222222"
	glmUID := "33333333-3333-3333-3333-333333333333"

	// 5 GiB EffectiveAvail (< 6 GiB hard threshold).
	writeSyntheticNode(t, procRoot, cgRoot, 5*1024*1024, 0, batchUID)
	writeSyntheticPod(t, procRoot, cgRoot, secondaryUID, 8<<30, 7003, 7004, "vllm")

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
		{
			UID:               secondaryUID,
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "inference-secondary",
			Priority:          policy.PriorityInferenceSecondary,
			Phase:             "Running",
		},
	})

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
		slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)),
	)

	t0 := time.Date(2027, 1, 2, 0, 5, 0, 0, time.UTC)
	if _, err := g.Tick(t0); err != nil {
		t.Fatal(err)
	}
	res, err := g.Tick(t0.Add(600 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if !res.SafetyBlocked || !res.Decision.Action || res.Decision.Victim.UID != batchUID {
		t.Fatalf("expected blocked decision targeting batch pod, got %+v", res)
	}

	// Continue ticking past HardKillWait (5s) while still blocked. Because no
	// signal was sent, history must NOT be recorded and the evaluator must NOT
	// enter WaitingForExit or skip past batch-worker to inference-secondary.
	for _, offset := range []time.Duration{2 * time.Second, 6 * time.Second, 7 * time.Second} {
		res, err = g.Tick(t0.Add(offset))
		if err != nil {
			t.Fatal(err)
		}
		if !res.SafetyBlocked {
			t.Fatalf("expected SafetyBlocked=true at %s", offset)
		}
		if res.Decision.WaitingForExit {
			t.Fatalf("blocked tick at %s must not record WaitingForExit, got %+v", offset, res.Decision)
		}
		if !res.Decision.Action || res.Decision.Victim.UID != batchUID {
			t.Fatalf("blocked tick at %s must keep selecting batch pod (%s), got %+v", offset, batchUID, res.Decision)
		}
	}
	if got := sig.calls(); len(got) != 0 {
		t.Fatalf("expected 0 signals while safety blocked, got %+v", got)
	}

	// Complete GLM migration to inference-primary. The first unblocked tick
	// MUST shed batch-worker (PID 7002), never glimmer-15 (PID 7004).
	cache.ReplaceAll([]k8s.PodInfo{
		{
			UID:               glmUID,
			Name:              "glm-53-flash-rank-0",
			Namespace:         "inference",
			Labels:            map[string]string{policy.InferenceModelLabelKey: policy.PrimaryInferenceModelValue},
			PriorityClassName: policy.InferencePrimaryClassName,
			Priority:          policy.PriorityInferencePrimary,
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
		{
			UID:               secondaryUID,
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "inference-secondary",
			Priority:          policy.PriorityInferenceSecondary,
			Phase:             "Running",
		},
	})

	res, err = g.Tick(t0.Add(7250 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if res.SafetyBlocked {
		t.Fatal("expected SafetyBlocked=false after GLM migration")
	}
	if res.SignalsSent != 1 {
		t.Fatalf("SignalsSent = %d, want 1", res.SignalsSent)
	}
	calls := sig.calls()
	if len(calls) != 1 || calls[0].pid != 7002 || calls[0].podUID != batchUID || calls[0].sig != policy.SignalKill {
		t.Fatalf("signals after unblocking = %+v, want SIGKILL on batch pod PID 7002", calls)
	}
	if got := reg.ShedCount("enforce", "hard", "compute-batch"); got != 1 {
		t.Fatalf("enforce hard shed count for compute-batch = %d, want 1", got)
	}
	if got := reg.ShedCount("enforce", "hard", "inference-secondary"); got != 0 {
		t.Fatalf("enforce hard shed count for inference-secondary = %d, want 0", got)
	}
}

func TestGuardUnsentSignalDoesNotCommitVictimHistory(t *testing.T) {
	procRoot := t.TempDir()
	cgRoot := t.TempDir()
	batchUID := "44444444-4444-4444-4444-444444444444"
	secondaryUID := "55555555-5555-5555-5555-555555555555"

	writeSyntheticNode(t, procRoot, cgRoot, 5*1024*1024, 0, batchUID)
	writeSyntheticPod(t, procRoot, cgRoot, secondaryUID, 8<<30, 7003, 7004, "vllm")

	cache := k8s.NewCache()
	cache.ReplaceAll([]k8s.PodInfo{
		{
			UID:               batchUID,
			Name:              "batch-worker",
			Namespace:         "build",
			PriorityClassName: "compute-batch",
			Priority:          policy.PriorityComputeBatch,
			Phase:             "Running",
		},
		{
			UID:               secondaryUID,
			Name:              "glimmer-15",
			Namespace:         "inference",
			PriorityClassName: "inference-secondary",
			Priority:          policy.PriorityInferenceSecondary,
			Phase:             "Running",
		},
	})

	sig := &fakeSignaller{err: fmt.Errorf("transient signal error")}
	reg := metrics.NewRegistry()

	g := New(
		Config{Interval: 250 * time.Millisecond, DryRun: false},
		mem.NewReader(procRoot, 65536),
		procscan.NewScanner(procRoot, cgRoot, 99999),
		cache,
		policy.NewEvaluator(policy.DefaultConfig()),
		sig,
		reg,
		slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)),
	)

	t0 := time.Date(2027, 1, 2, 0, 6, 0, 0, time.UTC)
	_, _ = g.Tick(t0)
	res, err := g.Tick(t0.Add(600 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if res.SignalsSent != 0 || res.SignalErrs != 1 {
		t.Fatalf("expected SignalsSent=0 SignalErrs=1, got %+v", res)
	}
	if got := reg.ShedCount("enforce", "hard", "compute-batch"); got != 0 {
		t.Fatalf("failed signal must not increment shed metric, got %d", got)
	}

	// Next tick after HardKillWait when signal delivery recovers must retry
	// batch-worker instead of skipping to inference-secondary.
	sig.err = nil
	res, err = g.Tick(t0.Add(6 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if res.SignalsSent != 1 {
		t.Fatalf("SignalsSent = %d, want 1", res.SignalsSent)
	}
	calls := sig.calls()
	if len(calls) != 1 || calls[0].podUID != batchUID {
		t.Fatalf("expected retry on batch pod %s, got %+v", batchUID, calls)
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
