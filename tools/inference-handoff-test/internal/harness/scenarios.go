package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Scenario names supported by the CLI and Go test suite.
const (
	ScenarioHealthyStreamOpenAI    = "healthy-stream-openai"
	ScenarioHealthyStreamAnthropic = "healthy-stream-anthropic"
	ScenarioBrief503RetryAfter     = "brief-503-retry-after"
	ScenarioExtendedRefusal503     = "extended-refusal-503"
	ScenarioPreHeaderDrop          = "pre-header-drop"
	ScenarioMidSSECut              = "mid-sse-cut"
	ScenarioClientCancelDuringHold = "client-cancel-during-hold"
	ScenarioTransitionHoldWake     = "transition-hold-wake"
	ScenarioTransitionHoldShrink   = "transition-hold-shrink"
	ScenarioInFlightDrainBarrier   = "in-flight-drain-barrier"
)

// AllScenarioNames returns the canonical ordered list of scenarios.
func AllScenarioNames() []string {
	return []string{
		ScenarioHealthyStreamOpenAI,
		ScenarioHealthyStreamAnthropic,
		ScenarioBrief503RetryAfter,
		ScenarioExtendedRefusal503,
		ScenarioPreHeaderDrop,
		ScenarioMidSSECut,
		ScenarioClientCancelDuringHold,
		ScenarioTransitionHoldWake,
		ScenarioTransitionHoldShrink,
		ScenarioInFlightDrainBarrier,
	}
}

// RunnerConfig controls offline or live scenario execution.
type RunnerConfig struct {
	Mode               Mode
	BaseURL            string
	Model              string
	APIKey             string // Loaded from env by caller; never serialized or logged.
	Timeout            time.Duration
	ClientOverride     string
	WakeHoldDuration   time.Duration
	ShrinkHoldDuration time.Duration
	BackoffScale       float64
}

// DefaultConfig returns deterministic offline defaults.
func DefaultConfig() RunnerConfig {
	return RunnerConfig{
		Mode:               ModeOffline,
		Model:              "GLM-5.3-Flash",
		Timeout:            30 * time.Second,
		WakeHoldDuration:   150 * time.Millisecond,
		ShrinkHoldDuration: 250 * time.Millisecond,
		BackoffScale:       0.02,
	}
}

// ResolveScenarios validates and expands "all" or a comma-separated list of
// scenario names.
func ResolveScenarios(spec string) ([]string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, "all") {
		return AllScenarioNames(), nil
	}
	valid := make(map[string]struct{}, len(AllScenarioNames()))
	for _, name := range AllScenarioNames() {
		valid[name] = struct{}{}
	}
	parts := strings.Split(spec, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			continue
		}
		if _, ok := valid[name]; !ok {
			return nil, fmt.Errorf("unknown scenario %q (valid: %s)", name, strings.Join(AllScenarioNames(), ", "))
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, errors.New("no scenarios selected")
	}
	return out, nil
}

