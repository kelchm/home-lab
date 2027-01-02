package spec

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCompileComputeReservation_ModeDefaultsAndAutoName(t *testing.T) {
	origSuffix := NameSuffixFn
	origHolder := DefaultHolderFn
	NameSuffixFn = func() string { return "abcd" }
	DefaultHolderFn = func() string { return "kelchm" }
	defer func() {
		NameSuffixFn = origSuffix
		DefaultHolderFn = origHolder
	}()

	now := time.Date(2027, 1, 2, 6, 30, 45, 0, time.UTC)

	cases := []struct {
		name        string
		in          ReserveSpec
		wantName    string
		wantTargets []string
	}{
		{
			name:        "quiet defaults to spark-1",
			in:          ReserveSpec{Mode: "quiet", Reason: "quiet compute window"},
			wantName:    "res-quiet-20270102-063045-abcd",
			wantTargets: []string{"spark-1"},
		},
		{
			name:        "glimmer-off defaults to spark-2",
			in:          ReserveSpec{Mode: "glimmer-off", Reason: "free spark-2 memory"},
			wantName:    "res-glimmer-off-20270102-063045-abcd",
			wantTargets: []string{"spark-2"},
		},
		{
			name:        "glm-shrink defaults to spark-1 with opt-in",
			in:          ReserveSpec{Mode: "glm-shrink", Reason: "test 1-spark standby", AllowUnqualifiedShrink: true},
			wantName:    "res-glm-shrink-20270102-063045-abcd",
			wantTargets: []string{"spark-1"},
		},
		{
			name:        "glm-off defaults to spark-1 and spark-2",
			in:          ReserveSpec{Mode: "glm-off", Reason: "exclusive 2-spark training"},
			wantName:    "res-glm-off-20270102-063045-abcd",
			wantTargets: []string{"spark-1", "spark-2"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := CompileComputeReservation(tc.in, now)
			if err != nil {
				t.Fatalf("CompileComputeReservation failed: %v", err)
			}
			if res.APIVersion != ComputeReservationAPIVersion || res.Kind != ComputeReservationKind {
				t.Errorf("unexpected GVK: %s/%s", res.APIVersion, res.Kind)
			}
			if res.Metadata.Name != tc.wantName {
				t.Errorf("name = %q, want %q", res.Metadata.Name, tc.wantName)
			}
			if res.Metadata.Namespace != DefaultNamespace {
				t.Errorf("namespace = %q, want %q", res.Metadata.Namespace, DefaultNamespace)
			}
			if res.Metadata.Labels[LabelManagedBy] != "rig" {
				t.Errorf("managed-by label = %q, want rig", res.Metadata.Labels[LabelManagedBy])
			}
			if strings.Join(res.Spec.Targets, ",") != strings.Join(tc.wantTargets, ",") {
				t.Errorf("targets = %v, want %v", res.Spec.Targets, tc.wantTargets)
			}
			if res.Spec.TTL != DefaultReservationTTL {
				t.Errorf("ttl = %q, want %q", res.Spec.TTL, DefaultReservationTTL)
			}
			if res.Spec.DrainTimeout != DefaultReservationDrainTimeout {
				t.Errorf("drainTimeout = %q, want %q", res.Spec.DrainTimeout, DefaultReservationDrainTimeout)
			}
			if res.Spec.Holder != "kelchm" {
				t.Errorf("holder = %q, want kelchm", res.Spec.Holder)
			}
		})
	}
}

