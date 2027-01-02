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

// Report is the normalized, deterministic status view rendered by `rig status`.
type Report struct {
	Namespace             string               `json:"namespace"`
	KueueInstalled        bool                 `json:"kueueInstalled"`
	ReservationsInstalled bool                 `json:"reservationsInstalled"`
	ActiveReservations    int                  `json:"activeReservations"`
	PendingReservations   int                  `json:"pendingReservations,omitempty"`
	Nodes                 []NodeSummary        `json:"nodes"`
	Inference             []InferenceSummary   `json:"inference"`
	Reservations          []ReservationSummary `json:"reservations,omitempty"`
	LocalQueues           []LocalQueueSummary  `json:"localQueues,omitempty"`
	ClusterQueues         []ClusterQueueInfo   `json:"clusterQueues,omitempty"`
	Workloads             []WorkloadSummary    `json:"workloads"`
}

type NodeSummary struct {
	Name        string `json:"name"`
	Pool        string `json:"pool"`
	Arch        string `json:"arch"`
	Status      string `json:"status"`
	CPU         string `json:"cpu"`
	Memory      string `json:"memory"`
	GPU         string `json:"gpu"`
	ActivePods  int    `json:"activePods"`
	InferenceUp int    `json:"inferencePods"`
}

type InferenceSummary struct {
	Model         string `json:"model"`
	Pod           string `json:"pod"`
	Node          string `json:"node"`
	PriorityClass string `json:"priorityClass"`
	Phase         string `json:"phase"`
	Ready         bool   `json:"ready"`
	MemoryRequest string `json:"memoryRequest"`
}

type LocalQueueSummary struct {
	Name         string `json:"name"`
	Namespace    string `json:"namespace"`
	ClusterQueue string `json:"clusterQueue"`
	Admitted     int32  `json:"admitted"`
	Pending      int32  `json:"pending"`
	Reserving    int32  `json:"reserving"`
}

type ClusterQueueInfo struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Admitted  int32  `json:"admitted"`
	Pending   int32  `json:"pending"`
	Reserving int32  `json:"reserving"`
	Active    bool   `json:"active"`
}

type WorkloadSummary struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Namespace     string `json:"namespace"`
	Queue         string `json:"queue,omitempty"`
	PriorityClass string `json:"priorityClass,omitempty"`
	Pool          string `json:"pool,omitempty"`
	State         string `json:"state"`
	Node          string `json:"node,omitempty"`
	Deadline      string `json:"deadline,omitempty"`
	Age           string `json:"age,omitempty"`
	WaitReason    string `json:"waitReason,omitempty"`
	Why           string `json:"why,omitempty"`
}

