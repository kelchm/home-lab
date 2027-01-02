package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func derefInt(t *testing.T, p *int, name string) int {
	t.Helper()
	if p == nil {
		t.Fatalf("expected non-nil %s in offline mode", name)
	}
	return *p
}

func TestAllOfflineScenariosPass(t *testing.T) {
	cfg := DefaultConfig()
	cfg.WakeHoldDuration = 60 * time.Millisecond
	cfg.ShrinkHoldDuration = 90 * time.Millisecond
	cfg.BackoffScale = 0.02

	report, err := Run(context.Background(), cfg, AllScenarioNames())
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !report.Passed {
		t.Fatalf("expected all offline scenarios to pass:\n%s", report.FormatText())
	}
	if report.Summary.Total != 10 || report.Summary.Passed != 10 || report.Summary.Failed != 0 || report.Summary.Skipped != 0 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}

	byName := make(map[string]ScenarioResult, len(report.Scenarios))
	for _, sc := range report.Scenarios {
		byName[sc.Name] = sc
	}

	if sc := byName[ScenarioHealthyStreamOpenAI]; derefInt(t, sc.EngineAcceptances, "acceptances") != 1 || !sc.StreamComplete || derefInt(t, sc.DuplicateStarts, "dup") != 0 {
		t.Fatalf("unexpected healthy-stream-openai result: %+v", sc)
	}
	if sc := byName[ScenarioHealthyStreamAnthropic]; derefInt(t, sc.EngineAcceptances, "acceptances") != 1 || !sc.StreamComplete || sc.Format != FormatAnthropic {
		t.Fatalf("unexpected healthy-stream-anthropic result: %+v", sc)
	}
	if sc := byName[ScenarioBrief503RetryAfter]; derefInt(t, sc.EngineAcceptances, "acceptances") != 1 || sc.Attempts != 2 || !sc.RetryAfterHonored || sc.TotalMs < 16 {
		t.Fatalf("unexpected brief-503-retry-after result: %+v", sc)
	}
	// Measured baseline pi makes 4 attempts (1 + 3 retries) against persistent 503
	// with 0 engine acceptances unless --fast-fail-on-reserved is enabled.
	if sc := byName[ScenarioExtendedRefusal503]; sc.HTTPStatus != 503 || derefInt(t, sc.EngineAcceptances, "acceptances") != 0 || sc.Attempts != 4 || sc.ErrorCode != "model_reserved" || sc.RetryAfterSeconds != 30 {
		t.Fatalf("unexpected extended-refusal-503 result: %+v", sc)
	}
	if sc := byName[ScenarioPreHeaderDrop]; derefInt(t, sc.EngineAcceptances, "acceptances") != 2 || derefInt(t, sc.DuplicateStarts, "dup") != 1 || sc.HTTPStatus != 200 {
		t.Fatalf("unexpected pre-header-drop result: %+v", sc)
	}
	// Measured baseline pi retries mid-SSE cut -> 2 acceptances, 1 duplicate start.
	if sc := byName[ScenarioMidSSECut]; derefInt(t, sc.EngineAcceptances, "acceptances") != 2 || derefInt(t, sc.DuplicateStarts, "dup") != 1 || sc.Attempts != 2 || sc.HTTPStatus != 200 {
		t.Fatalf("unexpected mid-sse-cut result: %+v", sc)
	}
	if sc := byName[ScenarioClientCancelDuringHold]; derefInt(t, sc.EngineAcceptances, "acceptances") != 0 || derefInt(t, sc.LeakedGenerations, "leaked") != 0 {
		t.Fatalf("unexpected client-cancel-during-hold result: %+v", sc)
	}
	if sc := byName[ScenarioTransitionHoldWake]; derefInt(t, sc.EngineAcceptances, "acceptances") != 1 || sc.Attempts != 1 || sc.TTFTMs < 45 {
		t.Fatalf("unexpected transition-hold-wake result: %+v", sc)
	}
	if sc := byName[ScenarioTransitionHoldShrink]; derefInt(t, sc.EngineAcceptances, "acceptances") != 1 || sc.Attempts != 1 || sc.TTFTMs < 75 {
		t.Fatalf("unexpected transition-hold-shrink result: %+v", sc)
	}
	if sc := byName[ScenarioInFlightDrainBarrier]; derefInt(t, sc.EngineAcceptances, "acceptances") != 2 || derefInt(t, sc.DuplicateStarts, "dup") != 0 || derefInt(t, sc.LeakedGenerations, "leaked") != 0 || !sc.StreamComplete {
		t.Fatalf("unexpected in-flight-drain-barrier result: %+v", sc)
	}
}

func TestLeakedGenerationsOnIgnoreCancelDuringHoldFailsScenario(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MockIgnoreCancel = true

	report, err := Run(context.Background(), cfg, []string{ScenarioClientCancelDuringHold})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if report.Passed {
		t.Fatalf("expected client-cancel-during-hold to FAIL when IgnoreCancel=true:\n%s", report.FormatText())
	}
	if len(report.Scenarios) != 1 {
		t.Fatalf("expected 1 scenario, got %d", len(report.Scenarios))
	}
	sc := report.Scenarios[0]
	if sc.Status != StatusFail || sc.Passed {
		t.Fatalf("expected StatusFail, got %+v", sc)
	}
	if got := derefInt(t, sc.LeakedGenerations, "leaked_generations"); got <= 0 {
		t.Fatalf("expected leaked_generations > 0 when IgnoreCancel=true, got %d", got)
	}
	if got := derefInt(t, sc.EngineAcceptances, "engine_acceptances"); got != 1 {
		t.Fatalf("expected 1 leaked engine acceptance, got %d", got)
	}
}

