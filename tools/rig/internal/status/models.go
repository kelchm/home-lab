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
	Name            string   `json:"name"`
	Namespace       string   `json:"namespace"`
	Mode            string   `json:"mode"`
	Targets         []string `json:"targets"`
	Phase           string   `json:"phase"`
	Active          bool     `json:"active"`
	Pending         bool     `json:"pending,omitempty"`
	Holder          string   `json:"holder,omitempty"`
	TTL             string   `json:"ttl,omitempty"`
	DrainTimeout    string   `json:"drainTimeout,omitempty"`
	Reason          string   `json:"reason,omitempty"`
	ConditionReason string   `json:"conditionReason,omitempty"`
	Message         string   `json:"message,omitempty"`
	Age             string   `json:"age,omitempty"`
	ExpiresIn       string   `json:"expiresIn,omitempty"`
}

// IsReservationLive reports whether a ComputeReservation phase is currently
// occupying or transitioning Spark capacity (Draining, VerifyingRelease,
// Active, or Restoring). Queued Pending reservations are tracked separately so
// they never inflate active occupancy counts or obscure an occupying lease.
func IsReservationLive(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "draining", "verifyingrelease", "active", "restoring":
		return true
	default:
		return false
	}
}

// IsReservationPending reports whether a ComputeReservation is queued waiting
// for admission (empty phase or Pending).
func IsReservationPending(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "", "pending":
		return true
	default:
		return false
	}
}

// CountPendingReservations returns the number of queued Pending reservations.
func CountPendingReservations(items []ReservationSummary) int {
	n := 0
	for _, r := range items {
		if r.Pending {
			n++
		}
	}
	return n
}

func reservationPhaseRank(phase string) int {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "active":
		return 0
	case "verifyingrelease":
		return 1
	case "draining":
		return 2
	case "restoring":
		return 3
	case "pending", "":
		return 4
	case "completed", "restored":
		return 5
	case "expired":
		return 6
	case "failed":
		return 7
	default:
		return 8
	}
}

