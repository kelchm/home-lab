package handoff

import (
	"bytes"
	"context"
	"crypto/sha256"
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

	// Upstream failure must NEVER log Authorization, x-api-key, URL query params, or userinfo.
	failRec := httptest.NewRecorder()
	failReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?api_key=super-secret-query-key", strings.NewReader(`{"model":"GLM-5.3-Flash"}`))
	failReq.Header.Set("Authorization", "Bearer super-secret-bearer-token")
	failReq.Header.Set("x-api-key", "super-secret-anthropic-key")
	srv.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("upstream down status = %d, want 502", failRec.Code)
	}
	logs := logBuf.String()
	for _, secret := range []string{"super-secret-bearer-token", "super-secret-anthropic-key", "super-secret-query-key"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("sensitive value %q leaked into logs: %s", secret, logs)
		}
	}

	// Upstream URL with embedded userinfo must also be scrubbed from transport error logs.
	logBuf.Reset()
	srvUserInfo, err := NewServer(Config{
		Upstreams: map[string]string{types.ModelGLM: "http://svcuser:super-secret-userinfo@127.0.0.1:1"},
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("NewServer userinfo: %v", err)
	}
	uiRec := httptest.NewRecorder()
	uiReq := httptest.NewRequest(http.MethodPost, "/models/GLM-5.3-Flash/v1/chat/completions?token=another-secret", strings.NewReader(`{}`))
	srvUserInfo.ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusBadGateway {
		t.Fatalf("userinfo upstream down status = %d, want 502", uiRec.Code)
	}
	logs = logBuf.String()
	for _, secret := range []string{"super-secret-userinfo", "svcuser", "another-secret"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("sensitive URL credential/query %q leaked into logs: %s", secret, logs)
		}
	}
}

type countingReader struct {
	reads atomic.Int32
	data  *strings.Reader
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.reads.Add(1)
	return c.data.Read(p)
}

func TestRefuseModeZeroBodyAllocation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv, err := NewServer(Config{
		Upstreams: map[string]string{types.ModelGLM: upstream.URL},
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.SetState(types.ModelGLM, ModelState{Mode: ModeRefuse, ReservationName: "res-zero-alloc"})

	for _, tc := range []struct {
		name   string
		path   string
		header string
	}{
		{name: "path prefix", path: "/models/GLM-5.3-Flash/v1/chat/completions"},
		{name: "header alias", path: "/v1/chat/completions", header: "spark"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingReader{data: strings.NewReader(strings.Repeat("x", 1024))}
			req := httptest.NewRequest(http.MethodPost, tc.path, body)
			if tc.header != "" {
				req.Header.Set("X-Compute-Model", tc.header)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rec.Code)
			}
			if body.reads.Load() != 0 {
				t.Fatalf("Refuse mode read body %d times, want 0", body.reads.Load())
			}
		})
	}
}