// Build aggregates a raw ClusterSnapshot into a sorted, deterministic Report.
func Build(snap k8s.ClusterSnapshot, now time.Time) Report {
	rep := Report{
		Namespace:             snap.Namespace,
		KueueInstalled:        snap.KueueInstalled,
		ReservationsInstalled: snap.ReservationsInstalled,
		Nodes:                 make([]NodeSummary, 0, len(snap.Nodes)),
		Inference:             make([]InferenceSummary, 0, len(snap.InferencePods)),
		Workloads:             make([]WorkloadSummary, 0, len(snap.ComputeJobs)),
	}
	if snap.ReservationsInstalled {
		rep.Reservations, rep.ActiveReservations = SummarizeReservations(snap.Reservations, now)
		rep.PendingReservations = CountPendingReservations(rep.Reservations)
	}

	infByNode := make(map[string]int)
	for _, p := range snap.InferencePods {
		summary := summarizeInferencePod(p)
		if p.Spec.NodeName != "" && p.Status.Phase == "Running" && summary.Ready {
			infByNode[p.Spec.NodeName]++
		}
		rep.Inference = append(rep.Inference, summary)
	}
	sort.Slice(rep.Inference, func(i, j int) bool {
		if rep.Inference[i].Model != rep.Inference[j].Model {
			return rep.Inference[i].Model < rep.Inference[j].Model
		}
		return rep.Inference[i].Pod < rep.Inference[j].Pod
	})

	computePodsByNode := make(map[string]int)
	podsByJob := make(map[string][]k8s.Pod)
	var standalonePods []k8s.Pod
	for _, p := range snap.ComputePods {
		if p.Spec.NodeName != "" && (p.Status.Phase == "Running" || p.Status.Phase == "Pending") {
			computePodsByNode[p.Spec.NodeName]++
		}
		if jobName := ownerJobName(p); jobName != "" {
			podsByJob[jobName] = append(podsByJob[jobName], p)
		} else {
			standalonePods = append(standalonePods, p)
		}
	}

	for _, n := range snap.Nodes {
		rep.Nodes = append(rep.Nodes, summarizeNode(n, computePodsByNode[n.Metadata.Name], infByNode[n.Metadata.Name]))
	}
	sort.Slice(rep.Nodes, func(i, j int) bool {
		return rep.Nodes[i].Name < rep.Nodes[j].Name
	})

	if snap.KueueInstalled {
		for _, lq := range snap.LocalQueues {
			rep.LocalQueues = append(rep.LocalQueues, LocalQueueSummary{
				Name:         lq.Metadata.Name,
				Namespace:    lq.Metadata.Namespace,
				ClusterQueue: lq.Spec.ClusterQueue,
				Admitted:     lq.Status.AdmittedWorkloads,
				Pending:      lq.Status.PendingWorkloads,
				Reserving:    lq.Status.ReservingWorkloads,
			})
		}
		sort.Slice(rep.LocalQueues, func(i, j int) bool {
			return rep.LocalQueues[i].Name < rep.LocalQueues[j].Name
		})

		for _, cq := range snap.ClusterQueues {
			active := false
			cqStatus := "Unknown"
			for _, cond := range cq.Status.Conditions {
				if cond.Type == "Active" {
					switch cond.Status {
					case "True":
						active = true
						cqStatus = "Active"
					case "False":
						active = false
						cqStatus = "Inactive"
					default:
						active = false
						cqStatus = "Unknown"
					}
					break
				}
			}
			rep.ClusterQueues = append(rep.ClusterQueues, ClusterQueueInfo{
				Name:      cq.Metadata.Name,
				Status:    cqStatus,
				Admitted:  cq.Status.AdmittedWorkloads,
				Pending:   cq.Status.PendingWorkloads,
				Reserving: cq.Status.ReservingWorkloads,
				Active:    active,
			})
		}
		sort.Slice(rep.ClusterQueues, func(i, j int) bool {
			return rep.ClusterQueues[i].Name < rep.ClusterQueues[j].Name
		})
	}

	workloadsByOwnerUID := make(map[string]k8s.Workload)
	workloadsByOwnerName := make(map[string]k8s.Workload)
	for _, wl := range snap.Workloads {
		for _, ref := range wl.Metadata.OwnerReferences {
			if ref.UID != "" {
				workloadsByOwnerUID[ref.UID] = wl
			}
			if ref.Name != "" {
				workloadsByOwnerName[ref.Kind+"/"+ref.Name] = wl
			}
		}
		if uid := wl.Metadata.Labels["kueue.x-k8s.io/job-uid"]; uid != "" {
			workloadsByOwnerUID[uid] = wl
		}
	}

	for _, job := range snap.ComputeJobs {
		wl := matchWorkload(job.Metadata.UID, "Job", job.Metadata.Name, workloadsByOwnerUID, workloadsByOwnerName)
		jobPods := filterJobOwnedPods(podsByJob[job.Metadata.Name], job)
		rep.Workloads = append(rep.Workloads, summarizeJob(job, jobPods, wl, now))
	}
	for _, pod := range standalonePods {
		wl := matchWorkload(pod.Metadata.UID, "Pod", pod.Metadata.Name, workloadsByOwnerUID, workloadsByOwnerName)
		rep.Workloads = append(rep.Workloads, summarizeStandalonePod(pod, wl, now))
	}

	sort.Slice(rep.Workloads, func(i, j int) bool {
		if rep.Workloads[i].State != rep.Workloads[j].State {
			return stateRank(rep.Workloads[i].State) < stateRank(rep.Workloads[j].State)
		}
		return rep.Workloads[i].Name < rep.Workloads[j].Name
	})

	return rep
}

func stateRank(state string) int {
	switch state {
	case "Running":
		return 0
	case "Queued":
		return 1
	case "Pending":
		return 2
	case "Suspended":
		return 3
	case "Failed":
		return 4
	case "Succeeded":
		return 5
	default:
		return 6
	}
}