// Run executes the requested scenarios and returns a structured Report.
func Run(ctx context.Context, cfg RunnerConfig, scenarios []string) (Report, error) {
	if cfg.Mode == "" {
		cfg.Mode = ModeOffline
	}
	if cfg.Mode != ModeOffline && cfg.Mode != ModeLive {
		return Report{}, fmt.Errorf("invalid mode %q (expected offline or live)", cfg.Mode)
	}
	if cfg.Model == "" {
		cfg.Model = "GLM-5.3-Flash"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.WakeHoldDuration <= 0 {
		cfg.WakeHoldDuration = 150 * time.Millisecond
	}
	if cfg.ShrinkHoldDuration <= 0 {
		cfg.ShrinkHoldDuration = 250 * time.Millisecond
	}
	if cfg.BackoffScale <= 0 {
		if cfg.Mode == ModeOffline {
			cfg.BackoffScale = 0.02
		} else {
			cfg.BackoffScale = 1.0
		}
	}
	if cfg.Mode == ModeLive && strings.TrimSpace(cfg.BaseURL) == "" {
		return Report{}, errors.New("live mode requires --base-url")
	}
	if cfg.ClientOverride != "" {
		if _, err := LookupProfile(cfg.ClientOverride); err != nil {
			return Report{}, err
		}
	}
	if len(scenarios) == 0 {
		scenarios = AllScenarioNames()
	}

	started := time.Now()
	report := Report{
		Mode:      cfg.Mode,
		Model:     cfg.Model,
		Scenarios: make([]ScenarioResult, 0, len(scenarios)),
	}
	if cfg.Mode == ModeLive {
		report.BaseURL = RedactURL(cfg.BaseURL)
	}

	for _, name := range scenarios {
		scCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		var res ScenarioResult
		if cfg.Mode == ModeOffline {
			res = runOfflineScenario(scCtx, cfg, name)
		} else {
			res = runLiveScenario(scCtx, cfg, name)
		}
		cancel()
		report.Scenarios = append(report.Scenarios, res)
	}

	report.Finalize(started)
	return report, nil
}

func profileFor(cfg RunnerConfig, fallback ClientProfile) ClientProfile {
	if cfg.ClientOverride == "" {
		return fallback
	}
	p, err := LookupProfile(cfg.ClientOverride)
	if err != nil {
		return fallback
	}
	return p
}

func runOfflineScenario(ctx context.Context, cfg RunnerConfig, name string) ScenarioResult {
	switch name {
	case ScenarioHealthyStreamOpenAI:
		return offlineHealthyStream(ctx, cfg, name, FormatOpenAI, profileFor(cfg, ProfilePi))
	case ScenarioHealthyStreamAnthropic:
		return offlineHealthyStream(ctx, cfg, name, FormatAnthropic, profileFor(cfg, ProfileClaudeCode))
	case ScenarioBrief503RetryAfter:
		return offlineBrief503RetryAfter(ctx, cfg)
	case ScenarioExtendedRefusal503:
		return offlineExtendedRefusal503(ctx, cfg)
	case ScenarioPreHeaderDrop:
		return offlinePreHeaderDrop(ctx, cfg)
	case ScenarioMidSSECut:
		return offlineMidSSECut(ctx, cfg)
	case ScenarioClientCancelDuringHold:
		return offlineClientCancelDuringHold(ctx, cfg)
	case ScenarioTransitionHoldWake:
		return offlineTransitionHold(ctx, cfg, name, cfg.WakeHoldDuration, "glimmer-0-to-1-wake")
	case ScenarioTransitionHoldShrink:
		return offlineTransitionHold(ctx, cfg, name, cfg.ShrinkHoldDuration, "glm-tp2-to-1spark-shrink")
	case ScenarioInFlightDrainBarrier:
		return offlineInFlightDrainBarrier(ctx, cfg)
	default:
		return ScenarioResult{
			Name:    name,
			Mode:    ModeOffline,
			Status:  StatusFail,
			Message: fmt.Sprintf("unsupported scenario %q", name),
		}
	}
}

func offlineHealthyStream(ctx context.Context, cfg RunnerConfig, name string, format WireFormat, profile ClientProfile) ScenarioResult {
	profile.Format = format
	const mockKey = "offline-mock-key"
	srv := NewMockServer(MockConfig{
		Model:          cfg.Model,
		ExpectedAPIKey: mockKey,
		Chunks:         []string{"The", " handoff", " succeeded."},
	})
	defer srv.Close()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		APIKey:       mockKey,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}
	out := client.Send(ctx, "Reply with a short confirmation.", true)
	stats := srv.Stats()

	expectedPayload := "The handoff succeeded."
	ok := out.Err == nil &&
		out.HTTPStatus == 200 &&
		out.StreamComplete &&
		out.Payload == expectedPayload &&
		stats.EngineAcceptances == 1 &&
		stats.LeakedGenerations == 0 &&
		stats.DuplicateStarts(1) == 0

	msg := "clean SSE stream with single engine acceptance"
	if !ok {
		msg = fmt.Sprintf("expected complete payload %q with 1 acceptance; got status=%d complete=%t acceptances=%d payload=%q err=%v",
			expectedPayload, out.HTTPStatus, out.StreamComplete, stats.EngineAcceptances, out.Payload, out.Err)
	}
	return buildResult(name, ModeOffline, profile, ok, out, stats, 1, msg, map[string]any{
		"payload_bytes": len(out.Payload),
	})
}

