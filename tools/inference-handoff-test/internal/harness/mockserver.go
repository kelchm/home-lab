package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MockConfig scripts deterministic upstream gateway/engine behaviors for
// offline handoff scenarios.
type MockConfig struct {
	Model string
	// ExpectedAPIKey, if non-empty, requires callers to present the key via
	// Authorization: Bearer (OpenAI) or x-api-key (Anthropic). Never logged.
	ExpectedAPIKey string

	// Chunks are emitted sequentially on healthy SSE streams.
	Chunks []string
	// ChunkDelay optionally pauses between SSE deltas (used to hold an active
	// stream open while testing the in-flight drain barrier or cancel leaks).
	ChunkDelay time.Duration

	// Initial503Count returns HTTP 503 with Initial503RetryAfter for the first N
	// requests before transitioning to healthy service.
	Initial503Count      int
	Initial503RetryAfter int

	// RefuseAll simulates an active --glm off exclusive reservation refusal.
	RefuseAll        bool
	RefuseRetryAfter int
	RefuseErrorCode  string
	RefuseMessage    string

	// PreHeaderDropCount accepts the POST on the mock engine (incrementing
	// EngineAcceptances) and then drops the TCP socket before sending headers.
	PreHeaderDropCount int

	// MidSSECutCount sends HTTP 200 and the first SSE delta, then drops TCP
	// without emitting the terminal [DONE] or message_stop marker.
	MidSSECutCount int

	// StartInHold puts the embedded Transition Holder in Hold mode at startup.
	StartInHold bool

	// IgnoreCancel injects a leaky Transition Holder / upstream engine fault:
	// - During Hold, ignores caller cancellation and dispatches to the engine
	//   anyway when the hold releases (recording a leaked generation).
	// - During active streaming, ignores caller cancellation and keeps
	//   generating to completion (recording a leaked generation).
	IgnoreCancel bool

	// OnFirstChunk is invoked (if non-nil) immediately after the first SSE delta
	// of a generation is flushed to the caller.
	OnFirstChunk func()
}

// MockStats captures exact backend acceptance, leak, and barrier counters.
type MockStats struct {
	HTTPRequests               int64
	EngineAcceptances          int64
	CompletedGenerations       int64
	LeakedGenerations          int64
	CanceledDuringHold         int64
	HoldEntries                int64
	Refusals                   int64
	PreHeaderDrops             int64
	MidSSECuts                 int64
	MaxConcurrentEngineStreams int64
}

// DuplicateStarts returns the number of redundant backend acceptances beyond
// expectedLogicalRequests.
func (s MockStats) DuplicateStarts(expectedLogicalRequests int64) int64 {
	if expectedLogicalRequests < 1 {
		expectedLogicalRequests = 1
	}
	if s.EngineAcceptances > expectedLogicalRequests {
		return s.EngineAcceptances - expectedLogicalRequests
	}
	return 0
}

// MockServer simulates agentgateway + compute-controller Transition Holder +
// TensorFold OpenAI/Anthropic endpoints locally over loopback TCP.
type MockServer struct {
	cfg    MockConfig
	server *httptest.Server

	mu            sync.Mutex
	holding       bool
	holdReleaseCh chan struct{}
	refusing      bool
	refuseCode    string
	refuseMsg     string
	refuseRetry   int

	httpRequests         atomic.Int64
	activeHandlers       atomic.Int64
	engineAcceptances    atomic.Int64
	completedGenerations atomic.Int64
	leakedGenerations    atomic.Int64
	canceledDuringHold   atomic.Int64
	holdEntries          atomic.Int64
	refusals             atomic.Int64
	preHeaderDrops       atomic.Int64
	midSSECuts           atomic.Int64
	activeEngineStreams  atomic.Int64
	maxConcurrentStreams atomic.Int64
	initial503Remaining  atomic.Int64
	preHeaderRemaining   atomic.Int64
	midSSECutRemaining   atomic.Int64
	firstChunkFired      atomic.Bool

	holdEnteredCh chan struct{}
	holdEnterOnce sync.Once
}

