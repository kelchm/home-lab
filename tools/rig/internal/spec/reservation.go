package spec

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// reservationDurationPattern matches the exact OpenAPI pattern on
// ComputeReservation spec.ttl and spec.drainTimeout in compute-controller's CRD.
var reservationDurationPattern = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?(s|m|h))+$`)

// ComputeReservation API and guardrail constants aligned with
// compute.home.kelch.io/v1alpha1 CRD CEL rules.
const (
	ComputeReservationAPIVersion = "compute.home.kelch.io/v1alpha1"
	ComputeReservationKind       = "ComputeReservation"
	ComputeReservationResource   = "computereservations.compute.home.kelch.io"

	ReservationModeQuiet      = "quiet"
	ReservationModeGlimmerOff = "glimmer-off"
	ReservationModeGLMShrink  = "glm-shrink"
	ReservationModeGLMOff     = "glm-off"

	TargetSpark1 = "spark-1"
	TargetSpark2 = "spark-2"

	DefaultReservationTTL          = "2h"
	DefaultReservationDrainTimeout = "120s"
	DefaultReservationWaitTimeout  = "10m"

	MinReservationTTL          = time.Minute
	MaxReservationTTL          = 8 * time.Hour
	MinReservationDrainTimeout = 10 * time.Second
	MaxReservationDrainTimeout = 10 * time.Minute

	MaxReservationReasonLen = 256
	MaxReservationHolderLen = 128
)

// DefaultHolderFn resolves the default ComputeReservation holder when --holder
// is omitted. Tests may override this for deterministic manifests.
var DefaultHolderFn = defaultReservationHolder

func defaultReservationHolder() string {
	if u := strings.TrimSpace(os.Getenv("USER")); u != "" {
		return u
	}
	return "rig"
}

// ReserveSpec captures user intent for `rig reserve create`.
type ReserveSpec struct {
	Name                   string
	Namespace              string
	Mode                   string
	Targets                []string
	TTL                    string
	DrainTimeout           string
	Reason                 string
	Holder                 string
	AllowUnqualifiedShrink bool
}

// ComputeReservation is the rendered compute.home.kelch.io/v1alpha1 manifest.
type ComputeReservation struct {
	APIVersion string                 `json:"apiVersion"`
	Kind       string                 `json:"kind"`
	Metadata   ObjectMeta             `json:"metadata"`
	Spec       ComputeReservationSpec `json:"spec"`
}

// ComputeReservationSpec mirrors the compute.home.kelch.io/v1alpha1 spec schema.
type ComputeReservationSpec struct {
	Mode         string   `json:"mode"`
	Targets      []string `json:"targets"`
	TTL          string   `json:"ttl"`
	DrainTimeout string   `json:"drainTimeout"`
	Reason       string   `json:"reason"`
	Holder       string   `json:"holder,omitempty"`
}

// CompileComputeReservation validates a ReserveSpec against client-side
// guardrails matching the ComputeReservation CRD CEL rules and compiles a
// compute.home.kelch.io/v1alpha1 ComputeReservation object.
func CompileComputeReservation(in ReserveSpec, now time.Time) (*ComputeReservation, error) {
	s := in
	if strings.TrimSpace(s.Namespace) == "" {
		s.Namespace = DefaultNamespace
	}
	if err := ValidateDNSLabel("namespace", s.Namespace); err != nil {
		return nil, err
	}

	mode, err := validateReservationMode(s.Mode)
	if err != nil {
		return nil, err
	}

	targets, err := resolveReservationTargets(mode, s.Targets)
	if err != nil {
		return nil, err
	}

	if mode == ReservationModeGLMShrink && !s.AllowUnqualifiedShrink {
		return nil, fmt.Errorf("mode %q (1-Spark standby GLM) is not yet hardware-qualified; pass --allow-unqualified-shrink to explicitly opt in", mode)
	}

	ttlRaw := strings.TrimSpace(s.TTL)
	if ttlRaw == "" {
		ttlRaw = DefaultReservationTTL
	}
	ttlDur, err := parseStrictGoDuration("--ttl", ttlRaw)
	if err != nil {
		return nil, err
	}
	if ttlDur < MinReservationTTL || ttlDur > MaxReservationTTL {
		return nil, fmt.Errorf("--ttl %q must be between 1m and 8h (inclusive)", ttlRaw)
	}

	drainRaw := strings.TrimSpace(s.DrainTimeout)
	if drainRaw == "" {
		drainRaw = DefaultReservationDrainTimeout
	}
	drainDur, err := parseStrictGoDuration("--drain-timeout", drainRaw)
	if err != nil {
		return nil, err
	}
	if drainDur < MinReservationDrainTimeout || drainDur > MaxReservationDrainTimeout {
		return nil, fmt.Errorf("--drain-timeout %q must be between 10s and 10m (inclusive)", drainRaw)
	}

	reason := strings.TrimSpace(s.Reason)
	if reason == "" {
		return nil, fmt.Errorf("--reason is required and must be non-empty")
	}
	if utf8.RuneCountInString(reason) > MaxReservationReasonLen {
		return nil, fmt.Errorf("--reason exceeds maximum length of %d characters", MaxReservationReasonLen)
	}

	holder := strings.TrimSpace(s.Holder)
	if holder == "" {
		holder = strings.TrimSpace(DefaultHolderFn())
		if holder == "" {
			holder = "rig"
		}
	}
	if utf8.RuneCountInString(holder) > MaxReservationHolderLen {
		return nil, fmt.Errorf("--holder exceeds maximum length of %d characters", MaxReservationHolderLen)
	}

	name, err := resolveReservationName(s.Name, mode, now)
	if err != nil {
		return nil, err
	}

	return &ComputeReservation{
		APIVersion: ComputeReservationAPIVersion,
		Kind:       ComputeReservationKind,
		Metadata: ObjectMeta{
			Name:      name,
			Namespace: s.Namespace,
			Labels: map[string]string{
				LabelManagedBy: "rig",
			},
		},
		Spec: ComputeReservationSpec{
			Mode:         mode,
			Targets:      targets,
			TTL:          ttlRaw,
			DrainTimeout: drainRaw,
			Reason:       reason,
			Holder:       holder,
		},
	}, nil
}

func validateReservationMode(raw string) (string, error) {
	mode := strings.TrimSpace(raw)
	switch mode {
	case ReservationModeQuiet, ReservationModeGlimmerOff, ReservationModeGLMShrink, ReservationModeGLMOff:
		return mode, nil
	case "":
		return "", fmt.Errorf("--mode is required (allowed: quiet, glimmer-off, glm-shrink, glm-off)")
	default:
		return "", fmt.Errorf("invalid --mode %q (allowed: quiet, glimmer-off, glm-shrink, glm-off)", raw)
	}
}

func resolveReservationTargets(mode string, rawTargets []string) ([]string, error) {
	var targets []string
	if len(rawTargets) == 0 {
		switch mode {
		case ReservationModeGLMOff:
			targets = []string{TargetSpark1, TargetSpark2}
		case ReservationModeGlimmerOff:
			targets = []string{TargetSpark2}
		case ReservationModeGLMShrink:
			targets = []string{TargetSpark1}
		case ReservationModeQuiet:
			targets = []string{TargetSpark1}
		}
	} else {
		seen := make(map[string]struct{}, len(rawTargets))
		for _, entry := range rawTargets {
			for _, part := range strings.Split(entry, ",") {
				t := strings.TrimSpace(part)
				if t == "" {
					return nil, fmt.Errorf("invalid --target %q: target entry cannot be empty (allowed: spark-1, spark-2)", entry)
				}
				if t != TargetSpark1 && t != TargetSpark2 {
					return nil, fmt.Errorf("invalid --target %q (allowed: spark-1, spark-2)", t)
				}
				if _, dup := seen[t]; !dup {
					seen[t] = struct{}{}
					targets = append(targets, t)
				}
			}
		}
		sort.Strings(targets)
	}

	hasTarget := func(want string) bool {
		for _, t := range targets {
			if t == want {
				return true
			}
		}
		return false
	}

	switch mode {
	case ReservationModeGLMOff:
		if !hasTarget(TargetSpark1) || !hasTarget(TargetSpark2) {
			return nil, fmt.Errorf("mode %q requires both spark-1 and spark-2 targets (GLM-5.3-Flash TP=2 spans both Sparks), got %v", mode, targets)
		}
	case ReservationModeGlimmerOff:
		if !hasTarget(TargetSpark2) {
			return nil, fmt.Errorf("mode %q must include target spark-2 (Muse-Glimmer-1.5 runs on spark-2), got %v", mode, targets)
		}
	case ReservationModeGLMShrink:
		if !hasTarget(TargetSpark1) {
			return nil, fmt.Errorf("mode %q must include target spark-1, got %v", mode, targets)
		}
	}

	return targets, nil
}

func parseStrictGoDuration(flagName, raw string) (time.Duration, error) {
	if strings.HasPrefix(raw, "+") || strings.HasPrefix(raw, "-") {
		return 0, fmt.Errorf("%s %q must be a positive unsigned Go duration (e.g. 2h, 30m, 120s)", flagName, raw)
	}
	if !reservationDurationPattern.MatchString(raw) {
		return 0, fmt.Errorf("invalid %s %q: must be a Go duration using s/m/h units matching CRD pattern ^([0-9]+(\\.[0-9]+)?(s|m|h))+$ (e.g. 2h, 2h30m, 120s, 2m0s)", flagName, raw)
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: must be a Go duration (e.g. 2h, 30m, 120s): %w", flagName, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s %q must be positive", flagName, raw)
	}
	return d, nil
}

func resolveReservationName(explicit, mode string, now time.Time) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		if err := ValidateDNSLabel("name", explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	ts := now.UTC().Format("20060102-150405")
	suffix := NameSuffixFn()
	name := fmt.Sprintf("res-%s-%s-%s", mode, ts, suffix)
	if len(name) > 63 {
		maxPrefix := 63 - 1 - len(suffix)
		name = strings.TrimRight(name[:maxPrefix], "-") + "-" + suffix
	}
	if err := ValidateDNSLabel("name", name); err != nil {
		return "", err
	}
	return name, nil
}