func offlineBrief503RetryAfter(ctx context.Context, cfg RunnerConfig) ScenarioResult {
	profile := profileFor(cfg, ProfilePi)
	profile.Format = FormatOpenAI
	profile.HonorRetryAfter = true

	srv := NewMockServer(MockConfig{
		Model:                cfg.Model,
		Initial503Count:      1,
		Initial503RetryAfter: 1,
		Chunks:               []string{"recovered", " cleanly"},
	})
	defer srv.Close()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}
	out := client.Send(ctx, "Ping after transient 503.", true)
	stats := srv.Stats()

	ok := out.Err == nil &&
		out.HTTPStatus == 200 &&
		out.Attempts == 2 &&
		out.StreamComplete &&
		out.RetryAfterHonored &&
		out.Payload == "recovered cleanly" &&
		stats.EngineAcceptances == 1 &&
		stats.LeakedGenerations == 0 &&
		stats.DuplicateStarts(1) == 0

	msg := "transient 503 + Retry-After: 1 recovered cleanly with 1 acceptance"
	if !ok {
		msg = fmt.Sprintf("recovery assertion failed: status=%d attempts=%d acceptances=%d retry_after_honored=%t err=%v",
			out.HTTPStatus, out.Attempts, stats.EngineAcceptances, out.RetryAfterHonored, out.Err)
	}
	return buildResult(ScenarioBrief503RetryAfter, ModeOffline, profile, ok, out, stats, 1, msg, map[string]any{
		"refusals": stats.Refusals,
	})
}

func offlineExtendedRefusal503(ctx context.Context, cfg RunnerConfig) ScenarioResult {
	profile := profileFor(cfg, ProfilePi)
	profile.Format = FormatOpenAI

	refuseMsg := fmt.Sprintf("%s is offline for an exclusive Spark reservation (--glm off); retry after 30s", cfg.Model)
	srv := NewMockServer(MockConfig{
		Model:            cfg.Model,
		RefuseAll:        true,
		RefuseRetryAfter: 30,
		RefuseErrorCode:  "model_reserved",
		RefuseMessage:    refuseMsg,
	})
	defer srv.Close()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}
	out := client.Send(ctx, "Prompt during --glm off reservation.", true)
	stats := srv.Stats()

	ok := errors.Is(out.Err, ErrExtendedRefusal) &&
		out.HTTPStatus == 503 &&
		out.Attempts == 1 &&
		out.RetryAfterSeconds == 30 &&
		out.ErrorCode == "model_reserved" &&
		strings.Contains(out.ErrorMessage, "--glm off") &&
		stats.EngineAcceptances == 0 &&
		stats.LeakedGenerations == 0 &&
		stats.DuplicateStarts(1) == 0

	msg := "extended 503 model_reserved failed fast with 0 engine acceptances"
	if !ok {
		msg = fmt.Sprintf("expected fast fail on model_reserved: status=%d attempts=%d code=%q retry_after=%d acceptances=%d err=%v",
			out.HTTPStatus, out.Attempts, out.ErrorCode, out.RetryAfterSeconds, stats.EngineAcceptances, out.Err)
	}
	return buildResult(ScenarioExtendedRefusal503, ModeOffline, profile, ok, out, stats, 1, msg, map[string]any{
		"fail_fast":             out.Attempts == 1,
		"actionable_error_body": out.ErrorMessage,
	})
}