func TestLeakedGenerationsOnMidStreamIgnoreCancel(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ignoreCancel  bool
		wantLeaked    int64
		wantCompleted int64
	}{
		{name: "clean-cancel", ignoreCancel: false, wantLeaked: 0, wantCompleted: 0},
		{name: "ignore-cancel-leaks", ignoreCancel: true, wantLeaked: 1, wantCompleted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			firstChunk := make(chan struct{})
			srv := NewMockServer(MockConfig{
				Model:        "GLM-5.3-Flash",
				Chunks:       []string{"tok1 ", "tok2 ", "tok3"},
				ChunkDelay:   30 * time.Millisecond,
				IgnoreCancel: tc.ignoreCancel,
				OnFirstChunk: func() {
					close(firstChunk)
				},
			})
			defer srv.Close()

			profile := ProfilePi
			profile.RetryOnMidStream = false
			c := &Client{
				BaseURL: srv.BaseURL(),
				Model:   "GLM-5.3-Flash",
				Profile: profile,
			}

			reqCtx, cancel := context.WithCancel(context.Background())
			done := make(chan CallOutcome, 1)
			go func() {
				done <- c.Send(reqCtx, "cancel mid-stream", true)
			}()

			<-firstChunk
			cancel()
			<-done

			if !srv.WaitIdle(2 * time.Second) {
				t.Fatalf("mock server handler did not finish")
			}
			stats := srv.Stats()
			if stats.LeakedGenerations != tc.wantLeaked {
				t.Fatalf("leaked_generations=%d, want %d (stats=%+v)", stats.LeakedGenerations, tc.wantLeaked, stats)
			}
			if stats.CompletedGenerations != tc.wantCompleted {
				t.Fatalf("completed_generations=%d, want %d (stats=%+v)", stats.CompletedGenerations, tc.wantCompleted, stats)
			}
		})
	}
}

func TestNonStreamingOpenAIAndAnthropic(t *testing.T) {
	const key = "non-stream-test-token"
	srv := NewMockServer(MockConfig{
		Model:          "GLM-5.3-Flash",
		ExpectedAPIKey: key,
		Chunks:         []string{"non", "-", "streaming"},
	})
	defer srv.Close()

	for _, tc := range []struct {
		name    string
		profile ClientProfile
	}{
		{name: "openai", profile: ProfilePi},
		{name: "anthropic", profile: ProfileClaudeCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{
				BaseURL: srv.BaseURL(),
				Model:   "GLM-5.3-Flash",
				APIKey:  key,
				Profile: tc.profile,
			}
			out := c.Send(context.Background(), "hello", false)
			if out.Err != nil || out.HTTPStatus != 200 || out.Payload != "non-streaming" {
				t.Fatalf("unexpected non-streaming outcome: %+v", out)
			}
		})
	}
	if got := srv.Stats().EngineAcceptances; got != 2 {
		t.Fatalf("expected 2 engine acceptances, got %d", got)
	}
}

func TestAnthropicMidSSECutRejectedWithoutRetry(t *testing.T) {
	srv := NewMockServer(MockConfig{
		Model:          "Muse-Glimmer-1.5",
		MidSSECutCount: 1,
		Chunks:         []string{"first-chunk", "second-chunk"},
	})
	defer srv.Close()

	profile := ProfileClaudeCode
	profile.RetryOnMidStream = false
	c := &Client{
		BaseURL: srv.BaseURL(),
		Model:   "Muse-Glimmer-1.5",
		Profile: profile,
	}
	out := c.Send(context.Background(), "stream cut test", true)
	if !errors.Is(out.Err, ErrTruncatedStream) {
		t.Fatalf("expected ErrTruncatedStream, got err=%v", out.Err)
	}
	if out.StreamComplete {
		t.Fatalf("truncated Anthropic stream must never report StreamComplete=true")
	}
	if out.Payload != "first-chunk" {
		t.Fatalf("expected partial payload 'first-chunk', got %q", out.Payload)
	}
}

func TestStrictSSEParsing(t *testing.T) {
	t.Run("anthropic-bare-message-stop-rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n")
			// Bare event: message_stop without data: {"type":"message_stop"} followed by EOF.
			_, _ = fmt.Fprint(w, "event: message_stop\n")
		}))
		defer srv.Close()

		profile := ProfileClaudeCode
		profile.RetryOnMidStream = false
		c := &Client{BaseURL: srv.URL + "/v1", Model: "GLM-5.3-Flash", Profile: profile}
		out := c.Send(context.Background(), "test", true)
		if !errors.Is(out.Err, ErrTruncatedStream) || out.StreamComplete {
			t.Fatalf("bare event: message_stop must be rejected as ErrTruncatedStream, got complete=%t err=%v", out.StreamComplete, out.Err)
		}
	})

	t.Run("anthropic-error-event-rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"backend overloaded\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer srv.Close()

		c := &Client{BaseURL: srv.URL + "/v1", Model: "GLM-5.3-Flash", Profile: ProfileClaudeCode}
		out := c.Send(context.Background(), "test", true)
		if !errors.Is(out.Err, ErrStreamError) || out.StreamComplete || out.ErrorCode != "overloaded_error" {
			t.Fatalf("Anthropic event: error must fail immediately with ErrStreamError, got complete=%t code=%q err=%v", out.StreamComplete, out.ErrorCode, out.Err)
		}
	})

	t.Run("openai-error-chunk-before-done-rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"error\":{\"code\":\"engine_oom\",\"type\":\"server_error\",\"message\":\"kv cache exhausted\"}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		c := &Client{BaseURL: srv.URL + "/v1", Model: "GLM-5.3-Flash", Profile: ProfilePi}
		out := c.Send(context.Background(), "test", true)
		if !errors.Is(out.Err, ErrStreamError) || out.StreamComplete || out.ErrorCode != "engine_oom" {
			t.Fatalf("OpenAI SSE error chunk must fail even if [DONE] follows, got complete=%t code=%q err=%v", out.StreamComplete, out.ErrorCode, out.Err)
		}
	})
}

