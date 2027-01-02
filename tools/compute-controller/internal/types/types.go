package types

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	APIGroup       = "compute.home.kelch.io"
	APIVersion     = "v1alpha1"
	ResourceKind   = "ComputeReservation"
	ResourcePlural = "computereservations"

	FinalizerName = "compute.home.kelch.io/reservation-restore"

	ModeQuiet      = "quiet"
	ModeGlimmerOff = "glimmer-off"
	ModeGLMShrink  = "glm-shrink"
	ModeGLMOff     = "glm-off"

	TargetSpark1 = "spark-1"
	TargetSpark2 = "spark-2"

	NodeSpark1 = "k8s-prod-spark-1"
	NodeSpark2 = "k8s-prod-spark-2"

	ModelGLM     = "GLM-5.3-Flash"
	ModelGlimmer = "Muse-Glimmer-1.5"
	AliasSpark   = "spark"

	PhasePending          = "Pending"
	PhaseDraining         = "Draining"
	PhaseVerifyingRelease = "VerifyingRelease"
	PhaseActive           = "Active"
	PhaseRestoring        = "Restoring"
	PhaseCompleted        = "Completed"
	PhaseFailed           = "Failed"
	PhaseExpired          = "Expired"

	ConditionReady    = "Ready"
	ConditionDrained  = "Drained"
	ConditionReleased = "Released"
	ConditionRestored = "Restored"

	ConditionTrue    = "True"
	ConditionFalse   = "False"
	ConditionUnknown = "Unknown"

	MinTTL              = 1 * time.Minute
	MaxTTL              = 8 * time.Hour
	DefaultTTL          = 2 * time.Hour
	MinDrainTimeout     = 10 * time.Second
	MaxDrainTimeout     = 10 * time.Minute
	DefaultDrainTimeout = 120 * time.Second

	MaxReasonLength = 256
	MaxHolderLength = 128

	DefaultMinAvailGlimmerOff int64 = 24 << 30 // 24 GiB
	DefaultMinAvailGLMShrink  int64 = 48 << 30 // 48 GiB
	DefaultMinAvailGLMOff     int64 = 96 << 30 // 96 GiB
)

// ObjectMeta holds the subset of Kubernetes metadata used by ComputeReservation.
type ObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	CreationTimestamp time.Time         `json:"creationTimestamp,omitempty"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp,omitempty"`
	Finalizers        []string          `json:"finalizers,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
}

// ComputeReservation models compute.home.kelch.io/v1alpha1 ComputeReservation.
type ComputeReservation struct {
	APIVersion string                   `json:"apiVersion,omitempty"`
	Kind       string                   `json:"kind,omitempty"`
	Metadata   ObjectMeta               `json:"metadata"`
	Spec       ComputeReservationSpec   `json:"spec"`
	Status     ComputeReservationStatus `json:"status,omitempty"`
}

// ComputeReservationList models a Kubernetes list response for ComputeReservation.
type ComputeReservationList struct {
	APIVersion string               `json:"apiVersion,omitempty"`
	Kind       string               `json:"kind,omitempty"`
	Items      []ComputeReservation `json:"items"`
}

// ComputeReservationSpec declares the requested Spark capacity transition.
type ComputeReservationSpec struct {
	Mode              string   `json:"mode"`
	Targets           []string `json:"targets"`
	TTL               string   `json:"ttl"`
	DrainTimeout      string   `json:"drainTimeout,omitempty"`
	Reason            string   `json:"reason"`
	Holder            string   `json:"holder,omitempty"`
	MinAvailableBytes int64    `json:"minAvailableBytes,omitempty"`
	Canceled          bool     `json:"canceled,omitempty"`
}

// SavedReplicas records pre-reservation replica counts so restoration returns
// each workload to its original desired state across controller restarts.
type SavedReplicas struct {
	Glimmer *int32 `json:"glimmer,omitempty"`
	GLM     *int32 `json:"glm,omitempty"`
}

// Condition follows standard Kubernetes condition conventions.
type Condition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	ObservedGeneration int64     `json:"observedGeneration,omitempty"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
	Reason             string    `json:"reason"`
	Message            string    `json:"message"`
}

// ComputeReservationStatus reports lifecycle progress and verification proof.
type ComputeReservationStatus struct {
	Phase              string         `json:"phase,omitempty"`
	ObservedGeneration int64          `json:"observedGeneration,omitempty"`
	ActiveSince        *time.Time     `json:"activeSince,omitempty"`
	ExpiresAt          *time.Time     `json:"expiresAt,omitempty"`
	RestoredAt         *time.Time     `json:"restoredAt,omitempty"`
	ReleasedBytes      int64          `json:"releasedBytes,omitempty"`
	Message            string         `json:"message,omitempty"`
	Conditions         []Condition    `json:"conditions,omitempty"`
	SavedReplicas      *SavedReplicas `json:"savedReplicas,omitempty"`
}

