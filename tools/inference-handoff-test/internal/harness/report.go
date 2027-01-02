package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Mode selects offline mock execution or live gateway qualification.
type Mode string

const (
	ModeOffline Mode = "offline"
	ModeLive    Mode = "live"
)

// ScenarioStatus classifies the outcome of a single scenario.
type ScenarioStatus string

const (
	StatusPass ScenarioStatus = "pass"
	StatusFail ScenarioStatus = "fail"
	StatusSkip ScenarioStatus = "skip"
)

// ScenarioResult is the machine-readable record for one scenario run.
// Backend counters (EngineAcceptances, LeakedGenerations, DuplicateStarts) are
// nullable so --mode live serializes them as null rather than fabricating 0
// when backend instrumentation is unavailable.
type ScenarioResult struct {
	Name              string         `json:"name"`
	Mode              Mode           `json:"mode"`
	Format            WireFormat     `json:"format"`
	ClientProfile     string         `json:"client_profile"`
	Status            ScenarioStatus `json:"status"`
	Passed            bool           `json:"passed"`
	HTTPStatus        int            `json:"http_status"`
	Attempts          int            `json:"attempts"`
	EngineAcceptances *int           `json:"engine_acceptances"`
	LeakedGenerations *int           `json:"leaked_generations"`
	DuplicateStarts   *int           `json:"duplicate_starts"`
	TTFTMs            int64          `json:"ttft_ms"`
	TotalMs           int64          `json:"total_ms"`
	StreamComplete    bool           `json:"stream_complete"`
	RetryAfterSeconds int            `json:"retry_after_seconds,omitempty"`
	RetryAfterHonored bool           `json:"retry_after_honored"`
	ErrorCode         string         `json:"error_code,omitempty"`
	Message           string         `json:"message,omitempty"`
	Details           map[string]any `json:"details,omitempty"`
}

// ReportSummary aggregates scenario pass/fail/skip counts.
type ReportSummary struct {
	Total   int `json:"total"`
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

// Report is the top-level machine-readable result emitted by --json.
type Report struct {
	Mode       Mode             `json:"mode"`
	BaseURL    string           `json:"base_url,omitempty"`
	Model      string           `json:"model"`
	StartedAt  time.Time        `json:"started_at"`
	DurationMs int64            `json:"duration_ms"`
	Passed     bool             `json:"passed"`
	Summary    ReportSummary    `json:"summary"`
	Scenarios  []ScenarioResult `json:"scenarios"`
}

// Finalize computes aggregate pass/fail counts for the report.
func (r *Report) Finalize(started time.Time) {
	r.StartedAt = started.UTC()
	r.DurationMs = time.Since(started).Milliseconds()
	r.Summary = ReportSummary{Total: len(r.Scenarios)}
	allOK := true
	for _, sc := range r.Scenarios {
		switch sc.Status {
		case StatusPass:
			r.Summary.Passed++
		case StatusSkip:
			r.Summary.Skipped++
		default:
			r.Summary.Failed++
			allOK = false
		}
	}
	r.Passed = allOK
}

// FormatJSON renders the report as indented JSON.
func (r Report) FormatJSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// FormatText renders a concise human-readable table of scenario outcomes.
func (r Report) FormatText() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "inference-handoff-test mode=%s model=%s", r.Mode, r.Model)
	if r.BaseURL != "" {
		fmt.Fprintf(&sb, " base_url=%s", RedactURL(r.BaseURL))
	}
	fmt.Fprintf(&sb, " duration=%dms\n", r.DurationMs)
	for _, sc := range r.Scenarios {
		fmt.Fprintf(
			&sb,
			"  [%-4s] %-26s status=%d attempts=%d acceptances=%s leaked=%s dup=%s ttft=%dms retry_after_honored=%t",
			strings.ToUpper(string(sc.Status)),
			sc.Name,
			sc.HTTPStatus,
			sc.Attempts,
			formatOptInt(sc.EngineAcceptances),
			formatOptInt(sc.LeakedGenerations),
			formatOptInt(sc.DuplicateStarts),
			sc.TTFTMs,
			sc.RetryAfterHonored,
		)
		if sc.ErrorCode != "" {
			fmt.Fprintf(&sb, " code=%s", sc.ErrorCode)
		}
		if sc.Message != "" {
			fmt.Fprintf(&sb, " -- %s", sc.Message)
		}
		sb.WriteByte('\n')
	}
	fmt.Fprintf(
		&sb,
		"summary: total=%d passed=%d failed=%d skipped=%d overall=%s\n",
		r.Summary.Total,
		r.Summary.Passed,
		r.Summary.Failed,
		r.Summary.Skipped,
		boolStatus(r.Passed),
	)
	return sb.String()
}

func intPtr(v int) *int {
	return &v
}

func formatOptInt(v *int) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%d", *v)
}

func boolStatus(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

// ValidateBaseURL strictly validates a gateway base URL: requires http or https
// scheme with a non-empty host, rejects embedded credentials, query strings,
// and fragments, and never echoes the raw unredacted URL in error messages.
func ValidateBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("invalid base URL: must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("invalid base URL: failed to parse URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("invalid base URL: scheme must be http or https")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("invalid base URL: host is required")
	}
	if u.User != nil {
		return "", errors.New("invalid base URL: embedded credentials are not allowed")
	}
	if u.RawQuery != "" || strings.Contains(trimmed, "?") {
		return "", errors.New("invalid base URL: query strings are not allowed")
	}
	if u.Fragment != "" || strings.Contains(trimmed, "#") {
		return "", errors.New("invalid base URL: fragments are not allowed")
	}
	u.Scheme = scheme
	return strings.TrimRight(u.String(), "/"), nil
}

// RedactURL strips embedded credentials, query strings, and fragments from a
// URL so secrets can never leak into logs, errors, or JSON reports.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

var embeddedURLRe = regexp.MustCompile(`https?://[^\s"'<>)\]]+`)

// sanitizeDiagnostic strips any occurrence of secret (raw or URL-encoded) and
// redacts embedded credentials/query strings from any URLs in externally
// supplied diagnostics or transport errors.
func sanitizeDiagnostic(s, secret string) string {
	if s == "" {
		return ""
	}
	out := embeddedURLRe.ReplaceAllStringFunc(s, func(match string) string {
		trimmed := strings.TrimRight(match, ".,;:")
		suffix := match[len(trimmed):]
		return RedactURL(trimmed) + suffix
	})
	if secret != "" {
		out = strings.ReplaceAll(out, secret, "[REDACTED]")
		if escaped := url.QueryEscape(secret); escaped != "" && escaped != secret {
			out = strings.ReplaceAll(out, escaped, "[REDACTED]")
		}
	}
	out = strings.ReplaceAll(out, "\r", " ")
	out = strings.ReplaceAll(out, "\n", " ")
	if len(out) > 512 {
		out = out[:512] + "...[truncated]"
	}
	return strings.TrimSpace(out)
}

func sanitizeCode(code, secret string) string {
	clean := sanitizeDiagnostic(code, secret)
	if len(clean) > 128 {
		clean = clean[:128]
	}
	return clean
}
