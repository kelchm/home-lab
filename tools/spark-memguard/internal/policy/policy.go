package policy

import (
	"sort"
	"strings"
	"time"
)

// Tier identifies the severity tier of a shedding decision.
type Tier string

const (
	TierNone Tier = ""
	TierSoft Tier = "soft"
	TierHard Tier = "hard"
)

// Signal identifies the POSIX signal chosen for a shedding decision.
type Signal string

const (
	SignalNone Signal = ""
	SignalTerm Signal = "SIGTERM"
	SignalKill Signal = "SIGKILL"
)

const (
	DefaultSoftThresholdBytes   = 10 << 30 // 10.0 GiB
	DefaultSoftSustain          = 1 * time.Second
	DefaultSoftMaxPriority      = 200000
	DefaultHardThresholdBytes   = 6 << 30 // 6.0 GiB
	DefaultHardSustain          = 500 * time.Millisecond
	DefaultProtectedPriority    = 1000000
	DefaultSoftCooldown         = 3 * time.Second
	DefaultHardCooldown         = 1 * time.Second
	DefaultUnchargedMinDrop     = 64 << 20 // 64 MiB noise floor
	DefaultBaselineWindow       = 10 * time.Second
	kubernetesCriticalPriority  = 2000000000
	inferenceSecondaryClassName = "inference-secondary"
)

// Config defines thresholds, sustain windows, protection rules, and cooldowns.
type Config struct {
	SoftThresholdBytes       uint64
	SoftSustain              time.Duration
	SoftMaxPriority          int32
	HardThresholdBytes       uint64
	HardSustain              time.Duration
	ProtectedPriority        int32
	SoftCooldown             time.Duration
	HardCooldown             time.Duration
	UnchargedMinDropBytes    uint64
	BaselineWindow           time.Duration
	ProtectedPriorityClasses map[string]struct{}
	ProtectedNamespaces      map[string]struct{}
	SelfUID                  string
	SelfNamespace            string
	SelfName                 string
}

// DefaultConfig returns the production defaults tuned for NVIDIA DGX Spark (GB10).
func DefaultConfig() Config {
	return Config{
		SoftThresholdBytes:    DefaultSoftThresholdBytes,
		SoftSustain:           DefaultSoftSustain,
		SoftMaxPriority:       DefaultSoftMaxPriority,
		HardThresholdBytes:    DefaultHardThresholdBytes,
		HardSustain:           DefaultHardSustain,
		ProtectedPriority:     DefaultProtectedPriority,
		SoftCooldown:          DefaultSoftCooldown,
		HardCooldown:          DefaultHardCooldown,
		UnchargedMinDropBytes: DefaultUnchargedMinDrop,
		BaselineWindow:        DefaultBaselineWindow,
		ProtectedPriorityClasses: map[string]struct{}{
			"system-node-critical":    {},
			"system-cluster-critical": {},
			"inference-primary":       {},
		},
		ProtectedNamespaces: map[string]struct{}{
			"kube-system": {},
		},
	}
}

func (c Config) withDefaults() Config {
	def := DefaultConfig()
	if c.SoftThresholdBytes == 0 {
		c.SoftThresholdBytes = def.SoftThresholdBytes
	}
	if c.SoftSustain == 0 {
		c.SoftSustain = def.SoftSustain
	}
	if c.SoftMaxPriority == 0 {
		c.SoftMaxPriority = def.SoftMaxPriority
	}
	if c.HardThresholdBytes == 0 {
		c.HardThresholdBytes = def.HardThresholdBytes
	}
	if c.HardSustain == 0 {
		c.HardSustain = def.HardSustain
	}
	if c.ProtectedPriority == 0 {
		c.ProtectedPriority = def.ProtectedPriority
	}
	if c.SoftCooldown == 0 {
		c.SoftCooldown = def.SoftCooldown
	}
	if c.HardCooldown == 0 {
		c.HardCooldown = def.HardCooldown
	}
	if c.UnchargedMinDropBytes == 0 {
		c.UnchargedMinDropBytes = def.UnchargedMinDropBytes
	}
	if c.BaselineWindow == 0 {
		c.BaselineWindow = def.BaselineWindow
	}
	if c.ProtectedPriorityClasses == nil {
		c.ProtectedPriorityClasses = def.ProtectedPriorityClasses
	}
	if c.ProtectedNamespaces == nil {
		c.ProtectedNamespaces = def.ProtectedNamespaces
	}
	return c
}

