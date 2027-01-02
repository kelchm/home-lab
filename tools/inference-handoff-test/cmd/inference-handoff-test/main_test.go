package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kelchm/home-lab/tools/inference-handoff-test/internal/harness"
)

func TestCLIOfflineJSONAndText(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"--mode", "offline", "--json", "--wake-hold", "40ms", "--shrink-hold", "60ms"},
		&stdout,
		&stderr,
		func(string) (string, bool) { return "", false },
	)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d stderr=%s", code, stderr.String())
	}
	var report harness.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, stdout.String())
	}
	if !report.Passed || report.Summary.Total != 10 || report.Summary.Passed != 10 {
		t.Fatalf("unexpected report: %+v", report.Summary)
	}
}

func TestCLILiveRequiresAPIKeyEnvValidatesBaseURLAndNeverLogsSecret(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"--mode", "live", "--base-url", "https://ai.home.kelch.io/v1", "--api-key-env", "TEST_INFERENCE_KEY"},
		&stdout,
		&stderr,
		func(string) (string, bool) { return "", false },
	)
	if code != 2 {
		t.Fatalf("expected exit 2 when env var missing, got %d", code)
	}
	if !strings.Contains(stderr.String(), "TEST_INFERENCE_KEY") {
		t.Fatalf("expected error naming missing env var, got %q", stderr.String())
	}

	// Reject embedded credentials in --base-url without echoing the password.
	stdout.Reset()
	stderr.Reset()
	const urlPass = "embedded-url-password-999"
	code = run(
		[]string{"--mode", "live", "--base-url", "https://user:" + urlPass + "@ai.home.kelch.io/v1"},
		&stdout,
		&stderr,
		func(string) (string, bool) { return "sk-unused", true },
	)
	if code != 2 {
		t.Fatalf("expected exit 2 for embedded URL credentials, got %d", code)
	}
	if strings.Contains(stderr.String(), urlPass) || strings.Contains(stdout.String(), urlPass) {
		t.Fatalf("embedded URL password leaked into CLI output: %q", stderr.String())
	}

	const sentinel = "sk-cli-secret-never-appear-xyz"
	srv := harness.NewMockServer(harness.MockConfig{
		Model:          "GLM-5.3-Flash",
		ExpectedAPIKey: sentinel,
		Chunks:         []string{"OK"},
	})
	defer srv.Close()

	stdout.Reset()
	stderr.Reset()
	code = run(
		[]string{
			"--mode", "live",
			"--base-url", srv.BaseURL(),
			"--model", "GLM-5.3-Flash",
			"--scenario", "all",
			"--api-key-env", "INFERENCE_API_KEY",
			"--json",
		},
		&stdout,
		&stderr,
		func(name string) (string, bool) {
			if name == "INFERENCE_API_KEY" {
				return sentinel, true
			}
			return "", false
		},
	)
	if code != 0 {
		t.Fatalf("expected exit 0 against mock live gateway, got %d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if strings.Contains(stdout.String(), sentinel) || strings.Contains(stderr.String(), sentinel) {
		t.Fatalf("API key leaked into CLI output!")
	}
	if !strings.Contains(stdout.String(), `"engine_acceptances": null`) {
		t.Fatalf("expected live JSON to serialize unobserved engine_acceptances as null:\n%s", stdout.String())
	}
}

func TestCLIListScenariosAndInvalidFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--list-scenarios"}, &stdout, &stderr, nil); code != 0 {
		t.Fatalf("expected exit 0 for --list-scenarios, got %d", code)
	}
	if !strings.Contains(stdout.String(), harness.ScenarioInFlightDrainBarrier) {
		t.Fatalf("missing scenario in list output: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--mode", "bogus"}, &stdout, &stderr, nil); code != 2 {
		t.Fatalf("expected exit 2 for invalid mode, got %d", code)
	}
}
