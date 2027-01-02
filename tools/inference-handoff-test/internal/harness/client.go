package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrTruncatedStream indicates the HTTP 200 SSE stream ended without its
	// required protocol completion marker ([DONE] or message_stop).
	ErrTruncatedStream = errors.New("truncated SSE stream: missing terminal completion marker")

	// ErrExtendedRefusal indicates the gateway refused the request with a
	// reservation error (model_reserved) or a Retry-After beyond client budget.
	ErrExtendedRefusal = errors.New("extended refusal: model unavailable")
)

// Client sends OpenAI or Anthropic requests with configurable retry budgets.
type Client struct {
	BaseURL      string
	Model        string
	APIKey       string // Never logged, printed, or returned in errors.
	Profile      ClientProfile
	BackoffScale float64
	HTTPClient   *http.Client
}

// CallOutcome records detailed observations for a logical prompt submission.
type CallOutcome struct {
	HTTPStatus        int
	Attempts          int
	TTFT              time.Duration
	Total             time.Duration
	Payload           string
	StreamComplete    bool
	RetryAfterSeconds int
	RetryAfterHonored bool
	PreHeaderDrops    int
	ErrorCode         string
	ErrorMessage      string
	Err               error
}

// Send executes a prompt request (streaming or non-streaming) according to
// c.Profile's retry budget and wire format.
func (c *Client) Send(ctx context.Context, prompt string, stream bool) CallOutcome {
	httpClient := c.HTTPClient
	if httpClient == nil {
		tr := &http.Transport{
			DisableKeepAlives: true,
		}
		defer tr.CloseIdleConnections()
		httpClient = &http.Client{Transport: tr}
	}
	scale := c.BackoffScale
	if scale <= 0 {
		scale = 1.0
	}

	started := time.Now()
	var out CallOutcome

	maxAttempts := c.Profile.MaxRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		out.Attempts = attempt

		req, err := c.buildRequest(ctx, prompt, stream)
		if err != nil {
			out.Err = sanitizeErr(err, c.APIKey)
			out.Total = time.Since(started)
			return out
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				out.Err = ctx.Err()
				out.Total = time.Since(started)
				return out
			}
			// Pre-header transport error (e.g. EOF or connection reset before headers).
			out.PreHeaderDrops++
			if c.Profile.RetryOnPreHeader && attempt < maxAttempts {
				wait := scaleDuration(c.Profile.BackoffForAttempt(attempt), scale)
				if waitErr := sleepContext(ctx, wait); waitErr != nil {
					out.Err = waitErr
					out.Total = time.Since(started)
					return out
				}
				continue
			}
			out.Err = sanitizeErr(err, c.APIKey)
			out.Total = time.Since(started)
			return out
		}

		out.HTTPStatus = resp.StatusCode

		if resp.StatusCode == http.StatusOK {
			out.ErrorCode = ""
			out.ErrorMessage = ""
			if stream {
				payload, ttft, complete, parseErr := c.readSSE(resp.Body, started)
				_ = resp.Body.Close()
				out.Payload = payload
				out.TTFT = ttft
				out.StreamComplete = complete
				out.Total = time.Since(started)
				if parseErr != nil {
					if c.Profile.RetryOnMidStream && attempt < maxAttempts {
						wait := scaleDuration(c.Profile.BackoffForAttempt(attempt), scale)
						if waitErr := sleepContext(ctx, wait); waitErr != nil {
							out.Err = waitErr
							return out
						}
						continue
					}
					out.Err = sanitizeErr(parseErr, c.APIKey)
					return out
				}
				return out
			}

			payload, parseErr := c.readJSON(resp.Body)
			_ = resp.Body.Close()
			out.Payload = payload
			out.TTFT = time.Since(started)
			out.Total = out.TTFT
			out.StreamComplete = parseErr == nil
			if parseErr != nil {
				out.Err = sanitizeErr(parseErr, c.APIKey)
			}
			return out
		}

		// Non-200 HTTP response: inspect Retry-After and JSON error body.
		retryAfterSec := parseRetryAfterSeconds(resp.Header.Get("Retry-After"))
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()

		errCode, errMsg := parseErrorBody(bodyBytes)
		out.RetryAfterSeconds = retryAfterSec
		out.ErrorCode = errCode
		out.ErrorMessage = sanitizeText(errMsg, c.APIKey)

		if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests {
			// Fail fast on explicit model_reserved refusal or Retry-After exceeding
			// the client's retry budget.
			if errCode == "model_reserved" || (retryAfterSec > 0 && c.Profile.MaxRetryAfter > 0 && time.Duration(retryAfterSec)*time.Second > c.Profile.MaxRetryAfter) {
				out.Total = time.Since(started)
				out.Err = fmt.Errorf("%w (%s, retry after %ds): %s", ErrExtendedRefusal, errCode, retryAfterSec, out.ErrorMessage)
				return out
			}

			if attempt < maxAttempts {
				var wait time.Duration
				honoring := false
				if c.Profile.HonorRetryAfter && retryAfterSec > 0 {
					wait = scaleDuration(time.Duration(retryAfterSec)*time.Second, scale)
					honoring = true
				} else {
					wait = scaleDuration(c.Profile.BackoffForAttempt(attempt), scale)
				}
				if waitErr := sleepContext(ctx, wait); waitErr != nil {
					out.Err = waitErr
					out.Total = time.Since(started)
					return out
				}
				if honoring {
					out.RetryAfterHonored = true
				}
				continue
			}
		}

		out.Total = time.Since(started)
		out.Err = fmt.Errorf("HTTP %d (%s): %s", resp.StatusCode, errCode, out.ErrorMessage)
		return out
	}

	out.Total = time.Since(started)
	return out
}