func TestRetryAfterTimingVerification(t *testing.T) {
	// Zero wait must fail the timing gate.
	if ok, minWait := retryAfterTimingSatisfied(0, 1, 0.02); ok || minWait != 16*time.Millisecond {
		t.Fatalf("expected zero wait to fail timing assertion (minWait=16ms), got ok=%t minWait=%v", ok, minWait)
	}
	// Wait below 80% threshold must fail.
	if ok, _ := retryAfterTimingSatisfied(10*time.Millisecond, 1, 0.02); ok {
		t.Fatalf("expected 10ms wait (<80%% of 20ms) to fail timing assertion")
	}
	// Wait at >= 80% threshold passes.
	if ok, _ := retryAfterTimingSatisfied(18*time.Millisecond, 1, 0.02); !ok {
		t.Fatalf("expected 18ms wait (>=80%% of 20ms) to pass timing assertion")
	}

	// End-to-end verification that brief-503-retry-after measures real wall-clock sleep.
	cfg := DefaultConfig()
	cfg.BackoffScale = 0.05 // 1s Retry-After -> 50ms scaled, >= 40ms required.
	report, err := Run(context.Background(), cfg, []string{ScenarioBrief503RetryAfter})
	if err != nil || !report.Passed {
		t.Fatalf("brief-503-retry-after failed: err=%v\n%s", err, report.FormatText())
	}
	if report.Scenarios[0].TotalMs < 40 {
		t.Fatalf("expected TotalMs >= 40ms for 50ms scaled Retry-After, got %dms", report.Scenarios[0].TotalMs)
	}
}

func TestInFlightDrainBarrierRefuseMode(t *testing.T) {
	firstChunkCh := make(chan struct{})
	srv := NewMockServer(MockConfig{
		Model:      "GLM-5.3-Flash",
		Chunks:     []string{"active-1 ", "active-2 ", "active-3"},
		ChunkDelay: 40 * time.Millisecond,
		OnFirstChunk: func() {
			close(firstChunkCh)
		},
	})
	defer srv.Close()

	c := &Client{
		BaseURL:      srv.BaseURL(),
		Model:        "GLM-5.3-Flash",
		Profile:      ProfilePi.WithFastFailOnReserved(),
		BackoffScale: 0.01,
	}

	var (
		wg   sync.WaitGroup
		outA CallOutcome
		outB CallOutcome
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		outA = c.Send(context.Background(), "stream A", true)
	}()

	<-firstChunkCh
	// Simulate --glm off refusing new arrivals while stream A drains.
	srv.EnterRefuse("model_reserved", "GLM-5.3-Flash is draining for --glm off", 30)

	wg.Add(1)
	go func() {
		defer wg.Done()
		outB = c.Send(context.Background(), "stream B", true)
	}()

	wg.Wait()
	stats := srv.Stats()

	if outA.Err != nil || !outA.StreamComplete || outA.Payload != "active-1 active-2 active-3" {
		t.Fatalf("stream A must finish uninterrupted, got %+v", outA)
	}
	if !errors.Is(outB.Err, ErrExtendedRefusal) || outB.HTTPStatus != 503 || outB.ErrorCode != "model_reserved" || outB.Attempts != 1 {
		t.Fatalf("stream B must receive fast 503 refusal, got %+v", outB)
	}
	if stats.EngineAcceptances != 1 || stats.Refusals != 1 || stats.LeakedGenerations != 0 {
		t.Fatalf("unexpected barrier stats: %+v", stats)
	}
}

func TestClientProfilesMatchEvaluatedBaselines(t *testing.T) {
	wantRetries := map[string]int{
		"pi":          3,
		"claude-code": 5,
		"codex":       12,
		"hermes":      13,
	}
	for name, want := range wantRetries {
		p, err := LookupProfile(name)
		if err != nil {
			t.Fatalf("LookupProfile(%q) failed: %v", name, err)
		}
		if p.MaxRetries != want {
			t.Fatalf("profile %q MaxRetries=%d, want %d", name, p.MaxRetries, want)
		}
		if !p.RetryOnMidStream || !p.RetryOnPreHeader {
			t.Fatalf("profile %q must reflect measured RetryOnMidStream=true and RetryOnPreHeader=true", name)
		}
		if p.FastFailOnReserved {
			t.Fatalf("measured baseline profile %q must not enable synthetic FastFailOnReserved by default", name)
		}
	}
	if ProfileHermes.HonorRetryAfter {
		t.Fatalf("measured Hermes profile must have HonorRetryAfter=false")
	}
	if ProfileClaudeCode.Format != FormatAnthropic {
		t.Fatalf("Claude Code profile must default to FormatAnthropic")
	}
	if _, err := LookupProfile("unknown-client"); err == nil {
		t.Fatalf("expected error for unknown client profile")
	}
	// Verify Pi exponential backoff schedule (~2s, ~4s, ~8s = 14s).
	if d1, d2, d3 := ProfilePi.BackoffForAttempt(1), ProfilePi.BackoffForAttempt(2), ProfilePi.BackoffForAttempt(3); d1 != 2*time.Second || d2 != 4*time.Second || d3 != 8*time.Second {
		t.Fatalf("unexpected Pi backoff schedule: %v, %v, %v", d1, d2, d3)
	}
}

