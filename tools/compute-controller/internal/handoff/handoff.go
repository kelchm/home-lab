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

	DefaultMaxBodyBytes   int64 = 64 << 20 // 64 MiB (matches agentgateway maxBufferSize)
	DefaultHoldTTL              = 60 * time.Second
	DefaultRefuseRetrySec       = "30"
	DefaultHoldRetrySec         = "5"
	StatusClientClosed          = 499
)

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
	DefaultHoldTTL        time.Duration
	UpstreamDialTimeout   time.Duration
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

	mu       sync.Mutex
	states   map[string]ModelState
	notifyCh chan struct{}
}

// NewServer constructs a Transition Holder & Refusal Responder.
func NewServer(cfg Config) (*Server, error) {
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.DefaultHoldTTL <= 0 {
		cfg.DefaultHoldTTL = DefaultHoldTTL
	}
	if cfg.UpstreamDialTimeout <= 0 {
		cfg.UpstreamDialTimeout = 5 * time.Second
	}
	if cfg.UpstreamHeaderTimeout <= 0 {
		cfg.UpstreamHeaderTimeout = 5 * time.Minute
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

// ServeHTTP handles incoming inference proxy requests on the handoff listener.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return
	}

	// Enforce 64 MiB body cap before buffering.
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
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
		return
	}

	model, upstreamPath := extractModelAndPath(r, body)
	if model == "" {
		writeErrorJSON(w, http.StatusBadRequest, "", "invalid_request_error", "missing_model",
			"unable to determine target model from path, X-Compute-Model header, or JSON body")
		return
	}

	st, ch := s.snapshotState(model)

	switch st.Mode {
	case ModeRefuse:
		s.recordReq(model, string(ModeRefuse), "refused")
		s.writeRefuse(w, model, st)
		return

	case ModeHold:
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
			if err := s.forwardUpstream(w, r, model, upstreamPath, body); err != nil {
				s.recordReq(model, string(ModeHold), "upstream_error")
				return
			}
			s.recordReq(model, string(ModeHold), "hold_forwarded")
			return
		}

	default:
		if err := s.forwardUpstream(w, r, model, upstreamPath, body); err != nil {
			s.recordReq(model, string(ModePassThrough), "upstream_error")
			return
		}
		s.recordReq(model, string(ModePassThrough), "forwarded")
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

func (s *Server) forwardUpstream(w http.ResponseWriter, r *http.Request, model, upstreamPath string, body []byte) error {
	base, ok := s.upstreams[model]
	if !ok {
		writeErrorJSON(w, http.StatusBadGateway, "", "api_error", "upstream_unconfigured",
			fmt.Sprintf("no upstream backend configured for model %s", model))
		return errors.New("upstream unconfigured")
	}

	target := *base
	target.Path = singleJoiningSlash(base.Path, upstreamPath)
	target.RawQuery = r.URL.RawQuery

	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		writeErrorJSON(w, http.StatusBadGateway, "", "api_error", "upstream_request_error", "failed to construct upstream request")
		return err
	}
	copyRequestHeaders(upReq.Header, r.Header)
	upReq.ContentLength = int64(len(body))

	resp, err := s.client.Do(upReq)
	if err != nil {
		if r.Context().Err() != nil {
			w.WriteHeader(StatusClientClosed)
			return err
		}
		// Never log Authorization or x-api-key headers; log only model, method, path, and error.
		s.logger.Warn("handoff upstream dispatch failed",
			"model", model,
			"method", r.Method,
			"path", upstreamPath,
			"error", err.Error(),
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

// extractModelAndPath resolves the canonical model name and upstream path from
// either an explicit /models/{model}/... route prefix, X-Compute-Model header,
// or the JSON request body's "model" field.
func extractModelAndPath(r *http.Request, body []byte) (string, string) {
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

	if len(body) > 0 {
		var peek struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &peek); err == nil && strings.TrimSpace(peek.Model) != "" {
			return types.NormalizeModel(peek.Model), path
		}
	}

	return "", path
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

func copyRequestHeaders(dst, src http.Header) {
	for k, vals := range src {
		if _, hop := hopByHopHeaders[http.CanonicalHeaderKey(k)]; hop {
			continue
		}
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vals := range src {
		if _, hop := hopByHopHeaders[http.CanonicalHeaderKey(k)]; hop {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