func (c *Client) buildRequest(ctx context.Context, prompt string, stream bool) (*http.Request, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	var endpoint string
	var payload map[string]any

	if c.Profile.Format == FormatAnthropic {
		endpoint = base + "/messages"
		payload = map[string]any{
			"model":      c.Model,
			"max_tokens": 16,
			"stream":     stream,
			"messages": []map[string]any{
				{"role": "user", "content": prompt},
			},
		}
	} else {
		endpoint = base + "/chat/completions"
		payload = map[string]any{
			"model":      c.Model,
			"max_tokens": 16,
			"stream":     stream,
			"messages": []map[string]any{
				{"role": "user", "content": prompt},
			},
		}
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if c.Profile.Format == FormatAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
		if c.APIKey != "" {
			req.Header.Set("x-api-key", c.APIKey)
		}
	} else if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	return req, nil
}

func (c *Client) readSSE(body io.Reader, started time.Time) (string, time.Duration, bool, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var text strings.Builder
	var ttft time.Duration
	sawFirstToken := false
	currentEvent := ""
	completed := false

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			currentEvent = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			if c.Profile.Format == FormatAnthropic && currentEvent == "message_stop" {
				completed = true
			}
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if c.Profile.Format == FormatOpenAI {
			if data == "[DONE]" {
				completed = true
				break
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content          string `json:"content"`
						ReasoningContent string `json:"reasoning_content"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(data), &chunk); err == nil && len(chunk.Choices) > 0 {
				delta := chunk.Choices[0].Delta.Content
				if delta == "" {
					delta = chunk.Choices[0].Delta.ReasoningContent
				}
				if delta != "" {
					if !sawFirstToken {
						ttft = time.Since(started)
						sawFirstToken = true
					}
					text.WriteString(delta)
				}
			}
			continue
		}

		// Anthropic SSE frame parsing.
		var ev struct {
			Type  string `json:"type"`
			Delta struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err == nil {
			if ev.Type == "message_stop" || currentEvent == "message_stop" {
				completed = true
				break
			}
			if ev.Type == "content_block_delta" {
				piece := ev.Delta.Text
				if piece == "" {
					piece = ev.Delta.Thinking
				}
				if piece != "" {
					if !sawFirstToken {
						ttft = time.Since(started)
						sawFirstToken = true
					}
					text.WriteString(piece)
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return text.String(), ttft, false, fmt.Errorf("%w: %v", ErrTruncatedStream, err)
	}
	if !completed {
		return text.String(), ttft, false, ErrTruncatedStream
	}
	if !sawFirstToken {
		ttft = time.Since(started)
	}
	return text.String(), ttft, true, nil
}

func (c *Client) readJSON(body io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 2<<20))
	if err != nil {
		return "", err
	}
	if c.Profile.Format == FormatAnthropic {
		var resp struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, block := range resp.Content {
			sb.WriteString(block.Text)
		}
		return sb.String(), nil
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	if len(resp.Choices) == 0 {
		return "", nil
	}
	return resp.Choices[0].Message.Content, nil
}

func parseRetryAfterSeconds(val string) int {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return secs
	}
	if t, err := http.ParseTime(val); err == nil {
		d := time.Until(t)
		if d > 0 {
			return int(d.Seconds())
		}
	}
	return 0
}

func parseErrorBody(body []byte) (string, string) {
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		code := envelope.Error.Code
		if code == "" {
			code = envelope.Error.Type
		}
		return code, envelope.Error.Message
	}
	return "", strings.TrimSpace(string(body))
}

func scaleDuration(d time.Duration, scale float64) time.Duration {
	if d <= 0 {
		return 0
	}
	scaled := time.Duration(float64(d) * scale)
	if scaled < time.Millisecond {
		return time.Millisecond
	}
	return scaled
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sanitizeText(s, secret string) string {
	if secret == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[REDACTED]")
}

func sanitizeErr(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(msg, secret, "[REDACTED]"))
}