// NewMockServer starts a local loopback HTTP/SSE mock server.
func NewMockServer(cfg MockConfig) *MockServer {
	if len(cfg.Chunks) == 0 {
		cfg.Chunks = []string{"hello", " from", " spark"}
	}
	if cfg.Model == "" {
		cfg.Model = "GLM-5.3-Flash"
	}
	ms := &MockServer{
		cfg:           cfg,
		holdEnteredCh: make(chan struct{}),
	}
	ms.initial503Remaining.Store(int64(cfg.Initial503Count))
	ms.preHeaderRemaining.Store(int64(cfg.PreHeaderDropCount))
	ms.midSSECutRemaining.Store(int64(cfg.MidSSECutCount))
	if cfg.StartInHold {
		ms.holding = true
		ms.holdReleaseCh = make(chan struct{})
	}
	if cfg.RefuseAll {
		ms.refusing = true
		ms.refuseCode = cfg.RefuseErrorCode
		if ms.refuseCode == "" {
			ms.refuseCode = "model_reserved"
		}
		ms.refuseMsg = cfg.RefuseMessage
		if ms.refuseMsg == "" {
			ms.refuseMsg = fmt.Sprintf("%s is unavailable during an exclusive Spark reservation", cfg.Model)
		}
		ms.refuseRetry = cfg.RefuseRetryAfter
		if ms.refuseRetry <= 0 {
			ms.refuseRetry = 30
		}
	}
	ms.server = httptest.NewServer(http.HandlerFunc(ms.handle))
	return ms
}

// BaseURL returns the OpenAI/Anthropic /v1 base URL of the mock server.
func (m *MockServer) BaseURL() string {
	return m.server.URL + "/v1"
}

// Close shuts down the mock server.
func (m *MockServer) Close() {
	m.ReleaseHold()
	m.server.Close()
}

// WaitIdle waits up to timeout for all active HTTP handlers on the mock server
// to complete.
func (m *MockServer) WaitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if m.activeHandlers.Load() == 0 {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return m.activeHandlers.Load() == 0
}

// EnterHold engages the pre-dispatch Transition Holder for subsequent requests
// without disturbing any already-accepted active SSE stream.
func (m *MockServer) EnterHold() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holding {
		m.holding = true
		m.holdReleaseCh = make(chan struct{})
	}
}

// ReleaseHold opens the pre-dispatch Transition Holder gate so waiting requests
// dispatch cleanly to the mock engine.
func (m *MockServer) ReleaseHold() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holding && m.holdReleaseCh != nil {
		close(m.holdReleaseCh)
		m.holding = false
		m.holdReleaseCh = nil
	}
}

// EnterRefuse flips the Transition Holder into immediate 503 Refuse mode.
func (m *MockServer) EnterRefuse(code, message string, retryAfter int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refusing = true
	m.refuseCode = code
	m.refuseMsg = message
	m.refuseRetry = retryAfter
	if m.holding && m.holdReleaseCh != nil {
		close(m.holdReleaseCh)
		m.holding = false
		m.holdReleaseCh = nil
	}
}

// HoldEntered returns a channel closed the first time a request enters Hold.
func (m *MockServer) HoldEntered() <-chan struct{} {
	return m.holdEnteredCh
}

// ActiveEngineStreams returns how many generations are currently running on the
// mock engine.
func (m *MockServer) ActiveEngineStreams() int64 {
	return m.activeEngineStreams.Load()
}

// Stats returns a point-in-time snapshot of all mock server counters.
func (m *MockServer) Stats() MockStats {
	return MockStats{
		HTTPRequests:               m.httpRequests.Load(),
		EngineAcceptances:          m.engineAcceptances.Load(),
		CompletedGenerations:       m.completedGenerations.Load(),
		LeakedGenerations:          m.leakedGenerations.Load(),
		CanceledDuringHold:         m.canceledDuringHold.Load(),
		HoldEntries:                m.holdEntries.Load(),
		Refusals:                   m.refusals.Load(),
		PreHeaderDrops:             m.preHeaderDrops.Load(),
		MidSSECuts:                 m.midSSECuts.Load(),
		MaxConcurrentEngineStreams: m.maxConcurrentStreams.Load(),
	}
}

