package guard

import (
	"context"
	"log/slog"
	"time"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/k8s"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/mem"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/metrics"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/procscan"
)

// Signaller delivers a POSIX signal to a container PID.
type Signaller interface {
	Send(pid int, sig policy.Signal) error
}

// Config configures the Guard runtime loop.
type Config struct {
	Interval time.Duration
	DryRun   bool
}

// TickResult captures the observable outcome of a single Guard tick.
type TickResult struct {
	Snapshot    mem.Snapshot
	Decision    policy.Decision
	SignalsSent int
	SignalErrs  int
	CacheSynced bool
}

// Guard coordinates memory sensing, local process/cgroup inspection, cached
// Pod metadata, tiered policy evaluation, signalling, and Prometheus metrics.
type Guard struct {
	cfg       Config
	memReader *mem.Reader
	scanner   *procscan.Scanner
	podCache  *k8s.Cache
	evaluator *policy.Evaluator
	signaller Signaller
	metrics   *metrics.Registry
	logger    *slog.Logger
	nowFn     func() time.Time
}

// New constructs a Guard with all dependencies wired.
func New(
	cfg Config,
	memReader *mem.Reader,
	scanner *procscan.Scanner,
	podCache *k8s.Cache,
	evaluator *policy.Evaluator,
	signaller Signaller,
	reg *metrics.Registry,
	logger *slog.Logger,
) *Guard {
	if cfg.Interval <= 0 {
		cfg.Interval = 250 * time.Millisecond
	}
	if signaller == nil {
		signaller = OSSignaller{}
	}
	if reg == nil {
		reg = metrics.NewRegistry()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Guard{
		cfg:       cfg,
		memReader: memReader,
		scanner:   scanner,
		podCache:  podCache,
		evaluator: evaluator,
		signaller: signaller,
		metrics:   reg,
		logger:    logger,
		nowFn:     time.Now,
	}
}

// Run executes the memory-guard loop at cfg.Interval until ctx is canceled.
func (g *Guard) Run(ctx context.Context) {
	ticker := time.NewTicker(g.cfg.Interval)
	defer ticker.Stop()

	_, _ = g.Tick(g.nowFn())

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			_, _ = g.Tick(now)
		}
	}
}

// Tick performs one non-blocking memory sensing and policy evaluation cycle.
func (g *Guard) Tick(now time.Time) (TickResult, error) {
	var res TickResult

	snap, err := g.memReader.Read()
	if err != nil {
		g.logger.Error("read memory snapshot failed", "error", err.Error())
		return res, err
	}
	res.Snapshot = snap

	pods, synced := g.podCache.Snapshot()
	res.CacheSynced = synced
	g.metrics.RecordTick(now, snap, synced, len(pods))

	if !synced {
		return res, nil
	}

	scanRes := g.scanner.Scan()
	candidates := buildCandidates(pods, scanRes)
	decision := g.evaluator.Evaluate(now, snap.EffectiveAvailBytes, scanRes.TotalKubepodsWorkingSet, candidates)
	res.Decision = decision

	if decision.NoEligibleVictim {
		g.logger.Warn("memory pressure sustained with no eligible victim",
			"tier", string(decision.Tier),
			"effective_available_bytes", snap.EffectiveAvailBytes,
			"mem_available_bytes", snap.MemAvailableBytes,
			"parked_bytes", snap.ParkedBytes,
			"psi_some_avg10", snap.PSI.Some.Avg10,
			"psi_full_avg10", snap.PSI.Full.Avg10,
		)
		return res, nil
	}

	if !decision.Action {
		return res, nil
	}

	mode := "enforce"
	event := "SHED"
	if g.cfg.DryRun {
		mode = "dry_run"
		event = "WOULD_SHED"
	}

	priorityClass := decision.Victim.PriorityClassName
	if priorityClass == "" {
		priorityClass = "default"
	}
	g.metrics.IncShed(mode, string(decision.Tier), priorityClass)

	if !g.cfg.DryRun {
		for _, pid := range decision.Victim.ContainerPIDs {
			if sigErr := g.signaller.Send(pid, decision.Signal); sigErr != nil {
				res.SignalErrs++
				g.logger.Error("send signal failed",
					"pid", pid,
					"signal", string(decision.Signal),
					"victim_namespace", decision.Victim.Namespace,
					"victim_pod", decision.Victim.Name,
					"error", sigErr.Error(),
				)
			} else {
				res.SignalsSent++
			}
		}
	}

	g.logger.Warn("shedding decision",
		"event", event,
		"mode", mode,
		"tier", string(decision.Tier),
		"signal", string(decision.Signal),
		"victim_namespace", decision.Victim.Namespace,
		"victim_pod", decision.Victim.Name,
		"victim_uid", decision.Victim.UID,
		"priority_class", priorityClass,
		"priority", decision.Victim.Priority,
		"working_set_bytes", decision.Victim.WorkingSetBytes,
		"has_gpu", decision.Victim.HasGPU,
		"uncharged_gpu_pressure", decision.UnchargedGPUPressure,
		"avail_drop_bytes", decision.AvailDropBytes,
		"kubepods_ws_rise_bytes", decision.KubepodsWSRiseBytes,
		"target_pids", decision.Victim.ContainerPIDs,
		"skipped_pause_pids", decision.Victim.PausePIDs,
		"signals_sent", res.SignalsSent,
		"signal_errors", res.SignalErrs,
		"effective_available_bytes", snap.EffectiveAvailBytes,
		"mem_available_bytes", snap.MemAvailableBytes,
		"parked_bytes", snap.ParkedBytes,
		"psi_some_avg10", snap.PSI.Some.Avg10,
		"psi_full_avg10", snap.PSI.Full.Avg10,
		"ranked_candidates", summarizeRanked(decision.Ranked),
	)

	return res, nil
}

func buildCandidates(pods map[string]k8s.PodInfo, scan procscan.ScanResult) []policy.Candidate {
	candidates := make([]policy.Candidate, 0, len(pods))
	for uid, info := range pods {
		ps, ok := scan.Pods[uid]
		if !ok {
			continue
		}
		candidates = append(candidates, policy.Candidate{
			UID:                info.UID,
			Name:               info.Name,
			Namespace:          info.Namespace,
			PriorityClassName:  info.PriorityClassName,
			Priority:           info.Priority,
			CreationTimestamp:  info.CreationTimestamp,
			WorkingSetBytes:    ps.WorkingSetBytes,
			MemoryRequestBytes: info.MemoryRequestBytes,
			HasGPU:             ps.HasGPU,
			ContainerPIDs:      ps.ContainerPIDs,
			PausePIDs:          ps.PausePIDs,
		})
	}
	return candidates
}

type rankedSummary struct {
	Namespace       string `json:"namespace"`
	Pod             string `json:"pod"`
	PriorityClass   string `json:"priority_class"`
	Priority        int32  `json:"priority"`
	HasGPU          bool   `json:"has_gpu"`
	WorkingSetBytes uint64 `json:"working_set_bytes"`
}

func summarizeRanked(ranked []policy.Candidate) []rankedSummary {
	limit := min(len(ranked), 5)
	out := make([]rankedSummary, 0, limit)
	for i := 0; i < limit; i++ {
		c := ranked[i]
		pc := c.PriorityClassName
		if pc == "" {
			pc = "default"
		}
		out = append(out, rankedSummary{
			Namespace:       c.Namespace,
			Pod:             c.Name,
			PriorityClass:   pc,
			Priority:        c.Priority,
			HasGPU:          c.HasGPU,
			WorkingSetBytes: c.WorkingSetBytes,
		})
	}
	return out
}