func TestClientOverrideFormatConsistencyAndHermesAndFastFail(t *testing.T) {
	t.Run("claude-code-uses-anthropic-across-scenarios", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.ClientOverride = "claude-code"
		cfg.WakeHoldDuration = 40 * time.Millisecond
		cfg.ShrinkHoldDuration = 50 * time.Millisecond
		cfg.BackoffScale = 0.005

		report, err := Run(context.Background(), cfg, AllScenarioNames())
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !report.Passed {
			t.Fatalf("expected all scenarios to pass with --client claude-code:\n%s", report.FormatText())
		}
		for _, sc := range report.Scenarios {
			if sc.Name == ScenarioHealthyStreamOpenAI {
				if sc.Format != FormatOpenAI {
					t.Fatalf("healthy-stream-openai must stay openai, got %s", sc.Format)
				}
				continue
			}
			if sc.Format != FormatAnthropic {
				t.Fatalf("scenario %s with --client claude-code used format %s, want anthropic", sc.Name, sc.Format)
			}
			if sc.Name == ScenarioExtendedRefusal503 && sc.Attempts != 6 {
				t.Fatalf("claude-code extended-refusal-503 attempts=%d, want 6", sc.Attempts)
			}
		}
	})

	t.Run("hermes-preserves-no-retry-after-and-14-attempts", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.ClientOverride = "hermes"
		cfg.BackoffScale = 0.005

		report, err := Run(context.Background(), cfg, []string{
			ScenarioBrief503RetryAfter,
			ScenarioExtendedRefusal503,
		})
		if err != nil || !report.Passed {
			t.Fatalf("hermes run failed: err=%v\n%s", err, report.FormatText())
		}
		if report.Scenarios[0].RetryAfterHonored {
			t.Fatalf("hermes must NOT silently override HonorRetryAfter to true")
		}
		if report.Scenarios[1].Attempts != 14 || derefInt(t, report.Scenarios[1].EngineAcceptances, "acceptances") != 0 {
			t.Fatalf("hermes extended-refusal-503 expected 14 attempts and 0 acceptances, got %+v", report.Scenarios[1])
		}
	})

	t.Run("synthetic-fast-fail-on-reserved", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FastFailOnReserved = true
		cfg.BackoffScale = 0.01

		report, err := Run(context.Background(), cfg, []string{ScenarioExtendedRefusal503})
		if err != nil || !report.Passed {
			t.Fatalf("fast-fail run failed: err=%v\n%s", err, report.FormatText())
		}
		if report.Scenarios[0].Attempts != 1 {
			t.Fatalf("expected 1 attempt in fast-fail mode, got %d", report.Scenarios[0].Attempts)
		}
	})
}