func summarizeNode(n k8s.Node, computePods, infPods int) NodeSummary {
	pool := "core"
	if n.Metadata.Labels["lab.kelch.io/pool"] == "compute" ||
		n.Metadata.Labels["nvidia.com/gpu.present"] == "true" ||
		strings.Contains(n.Metadata.Name, "spark") {
		pool = "spark"
	} else if p := n.Metadata.Labels["lab.kelch.io/pool"]; p != "" {
		pool = p
	}

	arch := n.Metadata.Labels["kubernetes.io/arch"]
	if arch == "" {
		arch = "-"
	}

	status := "Unknown"
	for _, c := range n.Status.Conditions {
		if c.Type == "Ready" {
			if c.Status == "True" {
				status = "Ready"
			} else {
				status = "NotReady"
			}
			break
		}
	}
	if n.Spec.Unschedulable {
		status += ",SchedulingDisabled"
	}

	mem := n.Status.Allocatable["memory"]
	if b, err := spec.ParseMemoryBytes(mem); err == nil {
		mem = spec.FormatBytesGiB(b)
	}
	cpu := n.Status.Allocatable["cpu"]
	if cpu == "" {
		cpu = "-"
	}
	gpu := n.Status.Allocatable["nvidia.com/gpu"]
	if gpu == "" {
		gpu = "0"
	}

	return NodeSummary{
		Name:        n.Metadata.Name,
		Pool:        pool,
		Arch:        arch,
		Status:      status,
		CPU:         cpu,
		Memory:      mem,
		GPU:         gpu,
		ActivePods:  computePods,
		InferenceUp: infPods,
	}
}

func summarizeInferencePod(p k8s.Pod) InferenceSummary {
	model := p.Metadata.Labels["inference.model"]
	if model == "" {
		model = p.Metadata.Labels["app.kubernetes.io/name"]
	}
	if model == "" {
		model = p.Metadata.Name
	}

	ready := false
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" && c.Status == "True" {
			ready = true
			break
		}
	}

	var totalMem int64
	for _, c := range p.Spec.Containers {
		if m := c.Resources.Requests["memory"]; m != "" {
			if b, err := spec.ParseMemoryBytes(m); err == nil {
				totalMem += b
			}
		}
	}
	memStr := "-"
	if totalMem > 0 {
		memStr = spec.FormatBytesGiB(totalMem)
	}

	phase := p.Status.Phase
	if phase == "Running" && !ready {
		phase = "Running(NotReady)"
	}

	return InferenceSummary{
		Model:         model,
		Pod:           p.Metadata.Name,
		Node:          p.Spec.NodeName,
		PriorityClass: p.Spec.PriorityClassName,
		Phase:         phase,
		Ready:         ready,
		MemoryRequest: memStr,
	}
}

func summarizeJob(job k8s.Job, pods []k8s.Pod, wl *k8s.Workload, now time.Time) WorkloadSummary {
	queue := job.Metadata.Labels[spec.LabelKueueQueue]
	if queue == "" && wl != nil {
		queue = wl.Spec.QueueName
	}
	pool := job.Metadata.Labels[spec.LabelPool]
	if pool == "" {
		pool = job.Spec.Template.Metadata.Labels[spec.LabelPool]
	}
	why := job.Metadata.Annotations[spec.AnnotationWhy]
	if why == "" {
		why = job.Spec.Template.Metadata.Annotations[spec.AnnotationWhy]
	}
	prio := job.Spec.Template.Spec.PriorityClassName

	var latestPod *k8s.Pod
	for i := range pods {
		if latestPod == nil || pods[i].Metadata.CreationTimestamp.After(latestPod.Metadata.CreationTimestamp) {
			latestPod = &pods[i]
		}
	}

	node := ""
	if latestPod != nil {
		node = latestPod.Spec.NodeName
	}

	state, waitReason := deriveJobStateAndReason(job, latestPod, wl)

	deadline := ""
	if job.Spec.ActiveDeadlineSeconds != nil && *job.Spec.ActiveDeadlineSeconds > 0 {
		deadline = formatCompactDuration(time.Duration(*job.Spec.ActiveDeadlineSeconds) * time.Second)
	}

	return WorkloadSummary{
		Name:          job.Metadata.Name,
		Kind:          "Job",
		Namespace:     job.Metadata.Namespace,
		Queue:         queue,
		PriorityClass: prio,
		Pool:          pool,
		State:         state,
		Node:          node,
		Deadline:      deadline,
		Age:           formatAge(job.Metadata.CreationTimestamp, now),
		WaitReason:    waitReason,
		Why:           why,
	}
}

