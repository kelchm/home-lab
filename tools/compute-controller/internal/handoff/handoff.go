package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/metrics"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

// Mode controls how the embedded Transition Holder handles requests for a model.
type Mode string

const (
	ModePassThrough Mode = "pass-through"
	ModeHold        Mode = "hold"
	ModeRefuse      Mode = "refuse"

	DefaultMaxBodyBytes          int64 = 64 << 20 // 64 MiB per request (matches agentgateway maxBufferSize)
	DefaultMaxTotalBufferedBytes int64 = 64 << 20 // 64 MiB aggregate across all concurrent buffered requests
	DefaultMaxConcurrentHeld     int   = 16
	DefaultHoldTTL                     = 60 * time.Second
	DefaultRefuseRetrySec              = "30"
	DefaultHoldRetrySec                = "5"
	StatusClientClosed                 = 499
)

var errAggregateBufferExceeded = errors.New("aggregate buffered body capacity exceeded")

// ModelState describes the current transition handling policy for one canonical model.
type ModelState struct {
	Mode            Mode
	ReservationName string
	ExpiresAt       *time.Time
	Reason          string
	HoldTTL         time.Duration
}

// Config configures the embedded Transition Holder & Refusal Responder.
type Config struct {
	// Upstreams maps canonical model IDs (e.g. "GLM-5.3-Flash", "Muse-Glimmer-1.5")
	// to their internal backend base URLs (e.g. "http://tensorfold.inference.svc.cluster.local:8888").
	Upstreams             map[string]string
	MaxBodyBytes          int64
	MaxTotalBufferedBytes int64
	MaxConcurrentHeld     int
	DefaultHoldTTL        time.Duration
	UpstreamDialTimeout   time.Duration
	// UpstreamHeaderTimeout defaults to 0 (no response header timeout) so long
	// non-streaming LLM generations never time out mid-generation.
	UpstreamHeaderTimeout time.Duration
	HTTPClient            *http.Client
	Metrics               *metrics.Registry
	Logger                *slog.Logger
}

// Server is the zero-dependency embedded HTTP Transition Holder & Refusal Responder.
// It updates per-model state atomically in-memory and never retries generation requests.
type Server struct {
	cfg       Config
	upstreams map[string]*url.URL
	client    *http.Client
	metrics   *metrics.Registry
	logger    *slog.Logger

	mu                    sync.Mutex
	states                map[string]ModelState
	notifyCh              chan struct{}
	inFlightBufferedBytes int64
	inFlightHeld          int
}

// NewServer constructs a Transition Holder & Refusal Responder.
func NewServer(cfg Config) (*Server, error) {
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.MaxTotalBufferedBytes <= 0 {
		cfg.MaxTotalBufferedBytes = DefaultMaxTotalBufferedBytes
	}
	if cfg.MaxConcurrentHeld <= 0 {
		cfg.MaxConcurrentHeld = DefaultMaxConcurrentHeld
	}
	if cfg.DefaultHoldTTL <= 0 {
		cfg.DefaultHoldTTL = DefaultHoldTTL
	}
	if cfg.UpstreamDialTimeout <= 0 {
		cfg.UpstreamDialTimeout = 5 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	parsedUpstreams := make(map[string]*url.URL, len(cfg.Upstreams))
	for model, rawURL := range cfg.Upstreams {
		canon := types.NormalizeModel(model)
		if rawURL == "" {
			continue
		}
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid upstream URL %q for model %q", rawURL, model)
		}
		parsedUpstreams[canon] = u
	}

	client := cfg.HTTPClient
	if client == nil {
		transport := &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   cfg.UpstreamDialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: cfg.UpstreamHeaderTimeout,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
		}
		client = &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	return &Server{
		cfg:       cfg,
		upstreams: parsedUpstreams,
		client:    client,
		metrics:   cfg.Metrics,
		logger:    cfg.Logger,
		states:    make(map[string]ModelState),
		notifyCh:  make(chan struct{}),
	}, nil
}

