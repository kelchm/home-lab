package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/guard"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/k8s"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/mem"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/metrics"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/procscan"
)

var version = "dev"

func main() {
	var (
		showVersion              bool
		dryRun                   bool
		interval                 time.Duration
		softThresholdGiB         float64
		softSustain              time.Duration
		softMaxPriority          int
		hardThresholdGiB         float64
		hardSustain              time.Duration
		protectedPriority        int
		protectedPriorityClasses string
		protectedNamespaces      string
		softCooldown             time.Duration
		hardCooldown             time.Duration
		procRoot                 string
		cgroupRoot               string
		metricsAddr              string
		nodeName                 string
		mlock                    bool
		realtime                 bool
		schedPriority            int
	)

	flag.BoolVar(&showVersion, "version", false, "Print version and exit.")
	flag.BoolVar(&dryRun, "dry-run", true, "Log WOULD_SHED decisions without sending any signals.")
	flag.DurationVar(&interval, "interval", 250*time.Millisecond, "Memory sampling interval.")
	flag.Float64Var(&softThresholdGiB, "soft-threshold-gib", 10.0, "Tier 1 (soft/SIGTERM) EffectiveAvail threshold in GiB.")
	flag.DurationVar(&softSustain, "soft-sustain", 1*time.Second, "Tier 1 sustain duration before shedding.")
	flag.IntVar(&softMaxPriority, "soft-max-priority", policy.DefaultSoftMaxPriority, "Tier 1 sheds pods strictly below this priority.")
	flag.Float64Var(&hardThresholdGiB, "hard-threshold-gib", 6.0, "Tier 2 (hard/SIGKILL) EffectiveAvail threshold in GiB.")
	flag.DurationVar(&hardSustain, "hard-sustain", 500*time.Millisecond, "Tier 2 sustain duration before escalating to SIGKILL.")
	flag.IntVar(&protectedPriority, "protected-priority", policy.DefaultProtectedPriority, "Pods at or above this priority are never touched.")
	flag.StringVar(&protectedPriorityClasses, "protected-priority-classes", "system-node-critical,system-cluster-critical,inference-primary", "Comma-separated PriorityClass names that are never touched.")
	flag.StringVar(&protectedNamespaces, "protected-namespaces", "kube-system", "Comma-separated namespaces that are never touched.")
	flag.DurationVar(&softCooldown, "soft-cooldown", policy.DefaultSoftCooldown, "Minimum interval between Tier 1 sheds.")
	flag.DurationVar(&hardCooldown, "hard-cooldown", policy.DefaultHardCooldown, "Minimum interval between Tier 2 sheds.")
	flag.StringVar(&procRoot, "proc-root", "/proc", "Path to procfs root.")
	flag.StringVar(&cgroupRoot, "cgroup-root", "/host/sys/fs/cgroup/kubepods", "Path to kubepods cgroup v2 directory.")
	flag.StringVar(&metricsAddr, "metrics-addr", ":9464", "Listen address for /metrics and /healthz.")
	flag.StringVar(&nodeName, "node-name", os.Getenv("NODE_NAME"), "Local Kubernetes node name (defaults to NODE_NAME).")
	flag.BoolVar(&mlock, "mlock", true, "Attempt mlockall(MCL_CURRENT|MCL_FUTURE) on Linux.")
	flag.BoolVar(&realtime, "realtime", true, "Attempt best-effort SCHED_FIFO priority on Linux.")
	flag.IntVar(&schedPriority, "sched-priority", 50, "SCHED_FIFO priority (1-99) when --realtime is enabled.")
	flag.Parse()

	if showVersion {
		fmt.Printf("spark-memguard %s\n", version)
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	if cgroupRoot == "/host/sys/fs/cgroup/kubepods" {
		if _, err := os.Stat(cgroupRoot); errors.Is(err, os.ErrNotExist) {
			cgroupRoot = "/sys/fs/cgroup/kubepods"
		}
	}

	hardening := guard.ApplyHardening(mlock, realtime, schedPriority)
	if hardening.MlockErr != nil {
		logger.Warn("mlockall unavailable, continuing unlocked", "error", hardening.MlockErr.Error())
	}
	if hardening.RealtimeErr != nil {
		logger.Warn("SCHED_FIFO unavailable, continuing with default scheduler", "error", hardening.RealtimeErr.Error())
	}

	const gib = float64(1 << 30)
	policyCfg := policy.DefaultConfig()
	policyCfg.SoftThresholdBytes = uint64(softThresholdGiB * gib)
	policyCfg.SoftSustain = softSustain
	policyCfg.SoftMaxPriority = int32(softMaxPriority)
	policyCfg.HardThresholdBytes = uint64(hardThresholdGiB * gib)
	policyCfg.HardSustain = hardSustain
	policyCfg.ProtectedPriority = int32(protectedPriority)
	policyCfg.SoftCooldown = softCooldown
	policyCfg.HardCooldown = hardCooldown
	policyCfg.ProtectedPriorityClasses = policy.ParseCSVSet(protectedPriorityClasses)
	policyCfg.ProtectedNamespaces = policy.ParseCSVSet(protectedNamespaces)
	policyCfg.SelfUID = os.Getenv("POD_UID")
	policyCfg.SelfNamespace = os.Getenv("POD_NAMESPACE")
	policyCfg.SelfName = os.Getenv("POD_NAME")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	podCache := k8s.NewCache()
	watcher, err := k8s.NewInClusterWatcher(nodeName, podCache, logger)
	if err != nil {
		logger.Error("failed to initialize in-cluster Kubernetes watcher", "error", err.Error())
		os.Exit(1)
	}
	go watcher.Run(ctx)

	reg := metrics.NewRegistry()
	httpSrv := &http.Server{
		Addr:              metricsAddr,
		Handler:           reg.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics server failed", "addr", metricsAddr, "error", err.Error())
		}
	}()

	logger.Info("spark-memguard starting",
		"version", version,
		"node", nodeName,
		"dry_run", dryRun,
		"interval", interval.String(),
		"soft_threshold_gib", softThresholdGiB,
		"soft_sustain", softSustain.String(),
		"hard_threshold_gib", hardThresholdGiB,
		"hard_sustain", hardSustain.String(),
		"cgroup_root", cgroupRoot,
		"metrics_addr", metricsAddr,
		"mlock_applied", hardening.MlockApplied,
		"realtime_applied", hardening.RealtimeApplied,
	)

	g := guard.New(
		guard.Config{
			Interval: interval,
			DryRun:   dryRun,
		},
		mem.NewReader(procRoot, 0),
		procscan.NewScanner(procRoot, cgroupRoot, os.Getpid()),
		podCache,
		policy.NewEvaluator(policyCfg),
		guard.OSSignaller{},
		reg,
		logger,
	)

	g.Run(ctx)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	logger.Info("spark-memguard stopped")
}
