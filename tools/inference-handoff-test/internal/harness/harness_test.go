package harness

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAllOfflineScenariosPass(t *testing.T) {
	cfg := DefaultConfig()
	cfg.WakeHoldDuration = 60 * time.Millisecond
	cfg.ShrinkHoldDuration = 90 * time.Millisecond
	cfg.BackoffScale = 0.01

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

	// Verify key invariants across each required scenario.
	if sc := byName[ScenarioHealthyStreamOpenAI]; sc.EngineAcceptances != 1 || !sc.StreamComplete || sc.DuplicateStarts != 0 {
		t.Fatalf("unexpected healthy-stream-openai result: %+v", sc)
	}
	if sc := byName[ScenarioHealthyStreamAnthropic]; sc.EngineAcceptances != 1 || !sc.StreamComplete || sc.Format != FormatAnthropic {
		t.Fatalf("unexpected healthy-stream-anthropic result: %+v", sc)
	}
	if sc := byName[ScenarioBrief503RetryAfter]; sc.EngineAcceptances != 1 || sc.Attempts != 2 || !sc.RetryAfterHonored {
		t.Fatalf("unexpected brief-503-retry-after result: %+v", sc)
	}
	if sc := byName[ScenarioExtendedRefusal503]; sc.HTTPStatus != 503 || sc.EngineAcceptances != 0 || sc.Attempts != 1 || sc.ErrorCode != "model_reserved" || sc.RetryAfterSeconds != 30 {
		t.Fatalf("unexpected extended-refusal-503 result: %+v", sc)
	}
	if sc := byName[ScenarioPreHeaderDrop]; sc.EngineAcceptances != 2 || sc.DuplicateStarts != 1 || sc.HTTPStatus != 200 {
		t.Fatalf("unexpected pre-header-drop result: %+v", sc)
	}
	if sc := byName[ScenarioMidSSECut]; sc.StreamComplete || sc.EngineAcceptances != 1 || sc.HTTPStatus != 200 {
		t.Fatalf("unexpected mid-sse-cut result: %+v", sc)
	}
	if sc := byName[ScenarioClientCancelDuringHold]; sc.EngineAcceptances != 0 || sc.LeakedGenerations != 0 {
		t.Fatalf("unexpected client-cancel-during-hold result: %+v", sc)
	}
	if sc := byName[ScenarioTransitionHoldWake]; sc.EngineAcceptances != 1 || sc.Attempts != 1 || sc.TTFTMs < 45 {
		t.Fatalf("unexpected transition-hold-wake result: %+v", sc)
	}
	if sc := byName[ScenarioTransitionHoldShrink]; sc.EngineAcceptances != 1 || sc.Attempts != 1 || sc.TTFTMs < 75 {
		t.Fatalf("unexpected transition-hold-shrink result: %+v", sc)
	}
	if sc := byName[ScenarioInFlightDrainBarrier]; sc.EngineAcceptances != 2 || sc.DuplicateStarts != 0 || sc.LeakedGenerations != 0 || !sc.StreamComplete {
		t.Fatalf("unexpected in-flight-drain-barrier result: %+v", sc)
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

func TestAnthropicMidSSECutRejected(t *testing.T) {
	srv := NewMockServer(MockConfig{
		Model:          "Muse-Glimmer-1.5",
		MidSSECutCount: 1,
		Chunks:         []string{"first-chunk", "second-chunk"},
	})
	defer srv.Close()

	c := &Client{
		BaseURL: srv.BaseURL(),
		Model:   "Muse-Glimmer-1.5",
		Profile: ProfileClaudeCode,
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
		Profile:      ProfilePi,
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
	if !errors.Is(outB.Err, ErrExtendedRefusal) || outB.HTTPStatus != 503 || outB.ErrorCode != "model_reserved" {
		t.Fatalf("stream B must receive fast 503 refusal, got %+v", outB)
	}
	if stats.EngineAcceptances != 1 || stats.Refusals != 1 || stats.LeakedGenerations != 0 {
		t.Fatalf("unexpected barrier stats: %+v", stats)
	}
}

func TestClientProfilesAndBackoff(t *testing.T) {
	for _, name := range []string{"pi", "claude-code", "codex", "hermes"} {
		p, err := LookupProfile(name)
		if err != nil {
			t.Fatalf("LookupProfile(%q) failed: %v", name, err)
		}
		if p.MaxRetries < 3 {
			t.Fatalf("profile %q has unexpected retry count %d", name, p.MaxRetries)
		}
	}
	if _, err := LookupProfile("unknown-client"); err == nil {
		t.Fatalf("expected error for unknown client profile")
	}
	// Verify Pi exponential backoff schedule (~2s, ~4s, ~8s = 14s).
	if d1, d2, d3 := ProfilePi.BackoffForAttempt(1), ProfilePi.BackoffForAttempt(2), ProfilePi.BackoffForAttempt(3); d1 != 2*time.Second || d2 != 4*time.Second || d3 != 8*time.Second {
		t.Fatalf("unexpected Pi backoff schedule: %v, %v, %v", d1, d2, d3)
	}
}

func TestLiveModeAgainstLocalGatewayMockAndSecretRedaction(t *testing.T) {
	const sentinelSecret = "sk-super-secret-never-print-987654321"
	srv := NewMockServer(MockConfig{
		Model:          "GLM-5.3-Flash",
		ExpectedAPIKey: sentinelSecret,
		Chunks:         []string{"OK"},
	})
	defer srv.Close()

	// Embed fake credentials in base URL too to verify RedactURL strips them.
	rawURL := strings.Replace(srv.BaseURL(), "http://", "http://user:urlsecret@", 1)

	cfg := DefaultConfig()
	cfg.Mode = ModeLive
	cfg.BaseURL = rawURL
	cfg.Model = "GLM-5.3-Flash"
	cfg.APIKey = sentinelSecret
	cfg.BackoffScale = 1.0

	report, err := Run(context.Background(), cfg, AllScenarioNames())
	if err != nil {
		t.Fatalf("live Run failed: %v", err)
	}
	// extended-refusal-503 expects 503 on live; test healthy + skip scenarios cleanly.
	healthyCfg := cfg
	healthyReport, err := Run(context.Background(), healthyCfg, []string{
		ScenarioHealthyStreamOpenAI,
		ScenarioHealthyStreamAnthropic,
		ScenarioPreHeaderDrop,
		ScenarioMidSSECut,
		ScenarioInFlightDrainBarrier,
	})
	if err != nil {
		t.Fatalf("live healthy Run failed: %v", err)
	}
	if !healthyReport.Passed {
		t.Fatalf("expected live healthy + skipped scenarios to pass:\n%s", healthyReport.FormatText())
	}
	if healthyReport.Summary.Passed != 2 || healthyReport.Summary.Skipped != 3 || healthyReport.Summary.Failed != 0 {
		t.Fatalf("unexpected live summary: %+v", healthyReport.Summary)
	}

	jsonBytes, err := report.FormatJSON()
	if err != nil {
		t.Fatalf("FormatJSON failed: %v", err)
	}
	combined := string(jsonBytes) + "\n" + report.FormatText()
	if strings.Contains(combined, sentinelSecret) || strings.Contains(combined, "urlsecret") {
		t.Fatalf("secret leaked into report output!")
	}
	// Verify valid JSON structure.
	var decoded Report
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		t.Fatalf("report JSON did not unmarshal cleanly: %v", err)
	}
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