func summarizeStandalonePod(pod k8s.Pod, wl *k8s.Workload, now time.Time) WorkloadSummary {
	queue := pod.Metadata.Labels[spec.LabelKueueQueue]
	if queue == "" && wl != nil {
		queue = wl.Spec.QueueName
	}
	state := pod.Status.Phase
	if state == "" {
		state = "Pending"
	}
	waitReason := ""
	if wlReason := extractWorkloadWaitReason(wl); wlReason != "" && state == "Pending" {
		state = "Queued"
		waitReason = wlReason
	} else if state == "Pending" || state == "Failed" {
		waitReason = extractPodWaitReason(&pod)
	}

	deadline := ""
	if pod.Spec.ActiveDeadlineSeconds != nil && *pod.Spec.ActiveDeadlineSeconds > 0 {
		deadline = formatCompactDuration(time.Duration(*pod.Spec.ActiveDeadlineSeconds) * time.Second)
	}

	return WorkloadSummary{
		Name:          pod.Metadata.Name,
		Kind:          "Pod",
		Namespace:     pod.Metadata.Namespace,
		Queue:         queue,
		PriorityClass: pod.Spec.PriorityClassName,
		Pool:          pod.Metadata.Labels[spec.LabelPool],
		State:         state,
		Node:          pod.Spec.NodeName,
		Deadline:      deadline,
		Age:           formatAge(pod.Metadata.CreationTimestamp, now),
		WaitReason:    waitReason,
		Why:           pod.Metadata.Annotations[spec.AnnotationWhy],
	}
}

func deriveJobStateAndReason(job k8s.Job, pod *k8s.Pod, wl *k8s.Workload) (string, string) {
	for _, c := range job.Status.Conditions {
		if c.Status != "True" {
			continue
		}
		switch c.Type {
		case "Complete":
			return "Succeeded", ""
		case "Failed":
			reason := c.Reason
			if c.Message != "" {
				if reason != "" {
					reason += ": " + c.Message
				} else {
					reason = c.Message
				}
			}
			return "Failed", reason
		}
	}

	if job.Spec.Suspend != nil && *job.Spec.Suspend {
		if wlReason := extractWorkloadWaitReason(wl); wlReason != "" {
			return "Queued", wlReason
		}
		for _, c := range job.Status.Conditions {
			if c.Type == "Suspended" && c.Status == "True" && c.Message != "" {
				return "Queued", c.Message
			}
		}
		return "Suspended", "Job suspended (waiting for admission)"
	}

	if wlReason := extractWorkloadWaitReason(wl); wlReason != "" && job.Status.Active == 0 {
		return "Queued", wlReason
	}

	if pod != nil {
		switch pod.Status.Phase {
		case "Running":
			return "Running", ""
		case "Pending":
			return "Pending", extractPodWaitReason(pod)
		case "Failed":
			// Do not mark the Job itself terminally Failed until the Job
			// controller sets Failed=True (for example during retries).
			if job.Status.Active > 0 {
				return "Running", extractPodWaitReason(pod)
			}
			return "Pending", extractPodWaitReason(pod)
		case "Succeeded":
			// Do not mark the Job itself terminally Succeeded until the Job
			// controller sets Complete=True (for example multi-completion Jobs).
			if job.Status.Active > 0 {
				return "Running", ""
			}
			return "Pending", ""
		}
	}

	if job.Status.Active > 0 {
		return "Running", ""
	}
	return "Pending", ""
}

func extractWorkloadWaitReason(wl *k8s.Workload) string {
	if wl == nil {
		return ""
	}
	for _, c := range wl.Status.Conditions {
		if c.Type == "Evicted" && c.Status == "True" {
			return formatReasonMsg(c.Reason, c.Message)
		}
	}
	for _, ac := range wl.Status.AdmissionChecks {
		if ac.State == "Pending" || ac.State == "Rejected" {
			return formatReasonMsg("AdmissionCheck("+ac.Name+")", ac.Message)
		}
	}
	for _, c := range wl.Status.Conditions {
		if (c.Type == "QuotaReserved" || c.Type == "Admitted") && c.Status == "False" {
			return formatReasonMsg(c.Reason, c.Message)
		}
	}
	return ""
}

