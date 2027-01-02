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

// PriorityClass numeric ladder aligned with PR #2188.
const (
	PriorityComputeBatch       int32 = -100
	PriorityWorkloadDefault    int32 = 0
	PriorityComputeInteractive int32 = 50000
	PriorityInferenceSecondary int32 = 200000
	PriorityInferencePrimary   int32 = 500000
)

const (
	InferenceNamespace          = "inference"
	InferencePrimaryClassName   = "inference-primary"
	InferenceSecondaryClassName = "inference-secondary"
	InferenceModelLabelKey      = "inference.model"
	PrimaryInferenceModelValue  = "GLM-5.3-Flash"

	DefaultProtectedNamespacesCSV      = "kube-system,observability,flux-system,longhorn-system,cert-manager,cnpg-system,network"
	DefaultProtectedPriorityClassesCSV = "system-node-critical,system-cluster-critical,inference-primary"

	DefaultSoftThresholdBytes            uint64 = 10 << 30 // 10.0 GiB
	DefaultSoftSustain                          = 1 * time.Second
	DefaultSoftMaxPriority               int32  = PriorityInferenceSecondary // 200000
	DefaultHardThresholdBytes            uint64 = 6 << 30                    // 6.0 GiB
	DefaultHardSustain                          = 500 * time.Millisecond
	DefaultProtectedPriority             int32  = PriorityInferencePrimary // 500000
	DefaultSoftCooldown                         = 3 * time.Second
	DefaultHardCooldown                         = 1 * time.Second
	DefaultSoftTermGrace                        = 5 * time.Second
	DefaultHardKillWait                         = 5 * time.Second
	DefaultUnresponsiveSkipTTL                  = 60 * time.Second
	DefaultMinReclaimableWorkingSetBytes uint64 = 256 << 20 // 256 MiB
	DefaultUnchargedMinDrop              uint64 = 64 << 20  // 64 MiB noise floor
	DefaultBaselineWindow                       = 10 * time.Second
	kubernetesCriticalPriority           int32  = 2000000000
)

// Config defines thresholds, sustain windows, protection rules, and cooldowns.
type Config struct {
	SoftThresholdBytes            uint64
	SoftSustain                   time.Duration
	SoftMaxPriority               int32
	HardThresholdBytes            uint64
	HardSustain                   time.Duration
	ProtectedPriority             int32
	SoftCooldown                  time.Duration
	HardCooldown                  time.Duration
	SoftTermGrace                 time.Duration
	HardKillWait                  time.Duration
	UnresponsiveSkipTTL           time.Duration
	MinReclaimableWorkingSetBytes uint64
	AllowZeroMinReclaimable       bool
	UnchargedMinDropBytes         uint64
	BaselineWindow                time.Duration
	ProtectedPriorityClasses      map[string]struct{}
	ProtectedNamespaces           map[string]struct{}
	SelfUID                       string
	SelfNamespace                 string
	SelfName                      string
}

