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
	"strings"
	"syscall"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/handoff"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/k8s"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/metrics"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/reconciler"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

var version = "0.1.1"

func main() {
	var (
		showVersion          bool
		dryRun               bool
		namespace            string
		inferenceNS          string
		glimmerDeployment    string
		glmLWS               string
		residualQueue        string
		exclusiveQueue       string
		reconcileInterval    time.Duration
		releaseTimeout       time.Duration
		metricsAddr          string
		handoffAddr          string
		healthAddr           string
		holdTTL              time.Duration
		glimmerHoldTTL       time.Duration
		glmBaseURL           string
		glimmerBaseURL       string
		glmAPIKeyFile        string
		glimmerAPIKeyFile    string
		memguardEndpoints    string
		memguardPort         int
		memguardMaxStaleness time.Duration
	)

	flag.BoolVar(&showVersion, "version", false, "Print version and exit.")
	flag.BoolVar(&dryRun, "dry-run", true, "Observe and log planned transitions without mutating Kubernetes or gateway state.")
	flag.StringVar(&namespace, "namespace", "compute", "Namespace watched for ComputeReservation objects.")
	flag.StringVar(&inferenceNS, "inference-namespace", "inference", "Namespace containing inference Deployment and LeaderWorkerSet workloads.")
	flag.StringVar(&glimmerDeployment, "glimmer-deployment", "glimmer15-mia", "Deployment name for Muse-Glimmer-1.5.")
	flag.StringVar(&glmLWS, "glm-lws", "glm53-native-tp2", "LeaderWorkerSet name for GLM-5.3-Flash TP2.")
	flag.StringVar(&residualQueue, "residual-queue", "spark-residual", "Kueue ClusterQueue name for residual Spark jobs.")
	flag.StringVar(&exclusiveQueue, "exclusive-queue", "spark-exclusive", "Kueue ClusterQueue name for exclusive Spark jobs.")
	flag.DurationVar(&reconcileInterval, "reconcile-interval", 5*time.Second, "Reconciliation loop interval.")
	flag.DurationVar(&releaseTimeout, "release-timeout", reconciler.DefaultReleaseTimeout, "Maximum wait in VerifyingRelease before automatically routing through Restoring.")
	flag.StringVar(&metricsAddr, "metrics-addr", ":9465", "Listen address for Prometheus /metrics.")
	flag.StringVar(&handoffAddr, "handoff-addr", ":8081", "Listen address for embedded Transition Holder / Refusal Responder.")
	flag.StringVar(&healthAddr, "health-addr", ":8082", "Listen address for /healthz and /readyz.")
	flag.DurationVar(&holdTTL, "handoff-hold-ttl", 60*time.Second, "Default maximum hold duration for embedded Transition Holder.")
	flag.DurationVar(&glimmerHoldTTL, "glimmer-hold-ttl", 45*time.Second, "Hold duration used during glimmer-off transitions.")
	flag.StringVar(&glmBaseURL, "glm-base-url", "http://tensorfold.inference.svc.cluster.local:8888", "Internal base URL for GLM-5.3-Flash.")
	flag.StringVar(&glimmerBaseURL, "glimmer-base-url", "http://glimmer.inference.svc.cluster.local:8888", "Internal base URL for Muse-Glimmer-1.5.")
	flag.StringVar(&glmAPIKeyFile, "glm-api-key-file", "", "Optional path to Bearer token file for GLM /metrics and smoke tests.")
	flag.StringVar(&glimmerAPIKeyFile, "glimmer-api-key-file", "", "Optional path to Bearer token file for Glimmer /metrics and smoke tests.")
	flag.StringVar(&memguardEndpoints, "memguard-endpoints", "", "Optional comma-separated target=url overrides for spark-memguard metrics (e.g. spark-1=http://...:9464/metrics).")
	flag.IntVar(&memguardPort, "memguard-port", 9464, "Port used when scraping discovered spark-memguard pods.")
	flag.DurationVar(&memguardMaxStaleness, "memguard-max-staleness", k8s.DefaultMemguardMaxStaleness, "Maximum allowed age of spark_memguard_last_tick_timestamp_seconds samples.")
	flag.Parse()

	if showVersion {
		fmt.Printf("compute-controller %s\n", version)
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	k8sClient, err := k8s.NewInClusterClient()
	if err != nil {
		logger.Error("failed to initialize in-cluster Kubernetes client", "error", err.Error())
		os.Exit(1)
	}

	reg := metrics.NewRegistry(dryRun)
	reg.SetStaleThreshold(max(reconcileInterval*6, 90*time.Second))

	handoffSrv, err := handoff.NewServer(handoff.Config{
		Upstreams: map[string]string{
			types.ModelGLM:     glmBaseURL,
			types.ModelGlimmer: glimmerBaseURL,
		},
		MaxBodyBytes:          handoff.DefaultMaxBodyBytes,
		MaxTotalBufferedBytes: handoff.DefaultMaxTotalBufferedBytes,
		MaxConcurrentHeld:     handoff.DefaultMaxConcurrentHeld,
		DefaultHoldTTL:        holdTTL,
		Metrics:               reg,
		Logger:                logger,
	})
	if err != nil {
		logger.Error("failed to initialize embedded handoff server", "error", err.Error())
		os.Exit(1)
	}

	scraper := k8s.NewPrometheusScraper(k8s.ScraperConfig{
		ModelMetricsURLs: map[string]string{
			types.ModelGLM:     strings.TrimRight(glmBaseURL, "/") + "/metrics",
			types.ModelGlimmer: strings.TrimRight(glimmerBaseURL, "/") + "/metrics",
		},
		ModelAPIKeyFiles: map[string]string{
			types.ModelGLM:     glmAPIKeyFile,
			types.ModelGlimmer: glimmerAPIKeyFile,
		},
		MemguardURLs:         parseKeyValueCSV(memguardEndpoints),
		MemguardPort:         memguardPort,
		MemguardMaxStaleness: memguardMaxStaleness,
		Discoverer:           k8sClient,
	})

	probe := k8s.NewHTTPSmokeProbe(k8s.SmokeProbeConfig{
		BaseURLs: map[string]string{
			types.ModelGLM:     glmBaseURL,
			types.ModelGlimmer: glimmerBaseURL,
		},
		APIKeyFiles: map[string]string{
			types.ModelGLM:     glmAPIKeyFile,
			types.ModelGlimmer: glimmerAPIKeyFile,
		},
		Timeout: k8s.DefaultSmokeProbeTimeout,
	})

	rec := reconciler.New(
		reconciler.Config{
			Namespace:          namespace,
			InferenceNamespace: inferenceNS,
			BorrowerNamespaces: []string{"compute", "build-jobs"},
			GlimmerDeployment:  glimmerDeployment,
			GLMLWS:             glmLWS,
			ResidualQueue:      residualQueue,
			ExclusiveQueue:     exclusiveQueue,
			DryRun:             dryRun,
			GlimmerHoldTTL:     glimmerHoldTTL,
			ReleaseTimeout:     releaseTimeout,
		},
		k8sClient,
		scraper,
		probe,
		handoffSrv,
		reg,
		reconciler.RealClock{},
		logger,
	)

	metricsHTTP := &http.Server{
		Addr:              metricsAddr,
		Handler:           reg.MetricsHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	healthHTTP := &http.Server{
		Addr:              healthAddr,
		Handler:           reg.HealthHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	handoffHTTP := &http.Server{
		Addr:              handoffAddr,
		Handler:           handoffSrv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	startServer := func(name string, srv *http.Server) {
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("HTTP server failed", "server", name, "addr", srv.Addr, "error", err.Error())
				stop()
			}
		}()
	}

	startServer("metrics", metricsHTTP)
	startServer("health", healthHTTP)
	startServer("handoff", handoffHTTP)

	logger.Info("compute-controller starting",
		"version", version,
		"dry_run", dryRun,
		"namespace", namespace,
		"inference_namespace", inferenceNS,
		"reconcile_interval", reconcileInterval.String(),
		"release_timeout", releaseTimeout.String(),
		"memguard_max_staleness", memguardMaxStaleness.String(),
		"metrics_addr", metricsAddr,
		"handoff_addr", handoffAddr,
		"health_addr", healthAddr,
	)

	rec.Run(ctx, reconcileInterval)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = handoffHTTP.Shutdown(shutdownCtx)
	_ = healthHTTP.Shutdown(shutdownCtx)
	_ = metricsHTTP.Shutdown(shutdownCtx)
	logger.Info("compute-controller stopped")
}

func parseKeyValueCSV(raw string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}
