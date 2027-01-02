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
// inference client.
//
// The package presets (ProfilePi, ProfileClaudeCode, ProfileCodex,
// ProfileHermes) model the measured baseline behaviors recorded in
// docs/evaluations/inference-handoff.md:
//   - All four measured clients retried both pre-header TCP drops and mid-SSE
//     cuts into two engine starts (RetryOnPreHeader=true, RetryOnMidStream=true).
//   - On persistent HTTP 503 responses, measured retry counts were:
//     pi=3 (4 POSTs), claude-code=5 (6 POSTs), codex=12 (13 POSTs),
//     hermes=13 (14 POSTs).
//   - Hermes retried brief 503 refusals without honoring a 1 s Retry-After
//     header (HonorRetryAfter=false).
//   - None of the measured clients special-case a custom model_reserved code to
//     fail fast on attempt 1 (FastFailOnReserved=false). Enable synthetic
//     fast-fail explicitly with WithFastFailOnReserved / --fast-fail-on-reserved.
//   - Note on Codex: live Codex 0.180.0 uses OpenAI native Responses
//     (/v1/responses); this harness synthetically emulates its retry cadence
//     over OpenAI Chat Completions (/v1/chat/completions).
type ClientProfile struct {
	Name               string
	Format             WireFormat
	MaxRetries         int
	BaseBackoff        time.Duration
	BackoffMultiplier  float64
	HonorRetryAfter    bool
	RetryOnPreHeader   bool
	RetryOnMidStream   bool
	FastFailOnReserved bool
	// MaxRetryAfter, when > 0, enables synthetic fast-fail when an explicit
	// Retry-After header exceeds this threshold. Zero in measured baselines.
	MaxRetryAfter time.Duration
}

// Measured baseline client profiles from docs/evaluations/inference-handoff.md.
var (
	// ProfilePi models measured Pi 1.12.0 behavior: Chat Completions SSE,
	// 3 retries (4 POSTs total on persistent 503) with ~2 s, ~4 s, ~8 s
	// exponential backoff, honoring Retry-After, retrying pre-header drops and
	// mid-SSE cuts.
	ProfilePi = ClientProfile{
		Name:               "pi",
		Format:             FormatOpenAI,
		MaxRetries:         3,
		BaseBackoff:        2 * time.Second,
		BackoffMultiplier:  2.0,
		HonorRetryAfter:    true,
		RetryOnPreHeader:   true,
		RetryOnMidStream:   true,
		FastFailOnReserved: false,
	}

	// ProfileClaudeCode models measured Claude Code 2.1.358 behavior: Anthropic
	// Messages SSE (/v1/messages), 5 retries (6 POSTs total on persistent 503
	// by cutoff) with growing backoff, honoring Retry-After, retrying pre-header
	// drops and mid-SSE cuts.
	ProfileClaudeCode = ClientProfile{
		Name:               "claude-code",
		Format:             FormatAnthropic,
		MaxRetries:         5,
		BaseBackoff:        2 * time.Second,
		BackoffMultiplier:  1.8,
		HonorRetryAfter:    true,
		RetryOnPreHeader:   true,
		RetryOnMidStream:   true,
		FastFailOnReserved: false,
	}

	// ProfileCodex models measured Codex 0.180.0 retry cadence (~2 s fixed
	// intervals, 12 retries / 13 POSTs total on persistent 503 by cutoff,
	// retrying pre-header drops and mid-SSE cuts). Live Codex uses OpenAI native
	// Responses (/v1/responses); this profile emulates its retry behavior
	// synthetically over Chat Completions (/v1/chat/completions).
	ProfileCodex = ClientProfile{
		Name:               "codex",
		Format:             FormatOpenAI,
		MaxRetries:         12,
		BaseBackoff:        2 * time.Second,
		BackoffMultiplier:  1.0,
		HonorRetryAfter:    true,
		RetryOnPreHeader:   true,
		RetryOnMidStream:   true,
		FastFailOnReserved: false,
	}

	// ProfileHermes models measured Hermes 1.1.2 behavior: Chat Completions SSE
	// (via the spark alias in live deployments), 13 retries (14 POSTs total on
	// persistent 503 by cutoff), NOT honoring Retry-After on temporary refusals,
	// retrying pre-header drops and mid-SSE cuts.
	ProfileHermes = ClientProfile{
		Name:               "hermes",
		Format:             FormatOpenAI,
		MaxRetries:         13,
		BaseBackoff:        200 * time.Millisecond,
		BackoffMultiplier:  1.0,
		HonorRetryAfter:    false,
		RetryOnPreHeader:   true,
		RetryOnMidStream:   true,
		FastFailOnReserved: false,
	}
)

// WithFastFailOnReserved returns a copy of p configured for the synthetic/ideal
// fast-fail check on explicit model_reserved 503 refusals.
func (p ClientProfile) WithFastFailOnReserved() ClientProfile {
	p.FastFailOnReserved = true
	return p
}

// LookupProfile returns a named measured baseline ClientProfile preset.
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