func summarizeReservationCondition(r k8s.ComputeReservation) (string, string) {
	msg := strings.TrimSpace(r.Status.Message)
	condReason := ""
	condMsg := ""

	var prefer []string
	switch strings.ToLower(strings.TrimSpace(r.Status.Phase)) {
	case "restoring", "completed", "restored", "expired":
		prefer = []string{"Restored", "Ready"}
	case "verifyingrelease":
		prefer = []string{"Released", "Ready"}
	case "draining":
		prefer = []string{"Drained", "Ready"}
	default:
		prefer = []string{"Ready"}
	}

	for _, wantType := range prefer {
		for i := len(r.Status.Conditions) - 1; i >= 0; i-- {
			c := r.Status.Conditions[i]
			if !strings.EqualFold(c.Type, wantType) {
				continue
			}
			if cr := strings.TrimSpace(c.Reason); cr != "" {
				condReason = cr
				condMsg = strings.TrimSpace(c.Message)
				break
			}
			if condMsg == "" {
				condMsg = strings.TrimSpace(c.Message)
			}
		}
		if condReason != "" {
			break
		}
	}

	if condReason == "" {
		bestIdx := -1
		for i, c := range r.Status.Conditions {
			if strings.TrimSpace(c.Reason) == "" && strings.TrimSpace(c.Message) == "" {
				continue
			}
			if bestIdx < 0 {
				bestIdx = i
				continue
			}
			bestTime := r.Status.Conditions[bestIdx].LastTransitionTime
			if !c.LastTransitionTime.IsZero() && (bestTime.IsZero() || !c.LastTransitionTime.Before(bestTime)) {
				bestIdx = i
			} else if c.LastTransitionTime.IsZero() && bestTime.IsZero() {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			condReason = strings.TrimSpace(r.Status.Conditions[bestIdx].Reason)
			if condMsg == "" {
				condMsg = strings.TrimSpace(r.Status.Conditions[bestIdx].Message)
			}
		}
	}

	if msg == "" {
		msg = condMsg
	}
	return condReason, msg
}

// SummarizeReservations normalizes and sorts ComputeReservations, returning
// the summary slice and count of live occupying reservations
// (Draining | VerifyingRelease | Active | Restoring).
func SummarizeReservations(items []k8s.ComputeReservation, now time.Time) ([]ReservationSummary, int) {
	out := make([]ReservationSummary, 0, len(items))
	activeCount := 0
	for _, r := range items {
		phase := strings.TrimSpace(r.Status.Phase)
		if phase == "" {
			phase = "Pending"
		}
		live := IsReservationLive(phase)
		pending := IsReservationPending(phase)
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

		condReason, msg := summarizeReservationCondition(r)

		out = append(out, ReservationSummary{
			Name:            r.Metadata.Name,
			Namespace:       r.Metadata.Namespace,
			Mode:            r.Spec.Mode,
			Targets:         targets,
			Phase:           phase,
			Active:          live,
			Pending:         pending,
			Holder:          r.Spec.Holder,
			TTL:             r.Spec.TTL,
			DrainTimeout:    r.Spec.DrainTimeout,
			Reason:          r.Spec.Reason,
			ConditionReason: condReason,
			Message:         msg,
			Age:             formatAge(r.Metadata.CreationTimestamp, now),
			ExpiresIn:       expiresIn,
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
	PendingReservations   []ReservationSummary `json:"pendingReservations,omitempty"`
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
	pendingRes := make([]ReservationSummary, 0)
	for _, r := range allRes {
		if r.Active {
			activeRes = append(activeRes, r)
		} else if r.Pending {
			pendingRes = append(pendingRes, r)
		}
	}

	configMaps := make(map[string]map[string]string, len(snap.InferenceConfigMaps))
	for _, cm := range snap.InferenceConfigMaps {
		if name := strings.TrimSpace(cm.Metadata.Name); name != "" {
			configMaps[name] = cm.Data
		}
	}

	claimed := make([]bool, len(snap.InferencePods))
	models := make([]ModelSummary, 0, len(snap.LeaderWorkerSets)+len(snap.Deployments))

	for _, lws := range snap.LeaderWorkerSets {
		matched := matchLWSPods(lws, snap.InferencePods, claimed)
		m := summarizeLWSModel(infNS, lws, matched, activeRes, configMaps)
		models = append(models, m)
	}

	for _, dep := range snap.Deployments {
		// Always claim pods owned by this Deployment before filtering so
		// infrastructure Deployment pods (e.g. agentgateway) are not re-emitted
		// as standalone model pods below.
		matched := matchDeploymentPods(dep, snap.InferencePods, claimed)
		if !isModelDeployment(dep, matched) {
			continue
		}
		m := summarizeDeploymentModel(infNS, dep, matched, activeRes, configMaps)
		models = append(models, m)
	}

	// Surface any unmatched inference engine Pods so standalone models remain visible,
	// excluding non-model infrastructure pods (such as agentgateway).
	for i, p := range snap.InferencePods {
		if claimed[i] {
			continue
		}
		if !isModelPod(p) {
			continue
		}
		models = append(models, summarizeStandaloneModelPod(infNS, p, activeRes, configMaps))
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
		PendingReservations:   pendingRes,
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

func hasModelLabels(labels map[string]string) bool {
	if len(labels) == 0 {
		return false
	}
	for _, key := range []string{"inference.model", "inference.runtime", "inference.recipe"} {
		if strings.TrimSpace(labels[key]) != "" {
			return true
		}
	}
	return false
}

func hasGPUResourceOrRuntime(ps k8s.PodSpec) bool {
	if strings.EqualFold(strings.TrimSpace(ps.RuntimeClassName), "nvidia") {
		return true
	}
	for _, c := range ps.Containers {
		for _, resMap := range []map[string]string{c.Resources.Requests, c.Resources.Limits} {
			if q := strings.TrimSpace(resMap["nvidia.com/gpu"]); q != "" && q != "0" {
				return true
			}
		}
	}
	return false
}

func hasInferencePriorityClass(ps k8s.PodSpec) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ps.PriorityClassName)), "inference-")
}

func isNonModelInfraName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	for _, tok := range []string{"agentgateway", "gateway", "envoy", "proxy", "ingress", "exporter", "metrics", "controller"} {
		if strings.Contains(n, tok) {
			return true
		}
	}
	return false
}

func hasKnownModelName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	for _, tok := range []string{"glm", "glimmer", "tensorfold", "vllm", "llamacpp", "llama-cpp", "sglang", "ollama"} {
		if strings.Contains(n, tok) {
			return true
		}
	}
	return false
}

