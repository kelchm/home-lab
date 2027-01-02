package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

// SmokeProbeConfig configures real-token post-restoration inference smoke checks.
type SmokeProbeConfig struct {
	// BaseURLs maps canonical model IDs to their inference Service base URLs
	// (e.g. "http://tensorfold.inference.svc.cluster.local:8888").
	BaseURLs map[string]string
	// APIKeyFiles maps canonical model IDs to optional Bearer token file paths.
	APIKeyFiles map[string]string
	HTTPClient  *http.Client
}

// HTTPSmokeProbe implements reconciler.InferenceProbe by issuing a real,
// non-cached /v1/chat/completions request (max_tokens: 1, temperature: 0)
// and requiring HTTP 200 with a non-empty generated choice.
type HTTPSmokeProbe struct {
	cfg    SmokeProbeConfig
	client *http.Client
}

// NewHTTPSmokeProbe creates an HTTPSmokeProbe.
func NewHTTPSmokeProbe(cfg SmokeProbeConfig) *HTTPSmokeProbe {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &HTTPSmokeProbe{cfg: cfg, client: hc}
}

type chatCompletionRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens"`
	Temperature float64       `json:"temperature"`
	Stream      bool          `json:"stream"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Text    string `json:"text"`
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
		} `json:"message"`
	} `json:"choices"`
}

// SmokeTest verifies that model serves a real non-cached completion token.
func (p *HTTPSmokeProbe) SmokeTest(ctx context.Context, model string) error {
	canon := types.NormalizeModel(model)
	baseURL, ok := p.cfg.BaseURLs[canon]
	if !ok || baseURL == "" {
		return fmt.Errorf("no smoke-test base URL configured for model %s", canon)
	}

	payload, err := json.Marshal(chatCompletionRequest{
		Model: canon,
		Messages: []chatMessage{
			{Role: "user", Content: "Reply with OK."},
		},
		MaxTokens:   1,
		Temperature: 0,
		Stream:      false,
	})
	if err != nil {
		return err
	}

	endpoint := strings.TrimRight(baseURL, "/") + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")

	if keyFile := p.cfg.APIKeyFiles[canon]; keyFile != "" {
		raw, err := os.ReadFile(keyFile)
		if err != nil {
			return fmt.Errorf("read smoke-test API key file: %w", err)
		}
		if key := strings.TrimSpace(string(raw)); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("smoke test request to %s failed: %w", canon, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read smoke test response from %s: %w", canon, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("smoke test for %s returned HTTP %d", canon, resp.StatusCode)
	}

	var parsed chatCompletionResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("decode smoke test JSON from %s: %w", canon, err)
	}
	if len(parsed.Choices) == 0 {
		return fmt.Errorf("smoke test for %s returned zero choices", canon)
	}

	ch := parsed.Choices[0]
	hasOutput := strings.TrimSpace(ch.Message.Content) != "" ||
		strings.TrimSpace(ch.Message.ReasoningContent) != "" ||
		strings.TrimSpace(ch.Message.Reasoning) != "" ||
		strings.TrimSpace(ch.Text) != ""
	if !hasOutput {
		return fmt.Errorf("smoke test for %s returned empty choice content", canon)
	}
	return nil
}
