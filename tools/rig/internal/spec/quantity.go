package spec

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	KiB int64 = 1024
	MiB int64 = 1024 * KiB
	GiB int64 = 1024 * MiB
	TiB int64 = 1024 * GiB

	MinMemoryBytes int64 = 64 * MiB
	MaxMemoryBytes int64 = 112 * GiB
)

// ParseMemoryBytes parses a Kubernetes memory or storage quantity (e.g. "28Gi",
// "512Mi", "200G", "1Ti") into bytes.
func ParseMemoryBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty memory quantity")
	}

	var unit string
	var mult float64 = 1
	suffixes := []struct {
		s string
		m float64
	}{
		{"Ki", float64(KiB)},
		{"Mi", float64(MiB)},
		{"Gi", float64(GiB)},
		{"Ti", float64(TiB)},
		{"Pi", float64(TiB) * 1024},
		{"Ei", float64(TiB) * 1024 * 1024},
		{"k", 1e3},
		{"K", 1e3},
		{"M", 1e6},
		{"G", 1e9},
		{"T", 1e12},
		{"P", 1e15},
		{"E", 1e18},
	}

	numStr := s
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf.s) {
			unit = suf.s
			mult = suf.m
			numStr = strings.TrimSuffix(s, suf.s)
			break
		}
	}
	if numStr == "" {
		return 0, fmt.Errorf("invalid memory quantity %q", raw)
	}
	if strings.HasPrefix(numStr, "-") || strings.HasPrefix(numStr, "+") {
		return 0, fmt.Errorf("memory quantity %q must be positive", raw)
	}

	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("invalid memory quantity %q (unit %q)", raw, unit)
	}

	bytes := val * mult
	if bytes > float64(math.MaxInt64) {
		return 0, fmt.Errorf("memory quantity %q overflows int64", raw)
	}
	return int64(math.Round(bytes)), nil
}

// ParseCPUMillis parses a Kubernetes CPU quantity (e.g. "2", "12", "500m",
// "0.5") into millicores.
func ParseCPUMillis(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty CPU quantity")
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("CPU quantity %q must be positive", raw)
	}
	if strings.HasSuffix(s, "m") {
		numStr := strings.TrimSuffix(s, "m")
		v, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("invalid CPU quantity %q", raw)
		}
		return v, nil
	}
	val, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("invalid CPU quantity %q", raw)
	}
	return int64(math.Round(val * 1000)), nil
}

// ParseDuration parses a Go duration string plus day suffix ("d", e.g. "1d",
// "7d", "6h", "45m") and returns a positive duration.
func ParseDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if strings.HasSuffix(s, "d") && !strings.ContainsAny(s[:len(s)-1], "hmsuµn") {
		daysStr := strings.TrimSuffix(s, "d")
		days, err := strconv.ParseFloat(daysStr, 64)
		if err != nil || math.IsNaN(days) || math.IsInf(days, 0) || days <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Duration(days * float64(24*time.Hour)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("duration %q must be positive", raw)
	}
	return d, nil
}

// FormatBytesGiB renders bytes concisely in GiB or MiB for terminal display.
func FormatBytesGiB(b int64) string {
	if b <= 0 {
		return "0"
	}
	if b >= GiB {
		gib := float64(b) / float64(GiB)
		if math.Abs(gib-math.Round(gib)) < 0.05 {
			return fmt.Sprintf("%.0fGi", gib)
		}
		return fmt.Sprintf("%.1fGi", gib)
	}
	mib := float64(b) / float64(MiB)
	return fmt.Sprintf("%.0fMi", mib)
}