func isModelDeployment(dep k8s.Deployment, pods []k8s.Pod) bool {
	if hasModelLabels(dep.Metadata.Labels) || hasModelLabels(dep.Spec.Template.Metadata.Labels) {
		return true
	}
	if hasGPUResourceOrRuntime(dep.Spec.Template.Spec) || hasInferencePriorityClass(dep.Spec.Template.Spec) {
		return true
	}
	for _, p := range pods {
		if hasModelLabels(p.Metadata.Labels) || hasGPUResourceOrRuntime(p.Spec) || hasInferencePriorityClass(p.Spec) {
			return true
		}
	}
	if isNonModelInfraName(dep.Metadata.Name) ||
		isNonModelInfraName(dep.Metadata.Labels["app.kubernetes.io/name"]) ||
		isNonModelInfraName(dep.Spec.Template.Metadata.Labels["app.kubernetes.io/name"]) {
		return false
	}
	if hasKnownModelName(dep.Metadata.Name) ||
		hasKnownModelName(dep.Metadata.Labels["app.kubernetes.io/name"]) ||
		hasKnownModelName(dep.Spec.Template.Metadata.Labels["app.kubernetes.io/name"]) {
		return true
	}
	return false
}

func isModelPod(p k8s.Pod) bool {
	if hasModelLabels(p.Metadata.Labels) || hasGPUResourceOrRuntime(p.Spec) || hasInferencePriorityClass(p.Spec) {
		return true
	}
	if isNonModelInfraName(p.Metadata.Name) || isNonModelInfraName(p.Metadata.Labels["app.kubernetes.io/name"]) {
		return false
	}
	if hasKnownModelName(p.Metadata.Name) || hasKnownModelName(p.Metadata.Labels["app.kubernetes.io/name"]) {
		return true
	}
	return false
}