func TestCompileComputeReservation_TargetSortDedupAndHolderFallback(t *testing.T) {
	origHolder := DefaultHolderFn
	DefaultHolderFn = func() string { return "" }
	defer func() { DefaultHolderFn = origHolder }()

	res, err := CompileComputeReservation(ReserveSpec{
		Name:         "bench-both",
		Namespace:    "compute",
		Mode:         "glm-off",
		Targets:      []string{"spark-2,spark-1", "spark-2"},
		TTL:          "4h30m",
		DrainTimeout: "5m",
		Reason:       "full 2-spark benchmark: phase 3",
	}, time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Join(res.Spec.Targets, ",") != "spark-1,spark-2" {
		t.Errorf("targets = %v, want [spark-1 spark-2]", res.Spec.Targets)
	}
	if res.Spec.Holder != "rig" {
		t.Errorf("holder = %q, want rig fallback", res.Spec.Holder)
	}

	// Verify both YAML and JSON serialization are valid and clean.
	yml, err := MarshalYAML(res)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	for _, want := range []string{
		"apiVersion: compute.home.kelch.io/v1alpha1",
		"kind: ComputeReservation",
		"name: bench-both",
		"mode: glm-off",
		"- spark-1",
		"- spark-2",
		"ttl: 4h30m",
		"drainTimeout: 5m",
		`reason: "full 2-spark benchmark: phase 3"`,
		"holder: rig",
	} {
		if !strings.Contains(string(yml), want) {
			t.Errorf("YAML missing %q:\n%s", want, string(yml))
		}
	}

	rawJSON, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded ComputeReservation
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.Spec.Mode != "glm-off" || len(decoded.Spec.Targets) != 2 {
		t.Errorf("decoded reservation mismatch: %+v", decoded)
	}
}

func TestCompileComputeReservation_BoundaryValidations(t *testing.T) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)

	// Exact boundary maxima and minima must pass.
	_, err := CompileComputeReservation(ReserveSpec{
		Name:         "min-bounds",
		Mode:         "quiet",
		Targets:      []string{"spark-2"},
		TTL:          "1m",
		DrainTimeout: "10s",
		Reason:       strings.Repeat("a", MaxReservationReasonLen),
		Holder:       strings.Repeat("h", MaxReservationHolderLen),
	}, now)
	if err != nil {
		t.Fatalf("expected min/max exact boundary spec to pass, got: %v", err)
	}

	_, err = CompileComputeReservation(ReserveSpec{
		Name:         "max-bounds",
		Mode:         "glimmer-off",
		Targets:      []string{"spark-1", "spark-2"},
		TTL:          "8h",
		DrainTimeout: "10m",
		Reason:       "valid max bounds",
	}, now)
	if err != nil {
		t.Fatalf("expected max duration bounds to pass, got: %v", err)
	}

	// Valid CRD duration grammar samples must pass.
	for _, tc := range []struct {
		ttl   string
		drain string
	}{
		{ttl: "2h", drain: "120s"},
		{ttl: "2h30m", drain: "2m0s"},
		{ttl: "120s", drain: "10s"},
		{ttl: "2m0s", drain: "1.5m"},
		{ttl: "1.5h", drain: "30.5s"},
	} {
		t.Run("valid duration ttl="+tc.ttl+" drain="+tc.drain, func(t *testing.T) {
			res, err := CompileComputeReservation(ReserveSpec{
				Name:         "valid-dur",
				Mode:         "quiet",
				TTL:          tc.ttl,
				DrainTimeout: tc.drain,
				Reason:       "valid duration grammar",
			}, now)
			if err != nil {
				t.Fatalf("expected ttl=%q drain=%q to pass, got: %v", tc.ttl, tc.drain, err)
			}
			if res.Spec.TTL != tc.ttl || res.Spec.DrainTimeout != tc.drain {
				t.Errorf("got ttl=%q drain=%q, want %q / %q", res.Spec.TTL, res.Spec.DrainTimeout, tc.ttl, tc.drain)
			}
		})
	}

	errCases := []struct {
		name    string
		in      ReserveSpec
		wantSub string
	}{
		{
			name:    "missing mode",
			in:      ReserveSpec{Reason: "test"},
			wantSub: "--mode is required",
		},
		{
			name:    "invalid mode",
			in:      ReserveSpec{Mode: "nuclear", Reason: "test"},
			wantSub: "invalid --mode",
		},
		{
			name:    "glm-off single target spark-1",
			in:      ReserveSpec{Mode: "glm-off", Targets: []string{"spark-1"}, Reason: "test"},
			wantSub: "requires both spark-1 and spark-2",
		},
		{
			name:    "glm-off single target spark-2",
			in:      ReserveSpec{Mode: "glm-off", Targets: []string{"spark-2"}, Reason: "test"},
			wantSub: "requires both spark-1 and spark-2",
		},
		{
			name:    "glimmer-off without spark-2",
			in:      ReserveSpec{Mode: "glimmer-off", Targets: []string{"spark-1"}, Reason: "test"},
			wantSub: "must include target spark-2",
		},
		{
			name:    "glm-shrink requires opt-in flag",
			in:      ReserveSpec{Mode: "glm-shrink", Reason: "test"},
			wantSub: "--allow-unqualified-shrink",
		},
		{
			name:    "glm-shrink without spark-1",
			in:      ReserveSpec{Mode: "glm-shrink", Targets: []string{"spark-2"}, Reason: "test", AllowUnqualifiedShrink: true},
			wantSub: "must include target spark-1",
		},
		{
			name:    "unknown target",
			in:      ReserveSpec{Mode: "quiet", Targets: []string{"spark-3"}, Reason: "test"},
			wantSub: "invalid --target",
		},
		{
			name:    "empty target entry",
			in:      ReserveSpec{Mode: "quiet", Targets: []string{"spark-1,"}, Reason: "test"},
			wantSub: "cannot be empty",
		},
		{
			name:    "ttl zero",
			in:      ReserveSpec{Mode: "quiet", TTL: "0s", Reason: "test"},
			wantSub: "must be positive",
		},
		{
			name:    "ttl negative",
			in:      ReserveSpec{Mode: "quiet", TTL: "-1h", Reason: "test"},
			wantSub: "must be a positive unsigned Go duration",
		},
		{
			name:    "ttl leading plus rejected",
			in:      ReserveSpec{Mode: "quiet", TTL: "+2h", Reason: "test"},
			wantSub: "must be a positive unsigned Go duration",
		},
		{
			name:    "ttl below 1m",
			in:      ReserveSpec{Mode: "quiet", TTL: "59s", Reason: "test"},
			wantSub: "between 1m and 8h",
		},
		{
			name:    "ttl above 8h",
			in:      ReserveSpec{Mode: "quiet", TTL: "8h1s", Reason: "test"},
			wantSub: "between 1m and 8h",
		},
		{
			name:    "ttl non-Go day suffix",
			in:      ReserveSpec{Mode: "quiet", TTL: "1d", Reason: "test"},
			wantSub: "must be a Go duration",
		},
		{
			name:    "ttl milliseconds rejected by CRD regex",
			in:      ReserveSpec{Mode: "quiet", TTL: "60000ms", Reason: "test"},
			wantSub: "CRD pattern",
		},
		{
			name:    "ttl trailing dot rejected by CRD regex",
			in:      ReserveSpec{Mode: "quiet", TTL: "10.m", Reason: "test"},
			wantSub: "CRD pattern",
		},
		{
			name:    "ttl leading dot rejected by CRD regex",
			in:      ReserveSpec{Mode: "quiet", TTL: ".5h", Reason: "test"},
			wantSub: "CRD pattern",
		},
		{
			name:    "drain timeout milliseconds rejected by CRD regex",
			in:      ReserveSpec{Mode: "quiet", DrainTimeout: "60000ms", Reason: "test"},
			wantSub: "CRD pattern",
		},
		{
			name:    "drain timeout trailing dot rejected by CRD regex",
			in:      ReserveSpec{Mode: "quiet", DrainTimeout: "10.s", Reason: "test"},
			wantSub: "CRD pattern",
		},
		{
			name:    "drain timeout leading dot rejected by CRD regex",
			in:      ReserveSpec{Mode: "quiet", DrainTimeout: ".5m", Reason: "test"},
			wantSub: "CRD pattern",
		},
		{
			name:    "drain timeout below 10s",
			in:      ReserveSpec{Mode: "quiet", DrainTimeout: "9s", Reason: "test"},
			wantSub: "between 10s and 10m",
		},
		{
			name:    "drain timeout above 10m",
			in:      ReserveSpec{Mode: "quiet", DrainTimeout: "10m1s", Reason: "test"},
			wantSub: "between 10s and 10m",
		},
		{
			name:    "empty reason",
			in:      ReserveSpec{Mode: "quiet", Reason: "   "},
			wantSub: "--reason is required",
		},
		{
			name:    "reason too long",
			in:      ReserveSpec{Mode: "quiet", Reason: strings.Repeat("x", MaxReservationReasonLen+1)},
			wantSub: "maximum length of 256",
		},
		{
			name:    "holder too long",
			in:      ReserveSpec{Mode: "quiet", Reason: "ok", Holder: strings.Repeat("h", MaxReservationHolderLen+1)},
			wantSub: "maximum length of 128",
		},
		{
			name:    "invalid dns name injection",
			in:      ReserveSpec{Name: "--all", Mode: "quiet", Reason: "ok"},
			wantSub: "DNS-1123",
		},
		{
			name:    "invalid dns namespace",
			in:      ReserveSpec{Namespace: "Bad_NS", Mode: "quiet", Reason: "ok"},
			wantSub: "DNS-1123",
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileComputeReservation(tc.in, now)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}