// Candidate joins Kubernetes Pod metadata with local process and cgroup state.
type Candidate struct {
	UID                string
	Name               string
	Namespace          string
	PriorityClassName  string
	Priority           int32
	CreationTimestamp  time.Time
	WorkingSetBytes    uint64
	MemoryRequestBytes uint64
	HasGPU             bool
	ContainerPIDs      []int
	PausePIDs          []int
}

// Decision describes the outcome of evaluating one guard tick.
type Decision struct {
	Action               bool
	Tier                 Tier
	Signal               Signal
	Victim               Candidate
	Ranked               []Candidate
	NoEligibleVictim     bool
	UnchargedGPUPressure bool
	AvailDropBytes       int64
	KubepodsWSRiseBytes  int64
}

type pressureSample struct {
	at             time.Time
	effectiveAvail uint64
	kubepodsWS     uint64
}

// Evaluator tracks breach sustain windows, cooldowns, and rolling memory-drop
// baselines to decide when and whom to shed.
type Evaluator struct {
	cfg             Config
	samples         []pressureSample
	softBreachSince time.Time
	hardBreachSince time.Time
	lastSoftShedAt  time.Time
	lastHardShedAt  time.Time
}

// NewEvaluator creates a stateful policy Evaluator.
func NewEvaluator(cfg Config) *Evaluator {
	return &Evaluator{
		cfg: cfg.withDefaults(),
	}
}

// IsProtected returns true for pods spark-memguard must never touch.
func (e *Evaluator) IsProtected(c Candidate) bool {
	if e.cfg.SelfUID != "" && c.UID == e.cfg.SelfUID {
		return true
	}
	if e.cfg.SelfNamespace != "" && e.cfg.SelfName != "" &&
		c.Namespace == e.cfg.SelfNamespace && c.Name == e.cfg.SelfName {
		return true
	}
	if _, ok := e.cfg.ProtectedNamespaces[c.Namespace]; ok {
		return true
	}
	if _, ok := e.cfg.ProtectedPriorityClasses[c.PriorityClassName]; ok {
		return true
	}
	if c.Priority >= kubernetesCriticalPriority || c.Priority >= e.cfg.ProtectedPriority {
		return true
	}
	return false
}

// Eligible returns true if candidate c may be shed under the given tier.
func (e *Evaluator) Eligible(c Candidate, tier Tier) bool {
	if e.IsProtected(c) {
		return false
	}
	// Never select a pod with no workload container PIDs (e.g., pause-only sandbox).
	if len(c.ContainerPIDs) == 0 {
		return false
	}
	switch tier {
	case TierSoft:
		if c.PriorityClassName == inferenceSecondaryClassName {
			return false
		}
		return c.Priority < e.cfg.SoftMaxPriority
	case TierHard:
		return true
	default:
		return false
	}
}

// RankCandidates returns a deterministically sorted copy of candidates from
// first-to-shed to last-to-shed.
//
// Ordering:
//  1. Lowest Kubernetes PriorityClass value first.
//  2. Within the same priority tier:
//     (a) Active GPU holder first when uncharged GPU pressure is detected
//     (EffectiveAvail dropped faster than kubepods WorkingSet grew).
//     (b) Largest host cgroup WorkingSet.
//     (c) Newest pod (latest CreationTimestamp).
//     (d) Lexicographically smallest UID for total determinism.
func RankCandidates(candidates []Candidate, unchargedGPUPressure bool) []Candidate {
	ranked := make([]Candidate, len(candidates))
	copy(ranked, candidates)
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if unchargedGPUPressure && a.HasGPU != b.HasGPU {
			return a.HasGPU
		}
		if a.WorkingSetBytes != b.WorkingSetBytes {
			return a.WorkingSetBytes > b.WorkingSetBytes
		}
		if !a.CreationTimestamp.Equal(b.CreationTimestamp) {
			return a.CreationTimestamp.After(b.CreationTimestamp)
		}
		return a.UID < b.UID
	})
	return ranked
}

