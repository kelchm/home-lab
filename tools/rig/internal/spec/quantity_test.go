package spec

import (
	"testing"
	"time"
)

func TestParseMemoryBytes_StrictSyntax(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"64Mi", 64 * MiB},
		{"28Gi", 28 * GiB},
		{"1.5Gi", 1536 * MiB},
		{"100k", 100_000},
		{"1e9", 1_000_000_000},
		{"512", 512},
	}
	for _, tc := range valid {
		got, err := ParseMemoryBytes(tc.in)
		if err != nil {
			t.Errorf("ParseMemoryBytes(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseMemoryBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"0Gi",
		"-1Gi",
		"+1Gi",
		"1_000Gi",
		"0x10",
		"0x1p10",
		"1e3Gi",
		"2GiB",
		"100K",
		"1.2.3Gi",
		"1e",
		"1e+abc",
		"NaNGi",
		"InfGi",
		"999999999999Ei",
		"1e30",
	}
	for _, raw := range invalid {
		if got, err := ParseMemoryBytes(raw); err == nil {
			t.Errorf("ParseMemoryBytes(%q) = %d, want error", raw, got)
		}
	}
}

func TestParseCPUMillis_StrictSyntax(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"500m", 500},
		{"2", 2000},
		{"0.5", 500},
		{"1.25", 1250},
		{"1e1", 10000},
	}
	for _, tc := range valid {
		got, err := ParseCPUMillis(tc.in)
		if err != nil {
			t.Errorf("ParseCPUMillis(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseCPUMillis(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"0",
		"0m",
		"-1",
		"+2",
		"1_000",
		"1_000m",
		"0x1p2",
		"500.5m",
		"2core",
		"0.0001",
		"1e20",
		"1.2.3",
	}
	for _, raw := range invalid {
		if got, err := ParseCPUMillis(raw); err == nil {
			t.Errorf("ParseCPUMillis(%q) = %d, want error", raw, got)
		}
	}
}

func TestParseDuration_DayValidation(t *testing.T) {
	valid := []struct {
		in   string
		want time.Duration
	}{
		{"1d", 24 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"0.5d", 12 * time.Hour},
		{"6h", 6 * time.Hour},
		{"45m", 45 * time.Minute},
	}
	for _, tc := range valid {
		got, err := ParseDuration(tc.in)
		if err != nil {
			t.Errorf("ParseDuration(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseDuration(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"0d",
		"-1d",
		"+1d",
		"1_0d",
		"0x1d",
		"1e20d",
		"106752d",
		"0.0000000000000001d",
		"1.2.3d",
		"foo",
		"-5m",
		"0s",
	}
	for _, raw := range invalid {
		if got, err := ParseDuration(raw); err == nil {
			t.Errorf("ParseDuration(%q) = %s, want error", raw, got)
		}
	}
}