func TestLiveModeHonestSkippingNullableCountersAndStrictAssertions(t *testing.T) {
	const sentinelSecret = "sk-super-secret-never-print-987654321"
	healthySrv := NewMockServer(MockConfig{
		Model:          "GLM-5.3-Flash",
		ExpectedAPIKey: sentinelSecret,
		Chunks:         []string{"OK"},
	})
	defer healthySrv.Close()

	// 1. Default --mode live: only healthy-stream-openai and healthy-stream-anthropic run;
	// all 8 fault/transition scenarios are cleanly skipped; backend counters serialize as null.
	cfg := DefaultConfig()
	cfg.Mode = ModeLive
	cfg.BaseURL = healthySrv.BaseURL()
	cfg.Model = "GLM-5.3-Flash"
	cfg.APIKey = sentinelSecret
	cfg.BackoffScale = 1.0

	report, err := Run(context.Background(), cfg, AllScenarioNames())
	if err != nil {
		t.Fatalf("live Run failed: %v", err)
	}
	if !report.Passed {
		t.Fatalf("expected default live run to pass (2 passed, 8 skipped):\n%s", report.FormatText())
	}
	if report.Summary.Passed != 2 || report.Summary.Skipped != 8 || report.Summary.Failed != 0 {
		t.Fatalf("unexpected default live summary: %+v", report.Summary)
	}
	for _, sc := range report.Scenarios {
		if sc.EngineAcceptances != nil || sc.LeakedGenerations != nil || sc.DuplicateStarts != nil {
			t.Fatalf("live scenario %s must have nil unobserved backend counters, got %+v", sc.Name, sc)
		}
		if sc.Status == StatusSkip && sc.Passed {
			t.Fatalf("skipped scenario %s must have Passed=false", sc.Name)
		}
	}
	jsonBytes, err := report.FormatJSON()
	if err != nil {
		t.Fatalf("FormatJSON failed: %v", err)
	}
	jsonStr := string(jsonBytes)
	if !strings.Contains(jsonStr, `"engine_acceptances": null`) ||
		!strings.Contains(jsonStr, `"leaked_generations": null`) ||
		!strings.Contains(jsonStr, `"duplicate_starts": null`) {
		t.Fatalf("live JSON must explicitly serialize unobserved backend counters as null:\n%s", jsonStr)
	}
	textOut := report.FormatText()
	if !strings.Contains(textOut, "acceptances=n/a leaked=n/a dup=n/a") {
		t.Fatalf("live text output must render unobserved counters as n/a:\n%s", textOut)
	}
	if strings.Contains(jsonStr, sentinelSecret) || strings.Contains(textOut, sentinelSecret) {
		t.Fatalf("secret leaked into live report output")
	}
	var decoded Report
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		t.Fatalf("live JSON did not unmarshal cleanly: %v", err)
	}
	for _, sc := range decoded.Scenarios {
		if sc.EngineAcceptances != nil || sc.LeakedGenerations != nil || sc.DuplicateStarts != nil {
			t.Fatalf("decoded live scenario %s had non-nil backend counters: %+v", sc.Name, sc)
		}
	}

	// 2. Immediate HTTP 200 MUST FAIL refusal, retry, wake, shrink, and cancel
	// scenarios when --live-expect-refusal / --live-expect-transition are opted in.
	strictCfg := cfg
	strictCfg.LiveExpectRefusal = true
	strictCfg.LiveExpectTransition = true
	strictCfg.LiveMinHold = 500 * time.Millisecond
	strictReport, err := Run(context.Background(), strictCfg, []string{
		ScenarioExtendedRefusal503,
		ScenarioBrief503RetryAfter,
		ScenarioTransitionHoldWake,
		ScenarioTransitionHoldShrink,
		ScenarioClientCancelDuringHold,
	})
	if err != nil {
		t.Fatalf("strict live Run failed: %v", err)
	}
	if strictReport.Passed || strictReport.Summary.Failed != 5 {
		t.Fatalf("immediate 200 must fail all 5 opt-in live transition/refusal scenarios, got:\n%s", strictReport.FormatText())
	}

	// 3. Real live refusal (503 + Retry-After: 30 + model_reserved) PASSES with
	// --live-expect-refusal under default flags (FastFailOnReserved: false, default timeout).
	refusalSrv := NewMockServer(MockConfig{
		Model:            "GLM-5.3-Flash",
		ExpectedAPIKey:   sentinelSecret,
		RefuseAll:        true,
		RefuseRetryAfter: 30,
		RefuseErrorCode:  "model_reserved",
		RefuseMessage:    "reserved for maintenance",
	})
	defer refusalSrv.Close()

	refusalCfg := cfg
	refusalCfg.BaseURL = refusalSrv.BaseURL()
	refusalCfg.LiveExpectRefusal = true
	refusalCfg.FastFailOnReserved = false
	refusalStart := time.Now()
	refusalReport, err := Run(context.Background(), refusalCfg, []string{ScenarioExtendedRefusal503})
	if err != nil || !refusalReport.Passed {
		t.Fatalf("expected live refusal with default flags and 503 + Retry-After: 30 + model_reserved to pass: err=%v\n%s", err, refusalReport.FormatText())
	}
	if time.Since(refusalStart) >= 5*time.Second {
		t.Fatalf("live extended-refusal-503 blocked too long (%v); expected immediate first-response verification", time.Since(refusalStart))
	}
	if got := refusalReport.Scenarios[0].Attempts; got != 1 {
		t.Fatalf("expected single attempt for live refusal verification, got %d", got)
	}
	if got := refusalSrv.Stats().HTTPRequests; got != 1 {
		t.Fatalf("expected 1 HTTP request on live refusal stub, got %d", got)
	}

	// 4. Real live hold latency >= LiveMinHold PASSES with --live-expect-transition.
	holdSrv := NewMockServer(MockConfig{
		Model:          "GLM-5.3-Flash",
		ExpectedAPIKey: sentinelSecret,
		StartInHold:    true,
		Chunks:         []string{"woke"},
	})
	defer holdSrv.Close()
	go func() {
		<-holdSrv.HoldEntered()
		time.Sleep(80 * time.Millisecond)
		holdSrv.ReleaseHold()
	}()

	holdCfg := cfg
	holdCfg.BaseURL = holdSrv.BaseURL()
	holdCfg.LiveExpectTransition = true
	holdCfg.LiveMinHold = 50 * time.Millisecond
	holdReport, err := Run(context.Background(), holdCfg, []string{ScenarioTransitionHoldWake})
	if err != nil || !holdReport.Passed {
		t.Fatalf("expected live transition hold with real latency to pass: err=%v\n%s", err, holdReport.FormatText())
	}

	// 5. Real live cancel during hold PASSES with --live-expect-transition after
	// waiting at least LiveMinHold and reports honest pass wording.
	cancelHoldSrv := NewMockServer(MockConfig{
		Model:          "GLM-5.3-Flash",
		ExpectedAPIKey: sentinelSecret,
		StartInHold:    true,
	})
	defer cancelHoldSrv.Close()
	cancelCfg := cfg
	cancelCfg.BaseURL = cancelHoldSrv.BaseURL()
	cancelCfg.LiveExpectTransition = true
	cancelCfg.LiveMinHold = 150 * time.Millisecond
	cancelStart := time.Now()
	cancelReport, err := Run(context.Background(), cancelCfg, []string{ScenarioClientCancelDuringHold})
	if err != nil || !cancelReport.Passed {
		t.Fatalf("expected live cancel during active hold to pass: err=%v\n%s", err, cancelReport.FormatText())
	}
	if elapsed := time.Since(cancelStart); elapsed < cancelCfg.LiveMinHold {
		t.Fatalf("expected live cancel to wait at least %v, elapsed=%v", cancelCfg.LiveMinHold, elapsed)
	}
	if !strings.Contains(cancelReport.Scenarios[0].Message, "no HTTP response received before client cancel") {
		t.Fatalf("unexpected live cancel pass message: %q", cancelReport.Scenarios[0].Message)
	}
}