// SetState atomically updates the state for model and immediately wakes any held waiters.
func (s *Server) SetState(model string, state ModelState) {
	canon := types.NormalizeModel(model)
	if state.Mode == "" {
		state.Mode = ModePassThrough
	}
	if state.ExpiresAt != nil {
		t := *state.ExpiresAt
		state.ExpiresAt = &t
	}

	s.mu.Lock()
	prev := s.states[canon]
	if state.Mode == ModePassThrough {
		delete(s.states, canon)
	} else {
		s.states[canon] = state
	}
	// Wake all waiting Hold goroutines whenever state changes.
	if prev.Mode != state.Mode || prev.ReservationName != state.ReservationName {
		close(s.notifyCh)
		s.notifyCh = make(chan struct{})
	}
	s.mu.Unlock()
}

// GetState returns the current state for model (defaulting to ModePassThrough).
func (s *Server) GetState(model string) ModelState {
	canon := types.NormalizeModel(model)
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[canon]
	if !ok || st.Mode == "" {
		return ModelState{Mode: ModePassThrough}
	}
	if st.ExpiresAt != nil {
		t := *st.ExpiresAt
		st.ExpiresAt = &t
	}
	return st
}

// InFlightStats returns current aggregate buffered bytes and concurrent held count.
func (s *Server) InFlightStats() (bufferedBytes int64, held int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFlightBufferedBytes, s.inFlightHeld
}

func (s *Server) snapshotState(model string) (ModelState, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[model]
	if !ok || st.Mode == "" {
		st = ModelState{Mode: ModePassThrough}
	} else if st.ExpiresAt != nil {
		t := *st.ExpiresAt
		st.ExpiresAt = &t
	}
	return st, s.notifyCh
}

func (s *Server) tryAcquireHeldSlot() (func(), bool) {
	s.mu.Lock()
	if s.inFlightHeld >= s.cfg.MaxConcurrentHeld {
		s.mu.Unlock()
		return nil, false
	}
	s.inFlightHeld++
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if s.inFlightHeld > 0 {
				s.inFlightHeld--
			}
			s.mu.Unlock()
		})
	}, true
}

func (s *Server) tryReserveBytes(n int64) bool {
	if n <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlightBufferedBytes+n > s.cfg.MaxTotalBufferedBytes {
		return false
	}
	s.inFlightBufferedBytes += n
	return true
}

func (s *Server) releaseBytes(n int64) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.inFlightBufferedBytes -= n
	if s.inFlightBufferedBytes < 0 {
		s.inFlightBufferedBytes = 0
	}
	s.mu.Unlock()
}

func (s *Server) readBodyWithAggregateCap(w http.ResponseWriter, r *http.Request) ([]byte, func(), error) {
	noop := func() {}
	if r.Body == nil {
		return nil, noop, nil
	}
	if r.ContentLength > s.cfg.MaxBodyBytes {
		return nil, noop, &http.MaxBytesError{Limit: s.cfg.MaxBodyBytes}
	}

	var reserved int64
	if r.ContentLength > 0 {
		if !s.tryReserveBytes(r.ContentLength) {
			return nil, noop, errAggregateBufferExceeded
		}
		reserved = r.ContentLength
	} else if r.ContentLength < 0 {
		// Chunked/unknown length: fast-fail before reading when buffer pool is already full.
		s.mu.Lock()
		full := s.inFlightBufferedBytes >= s.cfg.MaxTotalBufferedBytes
		s.mu.Unlock()
		if full {
			return nil, noop, errAggregateBufferExceeded
		}
	}

	limited := http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	var buf bytes.Buffer
	if r.ContentLength > 0 && r.ContentLength <= 1<<20 {
		buf.Grow(int(r.ContentLength))
	}
	chunk := make([]byte, 32*1024)
	var totalRead int64

	for {
		n, readErr := limited.Read(chunk)
		if n > 0 {
			totalRead += int64(n)
			if totalRead > reserved {
				delta := totalRead - reserved
				if !s.tryReserveBytes(delta) {
					s.releaseBytes(reserved)
					return nil, noop, errAggregateBufferExceeded
				}
				reserved += delta
			}
			_, _ = buf.Write(chunk[:n])
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			s.releaseBytes(reserved)
			return nil, noop, readErr
		}
	}

	if reserved > totalRead {
		s.releaseBytes(reserved - totalRead)
		reserved = totalRead
	}

	finalReserved := reserved
	var once sync.Once
	release := func() {
		once.Do(func() {
			s.releaseBytes(finalReserved)
		})
	}
	return buf.Bytes(), release, nil
}

