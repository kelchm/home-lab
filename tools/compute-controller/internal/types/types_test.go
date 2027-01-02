package types

import (
	"strings"
	"testing"
	"time"
)

func TestValidateSpec(t *testing.T) {
	tests := []struct {
		name    string
		spec    ComputeReservationSpec
		wantErr string
	}{
		{
			name: "valid quiet on spark-1",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1},
				TTL:     "30m",
				Reason:  "quiet benchmark",
			},
		},
		{
			name: "valid glimmer-off on spark-2",
			spec: ComputeReservationSpec{
				Mode:         ModeGlimmerOff,
				Targets:      []string{TargetSpark2},
				TTL:          "2h",
				DrainTimeout: "90s",
				Reason:       "release glimmer memory",
				Holder:       "kelchm",
			},
		},
		{
			name: "valid glm-off on both sparks",
			spec: ComputeReservationSpec{
				Mode:    ModeGLMOff,
				Targets: []string{TargetSpark1, TargetSpark2},
				TTL:     "4h",
				Reason:  "full 2-spark training run",
			},
		},
		{
			name: "valid glm-shrink on spark-1",
			spec: ComputeReservationSpec{
				Mode:    ModeGLMShrink,
				Targets: []string{TargetSpark1},
				TTL:     "1h",
				Reason:  "standby qualification",
			},
		},
		{
			name: "glm-off rejects single spark",
			spec: ComputeReservationSpec{
				Mode:    ModeGLMOff,
				Targets: []string{TargetSpark1},
				TTL:     "1h",
				Reason:  "invalid single-spark glm-off",
			},
			wantErr: "both spark-1 and spark-2",
		},
		{
			name: "glimmer-off rejects spark-1 only",
			spec: ComputeReservationSpec{
				Mode:    ModeGlimmerOff,
				Targets: []string{TargetSpark1},
				TTL:     "1h",
				Reason:  "invalid glimmer-off",
			},
			wantErr: "requires spark-2",
		},
		{
			name: "glm-shrink rejects spark-2 only",
			spec: ComputeReservationSpec{
				Mode:    ModeGLMShrink,
				Targets: []string{TargetSpark2},
				TTL:     "1h",
				Reason:  "invalid glm-shrink",
			},
			wantErr: "requires spark-1",
		},
		{
			name: "rejects duplicate targets",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1, TargetSpark1},
				TTL:     "10m",
				Reason:  "dup",
			},
			wantErr: "duplicate target",
		},
		{
			name: "rejects ttl below 1m",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1},
				TTL:     "30s",
				Reason:  "too short",
			},
			wantErr: "out of allowed range",
		},
		{
			name: "rejects ttl above 8h",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1},
				TTL:     "9h",
				Reason:  "too long",
			},
			wantErr: "out of allowed range",
		},
		{
			name: "rejects drainTimeout below 10s",
			spec: ComputeReservationSpec{
				Mode:         ModeQuiet,
				Targets:      []string{TargetSpark1},
				TTL:          "10m",
				DrainTimeout: "5s",
				Reason:       "drain too short",
			},
			wantErr: "drainTimeout",
		},
		{
			name: "rejects drainTimeout above 10m",
			spec: ComputeReservationSpec{
				Mode:         ModeQuiet,
				Targets:      []string{TargetSpark1},
				TTL:          "10m",
				DrainTimeout: "11m",
				Reason:       "drain too long",
			},
			wantErr: "drainTimeout",
		},
		{
			name: "rejects empty reason",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1},
				TTL:     "10m",
				Reason:  "   ",
			},
			wantErr: "reason is required",
		},
		{
			name: "rejects negative minAvailableBytes",
			spec: ComputeReservationSpec{
				Mode:              ModeQuiet,
				Targets:           []string{TargetSpark1},
				TTL:               "10m",
				Reason:            "neg",
				MinAvailableBytes: -1,
			},
			wantErr: "minAvailableBytes",
		},
		{
			name: "accepts 256 multibyte UTF-8 runes in reason and 128 in holder",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1},
				TTL:     "10m",
				Reason:  strings.Repeat("é", MaxReasonLength),
				Holder:  strings.Repeat("é", MaxHolderLength),
			},
		},
		{
			name: "rejects 257 multibyte UTF-8 runes in reason",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1},
				TTL:     "10m",
				Reason:  strings.Repeat("é", MaxReasonLength+1),
			},
			wantErr: "spec.reason length 257 exceeds maximum 256",
		},
		{
			name: "rejects 129 multibyte UTF-8 runes in holder",
			spec: ComputeReservationSpec{
				Mode:    ModeQuiet,
				Targets: []string{TargetSpark1},
				TTL:     "10m",
				Reason:  "valid",
				Holder:  strings.Repeat("é", MaxHolderLength+1),
			},
			wantErr: "spec.holder length 129 exceeds maximum 128",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSpec(tc.spec)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected valid spec, got error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestEffectiveMinAvailableBytes(t *testing.T) {
	if got := (ComputeReservationSpec{Mode: ModeQuiet}).EffectiveMinAvailableBytes(); got != 0 {
		t.Fatalf("quiet default = %d, want 0", got)
	}
	if got := (ComputeReservationSpec{Mode: ModeGlimmerOff}).EffectiveMinAvailableBytes(); got != 24<<30 {
		t.Fatalf("glimmer-off default = %d, want 24 GiB", got)
	}
	if got := (ComputeReservationSpec{Mode: ModeGLMOff}).EffectiveMinAvailableBytes(); got != 96<<30 {
		t.Fatalf("glm-off default = %d, want 96 GiB", got)
	}
	if got := (ComputeReservationSpec{Mode: ModeGLMOff, MinAvailableBytes: 80 << 30}).EffectiveMinAvailableBytes(); got != 80<<30 {
		t.Fatalf("explicit override = %d, want 80 GiB", got)
	}
}

func TestHelpers(t *testing.T) {
	if !TargetsOverlap([]string{TargetSpark1, TargetSpark2}, []string{TargetSpark2}) {
		t.Fatal("expected targets to overlap")
	}
	if TargetsOverlap([]string{TargetSpark1}, []string{TargetSpark2}) {
		t.Fatal("expected disjoint targets not to overlap")
	}
	if NormalizeModel("spark") != ModelGLM {
		t.Fatalf("NormalizeModel(spark) = %q, want %q", NormalizeModel("spark"), ModelGLM)
	}
	if NodeNameForTarget(TargetSpark1) != NodeSpark1 || NodeNameForTarget(TargetSpark2) != NodeSpark2 {
		t.Fatal("unexpected target node mapping")
	}

	var st ComputeReservationStatus
	t1 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(30 * time.Second)
	st.SetCondition(Condition{Type: ConditionReady, Status: ConditionFalse, LastTransitionTime: t1, Reason: "A", Message: "m1"})
	st.SetCondition(Condition{Type: ConditionReady, Status: ConditionFalse, LastTransitionTime: t2, Reason: "B", Message: "m2"})
	got := st.FindCondition(ConditionReady)
	if got == nil || !got.LastTransitionTime.Equal(t1) || got.Reason != "B" {
		t.Fatalf("expected LastTransitionTime preserved on unchanged status, got %+v", got)
	}
	st.SetCondition(Condition{Type: ConditionReady, Status: ConditionTrue, LastTransitionTime: t2, Reason: "C", Message: "m3"})
	got = st.FindCondition(ConditionReady)
	if got == nil || !got.LastTransitionTime.Equal(t2) {
		t.Fatalf("expected LastTransitionTime updated on status change, got %+v", got)
	}
}