func (m *MockServer) handle(w http.ResponseWriter, r *http.Request) {
	m.httpRequests.Add(1)
	m.activeHandlers.Add(1)
	defer m.activeHandlers.Add(-1)

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var format WireFormat
	switch r.URL.Path {
	case "/v1/chat/completions":
		format = FormatOpenAI
	case "/v1/messages":
		format = FormatAnthropic
	default:
		http.NotFound(w, r)
		return
	}

	if m.cfg.ExpectedAPIKey != "" && !m.checkAuth(r, format) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","code":"invalid_api_key","message":"unauthorized"}}`))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var reqMeta struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &reqMeta)
	model := reqMeta.Model
	if model == "" {
		model = m.cfg.Model
	}

	// Pre-dispatch gate 1: immediate refusal (--glm off).
	if refused, code, msg, retryAfter := m.checkRefuse(); refused {
		m.refusals.Add(1)
		writeErrorJSON(w, http.StatusServiceUnavailable, retryAfter, code, msg)
		return
	}

	// Pre-dispatch gate 2: brief 503 with Retry-After.
	if decPositive(&m.initial503Remaining) {
		m.refusals.Add(1)
		retryAfter := m.cfg.Initial503RetryAfter
		if retryAfter <= 0 {
			retryAfter = 1
		}
		writeErrorJSON(w, http.StatusServiceUnavailable, retryAfter, "service_unavailable", "model is warming up; retry shortly")
		return
	}

	// Pre-dispatch gate 3: Transition Holder wait. A healthy holder aborts
	// cleanly on r.Context().Done() without touching EngineAcceptances; when
	// IgnoreCancel is injected, the buggy holder ignores client cancellation and
	// still dispatches on hold release, triggering a leaked generation below.
	if holdCh := m.currentHoldCh(); holdCh != nil {
		m.holdEntries.Add(1)
		m.holdEnterOnce.Do(func() { close(m.holdEnteredCh) })
		if m.cfg.IgnoreCancel {
			<-holdCh
		} else {
			select {
			case <-r.Context().Done():
				m.canceledDuringHold.Add(1)
				return
			case <-holdCh:
			}
		}
		// Re-check refusal if the holder transitioned from Hold to Refuse.
		if refused, code, msg, retryAfter := m.checkRefuse(); refused {
			m.refusals.Add(1)
			writeErrorJSON(w, http.StatusServiceUnavailable, retryAfter, code, msg)
			return
		}
	}

	// Guard against dispatching if caller already disconnected (unless fault
	// injection IgnoreCancel is active).
	if !m.cfg.IgnoreCancel && r.Context().Err() != nil {
		m.canceledDuringHold.Add(1)
		return
	}

	// Backend engine accepts generation here.
	// Leak condition (a): backend generation starts AFTER the caller's request
	// context was already canceled (e.g., broken Transition Holder during hold).
	leakedAlready := false
	if r.Context().Err() != nil {
		m.leakedGenerations.Add(1)
		leakedAlready = true
	}

	m.engineAcceptances.Add(1)
	cur := m.activeEngineStreams.Add(1)
	updateMax(&m.maxConcurrentStreams, cur)
	defer m.activeEngineStreams.Add(-1)

	// Fault 1: backend accepted POST, then dropped TCP before writing headers.
	if decPositive(&m.preHeaderRemaining) {
		m.preHeaderDrops.Add(1)
		hijackAndClose(w)
		return
	}

	// Fault 2: mid-SSE cut after HTTP 200 and first token delta.
	cutMidSSE := decPositive(&m.midSSECutRemaining)
	if cutMidSSE {
		m.midSSECuts.Add(1)
	}

	if !reqMeta.Stream {
		m.writeNonStreaming(w, format, model)
		m.completedGenerations.Add(1)
		return
	}

	m.writeStreaming(w, r, format, model, cutMidSSE, leakedAlready)
}