func extractPodWaitReason(pod *k8s.Pod) string {
	if pod == nil {
		return ""
	}
	if reason := extractContainerWaitReason(pod.Status.InitContainerStatuses, true); reason != "" {
		return reason
	}
	if reason := extractContainerWaitReason(pod.Status.ContainerStatuses, false); reason != "" {
		return reason
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == "PodScheduled" && c.Status == "False" {
			return formatReasonMsg(c.Reason, c.Message)
		}
	}
	return formatReasonMsg(pod.Status.Reason, pod.Status.Message)
}

func extractContainerWaitReason(statuses []k8s.ContainerStatus, isInit bool) string {
	for _, cs := range statuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			r := cs.State.Waiting.Reason
			if isInit && cs.Name != "" {
				r = fmt.Sprintf("init/%s %s", cs.Name, r)
			}
			return formatReasonMsg(r, cs.State.Waiting.Message)
		}
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			r := fmt.Sprintf("%s(exit=%d)", cs.State.Terminated.Reason, cs.State.Terminated.ExitCode)
			if isInit && cs.Name != "" {
				r = fmt.Sprintf("init/%s %s", cs.Name, r)
			}
			return formatReasonMsg(r, cs.State.Terminated.Message)
		}
	}
	return ""
}

func formatReasonMsg(reason, msg string) string {
	reason = strings.TrimSpace(reason)
	msg = strings.TrimSpace(msg)
	if reason != "" && msg != "" {
		return reason + ": " + msg
	}
	if reason != "" {
		return reason
	}
	return msg
}

func matchWorkload(uid, kind, name string, byUID, byName map[string]k8s.Workload) *k8s.Workload {
	if uid != "" {
		if wl, ok := byUID[uid]; ok {
			return &wl
		}
	}
	if wl, ok := byName[kind+"/"+name]; ok {
		if uid != "" && hasMismatchedOwnerUID(wl.Metadata.OwnerReferences, kind, uid) {
			return nil
		}
		return &wl
	}
	return nil
}

func hasMismatchedOwnerUID(refs []k8s.OwnerReference, kind, uid string) bool {
	if uid == "" {
		return false
	}
	sawKindUID := false
	for _, ref := range refs {
		if ref.Kind == kind && ref.UID != "" {
			if ref.UID == uid {
				return false
			}
			sawKindUID = true
		}
	}
	return sawKindUID
}

func filterJobOwnedPods(candidates []k8s.Pod, job k8s.Job) []k8s.Pod {
	if len(candidates) == 0 {
		return nil
	}
	out := make([]k8s.Pod, 0, len(candidates))
	for _, p := range candidates {
		if podBelongsToJob(p, job) {
			out = append(out, p)
		}
	}
	return out
}

func podBelongsToJob(p k8s.Pod, job k8s.Job) bool {
	hasJobOwnerRef := false
	for _, ref := range p.Metadata.OwnerReferences {
		if ref.Kind != "Job" {
			continue
		}
		hasJobOwnerRef = true
		if ref.UID != "" && job.Metadata.UID != "" {
			if ref.UID == job.Metadata.UID {
				return true
			}
			continue
		}
		if ref.Name == job.Metadata.Name {
			return true
		}
	}
	if hasJobOwnerRef {
		return false
	}
	return ownerJobName(p) == job.Metadata.Name
}

func ownerJobName(p k8s.Pod) string {
	for _, ref := range p.Metadata.OwnerReferences {
		if ref.Kind == "Job" && ref.Name != "" {
			return ref.Name
		}
	}
	if name := p.Metadata.Labels["batch.kubernetes.io/job-name"]; name != "" {
		return name
	}
	if name := p.Metadata.Labels["job-name"]; name != "" {
		return name
	}
	return ""
}

func formatAge(created, now time.Time) string {
	if created.IsZero() {
		return "-"
	}
	d := now.Sub(created)
	if d < 0 {
		d = 0
	}
	return formatCompactDuration(d)
}

func formatCompactDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		h := int(d.Hours())
		m := int(d.Minutes()) % 60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	if hours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd%dh", days, hours)
}

// RenderJSON writes a deterministic, indented JSON representation of Report.
func (r Report) RenderJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// RenderTable writes a crisp, scannable terminal overview of Fleet, Inference,
// Kueue Queues, and Compute Workloads.
func (r Report) RenderTable(w io.Writer) error {
	fmt.Fprintln(w, "FLEET")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tPOOL\tARCH\tSTATUS\tCPU\tMEMORY\tGPU\tINFERENCE\tCOMPUTE")
	for _, n := range r.Nodes {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\n",
			n.Name, n.Pool, n.Arch, n.Status, n.CPU, n.Memory, n.GPU, n.InferenceUp, n.ActivePods)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "INFERENCE")
	if len(r.Inference) == 0 {
		fmt.Fprintln(w, "  (none)")
	} else {
		tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "MODEL\tPOD\tNODE\tPRIORITY\tPHASE\tMEM-REQ")
		for _, inf := range r.Inference {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
				inf.Model, inf.Pod, dashIfEmpty(inf.Node), dashIfEmpty(inf.PriorityClass), inf.Phase, inf.MemoryRequest)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	fmt.Fprintln(w)
	if !r.ReservationsInstalled {
		fmt.Fprintln(w, "RESERVATIONS (ComputeReservation CRD: not installed)")
	} else {
		if r.PendingReservations > 0 {
			fmt.Fprintf(w, "RESERVATIONS (namespace: %s, active: %d, pending: %d)\n", r.Namespace, r.ActiveReservations, r.PendingReservations)
		} else {
			fmt.Fprintf(w, "RESERVATIONS (namespace: %s, active: %d)\n", r.Namespace, r.ActiveReservations)
		}
		if len(r.Reservations) == 0 {
			fmt.Fprintln(w, "  (none)")
		} else {
			if err := RenderReservationsTable(w, r.Reservations); err != nil {
				return err
			}
		}
	}

	fmt.Fprintln(w)
	if !r.KueueInstalled {
		fmt.Fprintln(w, "QUEUES (Kueue: not installed)")
	} else {
		fmt.Fprintf(w, "QUEUES (namespace: %s)\n", r.Namespace)
		if len(r.LocalQueues) == 0 && len(r.ClusterQueues) == 0 {
			fmt.Fprintln(w, "  (none)")
		} else {
			if len(r.LocalQueues) > 0 {
				tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "LOCALQUEUE\tCLUSTERQUEUE\tADMITTED\tPENDING\tRESERVING")
				for _, lq := range r.LocalQueues {
					fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\n",
						lq.Name, dashIfEmpty(lq.ClusterQueue), lq.Admitted, lq.Pending, lq.Reserving)
				}
				if err := tw.Flush(); err != nil {
					return err
				}
			}
			if len(r.ClusterQueues) > 0 {
				if len(r.LocalQueues) > 0 {
					fmt.Fprintln(w)
				}
				tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "CLUSTERQUEUE\tSTATUS\tADMITTED\tPENDING\tRESERVING")
				for _, cq := range r.ClusterQueues {
					fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\n",
						cq.Name, dashIfEmpty(cq.Status), cq.Admitted, cq.Pending, cq.Reserving)
				}
				if err := tw.Flush(); err != nil {
					return err
				}
			}
		}
	}

	fmt.Fprintln(w)
	fmt.Fprintf(w, "WORKLOADS (namespace: %s)\n", r.Namespace)
	if len(r.Workloads) == 0 {
		fmt.Fprintln(w, "  (none)")
	} else {
		tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tKIND\tQUEUE\tPRIORITY\tSTATE\tNODE\tAGE\tDEADLINE\tWAIT/REASON")
		for _, wl := range r.Workloads {
			reason := wl.WaitReason
			if reason == "" {
				reason = wl.Why
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				wl.Name, wl.Kind, dashIfEmpty(wl.Queue), dashIfEmpty(wl.PriorityClass),
				wl.State, dashIfEmpty(wl.Node), dashIfEmpty(wl.Age), dashIfEmpty(wl.Deadline), dashIfEmpty(reason))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
