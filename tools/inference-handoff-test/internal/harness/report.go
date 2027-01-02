package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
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
type ScenarioResult struct {
	Name              string         `json:"name"`
	Mode              Mode           `json:"mode"`
	Format            WireFormat     `json:"format"`
	ClientProfile     string         `json:"client_profile"`
	Status            ScenarioStatus `json:"status"`
	Passed            bool           `json:"passed"`
	HTTPStatus        int            `json:"http_status"`
	Attempts          int            `json:"attempts"`
	EngineAcceptances int64          `json:"engine_acceptances"`
	LeakedGenerations int64          `json:"leaked_generations"`
	DuplicateStarts   int64          `json:"duplicate_starts"`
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
			"  [%-4s] %-26s status=%d attempts=%d acceptances=%d leaked=%d dup=%d ttft=%dms retry_after_honored=%t",
			strings.ToUpper(string(sc.Status)),
			sc.Name,
			sc.HTTPStatus,
			sc.Attempts,
			sc.EngineAcceptances,
			sc.LeakedGenerations,
			sc.DuplicateStarts,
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

func boolStatus(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

// RedactURL strips embedded credentials and query strings from a URL so
// secrets can never leak into logs or JSON reports.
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