func offlinePreHeaderDrop(ctx context.Context, cfg RunnerConfig) ScenarioResult {
	profile := profileFor(cfg, ProfilePi)
	profile.Format = FormatOpenAI
	profile.RetryOnPreHeader = true

	srv := NewMockServer(MockConfig{
		Model:              cfg.Model,
		PreHeaderDropCount: 1,
		Chunks:             []string{"retried", " response"},
	})
	defer srv.Close()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}
	out := client.Send(ctx, "Prompt across pre-header TCP drop.", true)
	stats := srv.Stats()
	dupStarts := stats.DuplicateStarts(1)
	duplicateDetected := dupStarts > 0

	// This scenario validates both retry recovery AND that the harness detects
	// and flags the duplicate engine start caused by retrying after an ambiguous
	// pre-header drop (matching docs/evaluations/inference-handoff.md).
	ok := out.Err == nil &&
		out.HTTPStatus == 200 &&
		out.Attempts == 2 &&
		out.PreHeaderDrops == 1 &&
		out.StreamComplete &&
		stats.EngineAcceptances == 2 &&
		duplicateDetected &&
		dupStarts == 1 &&
		stats.LeakedGenerations == 0

	msg := "detected duplicate engine start (engine_acceptances=2, duplicate_starts=1) after pre-header TCP drop retry"
	if !ok {
		msg = fmt.Sprintf("expected retry + duplicate start detection: status=%d attempts=%d drops=%d acceptances=%d dup=%d err=%v",
			out.HTTPStatus, out.Attempts, out.PreHeaderDrops, stats.EngineAcceptances, dupStarts, out.Err)
	}
	return buildResult(ScenarioPreHeaderDrop, ModeOffline, profile, ok, out, stats, 1, msg, map[string]any{
		"pre_header_drops":         out.PreHeaderDrops,
		"duplicate_start_detected": duplicateDetected,
	})
}

func offlineMidSSECut(ctx context.Context, cfg RunnerConfig) ScenarioResult {
	profile := profileFor(cfg, ProfilePi)
	profile.Format = FormatOpenAI
	profile.RetryOnMidStream = false

	srv := NewMockServer(MockConfig{
		Model:          cfg.Model,
		MidSSECutCount: 1,
		Chunks:         []string{"partial-delta", "-never-sent"},
	})
	defer srv.Close()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}
	out := client.Send(ctx, "Prompt cut mid-SSE.", true)
	stats := srv.Stats()

	truncatedDetected := errors.Is(out.Err, ErrTruncatedStream) && !out.StreamComplete
	ok := truncatedDetected &&
		out.HTTPStatus == 200 &&
		out.Payload == "partial-delta" &&
		stats.EngineAcceptances == 1 &&
		stats.DuplicateStarts(1) == 0 &&
		stats.CompletedGenerations == 0

	msg := "truncated mid-SSE stream detected and rejected (never treated as success)"
	if !ok {
		msg = fmt.Sprintf("expected truncated stream error: status=%d complete=%t payload=%q acceptances=%d err=%v",
			out.HTTPStatus, out.StreamComplete, out.Payload, stats.EngineAcceptances, out.Err)
	}
	return buildResult(ScenarioMidSSECut, ModeOffline, profile, ok, out, stats, 1, msg, map[string]any{
		"truncated_stream_detected": truncatedDetected,
		"partial_payload_bytes":     len(out.Payload),
	})
}

func offlineClientCancelDuringHold(ctx context.Context, cfg RunnerConfig) ScenarioResult {
	profile := profileFor(cfg, ProfilePi)
	profile.Format = FormatOpenAI

	srv := NewMockServer(MockConfig{
		Model:       cfg.Model,
		StartInHold: true,
	})
	defer srv.Close()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}

	reqCtx, cancel := context.WithCancel(ctx)
	var out CallOutcome
	done := make(chan struct{})
	go func() {
		defer close(done)
		out = client.Send(reqCtx, "Prompt canceled while held.", true)
	}()

	// Wait deterministically for the request to enter Hold, then cancel caller.
	select {
	case <-srv.HoldEntered():
		cancel()
	case <-ctx.Done():
		cancel()
	}
	<-done

	// Wait for the server's Transition Holder to observe the caller TCP disconnect
	// before the backend later turns Ready and releases the hold gate.
	waitUntil(500*time.Millisecond, func() bool {
		return srv.Stats().CanceledDuringHold >= 1
	})
	srv.ReleaseHold()
	stats := srv.Stats()

	ok := errors.Is(out.Err, context.Canceled) &&
		stats.EngineAcceptances == 0 &&
		stats.LeakedGenerations == 0 &&
		stats.CanceledDuringHold == 1

	msg := "caller disconnect mid-hold aborted pre-dispatch with 0 leaked generations"
	if !ok {
		msg = fmt.Sprintf("expected clean cancel during hold: acceptances=%d leaked=%d canceled_hold=%d err=%v",
			stats.EngineAcceptances, stats.LeakedGenerations, stats.CanceledDuringHold, out.Err)
	}
	return buildResult(ScenarioClientCancelDuringHold, ModeOffline, profile, ok, out, stats, 0, msg, map[string]any{
		"canceled_during_hold": stats.CanceledDuringHold,
	})
}