func summarizeLWSModel(defaultNS string, lws k8s.LeaderWorkerSet, pods []k8s.Pod, activeRes []ReservationSummary, configMaps map[string]map[string]string) ModelSummary {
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

	podStates, readyPods, hasLivePods, hasTerminating := buildModelPodStates(pods, configMaps)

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
	oomAdj := extractOOMScoreAdj(pods, configMaps, templateSpecs...)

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

func summarizeDeploymentModel(defaultNS string, dep k8s.Deployment, pods []k8s.Pod, activeRes []ReservationSummary, configMaps map[string]map[string]string) ModelSummary {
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
	podStates, readyPods, hasLivePods, hasTerminating := buildModelPodStates(pods, configMaps)

	nodes := collectTargetNodes(pods, dep.Spec.Template.Spec)
	priority := extractPriorityClass(pods, dep.Spec.Template.Spec)
	oomAdj := extractOOMScoreAdj(pods, configMaps, dep.Spec.Template.Spec)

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

func summarizeStandaloneModelPod(defaultNS string, p k8s.Pod, activeRes []ReservationSummary, configMaps map[string]map[string]string) ModelSummary {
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

	podStates, readyPods, hasLivePods, hasTerminating := buildModelPodStates([]k8s.Pod{p}, configMaps)
	nodes := collectTargetNodes([]k8s.Pod{p})
	priority := extractPriorityClass([]k8s.Pod{p})
	oomAdj := extractOOMScoreAdj([]k8s.Pod{p}, configMaps)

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

func buildModelPodStates(pods []k8s.Pod, configMaps map[string]map[string]string) ([]ModelPodState, int32, bool, bool) {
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
		resolvedOOM, fallbackOOM := podOOMScoreAdj(p.Spec, configMaps)
		oom := resolvedOOM
		if oom == "" {
			oom = fallbackOOM
		}
		if oom == "" {
			oom = "unknown"
		}
		states = append(states, ModelPodState{
			Name:          p.Metadata.Name,
			Node:          p.Spec.NodeName,
			Phase:         phase,
			Ready:         ready && !terminating,
			Terminating:   terminating,
			PriorityClass: p.Spec.PriorityClassName,
			OOMScoreAdj:   oom,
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

func extractOOMScoreAdj(pods []k8s.Pod, configMaps map[string]map[string]string, templates ...k8s.PodSpec) string {
	addUnique := func(seen map[string]struct{}, dst *[]string, v string) {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if _, ok := seen[part]; !ok {
				seen[part] = struct{}{}
				*dst = append(*dst, part)
			}
		}
	}

	resolvedSeen := make(map[string]struct{})
	var resolved []string
	fallbackSeen := make(map[string]struct{})
	var fallbacks []string

	for _, p := range pods {
		r, fb := podOOMScoreAdj(p.Spec, configMaps)
		addUnique(resolvedSeen, &resolved, r)
		addUnique(fallbackSeen, &fallbacks, fb)
	}
	if len(resolved) == 0 {
		for _, tmpl := range templates {
			r, fb := podOOMScoreAdj(tmpl, configMaps)
			addUnique(resolvedSeen, &resolved, r)
			addUnique(fallbackSeen, &fallbacks, fb)
		}
	}
	if len(resolved) > 0 {
		sort.Strings(resolved)
		return strings.Join(resolved, ",")
	}
	if len(fallbacks) > 0 {
		sort.Strings(fallbacks)
		return strings.Join(fallbacks, ",")
	}
	return "unknown"
}

func podOOMScoreAdj(ps k8s.PodSpec, configMaps map[string]map[string]string) (string, string) {
	var fallbacks []string
	seenFB := make(map[string]struct{})
	addFB := func(fb string) {
		if fb == "" {
			return
		}
		if _, ok := seenFB[fb]; !ok {
			seenFB[fb] = struct{}{}
			fallbacks = append(fallbacks, fb)
		}
	}

	for _, c := range ps.Containers {
		for _, e := range c.Env {
			if e.Name != "MEMGUARD_OOM_SCORE_ADJ" {
				continue
			}
			if v := strings.TrimSpace(e.Value); v != "" {
				return v, ""
			}
			if e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef != nil {
				cmName := strings.TrimSpace(e.ValueFrom.ConfigMapKeyRef.Name)
				cmKey := strings.TrimSpace(e.ValueFrom.ConfigMapKeyRef.Key)
				if cmKey == "" {
					cmKey = "MEMGUARD_OOM_SCORE_ADJ"
				}
				if cmName != "" {
					if data, ok := configMaps[cmName]; ok {
						if v := strings.TrimSpace(data[cmKey]); v != "" {
							return v, ""
						}
					}
					addFB("configMap:" + cmName)
				}
			}
		}
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef == nil {
				continue
			}
			cmName := strings.TrimSpace(ef.ConfigMapRef.Name)
			if cmName == "" {
				continue
			}
			if data, ok := configMaps[cmName]; ok {
				key := "MEMGUARD_OOM_SCORE_ADJ"
				if ef.Prefix == "" || strings.HasPrefix(key, ef.Prefix) {
					lookup := strings.TrimPrefix(key, ef.Prefix)
					if v := strings.TrimSpace(data[lookup]); v != "" {
						return v, ""
					}
				}
			}
			addFB("envFrom:" + cmName)
		}
	}

	sort.Strings(fallbacks)
	return "", strings.Join(fallbacks, ",")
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
		if len(r.PendingReservations) > 0 {
			fmt.Fprintln(w)
			fmt.Fprintf(w, "PENDING RESERVATIONS (namespace: %s)\n", r.ReservationNamespace)
			if err := RenderReservationsTable(w, r.PendingReservations); err != nil {
				return err
			}
		}
	}
	return nil
}
