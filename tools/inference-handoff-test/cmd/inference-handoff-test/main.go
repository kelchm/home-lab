package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kelchm/home-lab/tools/inference-handoff-test/internal/harness"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func run(args []string, stdout, stderr io.Writer, lookupEnv func(string) (string, bool)) int {
	fs := flag.NewFlagSet("inference-handoff-test", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		modeFlag                 = fs.String("mode", string(harness.ModeOffline), "Execution mode: offline or live")
		scenarioFlag             = fs.String("scenario", "all", "Scenario name, comma-separated list, or 'all'")
		jsonFlag                 = fs.Bool("json", false, "Emit machine-readable JSON report to stdout")
		baseURLFlag              = fs.String("base-url", "https://ai.home.kelch.io/v1", "Gateway /v1 base URL (used in --mode live)")
		modelFlag                = fs.String("model", "GLM-5.3-Flash", "Target model ID")
		timeoutFlag              = fs.Duration("timeout", 30*time.Second, "Per-scenario timeout")
		apiKeyEnvFlag            = fs.String("api-key-env", "INFERENCE_API_KEY", "Environment variable holding the API key for --mode live (never logged)")
		clientFlag               = fs.String("client", "", "Optional client profile override: pi, claude-code, codex, or hermes")
		wakeHoldFlag             = fs.Duration("wake-hold", 150*time.Millisecond, "Simulated Glimmer 0->1 wake hold duration in --mode offline")
		shrinkHold               = fs.Duration("shrink-hold", 250*time.Millisecond, "Simulated GLM TP2<->1-Spark shrink hold duration in --mode offline")
		fastFailOnReservedFlag   = fs.Bool("fast-fail-on-reserved", false, "Enable synthetic fast-fail on 503 model_reserved instead of measured client retry counts")
		liveExpectRefusalFlag    = fs.Bool("live-expect-refusal", false, "In --mode live, run extended-refusal-503 and require an actual first-response 503 + Retry-After + model_reserved")
		liveExpectTransitionFlag = fs.Bool("live-expect-transition", false, "In --mode live, run transition/cancel scenarios and require observed single-attempt pre-header hold latency, 503 recovery, or pre-response cancel")
		liveMinHoldFlag          = fs.Duration("live-min-hold", time.Second, "Minimum single-attempt pre-header hold duration (and pre-cancel wait) required by --live-expect-transition")
		listFlag                 = fs.Bool("list-scenarios", false, "Print available scenario names and exit")
	)

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *listFlag {
		for _, name := range harness.AllScenarioNames() {
			_, _ = fmt.Fprintln(stdout, name)
		}
		return 0
	}

	mode := harness.Mode(strings.ToLower(strings.TrimSpace(*modeFlag)))
	if mode != harness.ModeOffline && mode != harness.ModeLive {
		_, _ = fmt.Fprintf(stderr, "error: invalid --mode %q (expected offline or live)\n", *modeFlag)
		return 2
	}

	scenarios, err := harness.ResolveScenarios(*scenarioFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	cfg := harness.DefaultConfig()
	cfg.Mode = mode
	cfg.Model = *modelFlag
	cfg.Timeout = *timeoutFlag
	cfg.ClientOverride = *clientFlag
	cfg.WakeHoldDuration = *wakeHoldFlag
	cfg.ShrinkHoldDuration = *shrinkHold
	cfg.FastFailOnReserved = *fastFailOnReservedFlag
	cfg.LiveExpectRefusal = *liveExpectRefusalFlag
	cfg.LiveExpectTransition = *liveExpectTransitionFlag
	cfg.LiveMinHold = *liveMinHoldFlag

	if mode == harness.ModeLive {
		validatedURL, err := harness.ValidateBaseURL(*baseURLFlag)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
			return 2
		}
		cfg.BaseURL = validatedURL

		envName := strings.TrimSpace(*apiKeyEnvFlag)
		if envName == "" {
			_, _ = fmt.Fprintln(stderr, "error: --api-key-env must not be empty in --mode live")
			return 2
		}
		key, ok := lookupEnv(envName)
		if !ok || strings.TrimSpace(key) == "" {
			_, _ = fmt.Fprintf(stderr, "error: environment variable %s is unset or empty (required for --mode live)\n", envName)
			return 2
		}
		// Trim only surrounding whitespace; never log or print this value.
		cfg.APIKey = strings.TrimSpace(key)
		cfg.BackoffScale = 1.0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := harness.Run(ctx, cfg, scenarios)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if *jsonFlag {
		encoded, err := report.FormatJSON()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error formatting JSON report: %v\n", err)
			return 1
		}
		_, _ = stdout.Write(encoded)
	} else {
		_, _ = io.WriteString(stdout, report.FormatText())
	}

	if !report.Passed {
		return 1
	}
	return 0
}