func offlineTransitionHold(ctx context.Context, cfg RunnerConfig, name string, holdDuration time.Duration, label string) ScenarioResult {
	profile := profileFor(cfg, ProfilePi)
	profile.Format = FormatOpenAI

	srv := NewMockServer(MockConfig{
		Model:       cfg.Model,
		StartInHold: true,
		Chunks:      []string{"ready", " after ", label},
	})
	defer srv.Close()

	// Release hold after holdDuration once the request enters the Transition Holder.
	go func() {
		select {
		case <-srv.HoldEntered():
			timer := time.NewTimer(holdDuration)
			defer timer.Stop()
			select {
			case <-timer.C:
				srv.ReleaseHold()
			case <-ctx.Done():
				srv.ReleaseHold()
			}
		case <-ctx.Done():
			srv.ReleaseHold()
		}
	}()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}
	out := client.Send(ctx, "Prompt arriving during backend transition.", true)
	stats := srv.Stats()

	abortedSessions := 0
	if out.Err != nil || !out.StreamComplete {
		abortedSessions = 1
	}

	ok := out.Err == nil &&
		out.HTTPStatus == 200 &&
		out.Attempts == 1 &&
		out.StreamComplete &&
		out.Payload == "ready after "+label &&
		out.TTFT >= holdDuration-15*time.Millisecond &&
		stats.HoldEntries == 1 &&
		stats.EngineAcceptances == 1 &&
		stats.LeakedGenerations == 0 &&
		stats.DuplicateStarts(1) == 0 &&
		abortedSessions == 0

	msg := fmt.Sprintf("pre-dispatch hold (%dms) released cleanly on Ready with 1 acceptance and 0 aborted sessions", holdDuration.Milliseconds())
	if !ok {
		msg = fmt.Sprintf("transition hold failed (%s): status=%d attempts=%d ttft=%dms hold_entries=%d acceptances=%d err=%v",
			label, out.HTTPStatus, out.Attempts, out.TTFT.Milliseconds(), stats.HoldEntries, stats.EngineAcceptances, out.Err)
	}
	return buildResult(name, ModeOffline, profile, ok, out, stats, 1, msg, map[string]any{
		"transition_kind":  label,
		"hold_duration_ms": holdDuration.Milliseconds(),
		"hold_entries":     stats.HoldEntries,
		"aborted_sessions": abortedSessions,
	})
}