func TestLiveExtendedRefusalDefaultFlagsAndStatusChecks(t *testing.T) {
	const apiKey = "sk-live-refusal-default-flags"

	t.Run("default-flags-pass-on-503-retry-after-30-model-reserved", func(t *testing.T) {
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"model_reserved","code":"model_reserved","message":"GLM-5.3-Flash reserved for exclusive Spark job"}}`))
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.Mode = ModeLive
		cfg.BaseURL = srv.URL + "/v1"
		cfg.APIKey = apiKey
		cfg.BackoffScale = 1.0
		cfg.LiveExpectRefusal = true
		// Explicitly assert defaults: FastFailOnReserved=false, Timeout=30s.
		if cfg.FastFailOnReserved || cfg.Timeout != 30*time.Second {
			t.Fatalf("unexpected default config: FastFailOnReserved=%t Timeout=%v", cfg.FastFailOnReserved, cfg.Timeout)
		}

		start := time.Now()
		report, err := Run(context.Background(), cfg, []string{ScenarioExtendedRefusal503})
		elapsed := time.Since(start)
		if err != nil || !report.Passed {
			t.Fatalf("expected live extended-refusal-503 to PASS with default flags: err=%v\n%s", err, report.FormatText())
		}
		if elapsed >= 5*time.Second {
			t.Fatalf("expected immediate first-response pass, took %v", elapsed)
		}
		sc := report.Scenarios[0]
		if sc.HTTPStatus != http.StatusServiceUnavailable || sc.Attempts != 1 || sc.RetryAfterSeconds != 30 || sc.ErrorCode != "model_reserved" {
			t.Fatalf("unexpected refusal result: %+v", sc)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("expected 1 HTTP request, got %d", got)
		}
	})

	t.Run("429-model-reserved-fails-extended-refusal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"model_reserved","code":"model_reserved","message":"rate limited"}}`))
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.Mode = ModeLive
		cfg.BaseURL = srv.URL + "/v1"
		cfg.APIKey = apiKey
		cfg.BackoffScale = 1.0
		cfg.LiveExpectRefusal = true

		report, err := Run(context.Background(), cfg, []string{ScenarioExtendedRefusal503})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if report.Passed || report.Scenarios[0].Status != StatusFail {
			t.Fatalf("429 must FAIL live extended-refusal-503:\n%s", report.FormatText())
		}
	})
}

