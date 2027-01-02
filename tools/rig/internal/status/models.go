package status

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kelchm/home-lab/tools/rig/internal/k8s"
	"github.com/kelchm/home-lab/tools/rig/internal/spec"
)

// ReservationSummary is the normalized view of a ComputeReservation used by
// `rig reserve list`, `rig models`, and `rig status`.
type ReservationSummary struct {
	Name         string   `json:"name"`
	Namespace    string   `json:"namespace"`
	Mode         string   `json:"mode"`
	Targets      []string `json:"targets"`
	Phase        string   `json:"phase"`
	Active       bool     `json:"active"`
	Holder       string   `json:"holder,omitempty"`
	TTL          string   `json:"ttl,omitempty"`
	DrainTimeout string   `json:"drainTimeout,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	Message      string   `json:"message,omitempty"`
	Age          string   `json:"age,omitempty"`
	ExpiresIn    string   `json:"expiresIn,omitempty"`
}

// IsReservationLive reports whether a ComputeReservation phase is currently
// active or in-flight (not yet completed/expired/failed).
func IsReservationLive(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "", "pending", "draining", "active", "restoring":
		return true
	default:
		return false
	}
}

func reservationPhaseRank(phase string) int {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "active":
		return 0
	case "draining":
		return 1
	case "pending", "":
		return 2
	case "restoring":
		return 3
	case "completed", "restored":
		return 4
	case "expired":
		return 5
	case "failed":
		return 6
	default:
		return 7
	}
}

// SummarizeReservations normalizes and sorts ComputeReservations, returning
// the summary slice and count of live/active reservations.
func SummarizeReservations(items []k8s.ComputeReservation, now time.Time) ([]ReservationSummary, int) {
	out := make([]ReservationSummary, 0, len(items))
	activeCount := 0
	for _, r := range items {
		phase := strings.TrimSpace(r.Status.Phase)
		if phase == "" {
			phase = "Pending"
		}
		live := IsReservationLive(phase)
		if live {
			activeCount++
		}
		targets := append([]string(nil), r.Spec.Targets...)
		sort.Strings(targets)
		if targets == nil {
			targets = make([]string, 0)
		}

		expiresIn := ""
		if r.Status.ExpiresAt != nil && !r.Status.ExpiresAt.IsZero() && live {
			rem := r.Status.ExpiresAt.Sub(now)
			if rem <= 0 {
				expiresIn = "expired"
			} else {
				expiresIn = formatCompactDuration(rem)
			}
		}

		msg := strings.TrimSpace(r.Status.Message)
		if msg == "" {
			for i := len(r.Status.Conditions) - 1; i >= 0; i-- {
				if m := strings.TrimSpace(r.Status.Conditions[i].Message); m != "" {
					msg = m
					break
				}
			}
		}

		out = append(out, ReservationSummary{
			Name:         r.Metadata.Name,
			Namespace:    r.Metadata.Namespace,
			Mode:         r.Spec.Mode,
			Targets:      targets,
			Phase:        phase,
			Active:       live,
			Holder:       r.Spec.Holder,
			TTL:          r.Spec.TTL,
			DrainTimeout: r.Spec.DrainTimeout,
			Reason:       r.Spec.Reason,
			Message:      msg,
			Age:          formatAge(r.Metadata.CreationTimestamp, now),
			ExpiresIn:    expiresIn,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		ri, rj := reservationPhaseRank(out[i].Phase), reservationPhaseRank(out[j].Phase)
		if ri != rj {
			return ri < rj
		}
		return out[i].Name < out[j].Name
	})
	return out, activeCount
}

// RenderReservationsTable writes a tabwriter table of ComputeReservations.
func RenderReservationsTable(w io.Writer, items []ReservationSummary) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tMODE\tTARGETS\tPHASE\tHOLDER\tTTL\tEXPIRES/AGE\tREASON")
	for _, r := range items {
		timing := dashIfEmpty(r.Age)
		if r.ExpiresIn != "" {
			if r.ExpiresIn == "expired" {
				timing = "expired"
			} else {
				timing = "in " + r.ExpiresIn
			}
		}
		targets := "-"
		if len(r.Targets) > 0 {
			targets = strings.Join(r.Targets, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Name,
			dashIfEmpty(r.Mode),
			targets,
			dashIfEmpty(r.Phase),
			dashIfEmpty(r.Holder),
			dashIfEmpty(r.TTL),
			timing,
			dashIfEmpty(r.Reason),
		)
	}
	return tw.Flush()
}

// ModelsReport is the normalized, deterministic serving & reservation view
// rendered by `rig models`.
type ModelsReport struct {
	InferenceNamespace    string               `json:"inferenceNamespace"`
	ReservationNamespace  string               `json:"reservationNamespace"`
	LWSInstalled          bool                 `json:"lwsInstalled"`
	ReservationsInstalled bool                 `json:"reservationsInstalled"`
	Models                []ModelSummary       `json:"models"`
	ActiveReservations    []ReservationSummary `json:"activeReservations"`
}

// ModelSummary captures one inference model workload and its live serving state.
type ModelSummary struct {
	Model            string          `json:"model"`
	Workload         string          `json:"workload"`
	Kind             string          `json:"kind"`
	Namespace        string          `json:"namespace"`
	DesiredReplicas  int32           `json:"desiredReplicas"`
	ReadyReplicas    int32           `json:"readyReplicas"`
	GroupSize        int32           `json:"groupSize,omitempty"`
	DesiredPods      int32           `json:"desiredPods"`
	ReadyPods        int32           `json:"readyPods"`
	Nodes            []string        `json:"nodes"`
	PriorityClass    string          `json:"priorityClass,omitempty"`
	OOMScoreAdj      string          `json:"oomScoreAdj,omitempty"`
	State            string          `json:"state"`
	Reservation      string          `json:"reservation,omitempty"`
	ReservationMode  string          `json:"reservationMode,omitempty"`
	ReservationPhase string          `json:"reservationPhase,omitempty"`
	Pods             []ModelPodState `json:"pods,omitempty"`
}

// ModelPodState records per-pod readiness, placement, priority, and OOM tuning.
type ModelPodState struct {
	Name          string `json:"name"`
	Node          string `json:"node,omitempty"`
	Phase         string `json:"phase"`
	Ready         bool   `json:"ready"`
	Terminating   bool   `json:"terminating,omitempty"`
	PriorityClass string `json:"priorityClass,omitempty"`
	OOMScoreAdj   string `json:"oomScoreAdj,omitempty"`
}

// BuildModels aggregates inference LeaderWorkerSets, Deployments, Pods, and
// active ComputeReservations into a deterministic ModelsReport.
func BuildModels(snap k8s.ModelsSnapshot, now time.Time) ModelsReport {
	infNS := snap.InferenceNamespace
	if infNS == "" {
		infNS = "inference"
	}
	resNS := snap.ReservationNamespace
	if resNS == "" {
		resNS = spec.DefaultNamespace
	}

	allRes, _ := SummarizeReservations(snap.Reservations, now)
	activeRes := make([]ReservationSummary, 0, len(allRes))
	for _, r := range allRes {
		if r.Active {
			activeRes = append(activeRes, r)
		}
	}

	claimed := make([]bool, len(snap.InferencePods))
	models := make([]ModelSummary, 0, len(snap.LeaderWorkerSets)+len(snap.Deployments))

	for _, lws := range snap.LeaderWorkerSets {
		matched := matchLWSPods(lws, snap.InferencePods, claimed)
		m := summarizeLWSModel(infNS, lws, matched, activeRes)
		models = append(models, m)
	}

	for _, dep := range snap.Deployments {
		matched := matchDeploymentPods(dep, snap.InferencePods, claimed)
		m := summarizeDeploymentModel(infNS, dep, matched, activeRes)
		models = append(models, m)
	}

	// Surface any unmatched inference Pods so standalone models remain visible.
	for i, p := range snap.InferencePods {
		if claimed[i] {
			continue
		}
		models = append(models, summarizeStandaloneModelPod(infNS, p, activeRes))
	}

	sort.Slice(models, func(i, j int) bool {
		if models[i].Model != models[j].Model {
			return models[i].Model < models[j].Model
		}
		if models[i].Kind != models[j].Kind {
			return models[i].Kind < models[j].Kind
		}
		return models[i].Workload < models[j].Workload
	})

	return ModelsReport{
		InferenceNamespace:    infNS,
		ReservationNamespace:  resNS,
		LWSInstalled:          snap.LWSInstalled,
		ReservationsInstalled: snap.ReservationsInstalled,
		Models:                models,
		ActiveReservations:    activeRes,
	}
}

func matchLWSPods(lws k8s.LeaderWorkerSet, pods []k8s.Pod, claimed []bool) []k8s.Pod {
	var out []k8s.Pod
	lwsModel := lwsModelName(lws)
	for i, p := range pods {
		if claimed[i] {
			continue
		}
		if podMatchesLWS(p, lws, lwsModel) {
			claimed[i] = true
			out = append(out, p)
		}
	}
	return out
}

func podMatchesLWS(p k8s.Pod, lws k8s.LeaderWorkerSet, lwsModel string) bool {
	if p.Metadata.Labels["leaderworkerset.sigs.k8s.io/name"] == lws.Metadata.Name {
		return true
	}
	for _, ref := range p.Metadata.OwnerReferences {
		if ref.Kind == "LeaderWorkerSet" && ref.Name == lws.Metadata.Name {
			return true
		}
		if ref.Kind == "StatefulSet" && (ref.Name == lws.Metadata.Name || strings.HasPrefix(ref.Name, lws.Metadata.Name+"-")) {
			return true
		}
	}
	if strings.HasPrefix(p.Metadata.Name, lws.Metadata.Name+"-") && !podOwnedByReplicaSet(p) {
		return true
	}
	if lwsModel != "" && lwsModel != lws.Metadata.Name &&
		p.Metadata.Labels["inference.model"] == lwsModel &&
		!podOwnedByReplicaSet(p) {
		return true
	}
	return false
}

func podOwnedByReplicaSet(p k8s.Pod) bool {
	for _, ref := range p.Metadata.OwnerReferences {
		if ref.Kind == "ReplicaSet" {
			return true
		}
	}
	return false
}

func matchDeploymentPods(dep k8s.Deployment, pods []k8s.Pod, claimed []bool) []k8s.Pod {
	var out []k8s.Pod
	for i, p := range pods {
		if claimed[i] {
			continue
		}
		if podMatchesDeployment(p, dep) {
			claimed[i] = true
			out = append(out, p)
		}
	}
	return out
}

func podMatchesDeployment(p k8s.Pod, dep k8s.Deployment) bool {
	if dep.Spec.Selector != nil && len(dep.Spec.Selector.MatchLabels) > 0 {
		allMatch := true
		for k, v := range dep.Spec.Selector.MatchLabels {
			if p.Metadata.Labels[k] != v {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	for _, ref := range p.Metadata.OwnerReferences {
		if ref.Kind == "ReplicaSet" && strings.HasPrefix(ref.Name, dep.Metadata.Name+"-") {
			return true
		}
	}
	if strings.HasPrefix(p.Metadata.Name, dep.Metadata.Name+"-") {
		return true
	}
	return false
}

func lwsModelName(lws k8s.LeaderWorkerSet) string {
	if m := strings.TrimSpace(lws.Metadata.Labels["inference.model"]); m != "" {
		return m
	}
	if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
		if m := strings.TrimSpace(lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Metadata.Labels["inference.model"]); m != "" {
			return m
		}
	}
	if m := strings.TrimSpace(lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Metadata.Labels["inference.model"]); m != "" {
		return m
	}
	return lws.Metadata.Name
}

func deploymentModelName(dep k8s.Deployment) string {
	if m := strings.TrimSpace(dep.Metadata.Labels["inference.model"]); m != "" {
		return m
	}
	if m := strings.TrimSpace(dep.Spec.Template.Metadata.Labels["inference.model"]); m != "" {
		return m
	}
	return dep.Metadata.Name
}

func summarizeLWSModel(defaultNS string, lws k8s.LeaderWorkerSet, pods []k8s.Pod, activeRes []ReservationSummary) ModelSummary {
	ns := lws.Metadata.Namespace
	if ns == "" {
		ns = defaultNS
	}
	model := lwsModelName(lws)
	if model == lws.Metadata.Name {
		for _, p := range pods {
			if m := strings.TrimSpace(p.Metadata.Labels["inference.model"]); m != "" {
				model = m
				break
			}
		}
	}

	desiredReplicas := int32(1)
	if lws.Spec.Replicas != nil {
		desiredReplicas = *lws.Spec.Replicas
	}
	groupSize := int32(1)
	if lws.Spec.LeaderWorkerTemplate.Size != nil && *lws.Spec.LeaderWorkerTemplate.Size > 0 {
		groupSize = *lws.Spec.LeaderWorkerTemplate.Size
	}
	desiredPods := desiredReplicas * groupSize

	podStates, readyPods, hasLivePods, hasTerminating := buildModelPodStates(pods)

	readyReplicas := lws.Status.ReadyReplicas
	if readyReplicas == 0 && desiredPods > 0 && readyPods >= desiredPods {
		readyReplicas = desiredReplicas
	}

	var templateSpecs []k8s.PodSpec
	if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
		templateSpecs = append(templateSpecs, lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec)
	}
	templateSpecs = append(templateSpecs, lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec)

	nodes := collectTargetNodes(pods, templateSpecs...)
	priority := extractPriorityClass(pods, templateSpecs...)
	oomAdj := extractOOMScoreAdj(pods, templateSpecs...)

	m := ModelSummary{
		Model:           model,
		Workload:        lws.Metadata.Name,
		Kind:            "LeaderWorkerSet",
		Namespace:       ns,
		DesiredReplicas: desiredReplicas,
		ReadyReplicas:   readyReplicas,
		GroupSize:       groupSize,
		DesiredPods:     desiredPods,
		ReadyPods:       readyPods,
		Nodes:           nodes,
		PriorityClass:   priority,
		OOMScoreAdj:     oomAdj,
		Pods:            podStates,
	}

	attachReservationAndState(&m, activeRes, hasLivePods, hasTerminating)
	return m
}

func summarizeDeploymentModel(defaultNS string, dep k8s.Deployment, pods []k8s.Pod, activeRes []ReservationSummary) ModelSummary {
	ns := dep.Metadata.Namespace
	if ns == "" {
		ns = defaultNS
	}
	model := deploymentModelName(dep)
	if model == dep.Metadata.Name {
		for _, p := range pods {
			if m := strings.TrimSpace(p.Metadata.Labels["inference.model"]); m != "" {
				model = m
				break
			}
		}
	}

	desiredReplicas := int32(1)
	if dep.Spec.Replicas != nil {
		desiredReplicas = *dep.Spec.Replicas
	}
	podStates, readyPods, hasLivePods, hasTerminating := buildModelPodStates(pods)

	nodes := collectTargetNodes(pods, dep.Spec.Template.Spec)
	priority := extractPriorityClass(pods, dep.Spec.Template.Spec)
	oomAdj := extractOOMScoreAdj(pods, dep.Spec.Template.Spec)

	m := ModelSummary{
		Model:           model,
		Workload:        dep.Metadata.Name,
		Kind:            "Deployment",
		Namespace:       ns,
		DesiredReplicas: desiredReplicas,
		ReadyReplicas:   readyPods,
		DesiredPods:     desiredReplicas,
		ReadyPods:       readyPods,
		Nodes:           nodes,
		PriorityClass:   priority,
		OOMScoreAdj:     oomAdj,
		Pods:            podStates,
	}

	attachReservationAndState(&m, activeRes, hasLivePods, hasTerminating)
	return m
}

func summarizeStandaloneModelPod(defaultNS string, p k8s.Pod, activeRes []ReservationSummary) ModelSummary {
	ns := p.Metadata.Namespace
	if ns == "" {
		ns = defaultNS
	}
	model := strings.TrimSpace(p.Metadata.Labels["inference.model"])
	if model == "" {
		model = strings.TrimSpace(p.Metadata.Labels["app.kubernetes.io/name"])
	}
	if model == "" {
		model = p.Metadata.Name
	}

	podStates, readyPods, hasLivePods, hasTerminating := buildModelPodStates([]k8s.Pod{p})
	nodes := collectTargetNodes([]k8s.Pod{p})
	priority := extractPriorityClass([]k8s.Pod{p})
	oomAdj := extractOOMScoreAdj([]k8s.Pod{p})

	m := ModelSummary{
		Model:           model,
		Workload:        p.Metadata.Name,
		Kind:            "Pod",
		Namespace:       ns,
		DesiredReplicas: 1,
		ReadyReplicas:   readyPods,
		DesiredPods:     1,
		ReadyPods:       readyPods,
		Nodes:           nodes,
		PriorityClass:   priority,
		OOMScoreAdj:     oomAdj,
		Pods:            podStates,
	}

	attachReservationAndState(&m, activeRes, hasLivePods, hasTerminating)
	return m
}

func buildModelPodStates(pods []k8s.Pod) ([]ModelPodState, int32, bool, bool) {
	states := make([]ModelPodState, 0, len(pods))
	var readyCount int32
	var hasLive, hasTerminating bool
	for _, p := range pods {
		ready := isPodReady(p)
		terminating := p.Metadata.DeletionTimestamp != nil || strings.EqualFold(p.Status.Phase, "Terminating")
		if terminating {
			hasTerminating = true
			hasLive = true
		} else if p.Status.Phase == "Running" || p.Status.Phase == "Pending" || p.Status.Phase == "" {
			hasLive = true
		}
		if p.Status.Phase == "Running" && ready && !terminating {
			readyCount++
		}
		phase := p.Status.Phase
		if terminating {
			phase = "Terminating"
		} else if phase == "Running" && !ready {
			phase = "Running(NotReady)"
		}
		states = append(states, ModelPodState{
			Name:          p.Metadata.Name,
			Node:          p.Spec.NodeName,
			Phase:         phase,
			Ready:         ready && !terminating,
			Terminating:   terminating,
			PriorityClass: p.Spec.PriorityClassName,
			OOMScoreAdj:   podOOMScoreAdj(p.Spec),
		})
	}
	sort.Slice(states, func(i, j int) bool {
		return states[i].Name < states[j].Name
	})
	return states, readyCount, hasLive, hasTerminating
}

func isPodReady(p k8s.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" && c.Status == "True" {
			return true
		}
	}
	return false
}

func collectTargetNodes(pods []k8s.Pod, templates ...k8s.PodSpec) []string {
	seen := make(map[string]struct{})
	nodes := make([]string, 0)
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" {
			return
		}
		if _, ok := seen[n]; !ok {
			seen[n] = struct{}{}
			nodes = append(nodes, n)
		}
	}
	for _, p := range pods {
		add(p.Spec.NodeName)
	}
	for _, tmpl := range templates {
		if host := tmpl.NodeSelector["kubernetes.io/hostname"]; host != "" {
			add(host)
		}
	}
	sort.Strings(nodes)
	return nodes
}

func extractPriorityClass(pods []k8s.Pod, templates ...k8s.PodSpec) string {
	for _, p := range pods {
		if pc := strings.TrimSpace(p.Spec.PriorityClassName); pc != "" {
			return pc
		}
	}
	for _, tmpl := range templates {
		if pc := strings.TrimSpace(tmpl.PriorityClassName); pc != "" {
			return pc
		}
	}
	return ""
}

func extractOOMScoreAdj(pods []k8s.Pod, templates ...k8s.PodSpec) string {
	seen := make(map[string]struct{})
	var vals []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			vals = append(vals, v)
		}
	}
	for _, p := range pods {
		add(podOOMScoreAdj(p.Spec))
	}
	if len(vals) == 0 {
		for _, tmpl := range templates {
			add(podOOMScoreAdj(tmpl))
		}
	}
	sort.Strings(vals)
	return strings.Join(vals, ",")
}

func podOOMScoreAdj(ps k8s.PodSpec) string {
	for _, c := range ps.Containers {
		for _, e := range c.Env {
			if e.Name == "MEMGUARD_OOM_SCORE_ADJ" && strings.TrimSpace(e.Value) != "" {
				return strings.TrimSpace(e.Value)
			}
		}
	}
	return ""
}

func attachReservationAndState(m *ModelSummary, activeRes []ReservationSummary, hasLivePods, hasTerminating bool) {
	var resDraining bool
	for _, r := range activeRes {
		if reservationAffectsModel(r, *m) {
			m.Reservation = r.Name
			m.ReservationMode = r.Mode
			m.ReservationPhase = r.Phase
			if strings.EqualFold(r.Phase, "Draining") {
				resDraining = true
			}
			break
		}
	}
	m.State = deriveModelState(m.DesiredPods, m.ReadyPods, hasLivePods, hasTerminating, resDraining)
}

func deriveModelState(desiredPods, readyPods int32, hasLivePods, hasTerminatingPods, reservationDraining bool) string {
	if hasTerminatingPods || (reservationDraining && (hasLivePods || desiredPods > 0)) || (desiredPods == 0 && hasLivePods) {
		return "Draining"
	}
	if desiredPods == 0 && !hasLivePods {
		return "ScaledToZero"
	}
	if desiredPods > 0 && readyPods >= desiredPods {
		return "Serving"
	}
	return "Degraded"
}

func reservationAffectsModel(r ReservationSummary, m ModelSummary) bool {
	if !r.Active {
		return false
	}
	switch r.Mode {
	case spec.ReservationModeQuiet:
		// Quiet mode fences residual compute without scaling down inference models.
		return false
	case spec.ReservationModeGLMOff:
		if isGLMModel(m) {
			return true
		}
		return nodesOverlapTargets(m.Nodes, r.Targets)
	case spec.ReservationModeGLMShrink:
		if !isGLMModel(m) {
			return false
		}
		if len(m.Nodes) == 0 {
			return true
		}
		return nodesOverlapTargets(m.Nodes, r.Targets)
	case spec.ReservationModeGlimmerOff:
		if isGLMModel(m) {
			return false
		}
		if isGlimmerModel(m) {
			return len(m.Nodes) == 0 || nodesOverlapTargets(m.Nodes, r.Targets)
		}
		return nodesOverlapTargets(m.Nodes, r.Targets)
	default:
		return false
	}
}

func isGLMModel(m ModelSummary) bool {
	if m.PriorityClass == "inference-primary" {
		return true
	}
	lm := strings.ToLower(m.Model)
	lw := strings.ToLower(m.Workload)
	return strings.Contains(lm, "glm") || strings.Contains(lw, "glm")
}

func isGlimmerModel(m ModelSummary) bool {
	if m.PriorityClass == "inference-secondary" {
		return true
	}
	lm := strings.ToLower(m.Model)
	lw := strings.ToLower(m.Workload)
	return strings.Contains(lm, "glimmer") || strings.Contains(lw, "glimmer")
}

func nodesOverlapTargets(nodes, targets []string) bool {
	for _, n := range nodes {
		for _, t := range targets {
			if nodeMatchesTarget(n, t) {
				return true
			}
		}
	}
	return false
}

func nodeMatchesTarget(node, target string) bool {
	n := strings.ToLower(strings.TrimSpace(node))
	t := strings.ToLower(strings.TrimSpace(target))
	if n == "" || t == "" {
		return false
	}
	return n == t || strings.HasSuffix(n, "-"+t)
}

// RenderJSON writes a deterministic, indented JSON representation of ModelsReport.
func (r ModelsReport) RenderJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// RenderTable writes an operator-friendly table of live inference models and
// any active ComputeReservations.
func (r ModelsReport) RenderTable(w io.Writer) error {
	header := fmt.Sprintf("MODELS (namespace: %s)", r.InferenceNamespace)
	if !r.LWSInstalled {
		header = fmt.Sprintf("MODELS (namespace: %s, LeaderWorkerSet CRD: not installed)", r.InferenceNamespace)
	}
	fmt.Fprintln(w, header)
	if len(r.Models) == 0 {
		fmt.Fprintln(w, "  (none)")
	} else {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "MODEL\tWORKLOAD\tKIND\tREPLICAS\tSTATE\tNODES\tPRIORITY\tOOM-ADJ\tRESERVATION")
		for _, m := range r.Models {
			nodesStr := "-"
			if len(m.Nodes) > 0 {
				nodesStr = strings.Join(m.Nodes, ",")
			}
			resStr := "-"
			if m.Reservation != "" {
				resStr = fmt.Sprintf("%s (%s/%s)", m.Reservation, m.ReservationMode, m.ReservationPhase)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d/%d\t%s\t%s\t%s\t%s\t%s\n",
				m.Model,
				m.Workload,
				m.Kind,
				m.ReadyPods,
				m.DesiredPods,
				m.State,
				nodesStr,
				dashIfEmpty(m.PriorityClass),
				dashIfEmpty(m.OOMScoreAdj),
				resStr,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	fmt.Fprintln(w)
	if !r.ReservationsInstalled {
		fmt.Fprintln(w, "ACTIVE RESERVATIONS (ComputeReservation CRD: not installed)")
	} else {
		fmt.Fprintf(w, "ACTIVE RESERVATIONS (namespace: %s)\n", r.ReservationNamespace)
		if len(r.ActiveReservations) == 0 {
			fmt.Fprintln(w, "  (none)")
		} else {
			if err := RenderReservationsTable(w, r.ActiveReservations); err != nil {
				return err
			}
		}
	}
	return nil
}