// ServeHTTP handles incoming inference proxy requests on the handoff listener.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return
	}

	// Fast-path model identification from route prefix or X-Compute-Model header
	// BEFORE touching r.Body, enabling zero-allocation Refusals, streaming
	// PassThrough, and pre-buffer capacity enforcement in Hold mode.
	model, upstreamPath := extractModelAndPathFromRequest(r)
	if model != "" {
		st, ch := s.snapshotState(model)
		switch st.Mode {
		case ModeRefuse:
			s.recordReq(model, string(ModeRefuse), "refused")
			s.writeRefuse(w, model, st)
			return

		case ModePassThrough:
			if r.ContentLength > s.cfg.MaxBodyBytes {
				writeErrorJSON(w, http.StatusRequestEntityTooLarge, "", "invalid_request_error", "request_too_large",
					fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", s.cfg.MaxBodyBytes))
				return
			}
			var bodyReader io.Reader
			if r.Body != nil {
				bodyReader = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
			}
			if err := s.forwardUpstream(w, r, model, upstreamPath, bodyReader, r.ContentLength); err != nil {
				s.recordReq(model, string(ModePassThrough), "upstream_error")
				return
			}
			s.recordReq(model, string(ModePassThrough), "forwarded")
			return

		case ModeHold:
			releaseSlot, ok := s.tryAcquireHeldSlot()
			if !ok {
				s.recordReq(model, string(ModeHold), "capacity_exceeded")
				writeErrorJSON(w, http.StatusServiceUnavailable, DefaultHoldRetrySec, "overloaded_error", "handoff_capacity_exceeded",
					fmt.Sprintf("transition holder concurrent capacity (%d) exceeded; retry shortly", s.cfg.MaxConcurrentHeld))
				return
			}
			defer releaseSlot()

			body, releaseBytes, err := s.readBodyWithAggregateCap(w, r)
			if err != nil {
				s.handleBodyReadError(w, r, model, string(ModeHold), err)
				return
			}
			defer releaseBytes()

			s.serveHeld(w, r, model, upstreamPath, body, st, ch)
			return
		}
	}

	// Fallback path: model not present in URL path or X-Compute-Model header, so
	// read body under both per-request and aggregate memory caps to inspect JSON.
	body, releaseBytes, err := s.readBodyWithAggregateCap(w, r)
	if err != nil {
		s.handleBodyReadError(w, r, "unknown", "buffer", err)
		return
	}
	defer releaseBytes()

	model = extractModelFromBody(body)
	if model == "" {
		writeErrorJSON(w, http.StatusBadRequest, "", "invalid_request_error", "missing_model",
			"unable to determine target model from path, X-Compute-Model header, or JSON body")
		return
	}

	st, ch := s.snapshotState(model)

	switch st.Mode {
	case ModeRefuse:
		releaseBytes()
		s.recordReq(model, string(ModeRefuse), "refused")
		s.writeRefuse(w, model, st)
		return

	case ModeHold:
		releaseSlot, ok := s.tryAcquireHeldSlot()
		if !ok {
			releaseBytes()
			s.recordReq(model, string(ModeHold), "capacity_exceeded")
			writeErrorJSON(w, http.StatusServiceUnavailable, DefaultHoldRetrySec, "overloaded_error", "handoff_capacity_exceeded",
				fmt.Sprintf("transition holder concurrent capacity (%d) exceeded; retry shortly", s.cfg.MaxConcurrentHeld))
			return
		}
		defer releaseSlot()
		s.serveHeld(w, r, model, upstreamPath, body, st, ch)
		return

	default:
		if err := s.forwardUpstream(w, r, model, upstreamPath, bytes.NewReader(body), int64(len(body))); err != nil {
			s.recordReq(model, string(ModePassThrough), "upstream_error")
			return
		}
		s.recordReq(model, string(ModePassThrough), "forwarded")
	}
}