// DefaultConfig returns the production defaults tuned for NVIDIA DGX Spark (GB10).
func DefaultConfig() Config {
	return Config{
		SoftThresholdBytes:            DefaultSoftThresholdBytes,
		SoftSustain:                   DefaultSoftSustain,
		SoftMaxPriority:               DefaultSoftMaxPriority,
		HardThresholdBytes:            DefaultHardThresholdBytes,
		HardSustain:                   DefaultHardSustain,
		ProtectedPriority:             DefaultProtectedPriority,
		SoftCooldown:                  DefaultSoftCooldown,
		HardCooldown:                  DefaultHardCooldown,
		SoftTermGrace:                 DefaultSoftTermGrace,
		HardKillWait:                  DefaultHardKillWait,
		UnresponsiveSkipTTL:           DefaultUnresponsiveSkipTTL,
		MinReclaimableWorkingSetBytes: DefaultMinReclaimableWorkingSetBytes,
		UnchargedMinDropBytes:         DefaultUnchargedMinDrop,
		BaselineWindow:                DefaultBaselineWindow,
		ProtectedPriorityClasses:      ParseCSVSet(DefaultProtectedPriorityClassesCSV),
		ProtectedNamespaces:           ParseCSVSet(DefaultProtectedNamespacesCSV),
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
	if c.SoftTermGrace == 0 {
		c.SoftTermGrace = def.SoftTermGrace
	}
	if c.HardKillWait == 0 {
		c.HardKillWait = def.HardKillWait
	}
	if c.UnresponsiveSkipTTL == 0 {
		c.UnresponsiveSkipTTL = def.UnresponsiveSkipTTL
	}
	if c.MinReclaimableWorkingSetBytes == 0 && !c.AllowZeroMinReclaimable {
		c.MinReclaimableWorkingSetBytes = def.MinReclaimableWorkingSetBytes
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
	Labels             map[string]string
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
	WaitingForExit       bool
	WaitingVictimUID     string
	UnchargedGPUPressure bool
	AvailDropBytes       int64
	KubepodsWSRiseBytes  int64
}

type pressureSample struct {
	at             time.Time
	effectiveAvail uint64
	kubepodsWS     uint64
}

type shedAttempt struct {
	lastTier     Tier
	lastSignal   Signal
	signaledPIDs map[int]struct{}
	termSentAt   time.Time
	killSentAt   time.Time
	attempts     int
}

// Evaluator tracks breach sustain windows, cooldowns, per-pod shedding history,
// and rolling memory-drop baselines to decide when and whom to shed.
type Evaluator struct {
	cfg             Config
	samples         []pressureSample
	attempts        map[string]*shedAttempt
	softBreachSince time.Time
	hardBreachSince time.Time
	lastSoftShedAt  time.Time
	lastHardShedAt  time.Time
}

// NewEvaluator creates a stateful policy Evaluator.
func NewEvaluator(cfg Config) *Evaluator {
	return &Evaluator{
		cfg:      cfg.withDefaults(),
		attempts: make(map[string]*shedAttempt),
	}
}

// Config returns a copy of the evaluator's effective configuration.
func (e *Evaluator) Config() Config {
	return e.cfg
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
	// Always protect primary inference model pods regardless of PriorityClass
	// migration status or CLI overrides.
	if c.Labels[InferenceModelLabelKey] == PrimaryInferenceModelValue {
		return true
	}
	// Always protect every pod in namespace inference unless explicitly
	// classified as inference-secondary, as a fail-safe against unmigrated or
	// defaulted workloads (for example, workload-default after PR #2188).
	if c.Namespace == InferenceNamespace && c.PriorityClassName != InferenceSecondaryClassName {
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
	// Skip tiny non-GPU pods so spark-memguard never repeatedly kills small
	// exporters/helpers for negligible memory recovery. GPU holders remain
	// eligible even with small host RSS because CUDA UMA allocations can dwarf RSS.
	if !c.HasGPU && c.WorkingSetBytes < e.cfg.MinReclaimableWorkingSetBytes {
		return false
	}
	switch tier {
	case TierSoft:
		if c.PriorityClassName == InferenceSecondaryClassName {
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

// RecordIdle records a healthy sample when EffectiveAvail is above the scan
// threshold, resetting breach sustain timers while maintaining the rolling
// baseline used for uncharged GPU pressure detection.
func (e *Evaluator) RecordIdle(now time.Time, effectiveAvail, kubepodsWS uint64) {
	e.recordSample(now, effectiveAvail, kubepodsWS)
	if effectiveAvail >= e.cfg.HardThresholdBytes {
		e.hardBreachSince = time.Time{}
	}
	if effectiveAvail >= e.cfg.SoftThresholdBytes {
		e.softBreachSince = time.Time{}
	}
	// Prune expired attempts during idle ticks.
	for uid, att := range e.attempts {
		if e.attemptExpired(now, att) {
			delete(e.attempts, uid)
		}
	}
}

// Evaluate processes one telemetry sample and returns the shedding decision
// without mutating victim shedding history or cooldowns. Callers must call
// CommitShed only after signals are actually sent in enforcement mode (or
// RecordDryRunShed in dry-run mode).
func (e *Evaluator) Evaluate(now time.Time, effectiveAvail, kubepodsWS uint64, candidates []Candidate) Decision {
	unchargedGPU, availDrop, wsRise := e.recordSample(now, effectiveAvail, kubepodsWS)
	hardVictimExited := e.reconcileAttempts(now, candidates)
	if hardVictimExited {
		// Give reclaimed pages a fresh sustain window to settle before
		// considering another soft or hard shed.
		e.hardBreachSince = time.Time{}
		e.softBreachSince = time.Time{}
	}

	base := Decision{
		UnchargedGPUPressure: unchargedGPU,
		AvailDropBytes:       availDrop,
		KubepodsWSRiseBytes:  wsRise,
	}

	if effectiveAvail < e.cfg.HardThresholdBytes || effectiveAvail < e.cfg.SoftThresholdBytes {
		// Wait for any in-flight SIGKILL victim's PIDs to exit before shedding
		// another pod in either tier (hard or soft), and keep both sustain
		// timers reset while waiting.
		if waitingUID, waiting := e.waitingHardVictim(now); waiting {
			e.hardBreachSince = time.Time{}
			e.softBreachSince = time.Time{}
			base.Tier = TierHard
			base.WaitingForExit = true
			base.WaitingVictimUID = waitingUID
			return base
		}
	}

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

	// Tier 2 (Hard / SIGKILL) takes precedence once its sustain window is met.
	if !e.hardBreachSince.IsZero() && now.Sub(e.hardBreachSince) >= e.cfg.HardSustain {
		if e.lastHardShedAt.IsZero() || now.Sub(e.lastHardShedAt) >= e.cfg.HardCooldown {
			return e.selectForTier(now, TierHard, SignalKill, candidates, base)
		}
		return base
	}

	// Tier 1 (Soft / SIGTERM) runs for sustained moderate pressure.
	if !e.softBreachSince.IsZero() && now.Sub(e.softBreachSince) >= e.cfg.SoftSustain {
		if waitingUID, waiting := e.waitingSoftVictim(now); waiting {
			base.Tier = TierSoft
			base.WaitingForExit = true
			base.WaitingVictimUID = waitingUID
			return base
		}
		if e.lastSoftShedAt.IsZero() || now.Sub(e.lastSoftShedAt) >= e.cfg.SoftCooldown {
			return e.selectForTier(now, TierSoft, SignalTerm, candidates, base)
		}
		return base
	}

	return base
}

func (e *Evaluator) reconcileAttempts(now time.Time, candidates []Candidate) (hardVictimExited bool) {
	if len(e.attempts) == 0 {
		return false
	}
	byUID := make(map[string]Candidate, len(candidates))
	for _, c := range candidates {
		byUID[c.UID] = c
	}
	for uid, att := range e.attempts {
		c, exists := byUID[uid]
		if !exists || !anyPIDAlive(att.signaledPIDs, c.ContainerPIDs) {
			if !att.killSentAt.IsZero() {
				hardVictimExited = true
			}
			delete(e.attempts, uid)
			continue
		}
		if e.attemptExpired(now, att) {
			delete(e.attempts, uid)
		}
	}
	return hardVictimExited
}

func (e *Evaluator) attemptExpired(now time.Time, att *shedAttempt) bool {
	if !att.killSentAt.IsZero() {
		return now.Sub(att.killSentAt) >= e.cfg.HardKillWait+e.cfg.UnresponsiveSkipTTL
	}
	if !att.termSentAt.IsZero() {
		return now.Sub(att.termSentAt) >= e.cfg.SoftTermGrace+e.cfg.UnresponsiveSkipTTL
	}
	return true
}

func (e *Evaluator) waitingHardVictim(now time.Time) (string, bool) {
	for uid, att := range e.attempts {
		if !att.killSentAt.IsZero() && now.Sub(att.killSentAt) < e.cfg.HardKillWait {
			return uid, true
		}
	}
	return "", false
}

func (e *Evaluator) waitingSoftVictim(now time.Time) (string, bool) {
	for uid, att := range e.attempts {
		if !att.termSentAt.IsZero() && att.killSentAt.IsZero() && now.Sub(att.termSentAt) < e.cfg.SoftTermGrace {
			return uid, true
		}
	}
	return "", false
}

func (e *Evaluator) isSkippedForTier(now time.Time, uid string, tier Tier) bool {
	att, ok := e.attempts[uid]
	if !ok {
		return false
	}
	switch tier {
	case TierSoft:
		// If SIGTERM was already sent and the victim survived past SoftTermGrace
		// (e.g., container PID 1 ignores SIGTERM), skip it in Tier 1 and advance
		// to the next candidate instead of looping forever on one pod.
		if !att.termSentAt.IsZero() && now.Sub(att.termSentAt) >= e.cfg.SoftTermGrace &&
			now.Sub(att.termSentAt) < e.cfg.SoftTermGrace+e.cfg.UnresponsiveSkipTTL {
			return true
		}
		// If already SIGKILL'd and stuck past HardKillWait, skip in soft tier too.
		if !att.killSentAt.IsZero() && now.Sub(att.killSentAt) < e.cfg.HardKillWait+e.cfg.UnresponsiveSkipTTL {
			return true
		}
		return false
	case TierHard:
		// A pod that ignored soft-tier SIGTERM is NEVER skipped in hard tier:
		// Tier 2 escalates it directly to SIGKILL. Only skip a pod that survived
		// SIGKILL past HardKillWait (e.g., stuck in uninterruptible D-state).
		if !att.killSentAt.IsZero() && now.Sub(att.killSentAt) >= e.cfg.HardKillWait &&
			now.Sub(att.killSentAt) < e.cfg.HardKillWait+e.cfg.UnresponsiveSkipTTL {
			return true
		}
		return false
	default:
		return false
	}
}

func anyPIDAlive(signaled map[int]struct{}, current []int) bool {
	for _, pid := range current {
		if _, ok := signaled[pid]; ok {
			return true
		}
	}
	return false
}

func (e *Evaluator) selectForTier(now time.Time, tier Tier, sig Signal, candidates []Candidate, base Decision) Decision {
	eligible := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if !e.Eligible(c, tier) {
			continue
		}
		if e.isSkippedForTier(now, c.UID, tier) {
			continue
		}
		eligible = append(eligible, c)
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
	return base
}

// CommitShed records victim shedding history, cooldown timestamps, and breach
// timer resets after signals have actually been delivered in enforcement mode.
// When signaledPIDs is empty, it defaults to dec.Victim.ContainerPIDs.
func (e *Evaluator) CommitShed(now time.Time, dec Decision, signaledPIDs ...int) {
	if !dec.Action || dec.Victim.UID == "" {
		return
	}
	pids := signaledPIDs
	if len(pids) == 0 {
		pids = dec.Victim.ContainerPIDs
	}
	if len(pids) == 0 {
		return
	}

	att, ok := e.attempts[dec.Victim.UID]
	if !ok {
		att = &shedAttempt{}
		e.attempts[dec.Victim.UID] = att
	}
	att.lastTier = dec.Tier
	att.lastSignal = dec.Signal
	att.attempts++
	att.signaledPIDs = make(map[int]struct{}, len(pids))
	for _, pid := range pids {
		att.signaledPIDs[pid] = struct{}{}
	}

	if dec.Tier == TierHard {
		att.killSentAt = now
		e.lastHardShedAt = now
		e.hardBreachSince = time.Time{}
		e.softBreachSince = time.Time{}
	} else {
		att.termSentAt = now
		e.lastSoftShedAt = now
		e.softBreachSince = time.Time{}
	}
}

// RecordDryRunShed updates cooldown timestamps and resets breach timers for a
// dry-run WOULD_SHED decision without mutating victim shedding history.
func (e *Evaluator) RecordDryRunShed(now time.Time, tier Tier) {
	if tier == TierHard {
		e.lastHardShedAt = now
		e.hardBreachSince = time.Time{}
		e.softBreachSince = time.Time{}
	} else if tier == TierSoft {
		e.lastSoftShedAt = now
		e.softBreachSince = time.Time{}
	}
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