func TestLiveTransition429RejectionAndCancelHoldGuards(t *testing.T) {
	const apiKey = "sk-live-transition-guards"

	writeOpenAISSE := func(w http.ResponseWriter, text string) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", text)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}

	t.Run("429-retry-after-fails-brief-503-and-transition-hold", func(t *testing.T) {
		// Stub returns 429 + Retry-After: 1 on the first attempt of each scenario,
		// then 200 OK on attempt 2. Because Retry-After: 1 sleeps ~1s (> LiveMinHold),
		// this proves 429 retry backoff is never counted as a 503 recovery or hold.
		for _, scenario := range []string{
			ScenarioBrief503RetryAfter,
			ScenarioTransitionHoldWake,
			ScenarioTransitionHoldShrink,
		} {
			t.Run(scenario, func(t *testing.T) {
				var attempt atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if attempt.Add(1) == 1 {
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"}}`))
						return
					}
					writeOpenAISSE(w, "OK")
				}))
				defer srv.Close()

				cfg := DefaultConfig()
				cfg.Mode = ModeLive
				cfg.BaseURL = srv.URL + "/v1"
				cfg.APIKey = apiKey
				cfg.BackoffScale = 0.2 // 1s Retry-After -> 200ms (> 100ms LiveMinHold)
				cfg.LiveExpectTransition = true
				cfg.LiveMinHold = 100 * time.Millisecond

				report, err := Run(context.Background(), cfg, []string{scenario})
				if err != nil {
					t.Fatalf("Run error: %v", err)
				}
				if report.Passed || report.Scenarios[0].Status != StatusFail {
					t.Fatalf("429 + Retry-After must FAIL live %s:\n%s", scenario, report.FormatText())
				}
				if report.Scenarios[0].Attempts != 2 {
					t.Fatalf("expected 2 attempts (429 then 200), got %d", report.Scenarios[0].Attempts)
				}
			})
		}
	})

	t.Run("429-retry-after-fails-client-cancel-during-hold", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"rate limited"}}`))
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.Mode = ModeLive
		cfg.BaseURL = srv.URL + "/v1"
		cfg.APIKey = apiKey
		cfg.BackoffScale = 1.0
		cfg.LiveExpectTransition = true
		cfg.LiveMinHold = 200 * time.Millisecond

		report, err := Run(context.Background(), cfg, []string{ScenarioClientCancelDuringHold})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if report.Passed || report.Scenarios[0].Status != StatusFail {
			t.Fatalf("429 + Retry-After must FAIL live client-cancel-during-hold:\n%s", report.FormatText())
		}
		if report.Scenarios[0].HTTPStatus != http.StatusTooManyRequests {
			t.Fatalf("expected recorded HTTPStatus 429, got %d", report.Scenarios[0].HTTPStatus)
		}
	})

	t.Run("immediate-503-model-reserved-fails-client-cancel-during-hold", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"model_reserved","code":"model_reserved","message":"reserved"}}`))
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.Mode = ModeLive
		cfg.BaseURL = srv.URL + "/v1"
		cfg.APIKey = apiKey
		cfg.BackoffScale = 1.0
		cfg.LiveExpectTransition = true
		cfg.LiveMinHold = 200 * time.Millisecond

		report, err := Run(context.Background(), cfg, []string{ScenarioClientCancelDuringHold})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if report.Passed || report.Scenarios[0].Status != StatusFail {
			t.Fatalf("immediate 503 model_reserved must FAIL live client-cancel-during-hold:\n%s", report.FormatText())
		}
		if report.Scenarios[0].HTTPStatus != http.StatusServiceUnavailable {
			t.Fatalf("expected recorded HTTPStatus 503, got %d", report.Scenarios[0].HTTPStatus)
		}
	})

	t.Run("healthy-600ms-backend-fails-client-cancel-when-live-min-hold-is-longer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(600 * time.Millisecond):
				writeOpenAISSE(w, "OK")
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.Mode = ModeLive
		cfg.BaseURL = srv.URL + "/v1"
		cfg.APIKey = apiKey
		cfg.BackoffScale = 1.0
		cfg.LiveExpectTransition = true
		cfg.LiveMinHold = time.Second // Longer than the 600ms healthy backend latency.

		report, err := Run(context.Background(), cfg, []string{ScenarioClientCancelDuringHold})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if report.Passed || report.Scenarios[0].Status != StatusFail {
			t.Fatalf("healthy 600ms backend must FAIL live client-cancel-during-hold when --live-min-hold (1s) > 600ms:\n%s", report.FormatText())
		}
		if report.Scenarios[0].HTTPStatus != http.StatusOK || !report.Scenarios[0].StreamComplete {
			t.Fatalf("expected backend to complete 200 before 1s cancel, got %+v", report.Scenarios[0])
		}
	})

	t.Run("real-503-retry-after-passes-brief-503-and-transition-hold", func(t *testing.T) {
		for _, scenario := range []string{ScenarioBrief503RetryAfter, ScenarioTransitionHoldWake} {
			t.Run(scenario, func(t *testing.T) {
				srv := NewMockServer(MockConfig{
					Model:                "GLM-5.3-Flash",
					ExpectedAPIKey:       apiKey,
					Initial503Count:      1,
					Initial503RetryAfter: 1,
					Chunks:               []string{"OK"},
				})
				defer srv.Close()

				cfg := DefaultConfig()
				cfg.Mode = ModeLive
				cfg.BaseURL = srv.BaseURL()
				cfg.APIKey = apiKey
				cfg.BackoffScale = 0.05
				cfg.LiveExpectTransition = true
				cfg.LiveMinHold = 500 * time.Millisecond

				report, err := Run(context.Background(), cfg, []string{scenario})
				if err != nil || !report.Passed {
					t.Fatalf("real 503 + Retry-After recovery must PASS live %s: err=%v\n%s", scenario, err, report.FormatText())
				}
			})
		}
	})

	t.Run("bare-503-without-retry-after-fails-transition-hold-wake-while-retry-after-2-passes", func(t *testing.T) {
		var bareHits atomic.Int64
		bareSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if bareHits.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"type":"server_error","code":"upstream_unavailable","message":"unrelated 503"}}`))
				return
			}
			writeOpenAISSE(w, "OK")
		}))
		defer bareSrv.Close()

		cfg := DefaultConfig()
		cfg.Mode = ModeLive
		cfg.BaseURL = bareSrv.URL + "/v1"
		cfg.APIKey = apiKey
		cfg.BackoffScale = 0.02
		cfg.LiveExpectTransition = true
		cfg.LiveMinHold = 500 * time.Millisecond

		report, err := Run(context.Background(), cfg, []string{ScenarioTransitionHoldWake})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if report.Passed || report.Scenarios[0].Status != StatusFail {
			t.Fatalf("bare 503 without Retry-After must FAIL live transition-hold-wake:\n%s", report.FormatText())
		}

		var raHits atomic.Int64
		raSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if raHits.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"type":"service_unavailable","code":"model_transitioning","message":"waking"}}`))
				return
			}
			writeOpenAISSE(w, "OK")
		}))
		defer raSrv.Close()

		cfg.BaseURL = raSrv.URL + "/v1"
		report, err = Run(context.Background(), cfg, []string{ScenarioTransitionHoldWake})
		if err != nil || !report.Passed {
			t.Fatalf("503 with Retry-After: 2 must PASS live transition-hold-wake: err=%v\n%s", err, report.FormatText())
		}
	})

	t.Run("immediate-200-headers-with-slow-sse-body-fails-transition-hold", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, _ := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(150 * time.Millisecond)
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"slow-body\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.Mode = ModeLive
		cfg.BaseURL = srv.URL + "/v1"
		cfg.APIKey = apiKey
		cfg.BackoffScale = 1.0
		cfg.LiveExpectTransition = true
		cfg.LiveMinHold = 80 * time.Millisecond

		report, err := Run(context.Background(), cfg, []string{ScenarioTransitionHoldWake})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if report.Passed || report.Scenarios[0].Status != StatusFail {
			t.Fatalf("immediate 200 headers with slow SSE body must FAIL live transition-hold (not a pre-header hold):\n%s", report.FormatText())
		}
	})
}