// ParseTTL parses and bounds-checks spec.ttl (1m <= ttl <= 8h).
func ParseTTL(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return DefaultTTL, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid spec.ttl %q: %w", raw, err)
	}
	if d < MinTTL || d > MaxTTL {
		return 0, fmt.Errorf("spec.ttl %s out of allowed range [%s, %s]", d, MinTTL, MaxTTL)
	}
	return d, nil
}

// ParseDrainTimeout parses and bounds-checks spec.drainTimeout (10s <= d <= 10m).
func ParseDrainTimeout(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return DefaultDrainTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid spec.drainTimeout %q: %w", raw, err)
	}
	if d < MinDrainTimeout || d > MaxDrainTimeout {
		return 0, fmt.Errorf("spec.drainTimeout %s out of allowed range [%s, %s]", d, MinDrainTimeout, MaxDrainTimeout)
	}
	return d, nil
}

// ValidateSpec enforces the ComputeReservation spec invariants in Go as
// defense-in-depth alongside the CRD OpenAPI/CEL rules.
func ValidateSpec(spec ComputeReservationSpec) error {
	switch spec.Mode {
	case ModeQuiet, ModeGlimmerOff, ModeGLMShrink, ModeGLMOff:
	default:
		return fmt.Errorf("unsupported spec.mode %q", spec.Mode)
	}

	if len(spec.Targets) < 1 || len(spec.Targets) > 2 {
		return fmt.Errorf("spec.targets must contain 1 or 2 targets, got %d", len(spec.Targets))
	}
	seen := make(map[string]struct{}, len(spec.Targets))
	for _, t := range spec.Targets {
		if t != TargetSpark1 && t != TargetSpark2 {
			return fmt.Errorf("unsupported target %q in spec.targets", t)
		}
		if _, dup := seen[t]; dup {
			return fmt.Errorf("duplicate target %q in spec.targets", t)
		}
		seen[t] = struct{}{}
	}

	switch spec.Mode {
	case ModeGLMOff:
		if _, ok1 := seen[TargetSpark1]; !ok1 {
			return errors.New("mode=glm-off requires both spark-1 and spark-2 in spec.targets")
		}
		if _, ok2 := seen[TargetSpark2]; !ok2 {
			return errors.New("mode=glm-off requires both spark-1 and spark-2 in spec.targets")
		}
	case ModeGlimmerOff:
		if _, ok := seen[TargetSpark2]; !ok {
			return errors.New("mode=glimmer-off requires spark-2 in spec.targets")
		}
	case ModeGLMShrink:
		if _, ok := seen[TargetSpark1]; !ok {
			return errors.New("mode=glm-shrink requires spark-1 in spec.targets")
		}
	}

	if strings.TrimSpace(spec.TTL) == "" {
		return errors.New("spec.ttl is required")
	}
	if _, err := ParseTTL(spec.TTL); err != nil {
		return err
	}
	if _, err := ParseDrainTimeout(spec.DrainTimeout); err != nil {
		return err
	}

	if len(spec.Reason) == 0 || strings.TrimSpace(spec.Reason) == "" {
		return errors.New("spec.reason is required")
	}
	if reasonRunes := utf8.RuneCountInString(spec.Reason); reasonRunes > MaxReasonLength {
		return fmt.Errorf("spec.reason length %d exceeds maximum %d", reasonRunes, MaxReasonLength)
	}
	if holderRunes := utf8.RuneCountInString(spec.Holder); holderRunes > MaxHolderLength {
		return fmt.Errorf("spec.holder length %d exceeds maximum %d", holderRunes, MaxHolderLength)
	}
	if spec.MinAvailableBytes < 0 {
		return fmt.Errorf("spec.minAvailableBytes must be >= 0, got %d", spec.MinAvailableBytes)
	}

	return nil
}

// EffectiveMinAvailableBytes returns the physical effective-available memory
// threshold required before Gate 4 passes.
func (s ComputeReservationSpec) EffectiveMinAvailableBytes() int64 {
	if s.MinAvailableBytes > 0 {
		return s.MinAvailableBytes
	}
	switch s.Mode {
	case ModeGlimmerOff:
		return DefaultMinAvailGlimmerOff
	case ModeGLMShrink:
		return DefaultMinAvailGLMShrink
	case ModeGLMOff:
		return DefaultMinAvailGLMOff
	default:
		return 0
	}
}

// EffectivePhase returns the reservation phase, defaulting empty to Pending.
func (r *ComputeReservation) EffectivePhase() string {
	if r.Status.Phase == "" {
		return PhasePending
	}
	return r.Status.Phase
}

// IsTerminal reports whether the reservation has reached a terminal phase.
func (r *ComputeReservation) IsTerminal() bool {
	switch r.Status.Phase {
	case PhaseCompleted, PhaseFailed, PhaseExpired:
		return true
	default:
		return false
	}
}

