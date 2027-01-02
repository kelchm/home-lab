package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/metrics"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

func TestRefuseModeReturns503AndValidErrorJSON(t *testing.T) {
	var backendCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	reg := metrics.NewRegistry(false)
	srv, err := NewServer(Config{
		Upstreams: map[string]string{
			types.ModelGLM:     upstream.URL,
			types.ModelGlimmer: upstream.URL,
		},
		Metrics: reg,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	exp := time.Date(2027, 1, 2, 14, 30, 0, 0, time.UTC)
	srv.SetState(types.ModelGLM, ModelState{
		Mode:            ModeRefuse,
		ReservationName: "bench-full-sparks",
		ExpiresAt:       &exp,
		Reason:          "2-spark benchmark",
	})

	// Test both direct model ID and "spark" alias.
	for _, model := range []string{types.ModelGLM, types.AliasSpark} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("model=%s: status = %d, want 503", model, rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "30" {
			t.Fatalf("model=%s: Retry-After = %q, want 30", model, got)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("model=%s: Content-Type = %q, want application/json", model, ct)
		}
		var body struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("model=%s: invalid JSON body: %v (%s)", model, err, rec.Body.String())
		}
		if body.Type != "error" || body.Error.Type != "overloaded_error" || body.Error.Code != "model_reserved" {
			t.Fatalf("model=%s: unexpected error JSON: %+v", model, body)
		}
		if !strings.Contains(body.Error.Message, "bench-full-sparks") || !strings.Contains(body.Error.Message, "2027-01-02T14:30:00Z") {
			t.Fatalf("model=%s: message missing reservation name or expiry: %q", model, body.Error.Message)
		}
	}

	if backendCalls.Load() != 0 {
		t.Fatalf("expected 0 backend calls during Refuse mode, got %d", backendCalls.Load())
	}
	if got := reg.HandoffRequestCount(types.ModelGLM, "refuse", "refused"); got != 2 {
		t.Fatalf("refused metric count = %d, want 2", got)
	}
}

func TestHoldModeClientDisconnectCancelsWithZeroBackendCalls(t *testing.T) {
	var backendCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	reg := metrics.NewRegistry(false)
	srv, err := NewServer(Config{
		Upstreams: map[string]string{
			types.ModelGlimmer: upstream.URL,
		},
		DefaultHoldTTL: 10 * time.Second,
		Metrics:        reg,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeHold,
		ReservationName: "glimmer-reload",
		HoldTTL:         5 * time.Second,
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions",
		strings.NewReader(`{"model":"Muse-Glimmer-1.5"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		srv.ServeHTTP(rec, req)
		close(done)
	}()

	// Wait until the request is registered as held.
	deadline := time.Now().Add(2 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for held request gauge == 1")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Simulate client disconnecting while held.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP did not exit promptly on client cancel")
	}

	if rec.Code != StatusClientClosed {
		t.Fatalf("status = %d, want %d", rec.Code, StatusClientClosed)
	}
	if backendCalls.Load() != 0 {
		t.Fatalf("expected 0 backend calls on client disconnect, got %d", backendCalls.Load())
	}
	if got := reg.HandoffHeld(types.ModelGlimmer); got != 0 {
		t.Fatalf("held gauge after disconnect = %d, want 0", got)
	}
	if got := reg.HandoffRequestCount(types.ModelGlimmer, "hold", "client_canceled"); got != 1 {
		t.Fatalf("client_canceled metric = %d, want 1", got)
	}
}

func TestHoldToPassThroughForwardsCleanly(t *testing.T) {
	var backendCalls atomic.Int32
	var receivedPath string
	var receivedBody string
	var mu sync.Mutex

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		receivedPath = r.URL.Path
		receivedBody = string(raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer upstream.Close()

	reg := metrics.NewRegistry(false)
	srv, err := NewServer(Config{
		Upstreams: map[string]string{
			types.ModelGlimmer: upstream.URL,
		},
		Metrics: reg,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeHold,
		ReservationName: "glimmer-wake",
		HoldTTL:         5 * time.Second,
	})

	reqBody := `{"model":"Muse-Glimmer-1.5","messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions",
		strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		srv.ServeHTTP(rec, req)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for request to enter Hold")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Release hold -> PassThrough.
	srv.SetState(types.ModelGlimmer, ModelState{Mode: ModePassThrough})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("held request did not resume after SetState(PassThrough)")
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if backendCalls.Load() != 1 {
		t.Fatalf("backend calls = %d, want 1", backendCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if receivedPath != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want /v1/chat/completions", receivedPath)
	}
	if receivedBody != reqBody {
		t.Fatalf("upstream body mismatch: got %q", receivedBody)
	}
	if got := reg.HandoffRequestCount(types.ModelGlimmer, "hold", "hold_forwarded"); got != 1 {
		t.Fatalf("hold_forwarded metric = %d, want 1", got)
	}
}

func TestHoldTimeoutReturns503RetryAfter5(t *testing.T) {
	var backendCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
	}))
	defer upstream.Close()

	reg := metrics.NewRegistry(false)
	srv, err := NewServer(Config{
		Upstreams: map[string]string{types.ModelGlimmer: upstream.URL},
		Metrics:   reg,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeHold,
		ReservationName: "glimmer-res",
		HoldTTL:         40 * time.Millisecond,
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Muse-Glimmer-1.5"}`))
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("Retry-After = %q, want 5", got)
	}
	if !strings.Contains(rec.Body.String(), `"model_transition_timeout"`) {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
	if backendCalls.Load() != 0 {
		t.Fatalf("expected 0 backend calls on hold timeout, got %d", backendCalls.Load())
	}
}

func TestHoldToRefuseTransitionUnblocksWaiters(t *testing.T) {
	var backendCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
	}))
	defer upstream.Close()

	reg := metrics.NewRegistry(false)
	srv, err := NewServer(Config{
		Upstreams: map[string]string{types.ModelGlimmer: upstream.URL},
		Metrics:   reg,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeHold,
		ReservationName: "glimmer-drain",
		HoldTTL:         5 * time.Second,
	})

	const n = 5
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, n)
	for i := range n {
		recs[i] = httptest.NewRecorder()
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Muse-Glimmer-1.5"}`))
			srv.ServeHTTP(recs[idx], req)
		}(i)
	}

	deadline := time.Now().Add(2 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d held requests, got %d", n, reg.HandoffHeld(types.ModelGlimmer))
		}
		time.Sleep(5 * time.Millisecond)
	}

	exp := time.Date(2027, 1, 2, 16, 0, 0, 0, time.UTC)
	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeRefuse,
		ReservationName: "glimmer-drain",
		ExpiresAt:       &exp,
	})

	wg.Wait()
	for i, rec := range recs {
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("waiter %d status = %d, want 503", i, rec.Code)
		}
		if rec.Header().Get("Retry-After") != "30" {
			t.Fatalf("waiter %d Retry-After = %q, want 30", i, rec.Header().Get("Retry-After"))
		}
	}
	if backendCalls.Load() != 0 {
		t.Fatalf("expected 0 backend calls, got %d", backendCalls.Load())
	}
	if reg.HandoffHeld(types.ModelGlimmer) != 0 {
		t.Fatalf("expected 0 held requests after transition, got %d", reg.HandoffHeld(types.ModelGlimmer))
	}
}

func TestBodyCapAndNoSecretLogging(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Closed upstream triggers error log path.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	upstreamURL := upstream.URL
	upstream.Close()

	srv, err := NewServer(Config{
		Upstreams:    map[string]string{types.ModelGLM: upstreamURL},
		MaxBodyBytes: 64,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Oversized body returns 413.
	overRec := httptest.NewRecorder()
	overReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(strings.Repeat("a", 128)))
	srv.ServeHTTP(overRec, overReq)
	if overRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", overRec.Code)
	}

	// Upstream failure must NEVER log Authorization or x-api-key.
	failRec := httptest.NewRecorder()
	failReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"GLM-5.3-Flash"}`))
	failReq.Header.Set("Authorization", "Bearer super-secret-bearer-token")
	failReq.Header.Set("x-api-key", "super-secret-anthropic-key")
	srv.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("upstream down status = %d, want 502", failRec.Code)
	}
	logs := logBuf.String()
	if strings.Contains(logs, "super-secret-bearer-token") || strings.Contains(logs, "super-secret-anthropic-key") {
		t.Fatalf("sensitive auth header leaked into logs: %s", logs)
	}
}