func offlineInFlightDrainBarrier(ctx context.Context, cfg RunnerConfig) ScenarioResult {
	profile := profileFor(cfg, ProfilePi)
	profile.Format = FormatOpenAI

	firstChunkCh := make(chan struct{})
	srv := NewMockServer(MockConfig{
		Model:      cfg.Model,
		Chunks:     []string{"stream-A-1 ", "stream-A-2 ", "stream-A-3"},
		ChunkDelay: 60 * time.Millisecond,
		OnFirstChunk: func() {
			close(firstChunkCh)
		},
	})
	defer srv.Close()

	client := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        cfg.Model,
		Profile:      profile,
		BackoffScale: cfg.BackoffScale,
	}

	var (
		wg       sync.WaitGroup
		outcomeA CallOutcome
		outcomeB CallOutcome
	)

	// Client A starts an active SSE stream before the drain barrier activates.
	wg.Add(1)
	go func() {
		defer wg.Done()
		outcomeA = client.Send(ctx, "Active in-flight SSE stream A.", true)
	}()

	// Once Client A has received its first delta, engage the pre-dispatch drain
	// barrier so new arrivals hold while Client A drains uninterrupted.
	select {
	case <-firstChunkCh:
	case <-ctx.Done():
	}
	srv.EnterHold()

	// Client B arrives during the active drain barrier.
	wg.Add(1)
	go func() {
		defer wg.Done()
		outcomeB = client.Send(ctx, "New request B arriving during drain.", true)
	}()

	// Confirm Client B entered the hold barrier while Client A is still draining.
	select {
	case <-srv.HoldEntered():
	case <-ctx.Done():
	}
	activeWhileBHeld := srv.ActiveEngineStreams()

	// Wait for Client A to finish streaming cleanly before releasing Client B.
	waitUntil(2*time.Second, func() bool {
		return srv.ActiveEngineStreams() == 0
	})
	srv.ReleaseHold()

	wg.Wait()
	stats := srv.Stats()

	expectedPayload := "stream-A-1 stream-A-2 stream-A-3"
	ok := outcomeA.Err == nil &&
		outcomeA.HTTPStatus == 200 &&
		outcomeA.StreamComplete &&
		outcomeA.Payload == expectedPayload &&
		outcomeB.Err == nil &&
		outcomeB.HTTPStatus == 200 &&
		outcomeB.StreamComplete &&
		outcomeB.Payload == expectedPayload &&
		activeWhileBHeld == 1 &&
		stats.HoldEntries == 1 &&
		stats.MaxConcurrentEngineStreams == 1 &&
		stats.EngineAcceptances == 2 &&
		stats.CompletedGenerations == 2 &&
		stats.LeakedGenerations == 0 &&
		stats.DuplicateStarts(2) == 0

	msg := "active SSE stream finished uninterrupted while concurrent arrival waited behind drain barrier"
	if !ok {
		msg = fmt.Sprintf("drain barrier failed: A=(status=%d complete=%t err=%v) B=(status=%d complete=%t err=%v) active_while_held=%d max_conc=%d acceptances=%d",
			outcomeA.HTTPStatus, outcomeA.StreamComplete, outcomeA.Err,
			outcomeB.HTTPStatus, outcomeB.StreamComplete, outcomeB.Err,
			activeWhileBHeld, stats.MaxConcurrentEngineStreams, stats.EngineAcceptances)
	}
	return buildResult(ScenarioInFlightDrainBarrier, ModeOffline, profile, ok, outcomeA, stats, 2, msg, map[string]any{
		"barrier_held":                   stats.HoldEntries == 1,
		"active_streams_while_b_held":    activeWhileBHeld,
		"max_concurrent_engine_streams":  stats.MaxConcurrentEngineStreams,
		"client_a_complete":              outcomeA.StreamComplete,
		"client_b_complete":              outcomeB.StreamComplete,
		"client_b_ttft_ms":               outcomeB.TTFT.Milliseconds(),
		"expected_logical_request_count": 2,
	})
}

func runLiveScenario(ctx context.Context, cfg RunnerConfig, name string) ScenarioResult {
	switch name {
	case ScenarioHealthyStreamOpenAI:
		profile := profileFor(cfg, ProfilePi)
		profile.Format = FormatOpenAI
		return liveHealthyProbe(ctx, cfg, name, profile)
	case ScenarioHealthyStreamAnthropic:
		profile := profileFor(cfg, ProfileClaudeCode)
		profile.Format = FormatAnthropic
		return liveHealthyProbe(ctx, cfg, name, profile)
	case ScenarioBrief503RetryAfter, ScenarioTransitionHoldWake, ScenarioTransitionHoldShrink:
		profile := profileFor(cfg, ProfilePi)
		profile.Format = FormatOpenAI
		return liveHealthyProbe(ctx, cfg, name, profile)
	case ScenarioExtendedRefusal503:
		profile := profileFor(cfg, ProfilePi)
		profile.Format = FormatOpenAI
		client := &Client{
			BaseURL:      cfg.BaseURL,
			Model:        cfg.Model,
			APIKey:       cfg.APIKey,
			Profile:      profile,
			BackoffScale: 1.0,
		}
		out := client.Send(ctx, "Reply with OK.", true)
		ok := errors.Is(out.Err, ErrExtendedRefusal) && out.HTTPStatus == 503
		msg := "observed 503 extended refusal from live gateway"
		if !ok {
			msg = fmt.Sprintf("expected live 503 refusal during reservation window; got status=%d code=%q err=%v", out.HTTPStatus, out.ErrorCode, out.Err)
		}
		return buildLiveResult(name, profile, ok, out, msg)
	case ScenarioClientCancelDuringHold:
		profile := profileFor(cfg, ProfilePi)
		profile.Format = FormatOpenAI
		client := &Client{
			BaseURL:      cfg.BaseURL,
			Model:        cfg.Model,
			APIKey:       cfg.APIKey,
			Profile:      profile,
			BackoffScale: 1.0,
		}
		cancelCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		out := client.Send(cancelCtx, "Reply with OK.", true)
		ok := errors.Is(out.Err, context.DeadlineExceeded) || errors.Is(out.Err, context.Canceled) || (out.Err == nil && out.StreamComplete)
		msg := "live cancel probe completed cleanly"
		if !ok {
			msg = fmt.Sprintf("unexpected error during live cancel probe: %v", out.Err)
		}
		return buildLiveResult(name, profile, ok, out, msg)
	case ScenarioPreHeaderDrop, ScenarioMidSSECut, ScenarioInFlightDrainBarrier:
		return ScenarioResult{
			Name:          name,
			Mode:          ModeLive,
			Format:        FormatOpenAI,
			ClientProfile: profileFor(cfg, ProfilePi).Name,
			Status:        StatusSkip,
			Passed:        true,
			Message:       "requires local fault-injecting mock server; run with --mode offline",
		}
	default:
		return ScenarioResult{
			Name:    name,
			Mode:    ModeLive,
			Status:  StatusFail,
			Message: fmt.Sprintf("unsupported scenario %q", name),
		}
	}
}