// Evaluate processes one telemetry sample and returns the shedding decision.
func (e *Evaluator) Evaluate(now time.Time, effectiveAvail, kubepodsWS uint64, candidates []Candidate) Decision {
	unchargedGPU, availDrop, wsRise := e.recordSample(now, effectiveAvail, kubepodsWS)

	if effectiveAvail < e.cfg.HardThresholdBytes {
		if e.hardBreachSince.IsZero() {
			e.hardBreachSince = now
		}
	} else {
		e.hardBreachSince = time.Time{}
	}

	if effectiveAvail < e.cfg.SoftThresholdBytes {
		if e.softBreachSince.IsZero() {
			e.softBreachSince = now
		}
	} else {
		e.softBreachSince = time.Time{}
	}

	base := Decision{
		UnchargedGPUPressure: unchargedGPU,
		AvailDropBytes:       availDrop,
		KubepodsWSRiseBytes:  wsRise,
	}

	// Tier 2 (Hard / SIGKILL) takes precedence once its sustain window is met.
	if !e.hardBreachSince.IsZero() && now.Sub(e.hardBreachSince) >= e.cfg.HardSustain {
		if e.lastHardShedAt.IsZero() || now.Sub(e.lastHardShedAt) >= e.cfg.HardCooldown {
			return e.selectForTier(now, TierHard, SignalKill, candidates, base)
		}
		return base
	}

	// Tier 1 (Soft / SIGTERM) runs for sustained moderate pressure.
	if !e.softBreachSince.IsZero() && now.Sub(e.softBreachSince) >= e.cfg.SoftSustain {
		if e.lastSoftShedAt.IsZero() || now.Sub(e.lastSoftShedAt) >= e.cfg.SoftCooldown {
			return e.selectForTier(now, TierSoft, SignalTerm, candidates, base)
		}
		return base
	}

	return base
}

func (e *Evaluator) selectForTier(now time.Time, tier Tier, sig Signal, candidates []Candidate, base Decision) Decision {
	eligible := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if e.Eligible(c, tier) {
			eligible = append(eligible, c)
		}
	}

	base.Tier = tier
	base.Signal = sig

	if len(eligible) == 0 {
		base.NoEligibleVictim = true
		return base
	}

	ranked := RankCandidates(eligible, base.UnchargedGPUPressure)
	base.Action = true
	base.Victim = ranked[0]
	base.Ranked = ranked

	if tier == TierHard {
		e.lastHardShedAt = now
	} else {
		e.lastSoftShedAt = now
	}
	return base
}

func (e *Evaluator) recordSample(now time.Time, effectiveAvail, kubepodsWS uint64) (unchargedGPU bool, availDrop, wsRise int64) {
	cutoff := now.Add(-e.cfg.BaselineWindow)
	keep := 0
	for _, s := range e.samples {
		if !s.at.Before(cutoff) {
			e.samples[keep] = s
			keep++
		}
	}
	e.samples = append(e.samples[:keep], pressureSample{
		at:             now,
		effectiveAvail: effectiveAvail,
		kubepodsWS:     kubepodsWS,
	})

	if len(e.samples) < 2 {
		return false, 0, 0
	}

	// Compare against the highest EffectiveAvail sample in the rolling window so
	// uncharged cudaMalloc drops across the sustain window remain visible.
	peak := e.samples[0]
	for _, s := range e.samples[1 : len(e.samples)-1] {
		if s.effectiveAvail > peak.effectiveAvail {
			peak = s
		}
	}

	if peak.effectiveAvail > effectiveAvail {
		availDrop = int64(peak.effectiveAvail - effectiveAvail)
	}
	if kubepodsWS > peak.kubepodsWS {
		wsRise = int64(kubepodsWS - peak.kubepodsWS)
	}

	minDrop := int64(e.cfg.UnchargedMinDropBytes)
	unchargedDelta := availDrop - wsRise
	if availDrop >= minDrop && unchargedDelta >= minDrop {
		unchargedGPU = true
	}
	return unchargedGPU, availDrop, wsRise
}

// ParseCSVSet splits a comma-separated list into a trimmed non-empty set.
func ParseCSVSet(raw string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		if v != "" {
			out[v] = struct{}{}
		}
	}
	return out
}