func (m *MockServer) checkAuth(r *http.Request, format WireFormat) bool {
	if format == FormatAnthropic {
		return r.Header.Get("x-api-key") == m.cfg.ExpectedAPIKey
	}
	auth := r.Header.Get("Authorization")
	return auth == "Bearer "+m.cfg.ExpectedAPIKey
}

func (m *MockServer) checkRefuse() (bool, string, string, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.refusing {
		return false, "", "", 0
	}
	return true, m.refuseCode, m.refuseMsg, m.refuseRetry
}

func (m *MockServer) currentHoldCh() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holding {
		return m.holdReleaseCh
	}
	return nil
}

func (m *MockServer) writeNonStreaming(w http.ResponseWriter, format WireFormat, model string) {
	text := strings.Join(m.cfg.Chunks, "")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if format == FormatAnthropic {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_mock_1",
			"type":        "message",
			"role":        "assistant",
			"model":       model,
			"stop_reason": "end_turn",
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":    "chatcmpl_mock_1",
		"model": model,
		"choices": []map[string]any{
			{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": text},
			},
		},
	})
}

func (m *MockServer) writeStreaming(w http.ResponseWriter, r *http.Request, format WireFormat, model string, cutMidSSE bool, leakedAlready bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	if format == FormatAnthropic {
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_mock_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":%q}}\n\n", model)
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		flusher.Flush()
	}

	recordLeak := func() {
		if !leakedAlready {
			leakedAlready = true
			m.leakedGenerations.Add(1)
		}
	}

	for i, chunk := range m.cfg.Chunks {
		if r.Context().Err() != nil {
			if !m.cfg.IgnoreCancel {
				return
			}
			// Leak condition (b): upstream engine ignores client cancellation
			// and keeps generating until completion.
			recordLeak()
		}
		var writeErr error
		if format == FormatAnthropic {
			payload, _ := json.Marshal(map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "text_delta", "text": chunk},
			})
			_, writeErr = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", payload)
		} else {
			payload, _ := json.Marshal(map[string]any{
				"id":    "chatcmpl_mock_1",
				"model": model,
				"choices": []map[string]any{
					{
						"index": 0,
						"delta": map[string]any{"content": chunk},
					},
				},
			})
			_, writeErr = fmt.Fprintf(w, "data: %s\n\n", payload)
		}
		flusher.Flush()
		if writeErr != nil {
			if !m.cfg.IgnoreCancel {
				return
			}
			recordLeak()
		}

		if i == 0 && m.cfg.OnFirstChunk != nil && m.firstChunkFired.CompareAndSwap(false, true) {
			m.cfg.OnFirstChunk()
		}

		if cutMidSSE {
			hijackAndClose(w)
			return
		}

		if m.cfg.ChunkDelay > 0 && i < len(m.cfg.Chunks)-1 {
			timer := time.NewTimer(m.cfg.ChunkDelay)
			if m.cfg.IgnoreCancel {
				<-timer.C
				if r.Context().Err() != nil {
					recordLeak()
				}
			} else {
				select {
				case <-r.Context().Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}
	}

	if r.Context().Err() != nil {
		if !m.cfg.IgnoreCancel {
			return
		}
		recordLeak()
	}

	if format == FormatAnthropic {
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	} else {
		_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
	}
	flusher.Flush()
	m.completedGenerations.Add(1)
}

func writeErrorJSON(w http.ResponseWriter, status int, retryAfter int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    code,
			"code":    code,
			"message": message,
		},
	})
}

func hijackAndClose(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

func decPositive(v *atomic.Int64) bool {
	for {
		cur := v.Load()
		if cur <= 0 {
			return false
		}
		if v.CompareAndSwap(cur, cur-1) {
			return true
		}
	}
}

func updateMax(target *atomic.Int64, candidate int64) {
	for {
		cur := target.Load()
		if candidate <= cur {
			return
		}
		if target.CompareAndSwap(cur, candidate) {
			return
		}
	}
}
