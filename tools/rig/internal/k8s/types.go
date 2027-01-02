package k8s

import "time"

// Minimal Kubernetes API read types for cluster queries and watches.

type ObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	CreationTimestamp time.Time         `json:"creationTimestamp,omitempty"`
	OwnerReferences   []OwnerReference  `json:"ownerReferences,omitempty"`
}

type OwnerReference struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	UID        string `json:"uid,omitempty"`
}

type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// Nodes

type NodeList struct {
	Items []Node `json:"items"`
}

type Node struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     NodeSpec   `json:"spec"`
	Status   NodeStatus `json:"status"`
}

type NodeSpec struct {
	Unschedulable bool    `json:"unschedulable,omitempty"`
	Taints        []Taint `json:"taints,omitempty"`
}

type Taint struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

type NodeStatus struct {
	Allocatable map[string]string `json:"allocatable,omitempty"`
	Capacity    map[string]string `json:"capacity,omitempty"`
	Conditions  []Condition       `json:"conditions,omitempty"`
}

// Pods

type PodList struct {
	Items []Pod `json:"items"`
}

type Pod struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     PodSpec    `json:"spec"`
	Status   PodStatus  `json:"status"`
}

type PodSpec struct {
	NodeName              string         `json:"nodeName,omitempty"`
	PriorityClassName     string         `json:"priorityClassName,omitempty"`
	RuntimeClassName      string         `json:"runtimeClassName,omitempty"`
	ActiveDeadlineSeconds *int64         `json:"activeDeadlineSeconds,omitempty"`
	Containers            []PodContainer `json:"containers,omitempty"`
}

type PodContainer struct {
	Name      string       `json:"name"`
	Image     string       `json:"image"`
	Resources PodResources `json:"resources,omitempty"`
}

type PodResources struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type PodStatus struct {
	Phase                 string            `json:"phase,omitempty"`
	Reason                string            `json:"reason,omitempty"`
	Message               string            `json:"message,omitempty"`
	Conditions            []Condition       `json:"conditions,omitempty"`
	InitContainerStatuses []ContainerStatus `json:"initContainerStatuses,omitempty"`
	ContainerStatuses     []ContainerStatus `json:"containerStatuses,omitempty"`
}

type ContainerStatus struct {
	Name         string         `json:"name"`
	Ready        bool           `json:"ready"`
	RestartCount int32          `json:"restartCount"`
	State        ContainerState `json:"state,omitempty"`
}

type ContainerState struct {
	Waiting    *ContainerStateWaiting    `json:"waiting,omitempty"`
	Running    *ContainerStateRunning    `json:"running,omitempty"`
	Terminated *ContainerStateTerminated `json:"terminated,omitempty"`
}

type ContainerStateWaiting struct {
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type ContainerStateRunning struct {
	StartedAt time.Time `json:"startedAt,omitempty"`
}

type ContainerStateTerminated struct {
	ExitCode int32  `json:"exitCode"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"`
}

// Jobs

type JobList struct {
	Items []Job `json:"items"`
}

type Job struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     JobSpec    `json:"spec"`
	Status   JobStatus  `json:"status"`
}

type JobSpec struct {
	Suspend               *bool           `json:"suspend,omitempty"`
	ActiveDeadlineSeconds *int64          `json:"activeDeadlineSeconds,omitempty"`
	Template              JobTemplateSpec `json:"template,omitempty"`
}

type JobTemplateSpec struct {
	Metadata ObjectMeta `json:"metadata,omitempty"`
	Spec     PodSpec    `json:"spec,omitempty"`
}

type JobStatus struct {
	Active         int32       `json:"active,omitempty"`
	Succeeded      int32       `json:"succeeded,omitempty"`
	Failed         int32       `json:"failed,omitempty"`
	StartTime      *time.Time  `json:"startTime,omitempty"`
	CompletionTime *time.Time  `json:"completionTime,omitempty"`
	Conditions     []Condition `json:"conditions,omitempty"`
}

// Kueue types (kueue.x-k8s.io/v1beta1)

type LocalQueueList struct {
	Items []LocalQueue `json:"items"`
}

type LocalQueue struct {
	Metadata ObjectMeta       `json:"metadata"`
	Spec     LocalQueueSpec   `json:"spec"`
	Status   LocalQueueStatus `json:"status"`
}

type LocalQueueSpec struct {
	ClusterQueue string `json:"clusterQueue,omitempty"`
}

type LocalQueueStatus struct {
	AdmittedWorkloads  int32       `json:"admittedWorkloads,omitempty"`
	PendingWorkloads   int32       `json:"pendingWorkloads,omitempty"`
	ReservingWorkloads int32       `json:"reservingWorkloads,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

type ClusterQueueList struct {
	Items []ClusterQueue `json:"items"`
}

type ClusterQueue struct {
	Metadata ObjectMeta         `json:"metadata"`
	Status   ClusterQueueStatus `json:"status"`
}

type ClusterQueueStatus struct {
	AdmittedWorkloads  int32       `json:"admittedWorkloads,omitempty"`
	PendingWorkloads   int32       `json:"pendingWorkloads,omitempty"`
	ReservingWorkloads int32       `json:"reservingWorkloads,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

type WorkloadList struct {
	Items []Workload `json:"items"`
}

type Workload struct {
	Metadata ObjectMeta     `json:"metadata"`
	Spec     WorkloadSpec   `json:"spec"`
	Status   WorkloadStatus `json:"status"`
}

type WorkloadSpec struct {
	QueueName         string `json:"queueName,omitempty"`
	PriorityClassName string `json:"priorityClassName,omitempty"`
}

type WorkloadStatus struct {
	Admission       *WorkloadAdmission `json:"admission,omitempty"`
	Conditions      []Condition        `json:"conditions,omitempty"`
	AdmissionChecks []AdmissionCheck   `json:"admissionChecks,omitempty"`
}

type WorkloadAdmission struct {
	ClusterQueue string `json:"clusterQueue,omitempty"`
}

type AdmissionCheck struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

// ClusterSnapshot holds the raw cluster objects fetched for `rig status`.
type ClusterSnapshot struct {
	Namespace      string
	Nodes          []Node
	InferencePods  []Pod
	ComputeJobs    []Job
	ComputePods    []Pod
	KueueInstalled bool
	LocalQueues    []LocalQueue
	ClusterQueues  []ClusterQueue
	Workloads      []Workload
}