func (s *Server) handleBodyReadError(w http.ResponseWriter, r *http.Request, model, mode string, err error) {
	if errors.Is(err, errAggregateBufferExceeded) {
		s.recordReq(model, mode, "capacity_exceeded")
		writeErrorJSON(w, http.StatusServiceUnavailable, DefaultHoldRetrySec, "overloaded_error", "handoff_buffer_capacity_exceeded",
			fmt.Sprintf("transition holder aggregate buffered memory cap (%d bytes) exceeded; retry shortly", s.cfg.MaxTotalBufferedBytes))
		return
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeErrorJSON(w, http.StatusRequestEntityTooLarge, "", "invalid_request_error", "request_too_large",
			fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", s.cfg.MaxBodyBytes))
		return
	}
	if r.Context().Err() != nil {
		w.WriteHeader(StatusClientClosed)
		return
	}
	writeErrorJSON(w, http.StatusBadRequest, "", "invalid_request_error", "body_read_error", "failed to read request body")
}

func (s *Server) serveHeld(w http.ResponseWriter, r *http.Request, model, upstreamPath string, body []byte, st ModelState, ch <-chan struct{}) {
	finalState, outcome := s.waitHold(r.Context(), model, st, ch)
	switch outcome {
	case "client_canceled":
		s.recordReq(model, string(ModeHold), "client_canceled")
		w.WriteHeader(StatusClientClosed)
		return
	case "hold_timeout":
		s.recordReq(model, string(ModeHold), "hold_timeout")
		writeErrorJSON(w, http.StatusServiceUnavailable, DefaultHoldRetrySec, "overloaded_error", "model_transition_timeout",
			formatHoldTimeoutMessage(model, finalState))
		return
	case "hold_refused":
		s.recordReq(model, string(ModeHold), "hold_refused")
		s.writeRefuse(w, model, finalState)
		return
	case "hold_forwarded":
		// Final disconnect check before dispatching upstream so an abandoned
		// request racing with state release never hits the inference engine.
		if r.Context().Err() != nil {
			s.recordReq(model, string(ModeHold), "client_canceled")
			w.WriteHeader(StatusClientClosed)
			return
		}
		if err := s.forwardUpstream(w, r, model, upstreamPath, bytes.NewReader(body), int64(len(body))); err != nil {
			s.recordReq(model, string(ModeHold), "upstream_error")
			return
		}
		s.recordReq(model, string(ModeHold), "hold_forwarded")
		return
	}
}

func (s *Server) waitHold(ctx context.Context, model string, initial ModelState, ch <-chan struct{}) (ModelState, string) {
	if s.metrics != nil {
		s.metrics.AddHandoffHeld(model, 1)
		defer s.metrics.AddHandoffHeld(model, -1)
	}

	holdTTL := initial.HoldTTL
	if holdTTL <= 0 {
		holdTTL = s.cfg.DefaultHoldTTL
	}
	timer := time.NewTimer(holdTTL)
	defer timer.Stop()

	st := initial
	for {
		select {
		case <-ctx.Done():
			return st, "client_canceled"
		case <-timer.C:
			return st, "hold_timeout"
		case <-ch:
			st, ch = s.snapshotState(model)
			switch st.Mode {
			case ModePassThrough:
				return st, "hold_forwarded"
			case ModeRefuse:
				return st, "hold_refused"
			case ModeHold:
				// Continue waiting until holdTTL expires or mode leaves Hold.
			}
		}
	}
}

func (s *Server) forwardUpstream(w http.ResponseWriter, r *http.Request, model, upstreamPath string, body io.Reader, contentLength int64) error {
	base, ok := s.upstreams[model]
	if !ok {
		writeErrorJSON(w, http.StatusBadGateway, "", "api_error", "upstream_unconfigured",
			fmt.Sprintf("no upstream backend configured for model %s", model))
		return errors.New("upstream unconfigured")
	}

	target := *base
	target.Path = singleJoiningSlash(base.Path, upstreamPath)
	target.RawQuery = r.URL.RawQuery

	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), body)
	if err != nil {
		writeErrorJSON(w, http.StatusBadGateway, "", "api_error", "upstream_request_error", "failed to construct upstream request")
		return err
	}
	copyRequestHeaders(upReq.Header, r.Header)
	if contentLength >= 0 {
		upReq.ContentLength = contentLength
	}

	resp, err := s.client.Do(upReq)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErrorJSON(w, http.StatusRequestEntityTooLarge, "", "invalid_request_error", "request_too_large",
				fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", s.cfg.MaxBodyBytes))
			return err
		}
		if r.Context().Err() != nil {
			w.WriteHeader(StatusClientClosed)
			return err
		}
		// Never log Authorization, x-api-key, URL query parameters, or userinfo.
		s.logger.Warn("handoff upstream dispatch failed",
			"model", model,
			"method", r.Method,
			"path", upstreamPath,
			"error", sanitizeTransportError(err),
		)
		writeErrorJSON(w, http.StatusBadGateway, DefaultHoldRetrySec, "api_error", "upstream_unavailable",
			fmt.Sprintf("upstream backend for model %s is unavailable", model))
		return err
	}
	defer resp.Body.Close()

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		_, copyErr := io.Copy(w, resp.Body)
		return copyErr
	}

	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			flusher.Flush()
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func sanitizeTransportError(err error) string {
	if err == nil {
		return ""
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Sprintf("%s %q: %s", urlErr.Op, sanitizeURLString(urlErr.URL), sanitizeTransportError(urlErr.Err))
	}
	return err.Error()
}

func sanitizeURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<redacted-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

func (s *Server) writeRefuse(w http.ResponseWriter, model string, st ModelState) {
	writeErrorJSON(w, http.StatusServiceUnavailable, DefaultRefuseRetrySec, "overloaded_error", "model_reserved",
		formatRefuseMessage(model, st))
}

func (s *Server) recordReq(model, mode, outcome string) {
	if s.metrics != nil {
		s.metrics.IncHandoffRequest(model, mode, outcome)
	}
}

type errorEnvelope struct {
	Type  string      `json:"type"`
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Code    string `json:"code"`
}

func writeErrorJSON(w http.ResponseWriter, statusCode int, retryAfter, errType, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(errorEnvelope{
		Type: "error",
		Error: errorDetail{
			Type:    errType,
			Message: msg,
			Code:    code,
		},
	})
}

func formatRefuseMessage(model string, st ModelState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Model %s is temporarily unavailable", model)
	if st.ReservationName != "" {
		fmt.Fprintf(&b, " due to active ComputeReservation %s", st.ReservationName)
	}
	if st.ExpiresAt != nil && !st.ExpiresAt.IsZero() {
		fmt.Fprintf(&b, " until %s", st.ExpiresAt.UTC().Format(time.RFC3339))
	}
	b.WriteByte('.')
	return b.String()
}

func formatHoldTimeoutMessage(model string, st ModelState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Timed out waiting for model %s transition", model)
	if st.ReservationName != "" {
		fmt.Fprintf(&b, " during ComputeReservation %s", st.ReservationName)
	}
	b.WriteString("; retry shortly.")
	return b.String()
}

// extractModelAndPathFromRequest resolves the canonical model name and upstream
// path from the /models/{model}/... route prefix or X-Compute-Model header
// without reading the request body.
func extractModelAndPathFromRequest(r *http.Request) (string, string) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/models/") {
		rest := strings.TrimPrefix(path, "/models/")
		if idx := strings.IndexByte(rest, '/'); idx > 0 {
			model := types.NormalizeModel(rest[:idx])
			return model, rest[idx:]
		}
		if rest != "" {
			return types.NormalizeModel(rest), "/"
		}
	}

	if hdr := strings.TrimSpace(r.Header.Get("X-Compute-Model")); hdr != "" {
		return types.NormalizeModel(hdr), path
	}

	return "", path
}

func extractModelFromBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var peek struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &peek); err == nil && strings.TrimSpace(peek.Model) != "" {
		return types.NormalizeModel(peek.Model)
	}
	return ""
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	default:
		return a + b
	}
}

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Proxy-Connection":    {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

func copyHeaders(dst, src http.Header, stripHost bool) {
	nominated := make(map[string]struct{})
	for _, connVal := range src.Values("Connection") {
		for _, tok := range strings.Split(connVal, ",") {
			tok = strings.TrimSpace(tok)
			if tok != "" {
				nominated[http.CanonicalHeaderKey(tok)] = struct{}{}
			}
		}
	}
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		if _, hop := hopByHopHeaders[canon]; hop {
			continue
		}
		if _, nom := nominated[canon]; nom {
			continue
		}
		if stripHost && canon == "Host" {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func copyRequestHeaders(dst, src http.Header) {
	copyHeaders(dst, src, true)
}

func copyResponseHeaders(dst, src http.Header) {
	copyHeaders(dst, src, false)
}
