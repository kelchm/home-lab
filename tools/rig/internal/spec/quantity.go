package spec

import (
	"fmt"
	"math"
	"regexp"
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

	// maxDurationDays stays strictly beneath math.MaxInt64 / (24*time.Hour)
	// (~106751.99 days) so float64 -> time.Duration conversion never overflows.
	maxDurationDays = 106751.0
)

var (
	// Strict positive Kubernetes decimal number: digits, digits.digits, digits., or .digits.
	strictDecimalRe = regexp.MustCompile(`^([0-9]+(\.[0-9]*)?|\.[0-9]+)$`)
	// Strict positive Kubernetes scientific notation (no SI suffix allowed alongside exponent).
	strictSciRe = regexp.MustCompile(`^([0-9]+(\.[0-9]*)?|\.[0-9]+)[eE][+-]?[0-9]+$`)
	// Strict positive integer for millicore CPU quantities (e.g. "500m").
	strictUintRe = regexp.MustCompile(`^[0-9]+$`)
)

// ParseMemoryBytes parses a strict Kubernetes memory or storage quantity
// (e.g. "28Gi", "512Mi", "200G", "1Ti", "1e9") into positive bytes.
func ParseMemoryBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty memory quantity")
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("memory quantity %q must be positive", raw)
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

	if unit != "" {
		if !strictDecimalRe.MatchString(numStr) {
			return 0, fmt.Errorf("invalid memory quantity %q (unit %q)", raw, unit)
		}
	} else {
		if !strictDecimalRe.MatchString(numStr) && !strictSciRe.MatchString(numStr) {
			return 0, fmt.Errorf("invalid memory quantity %q", raw)
		}
	}

	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("invalid memory quantity %q (unit %q)", raw, unit)
	}

	bytes := val * mult
	if math.IsNaN(bytes) || math.IsInf(bytes, 0) || bytes >= float64(1<<63) {
		return 0, fmt.Errorf("memory quantity %q overflows int64", raw)
	}
	rounded := math.Round(bytes)
	if rounded < 1 || rounded >= float64(1<<63) {
		return 0, fmt.Errorf("memory quantity %q out of int64 range", raw)
	}
	return int64(rounded), nil
}

// ParseCPUMillis parses a strict Kubernetes CPU quantity (e.g. "2", "12",
// "500m", "0.5", "1e1") into positive millicores.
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
		if !strictUintRe.MatchString(numStr) {
			return 0, fmt.Errorf("invalid CPU quantity %q", raw)
		}
		v, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("invalid CPU quantity %q", raw)
		}
		return v, nil
	}
	if !strictDecimalRe.MatchString(s) && !strictSciRe.MatchString(s) {
		return 0, fmt.Errorf("invalid CPU quantity %q", raw)
	}
	val, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("invalid CPU quantity %q", raw)
	}
	millis := math.Round(val * 1000)
	if math.IsNaN(millis) || math.IsInf(millis, 0) || millis >= float64(1<<63) {
		return 0, fmt.Errorf("CPU quantity %q overflows int64", raw)
	}
	if millis < 1 {
		return 0, fmt.Errorf("CPU quantity %q must be at least 1m", raw)
	}
	return int64(millis), nil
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
		if !strictDecimalRe.MatchString(daysStr) {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		days, err := strconv.ParseFloat(daysStr, 64)
		if err != nil || math.IsNaN(days) || math.IsInf(days, 0) || days <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		if days > maxDurationDays {
			return 0, fmt.Errorf("duration %q overflows time.Duration", raw)
		}
		ns := days * float64(24*time.Hour)
		if math.IsNaN(ns) || math.IsInf(ns, 0) || ns >= float64(1<<63) {
			return 0, fmt.Errorf("duration %q overflows time.Duration", raw)
		}
		d := time.Duration(ns)
		if d <= 0 {
			return 0, fmt.Errorf("duration %q must be positive", raw)
		}
		return d, nil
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