func TestHoldAggregateBufferCapAndConcurrentHeldCap(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	reg := metrics.NewRegistry(false)
	srv, err := NewServer(Config{
		Upstreams:             map[string]string{types.ModelGlimmer: upstream.URL},
		MaxBodyBytes:          1024,
		MaxTotalBufferedBytes: 512,
		MaxConcurrentHeld:     2,
		Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:               reg,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	// Verify default ResponseHeaderTimeout is 0 (no 5-minute mid-generation cutoff).
	if tr, ok := srv.client.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != 0 {
		t.Fatalf("expected ResponseHeaderTimeout == 0, got %+v", srv.client.Transport)
	}

	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeHold,
		ReservationName: "cap-test",
		HoldTTL:         5 * time.Second,
	})

	// 1. First held request consumes 400 bytes of the 512-byte aggregate cap.
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions",
			strings.NewReader(strings.Repeat("a", 400))).WithContext(ctx1)
		srv.ServeHTTP(httptest.NewRecorder(), req)
		close(done1)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for first held request")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 2. Second request with 200 bytes (400+200 > 512) MUST be rejected immediately with 503 Retry-After: 5 before buffering!
	overBody := &countingReader{data: strings.NewReader(strings.Repeat("b", 200))}
	overReq := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", overBody)
	overReq.ContentLength = 200
	overRec := httptest.NewRecorder()
	srv.ServeHTTP(overRec, overReq)
	if overRec.Code != http.StatusServiceUnavailable || overRec.Header().Get("Retry-After") != "5" {
		t.Fatalf("aggregate buffer cap rejection = (%d, Retry-After=%q), want (503, 5)", overRec.Code, overRec.Header().Get("Retry-After"))
	}
	if overBody.reads.Load() != 0 {
		t.Fatalf("expected 0 body reads when ContentLength exceeds aggregate cap, got %d", overBody.reads.Load())
	}

	// 2b. Chunked (ContentLength == -1) request streaming 200 bytes (400+200 > 512) MUST also fail with 503 Retry-After: 5!
	chunkedReq := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", strings.NewReader(strings.Repeat("z", 200)))
	chunkedReq.ContentLength = -1
	chunkedRec := httptest.NewRecorder()
	srv.ServeHTTP(chunkedRec, chunkedReq)
	if chunkedRec.Code != http.StatusServiceUnavailable || chunkedRec.Header().Get("Retry-After") != "5" {
		t.Fatalf("chunked aggregate buffer cap rejection = (%d, Retry-After=%q), want (503, 5)", chunkedRec.Code, chunkedRec.Header().Get("Retry-After"))
	}

	// 3. Second small request (50 bytes, total 450 <= 512) fills the 2nd held slot (MaxConcurrentHeld=2).
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions",
			strings.NewReader(strings.Repeat("c", 50))).WithContext(ctx2)
		srv.ServeHTTP(httptest.NewRecorder(), req)
		close(done2)
	}()

	deadline = time.Now().Add(2 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != 2 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for second held request")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 4. Third request exceeds MaxConcurrentHeld=2 -> immediate 503 Retry-After: 5 with zero body reads!
	thirdBody := &countingReader{data: strings.NewReader("{}")}
	thirdReq := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", thirdBody)
	thirdRec := httptest.NewRecorder()
	srv.ServeHTTP(thirdRec, thirdReq)
	if thirdRec.Code != http.StatusServiceUnavailable || thirdRec.Header().Get("Retry-After") != "5" {
		t.Fatalf("concurrent held cap rejection = (%d, Retry-After=%q), want (503, 5)", thirdRec.Code, thirdRec.Header().Get("Retry-After"))
	}
	if thirdBody.reads.Load() != 0 {
		t.Fatalf("expected 0 body reads when MaxConcurrentHeld exceeded, got %d", thirdBody.reads.Load())
	}

	// Cancel held requests and verify buffered bytes + held slots return to 0.
	cancel1()
	cancel2()
	<-done1
	<-done2
	if bytesInFlight, held := srv.InFlightStats(); bytesInFlight != 0 || held != 0 {
		t.Fatalf("expected (0, 0) in-flight stats after cleanup, got (%d, %d)", bytesInFlight, held)
	}
}