func TestSecuritySanitizationRedirectsAndBaseURLValidation(t *testing.T) {
	t.Run("server-echoing-secret-in-error-code-never-leaks", func(t *testing.T) {
		const secret = "sk-echoed-secret-value-42"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, `{"error":{"type":"%s","code":"%s","message":"rejected key %s from https://user:pw@host/v1?k=%s"}}`,
				secret, secret, secret, secret)
		}))
		defer srv.Close()

		c := &Client{
			BaseURL: srv.URL + "/v1",
			Model:   "GLM-5.3-Flash",
			APIKey:  secret,
			Profile: ClientProfile{Name: "test", Format: FormatOpenAI, MaxRetries: 0},
		}
		out := c.Send(context.Background(), "secret echo test", true)
		if out.Err == nil {
			t.Fatalf("expected error")
		}
		for label, val := range map[string]string{
			"ErrorCode":    out.ErrorCode,
			"ErrorMessage": out.ErrorMessage,
			"Err":          out.Err.Error(),
		} {
			if strings.Contains(val, secret) || strings.Contains(val, "pw@") || strings.Contains(val, "?k=") {
				t.Fatalf("%s leaked secret or URL credentials: %q", label, val)
			}
		}
	})

	t.Run("base-url-rejects-embedded-credentials-and-query-without-leaking", func(t *testing.T) {
		cases := []struct {
			raw    string
			secret string
		}{
			{raw: "https://alice:topsecretpw@ai.home.kelch.io/v1", secret: "topsecretpw"},
			{raw: "https://ai.home.kelch.io/v1?api_key=querysecret123", secret: "querysecret123"},
			{raw: "ftp://ai.home.kelch.io/v1", secret: "ftp://"},
			{raw: "https:///v1", secret: ""},
		}
		for _, tc := range cases {
			_, err := ValidateBaseURL(tc.raw)
			if err == nil {
				t.Fatalf("expected ValidateBaseURL(%q) to fail", tc.raw)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("ValidateBaseURL error leaked raw input/secret %q: %v", tc.secret, err)
			}
			cfg := DefaultConfig()
			cfg.Mode = ModeLive
			cfg.BaseURL = tc.raw
			if _, err := Run(context.Background(), cfg, []string{ScenarioHealthyStreamOpenAI}); err == nil {
				t.Fatalf("expected Run to reject invalid base URL %q", tc.raw)
			} else if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("Run error leaked secret %q: %v", tc.secret, err)
			}
		}
	})

	t.Run("redirect-302-refused-and-never-forwards-credentials", func(t *testing.T) {
		const secret = "sk-never-forward-across-redirect"
		var sinkHits atomic.Int64
		sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sinkHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer sink.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, sink.URL+"/v1/chat/completions?secret="+secret, http.StatusFound)
		}))
		defer redirector.Close()

		for _, profile := range []ClientProfile{ProfilePi, ProfileClaudeCode} {
			c := &Client{
				BaseURL: redirector.URL + "/v1",
				Model:   "GLM-5.3-Flash",
				APIKey:  secret,
				Profile: profile,
			}
			out := c.Send(context.Background(), "redirect test", true)
			if !errors.Is(out.Err, ErrUnexpectedRedirect) || out.HTTPStatus != http.StatusFound {
				t.Fatalf("profile %s expected ErrUnexpectedRedirect on 302, got status=%d err=%v", profile.Name, out.HTTPStatus, out.Err)
			}
			if strings.Contains(out.Err.Error(), secret) || strings.Contains(out.ErrorMessage, secret) {
				t.Fatalf("redirect error leaked secret")
			}
		}
		if got := sinkHits.Load(); got != 0 {
			t.Fatalf("redirect target received %d requests; automatic redirects must be disabled!", got)
		}
	})
}

func TestUnauthorizedFailureNeverLeaksAPIKey(t *testing.T) {
	const sentinelSecret = "sk-wrong-secret-000111222"
	srv := NewMockServer(MockConfig{
		Model:          "GLM-5.3-Flash",
		ExpectedAPIKey: "sk-expected-key",
	})
	defer srv.Close()

	c := &Client{
		BaseURL: srv.BaseURL(),
		Model:   "GLM-5.3-Flash",
		APIKey:  sentinelSecret,
		Profile: ProfilePi,
	}
	out := c.Send(context.Background(), "auth fail test", true)
	if out.HTTPStatus != http.StatusUnauthorized || out.Err == nil {
		t.Fatalf("expected 401 unauthorized, got %+v", out)
	}
	if strings.Contains(out.Err.Error(), sentinelSecret) || strings.Contains(out.ErrorMessage, sentinelSecret) {
		t.Fatalf("API key leaked into error output")
	}
}

func TestResolveScenarios(t *testing.T) {
	all, err := ResolveScenarios("all")
	if err != nil || len(all) != 10 {
		t.Fatalf("expected 10 scenarios for 'all', got %d err=%v", len(all), err)
	}
	subset, err := ResolveScenarios("healthy-stream-openai, mid-sse-cut, healthy-stream-openai")
	if err != nil || len(subset) != 2 {
		t.Fatalf("expected 2 deduplicated scenarios, got %v err=%v", subset, err)
	}
	if _, err := ResolveScenarios("does-not-exist"); err == nil {
		t.Fatalf("expected error for invalid scenario name")
	}
}
