package harness

import (
	"fmt"
	"strings"
	"time"
)

// WireFormat identifies the HTTP/SSE protocol spoken by a client profile.
type WireFormat string

const (
	FormatOpenAI    WireFormat = "openai"
	FormatAnthropic WireFormat = "anthropic"
)

// ClientProfile captures the retry budget, backoff curve, and wire format of an
// inference client measured in docs/evaluations/inference-handoff.md.
type ClientProfile struct {
	Name              string
	Format            WireFormat
	MaxRetries        int
	BaseBackoff       time.Duration
	BackoffMultiplier float64
	HonorRetryAfter   bool
	RetryOnPreHeader  bool
	RetryOnMidStream  bool
	// MaxRetryAfter caps how long a client will wait on an explicit Retry-After
	// header before failing fast (e.g., Pi's ~14 s retry budget refuses a 30 s
	// --glm off reservation immediately instead of sleeping through the outage).
	MaxRetryAfter time.Duration
}

// Measured client profiles from docs/evaluations/inference-handoff.md.
var (
	// ProfilePi models Pi 1.12.0: Chat Completions SSE, 3 retries (4 POSTs total)
	// with ~2 s, ~4 s, ~8 s exponential backoff (~14 s total budget).
	ProfilePi = ClientProfile{
		Name:              "pi",
		Format:            FormatOpenAI,
		MaxRetries:        3,
		BaseBackoff:       2 * time.Second,
		BackoffMultiplier: 2.0,
		HonorRetryAfter:   true,
		RetryOnPreHeader:  true,
		RetryOnMidStream:  false,
		MaxRetryAfter:     14 * time.Second,
	}

	// ProfileClaudeCode models Claude Code 2.1.358: Anthropic Messages SSE,
	// 5 retries (6 POSTs total) with growing backoff.
	ProfileClaudeCode = ClientProfile{
		Name:              "claude-code",
		Format:            FormatAnthropic,
		MaxRetries:        5,
		BaseBackoff:       2 * time.Second,
		BackoffMultiplier: 1.8,
		HonorRetryAfter:   true,
		RetryOnPreHeader:  true,
		RetryOnMidStream:  false,
		MaxRetryAfter:     25 * time.Second,
	}

	// ProfileCodex models Codex 0.180.0: streaming OpenAI wire format, ~2 s
	// fixed retry cadence up to 12 retries (13 POSTs total).
	ProfileCodex = ClientProfile{
		Name:              "codex",
		Format:            FormatOpenAI,
		MaxRetries:        12,
		BaseBackoff:       2 * time.Second,
		BackoffMultiplier: 1.0,
		HonorRetryAfter:   true,
		RetryOnPreHeader:  true,
		RetryOnMidStream:  false,
		MaxRetryAfter:     25 * time.Second,
	}

	// ProfileHermes models Hermes 1.1.2: Chat Completions SSE, up to 13 retries
	// (14 POSTs total); measured retrying brief refusals without honoring a full
	// 1 s Retry-After pause.
	ProfileHermes = ClientProfile{
		Name:              "hermes",
		Format:            FormatOpenAI,
		MaxRetries:        13,
		BaseBackoff:       200 * time.Millisecond,
		BackoffMultiplier: 1.0,
		HonorRetryAfter:   false,
		RetryOnPreHeader:  true,
		RetryOnMidStream:  false,
		MaxRetryAfter:     20 * time.Second,
	}
)

// LookupProfile returns a named ClientProfile preset.
func LookupProfile(name string) (ClientProfile, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "pi":
		return ProfilePi, nil
	case "claude-code", "claude":
		return ProfileClaudeCode, nil
	case "codex":
		return ProfileCodex, nil
	case "hermes":
		return ProfileHermes, nil
	default:
		return ClientProfile{}, fmt.Errorf("unknown client profile %q (expected pi, claude-code, codex, or hermes)", name)
	}
}

// BackoffForAttempt returns the unscaled backoff delay before retry attempt n
// (1-indexed: attempt 1 is the first retry after the initial request fails).
func (p ClientProfile) BackoffForAttempt(retryNumber int) time.Duration {
	if retryNumber < 1 {
		return 0
	}
	delay := float64(p.BaseBackoff)
	mult := p.BackoffMultiplier
	if mult <= 0 {
		mult = 1.0
	}
	for i := 1; i < retryNumber; i++ {
		delay *= mult
	}
	return time.Duration(delay)
}