func TestConnectionNominatedHopByHopHeadersStripped(t *testing.T) {
	var seenReqHeaders http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenReqHeaders = r.Header.Clone()
		w.Header().Add("Connection", "keep-alive, X-Upstream-Hop")
		w.Header().Set("X-Upstream-Hop", "must-be-stripped")
		w.Header().Set("X-Preserved-Resp", "keep-me")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv, err := NewServer(Config{
		Upstreams: map[string]string{types.ModelGLM: upstream.URL},
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/models/GLM-5.3-Flash/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Add("Connection", "keep-alive, X-Client-Hop, X-Another-Hop")
	req.Header.Set("X-Client-Hop", "strip-me")
	req.Header.Set("X-Another-Hop", "strip-me-too")
	req.Header.Set("X-Request-Id", "req-123")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if seenReqHeaders.Get("X-Client-Hop") != "" || seenReqHeaders.Get("X-Another-Hop") != "" {
		t.Fatalf("Connection-nominated request headers leaked upstream: %+v", seenReqHeaders)
	}
	if seenReqHeaders.Get("X-Request-Id") != "req-123" {
		t.Fatalf("expected X-Request-Id forwarded, got %q", seenReqHeaders.Get("X-Request-Id"))
	}
	if rec.Header().Get("X-Upstream-Hop") != "" || rec.Header().Get("Connection") != "" {
		t.Fatalf("Connection-nominated response headers leaked to client: %+v", rec.Header())
	}
	if rec.Header().Get("X-Preserved-Resp") != "keep-me" {
		t.Fatalf("expected X-Preserved-Resp preserved, got %q", rec.Header().Get("X-Preserved-Resp"))
	}
}

type smallPacketReader struct {
	data  []byte
	off   int
	chunk int
}

func (s *smallPacketReader) Read(p []byte) (int, error) {
	if s.off >= len(s.data) {
		return 0, io.EOF
	}
	n := min(len(p), s.chunk, len(s.data)-s.off)
	copy(p[:n], s.data[s.off:s.off+n])
	s.off += n
	return n, nil
}

// Regression test for Opus High #2: verify exact Content-Length preallocation,
// fixed-chunk streaming (no slice-doubling, no concatenation copy) for unknown-
// length chunked bodies across small TCP reads, byte-for-byte upstream fidelity,
// and clean sequential 20/40/63 MiB held bursts returning to zero buffered bytes.
func TestBufferedBodyPreallocChunkedFidelityAndLargeSequentialBursts(t *testing.T) {
	var lastDigest [32]byte
	var lastLen int64
	var lastContentLength int64
	var mu sync.Mutex

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		n, err := io.Copy(h, r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		copy(lastDigest[:], h.Sum(nil))
		lastLen = n
		lastContentLength = r.ContentLength
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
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

	makePayload := func(size int) ([]byte, [32]byte) {
		prefix := []byte(`{"model":"Muse-Glimmer-1.5","prompt":"`)
		suffix := []byte(`"}`)
		buf := make([]byte, size)
		copy(buf, prefix)
		fillEnd := size - len(suffix)
		for i := len(prefix); i < fillEnd; i++ {
			buf[i] = byte('a' + (i % 26))
		}
		copy(buf[fillEnd:], suffix)
		return buf, sha256.Sum256(buf)
	}

	// 1. Direct unit check of readBodyWithAggregateCap chunk packing on both
	// known-length and slow-packet chunked bodies (2 MiB).
	payload2M, digest2M := makePayload(2 << 20)
	knownReq := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", bytes.NewReader(payload2M))
	bodyKnown, releaseKnown, err := srv.readBodyWithAggregateCap(httptest.NewRecorder(), knownReq)
	if err != nil {
		t.Fatalf("readBody known-length: %v", err)
	}
	if len(bodyKnown.chunks) != 1 || bodyKnown.Len() != int64(len(payload2M)) {
		t.Fatalf("known-length expected 1 exact chunk of %d bytes, got %d chunks / %d bytes",
			len(payload2M), len(bodyKnown.chunks), bodyKnown.Len())
	}
	gotKnown, _ := io.ReadAll(bodyKnown.Reader())
	if sha256.Sum256(gotKnown) != digest2M {
		t.Fatal("known-length bufferedBody digest mismatch")
	}
	releaseKnown()

	chunkedReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &smallPacketReader{data: payload2M, chunk: 7 * 1024})
	chunkedReq.ContentLength = -1
	bodyChunked, releaseChunked, err := srv.readBodyWithAggregateCap(httptest.NewRecorder(), chunkedReq)
	if err != nil {
		t.Fatalf("readBody chunked: %v", err)
	}
	wantChunks := int((int64(len(payload2M)) + chunkedReadBufferSize - 1) / chunkedReadBufferSize)
	if len(bodyChunked.chunks) != wantChunks || bodyChunked.Len() != int64(len(payload2M)) {
		t.Fatalf("chunked expected %d packed 256KiB chunks of %d bytes, got %d chunks / %d bytes",
			wantChunks, len(payload2M), len(bodyChunked.chunks), bodyChunked.Len())
	}
	// Verify model extraction streams cleanly over chunks without consuming Reader state.
	if gotModel := extractModelFromBody(bodyChunked); gotModel != types.ModelGlimmer {
		t.Fatalf("extractModelFromBody(chunked) = %q, want %q", gotModel, types.ModelGlimmer)
	}
	gotChunked, _ := io.ReadAll(bodyChunked.Reader())
	if sha256.Sum256(gotChunked) != digest2M {
		t.Fatal("chunked bufferedBody digest mismatch")
	}
	releaseChunked()

	if bytesInFlight, held := srv.InFlightStats(); bytesInFlight != 0 || held != 0 {
		t.Fatalf("expected (0, 0) stats after direct buffer release, got (%d, %d)", bytesInFlight, held)
	}

	// 2. End-to-end sequential 20 MiB, 40 MiB, and 63 MiB held requests (covering
	// both known Content-Length and chunked transfer encoding on fallback path).
	cases := []struct {
		name    string
		sizeMiB int
		chunked bool
		path    string
	}{
		{name: "20MiB_known", sizeMiB: 20, chunked: false, path: "/models/Muse-Glimmer-1.5/v1/chat/completions"},
		{name: "40MiB_chunked_fallback", sizeMiB: 40, chunked: true, path: "/v1/chat/completions"},
		{name: "63MiB_known", sizeMiB: 63, chunked: false, path: "/models/Muse-Glimmer-1.5/v1/chat/completions"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.SetState(types.ModelGlimmer, ModelState{
				Mode:            ModeHold,
				ReservationName: "burst-" + tc.name,
				HoldTTL:         5 * time.Second,
			})

			size := tc.sizeMiB << 20
			payload, wantDigest := makePayload(size)
			var reader io.Reader = bytes.NewReader(payload)
			if tc.chunked {
				reader = &smallPacketReader{data: payload, chunk: 32 * 1024}
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, reader)
			if tc.chunked {
				req.ContentLength = -1
			}
			rec := httptest.NewRecorder()

			done := make(chan struct{})
			go func() {
				srv.ServeHTTP(rec, req)
				close(done)
			}()

			deadline := time.Now().Add(5 * time.Second)
			for reg.HandoffHeld(types.ModelGlimmer) != 1 {
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for %s to enter Hold", tc.name)
				}
				time.Sleep(5 * time.Millisecond)
			}

			srv.SetState(types.ModelGlimmer, ModelState{Mode: ModePassThrough})
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for %s forward", tc.name)
			}

			if rec.Code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200 (%s)", tc.name, rec.Code, rec.Body.String())
			}
			mu.Lock()
			gotLen, gotCL, gotDigest := lastLen, lastContentLength, lastDigest
			mu.Unlock()
			if gotLen != int64(size) || gotCL != int64(size) || gotDigest != wantDigest {
				t.Fatalf("%s upstream mismatch: len=%d cl=%d (want %d), digestMatch=%t",
					tc.name, gotLen, gotCL, size, gotDigest == wantDigest)
			}
			if bytesInFlight, held := srv.InFlightStats(); bytesInFlight != 0 || held != 0 {
				t.Fatalf("%s leaked stats: (%d, %d)", tc.name, bytesInFlight, held)
			}
		})
	}
}

func TestExtractModelFromReaderEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "model at start",
			body: `{"model":"spark","messages":[{"role":"user","content":"hi"}]}`,
			want: types.ModelGLM,
		},
		{
			name: "model after nested objects arrays and escaped quotes",
			body: `{"messages":[{"role":"user","content":"{\"model\":\"wrong\"}","meta":{"model":"also-wrong"}}],"temperature":0.1,"stream":false,"extra":null,"model":"Muse-Glimmer-1.5"}`,
			want: types.ModelGlimmer,
		},
		{
			name: "unicode escaped key and value",
			body: `{"\u006dodel":"\u0047LM-5.3-Flash"}`,
			want: types.ModelGLM,
		},
		{
			name: "non-string model skipped until valid or empty",
			body: `{"model":null,"messages":[]}`,
			want: "",
		},
		{
			name: "non-object JSON",
			body: `["GLM-5.3-Flash"]`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractModelFromReader(strings.NewReader(tc.body)); got != tc.want {
				t.Fatalf("extractModelFromReader = %q, want %q", got, tc.want)
			}
		})
	}
}

// Regression test for Opus Blocker: when upstream immediately replies 413
// without draining the request body, http.Transport's writeLoop may still be
// reading from chunkedReader while ServeHTTP returns and calls bufferedBody.reset().
// reset() must drop b.chunks without mutating elements of the shared slice.
func TestEarly413MultiChunkResponseRaceFree(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Deliberately reply 413 immediately without reading r.Body.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(`{"error":"payload too large"}`))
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

	const payloadSize = 8 << 20 // 8 MiB (32 x 256 KiB chunks)
	prefix := []byte(`{"model":"Muse-Glimmer-1.5","prompt":"`)
	suffix := []byte(`"}`)
	payload := make([]byte, payloadSize)
	copy(payload, prefix)
	for i := len(prefix); i < payloadSize-len(suffix); i++ {
		payload[i] = byte('a' + (i % 26))
	}
	copy(payload[payloadSize-len(suffix):], suffix)

	// Exercise the fallback path (buffers multi-chunk body, forwards chunkedReader,
	// immediately calls defer releaseBytes() -> body.reset() on early 413).
	for i := range 6 {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &smallPacketReader{data: payload, chunk: 64 * 1024})
		req.ContentLength = -1
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("iter %d: status = %d, want 413 (%s)", i, rec.Code, rec.Body.String())
		}
		if bytesInFlight, held := srv.InFlightStats(); bytesInFlight != 0 || held != 0 {
			t.Fatalf("iter %d: leaked stats (%d, %d)", i, bytesInFlight, held)
		}
	}

	// Also exercise Hold -> PassThrough release into an early-413 upstream.
	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeHold,
		ReservationName: "early-413-hold",
		HoldTTL:         5 * time.Second,
	})
	req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", &smallPacketReader{data: payload, chunk: 64 * 1024})
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.ServeHTTP(rec, req)
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for request to enter Hold")
		}
		time.Sleep(5 * time.Millisecond)
	}
	srv.SetState(types.ModelGlimmer, ModelState{Mode: ModePassThrough})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for held early-413 request to complete")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("held early-413 status = %d, want 413 (%s)", rec.Code, rec.Body.String())
	}
	if bytesInFlight, held := srv.InFlightStats(); bytesInFlight != 0 || held != 0 {
		t.Fatalf("held early-413 leaked stats (%d, %d)", bytesInFlight, held)
	}
}