func liveHealthyProbe(ctx context.Context, cfg RunnerConfig, name string, profile ClientProfile) ScenarioResult {
	client := &Client{
		BaseURL:      cfg.BaseURL,
		Model:        cfg.Model,
		APIKey:       cfg.APIKey,
		Profile:      profile,
		BackoffScale: 1.0,
	}
	out := client.Send(ctx, "Reply with the single word OK.", true)
	ok := out.Err == nil && out.HTTPStatus == 200 && out.StreamComplete && strings.TrimSpace(out.Payload) != ""
	msg := "live SSE stream completed cleanly"
	if !ok {
		msg = fmt.Sprintf("live probe failed: status=%d attempts=%d complete=%t err=%v", out.HTTPStatus, out.Attempts, out.StreamComplete, out.Err)
	}
	return buildLiveResult(name, profile, ok, out, msg)
}

func buildResult(
	name string,
	mode Mode,
	profile ClientProfile,
	ok bool,
	out CallOutcome,
	stats MockStats,
	expectedLogical int64,
	msg string,
	details map[string]any,
) ScenarioResult {
	status := StatusPass
	if !ok {
		status = StatusFail
	}
	var dup int64
	if expectedLogical > 0 {
		dup = stats.DuplicateStarts(expectedLogical)
	}
	return ScenarioResult{
		Name:              name,
		Mode:              mode,
		Format:            profile.Format,
		ClientProfile:     profile.Name,
		Status:            status,
		Passed:            ok,
		HTTPStatus:        out.HTTPStatus,
		Attempts:          out.Attempts,
		EngineAcceptances: stats.EngineAcceptances,
		LeakedGenerations: stats.LeakedGenerations,
		DuplicateStarts:   dup,
		TTFTMs:            out.TTFT.Milliseconds(),
		TotalMs:           out.Total.Milliseconds(),
		StreamComplete:    out.StreamComplete,
		RetryAfterSeconds: out.RetryAfterSeconds,
		RetryAfterHonored: out.RetryAfterHonored,
		ErrorCode:         out.ErrorCode,
		Message:           msg,
		Details:           details,
	}
}

func buildLiveResult(name string, profile ClientProfile, ok bool, out CallOutcome, msg string) ScenarioResult {
	status := StatusPass
	if !ok {
		status = StatusFail
	}
	return ScenarioResult{
		Name:              name,
		Mode:              ModeLive,
		Format:            profile.Format,
		ClientProfile:     profile.Name,
		Status:            status,
		Passed:            ok,
		HTTPStatus:        out.HTTPStatus,
		Attempts:          out.Attempts,
		TTFTMs:            out.TTFT.Milliseconds(),
		TotalMs:           out.Total.Milliseconds(),
		StreamComplete:    out.StreamComplete,
		RetryAfterSeconds: out.RetryAfterSeconds,
		RetryAfterHonored: out.RetryAfterHonored,
		ErrorCode:         out.ErrorCode,
		Message:           msg,
		Details: map[string]any{
			"payload_bytes": len(out.Payload),
		},
	}
}

func waitUntil(timeout time.Duration, cond func() bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}