// IsActiveOrTransitioning reports whether the reservation currently holds or is
// transitioning cluster resources on its targets.
func (r *ComputeReservation) IsActiveOrTransitioning() bool {
	switch r.Status.Phase {
	case PhaseDraining, PhaseVerifyingRelease, PhaseActive, PhaseRestoring:
		return true
	default:
		return false
	}
}

// TargetsOverlap reports whether two target lists share at least one Spark.
func TargetsOverlap(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

// NodeNameForTarget maps a ComputeReservation target ("spark-1", "spark-2") to
// its Kubernetes node name.
func NodeNameForTarget(target string) string {
	switch target {
	case TargetSpark1:
		return NodeSpark1
	case TargetSpark2:
		return NodeSpark2
	default:
		return target
	}
}

// NormalizeModel maps gateway model aliases to the canonical backend model ID.
func NormalizeModel(model string) string {
	if strings.EqualFold(strings.TrimSpace(model), AliasSpark) {
		return ModelGLM
	}
	return strings.TrimSpace(model)
}

// HasFinalizer reports whether metadata.finalizers contains name.
func (r *ComputeReservation) HasFinalizer(name string) bool {
	return slices.Contains(r.Metadata.Finalizers, name)
}

// AddFinalizer appends name to metadata.finalizers if absent and returns true
// when modified.
func (r *ComputeReservation) AddFinalizer(name string) bool {
	if r.HasFinalizer(name) {
		return false
	}
	r.Metadata.Finalizers = append(r.Metadata.Finalizers, name)
	return true
}

// RemoveFinalizer removes name from metadata.finalizers if present and returns
// true when modified.
func (r *ComputeReservation) RemoveFinalizer(name string) bool {
	idx := slices.Index(r.Metadata.Finalizers, name)
	if idx < 0 {
		return false
	}
	r.Metadata.Finalizers = append(r.Metadata.Finalizers[:idx], r.Metadata.Finalizers[idx+1:]...)
	return true
}

// FindCondition returns a pointer to the named condition or nil if absent.
func (s *ComputeReservationStatus) FindCondition(condType string) *Condition {
	for i := range s.Conditions {
		if s.Conditions[i].Type == condType {
			return &s.Conditions[i]
		}
	}
	return nil
}

// SetCondition inserts or updates a condition, preserving LastTransitionTime
// when the condition's Status has not changed.
func (s *ComputeReservationStatus) SetCondition(cond Condition) {
	for i := range s.Conditions {
		if s.Conditions[i].Type == cond.Type {
			if s.Conditions[i].Status == cond.Status && !s.Conditions[i].LastTransitionTime.IsZero() {
				cond.LastTransitionTime = s.Conditions[i].LastTransitionTime
			}
			s.Conditions[i] = cond
			return
		}
	}
	s.Conditions = append(s.Conditions, cond)
}

// DeepCopy returns a full value copy safe to mutate during reconciliation.
func (r *ComputeReservation) DeepCopy() *ComputeReservation {
	if r == nil {
		return nil
	}
	out := *r
	if r.Metadata.DeletionTimestamp != nil {
		t := *r.Metadata.DeletionTimestamp
		out.Metadata.DeletionTimestamp = &t
	}
	if r.Metadata.Finalizers != nil {
		out.Metadata.Finalizers = slices.Clone(r.Metadata.Finalizers)
	}
	if r.Metadata.Labels != nil {
		out.Metadata.Labels = make(map[string]string, len(r.Metadata.Labels))
		for k, v := range r.Metadata.Labels {
			out.Metadata.Labels[k] = v
		}
	}
	if r.Metadata.Annotations != nil {
		out.Metadata.Annotations = make(map[string]string, len(r.Metadata.Annotations))
		for k, v := range r.Metadata.Annotations {
			out.Metadata.Annotations[k] = v
		}
	}
	if r.Spec.Targets != nil {
		out.Spec.Targets = slices.Clone(r.Spec.Targets)
	}
	if r.Status.ActiveSince != nil {
		t := *r.Status.ActiveSince
		out.Status.ActiveSince = &t
	}
	if r.Status.ExpiresAt != nil {
		t := *r.Status.ExpiresAt
		out.Status.ExpiresAt = &t
	}
	if r.Status.RestoredAt != nil {
		t := *r.Status.RestoredAt
		out.Status.RestoredAt = &t
	}
	if r.Status.Conditions != nil {
		out.Status.Conditions = slices.Clone(r.Status.Conditions)
	}
	if r.Status.SavedReplicas != nil {
		sr := SavedReplicas{}
		if r.Status.SavedReplicas.Glimmer != nil {
			v := *r.Status.SavedReplicas.Glimmer
			sr.Glimmer = &v
		}
		if r.Status.SavedReplicas.GLM != nil {
			v := *r.Status.SavedReplicas.GLM
			sr.GLM = &v
		}
		out.Status.SavedReplicas = &sr
	}
	return &out
}