type blockingChunkReader struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	payload []byte
	off     int
}

func (b *blockingChunkReader) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	if b.off >= len(b.payload) {
		return 0, io.EOF
	}
	n := copy(p, b.payload[b.off:])
	b.off += n
	return n, nil
}

// Regression test for Astra item #2: slow/concurrent chunked readers must
// reserve their chunk capacity against MaxTotalBufferedBytes BEFORE allocating
// the chunk buffer, so concurrent slow readers cannot exceed the aggregate cap
// even before finishing a chunk read, and unused tail bytes are returned once
// the read finishes short or hits EOF.
func TestSlowConcurrentChunkedReadersRespectAggregateCapBeforeChunkCompletes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	const capBytes = 2 * chunkedReadBufferSize // 512 KiB
	reg := metrics.NewRegistry(false)
	srv, err := NewServer(Config{
		Upstreams:             map[string]string{types.ModelGlimmer: upstream.URL},
		MaxBodyBytes:          2 << 20,
		MaxTotalBufferedBytes: capBytes,
		MaxConcurrentHeld:     16,
		Metrics:               reg,
		Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv.SetState(types.ModelGlimmer, ModelState{
		Mode:            ModeHold,
		ReservationName: "slow-chunked-cap",
		HoldTTL:         5 * time.Second,
	})

	// 1. Start two slow chunked readers; each reserves 256 KiB before Read blocks.
	smallPayload := []byte(`{"model":"Muse-Glimmer-1.5"}`)
	r1 := &blockingChunkReader{started: make(chan struct{}), release: make(chan struct{}), payload: smallPayload}
	r2 := &blockingChunkReader{started: make(chan struct{}), release: make(chan struct{}), payload: smallPayload}

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", r1).WithContext(ctx1)
		req.ContentLength = -1
		srv.ServeHTTP(httptest.NewRecorder(), req)
		close(done1)
	}()

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", r2).WithContext(ctx2)
		req.ContentLength = -1
		srv.ServeHTTP(httptest.NewRecorder(), req)
		close(done2)
	}()

	<-r1.started
	<-r2.started

	// Both readers are blocked mid-chunk-read; aggregate reserved bytes must
	// already equal capBytes (512 KiB) and never exceed it.
	if inFlight, _ := srv.InFlightStats(); inFlight != capBytes {
		t.Fatalf("in-flight reserved bytes mid-chunk-read = %d, want %d", inFlight, capBytes)
	}

	// A 3rd concurrent chunked reader MUST fail immediately with 503 and 0 reads
	// while the first two readers are still blocked mid-chunk.
	thirdBody := &countingReader{data: strings.NewReader(`{"model":"Muse-Glimmer-1.5"}`)}
	thirdReq := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", thirdBody)
	thirdReq.ContentLength = -1
	thirdRec := httptest.NewRecorder()
	srv.ServeHTTP(thirdRec, thirdReq)
	if thirdRec.Code != http.StatusServiceUnavailable || thirdRec.Header().Get("Retry-After") != "5" {
		t.Fatalf("3rd concurrent slow chunked reader = (%d, Retry-After=%q), want (503, 5)",
			thirdRec.Code, thirdRec.Header().Get("Retry-After"))
	}
	if thirdBody.reads.Load() != 0 {
		t.Fatalf("3rd chunked reader read %d times when aggregate budget was exhausted, want 0", thirdBody.reads.Load())
	}
	if inFlight, _ := srv.InFlightStats(); inFlight > capBytes {
		t.Fatalf("in-flight bytes %d exceeded cap %d", inFlight, capBytes)
	}

	// 2. Unblock r1 and r2; both finish with only len(smallPayload) bytes and
	// MUST release their unused tail bytes back to the aggregate budget.
	close(r1.release)
	close(r2.release)
	deadline := time.Now().Add(2 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != 2 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for r1 and r2 to enter Hold")
		}
		time.Sleep(5 * time.Millisecond)
	}

	wantSmallTotal := int64(2 * len(smallPayload))
	if inFlight, held := srv.InFlightStats(); inFlight != wantSmallTotal || held != 2 {
		t.Fatalf("after short chunk EOF: InFlightStats = (%d, %d), want (%d, 2)", inFlight, held, wantSmallTotal)
	}

	// 3. Because unused tail bytes were released, a 3rd chunked request (4 KiB)
	// now succeeds in entering Hold alongside the first two.
	thirdOKPayload := strings.Repeat("k", 4096)
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	done3 := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", strings.NewReader(thirdOKPayload)).WithContext(ctx3)
		req.ContentLength = -1
		srv.ServeHTTP(httptest.NewRecorder(), req)
		close(done3)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for reg.HandoffHeld(types.ModelGlimmer) != 3 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for 3rd request to enter Hold after tail release")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if inFlight, held := srv.InFlightStats(); inFlight != wantSmallTotal+int64(len(thirdOKPayload)) || held != 3 {
		t.Fatalf("after 3rd held request: InFlightStats = (%d, %d), want (%d, 3)",
			inFlight, held, wantSmallTotal+int64(len(thirdOKPayload)))
	}

	cancel1()
	cancel2()
	cancel3()
	<-done1
	<-done2
	<-done3
	if inFlight, held := srv.InFlightStats(); inFlight != 0 || held != 0 {
		t.Fatalf("expected (0, 0) stats after cleanup, got (%d, %d)", inFlight, held)
	}

	// 4. Exact-boundary chunked body check: a body equal to MaxTotalBufferedBytes
	// succeeds, while MaxTotalBufferedBytes+1 fails with 503.
	t.Run("exact_aggregate_boundary", func(t *testing.T) {
		smallSrv, err := NewServer(Config{
			Upstreams:             map[string]string{types.ModelGlimmer: upstream.URL},
			MaxBodyBytes:          1024,
			MaxTotalBufferedBytes: 512,
			Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		exactReq := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", strings.NewReader(strings.Repeat("x", 512)))
		exactReq.ContentLength = -1
		body, release, err := smallSrv.readBodyWithAggregateCap(httptest.NewRecorder(), exactReq)
		if err != nil {
			t.Fatalf("exact 512-byte chunked body failed: %v", err)
		}
		if body.Len() != 512 {
			t.Fatalf("exact chunked body len = %d, want 512", body.Len())
		}
		release()

		overReq := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", strings.NewReader(strings.Repeat("x", 513)))
		overReq.ContentLength = -1
		if _, _, err := smallSrv.readBodyWithAggregateCap(httptest.NewRecorder(), overReq); err != errAggregateBufferExceeded {
			t.Fatalf("513-byte chunked body err = %v, want errAggregateBufferExceeded", err)
		}
		if inFlight, held := smallSrv.InFlightStats(); inFlight != 0 || held != 0 {
			t.Fatalf("boundary test leaked stats (%d, %d)", inFlight, held)
		}
	})

	// 5. Concurrent burst of 8 slow chunked readers racing on a 512 KiB cap:
	// at most 2 can reserve 256 KiB each; the remaining 6 fail fast with 503.
	t.Run("concurrent_slow_burst", func(t *testing.T) {
		const workers = 8
		releaseAll := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var admitted atomic.Int32
		var rejected atomic.Int32
		var wg sync.WaitGroup
		readers := make([]*blockingChunkReader, workers)
		for i := range workers {
			readers[i] = &blockingChunkReader{
				started: make(chan struct{}),
				release: releaseAll,
				payload: smallPayload,
			}
			wg.Add(1)
			go func(r *blockingChunkReader) {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodPost, "/models/Muse-Glimmer-1.5/v1/chat/completions", r).WithContext(ctx)
				req.ContentLength = -1
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				if rec.Code == http.StatusServiceUnavailable {
					rejected.Add(1)
				} else {
					admitted.Add(1)
				}
			}(readers[i])
		}

		// Wait until 6 workers have been fast-rejected while 2 are blocked in Read.
		deadline := time.Now().Add(3 * time.Second)
		for rejected.Load() < workers-2 {
			if inFlight, _ := srv.InFlightStats(); inFlight > capBytes {
				t.Fatalf("in-flight bytes %d exceeded cap %d during burst", inFlight, capBytes)
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %d fast rejections, got %d", workers-2, rejected.Load())
			}
			time.Sleep(5 * time.Millisecond)
		}
		if inFlight, _ := srv.InFlightStats(); inFlight > capBytes {
			t.Fatalf("in-flight bytes %d exceeded cap %d", inFlight, capBytes)
		}

		close(releaseAll)
		cancel()
		wg.Wait()

		if admitted.Load() != 2 || rejected.Load() != workers-2 {
			t.Fatalf("admitted=%d rejected=%d, want 2 and %d", admitted.Load(), rejected.Load(), workers-2)
		}
		if inFlight, held := srv.InFlightStats(); inFlight != 0 || held != 0 {
			t.Fatalf("burst test leaked stats (%d, %d)", inFlight, held)
		}
	})
}
