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
	DeletionTimestamp *time.Time        `json:"deletionTimestamp,omitempty"`
	OwnerReferences   []OwnerReference  `json:"ownerReferences,omitempty"`
}

type OwnerReference struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	UID        string `json:"uid,omitempty"`
}

type Condition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	ObservedGeneration int64     `json:"observedGeneration,omitempty"`
	LastTransitionTime time.Time `json:"lastTransitionTime,omitempty"`
	Reason             string    `json:"reason,omitempty"`
	Message            string    `json:"message,omitempty"`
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
	NodeName              string            `json:"nodeName,omitempty"`
	NodeSelector          map[string]string `json:"nodeSelector,omitempty"`
	PriorityClassName     string            `json:"priorityClassName,omitempty"`
	RuntimeClassName      string            `json:"runtimeClassName,omitempty"`
	ActiveDeadlineSeconds *int64            `json:"activeDeadlineSeconds,omitempty"`
	Containers            []PodContainer    `json:"containers,omitempty"`
}

type EnvVar struct {
	Name      string        `json:"name"`
	Value     string        `json:"value,omitempty"`
	ValueFrom *EnvVarSource `json:"valueFrom,omitempty"`
}

type EnvVarSource struct {
	ConfigMapKeyRef *ConfigMapKeySelector `json:"configMapKeyRef,omitempty"`
}

type ConfigMapKeySelector struct {
	Name string `json:"name,omitempty"`
	Key  string `json:"key,omitempty"`
}

type EnvFromSource struct {
	Prefix       string              `json:"prefix,omitempty"`
	ConfigMapRef *ConfigMapEnvSource `json:"configMapRef,omitempty"`
	SecretRef    *SecretEnvSource    `json:"secretRef,omitempty"`
}

type ConfigMapEnvSource struct {
	Name string `json:"name,omitempty"`
}

type SecretEnvSource struct {
	Name string `json:"name,omitempty"`
}

type ConfigMap struct {
	Metadata ObjectMeta        `json:"metadata"`
	Data     map[string]string `json:"data,omitempty"`
}

type PodContainer struct {
	Name      string          `json:"name"`
	Image     string          `json:"image"`
	Env       []EnvVar        `json:"env,omitempty"`
	EnvFrom   []EnvFromSource `json:"envFrom,omitempty"`
	Resources PodResources    `json:"resources,omitempty"`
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

// ComputeReservation types (compute.home.kelch.io/v1alpha1)

type ComputeReservationList struct {
	Items []ComputeReservation `json:"items"`
}

type ComputeReservation struct {
	APIVersion string                   `json:"apiVersion,omitempty"`
	Kind       string                   `json:"kind,omitempty"`
	Metadata   ObjectMeta               `json:"metadata"`
	Spec       ComputeReservationSpec   `json:"spec"`
	Status     ComputeReservationStatus `json:"status"`
}

type ComputeReservationSpec struct {
	Mode              string   `json:"mode,omitempty"`
	Targets           []string `json:"targets,omitempty"`
	TTL               string   `json:"ttl,omitempty"`
	DrainTimeout      string   `json:"drainTimeout,omitempty"`
	Reason            string   `json:"reason,omitempty"`
	Holder            string   `json:"holder,omitempty"`
	MinAvailableBytes int64    `json:"minAvailableBytes,omitempty"`
	Canceled          bool     `json:"canceled,omitempty"`
}

// SavedReplicas records pre-reservation inference replica counts persisted by
// compute-controller for restart-safe restoration.
type SavedReplicas struct {
	Glimmer *int32 `json:"glimmer,omitempty"`
	GLM     *int32 `json:"glm,omitempty"`
}

type ComputeReservationStatus struct {
	Phase              string         `json:"phase,omitempty"`
	ObservedGeneration int64          `json:"observedGeneration,omitempty"`
	ActiveSince        *time.Time     `json:"activeSince,omitempty"`
	ExpiresAt          *time.Time     `json:"expiresAt,omitempty"`
	RestoredAt         *time.Time     `json:"restoredAt,omitempty"`
	ReleasedBytes      int64          `json:"releasedBytes,omitempty"`
	Message            string         `json:"message,omitempty"`
	SavedReplicas      *SavedReplicas `json:"savedReplicas,omitempty"`
	Conditions         []Condition    `json:"conditions,omitempty"`
}

// Inference workload types (leaderworkerset.x-k8s.io/v1 and apps/v1)

type LabelSelector struct {
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

type PodTemplateSpec struct {
	Metadata ObjectMeta `json:"metadata,omitempty"`
	Spec     PodSpec    `json:"spec,omitempty"`
}

type LeaderWorkerSetList struct {
	Items []LeaderWorkerSet `json:"items"`
}

type LeaderWorkerSet struct {
	Metadata ObjectMeta            `json:"metadata"`
	Spec     LeaderWorkerSetSpec   `json:"spec"`
	Status   LeaderWorkerSetStatus `json:"status"`
}

type LeaderWorkerSetSpec struct {
	Replicas             *int32               `json:"replicas,omitempty"`
	LeaderWorkerTemplate LeaderWorkerTemplate `json:"leaderWorkerTemplate,omitempty"`
}

type LeaderWorkerTemplate struct {
	Size           *int32           `json:"size,omitempty"`
	LeaderTemplate *PodTemplateSpec `json:"leaderTemplate,omitempty"`
	WorkerTemplate PodTemplateSpec  `json:"workerTemplate,omitempty"`
}

type LeaderWorkerSetStatus struct {
	Replicas        int32       `json:"replicas,omitempty"`
	ReadyReplicas   int32       `json:"readyReplicas,omitempty"`
	UpdatedReplicas int32       `json:"updatedReplicas,omitempty"`
	Conditions      []Condition `json:"conditions,omitempty"`
}

type DeploymentList struct {
	Items []Deployment `json:"items"`
}

type Deployment struct {
	Metadata ObjectMeta       `json:"metadata"`
	Spec     DeploymentSpec   `json:"spec"`
	Status   DeploymentStatus `json:"status"`
}

type DeploymentSpec struct {
	Replicas *int32          `json:"replicas,omitempty"`
	Selector *LabelSelector  `json:"selector,omitempty"`
	Template PodTemplateSpec `json:"template,omitempty"`
}

type DeploymentStatus struct {
	Replicas          int32       `json:"replicas,omitempty"`
	ReadyReplicas     int32       `json:"readyReplicas,omitempty"`
	AvailableReplicas int32       `json:"availableReplicas,omitempty"`
	UpdatedReplicas   int32       `json:"updatedReplicas,omitempty"`
	Conditions        []Condition `json:"conditions,omitempty"`
}

// ClusterSnapshot holds the raw cluster objects fetched for `rig status`.
type ClusterSnapshot struct {
	Namespace             string
	Nodes                 []Node
	InferencePods         []Pod
	ComputeJobs           []Job
	ComputePods           []Pod
	KueueInstalled        bool
	LocalQueues           []LocalQueue
	ClusterQueues         []ClusterQueue
	Workloads             []Workload
	ReservationsInstalled bool
	Reservations          []ComputeReservation
}

// ModelsSnapshot holds the raw inference and reservation objects fetched for `rig models`.
type ModelsSnapshot struct {
	InferenceNamespace    string
	ReservationNamespace  string
	LWSInstalled          bool
	ReservationsInstalled bool
	LeaderWorkerSets      []LeaderWorkerSet
	Deployments           []Deployment
	InferencePods         []Pod
	InferenceConfigMaps   []ConfigMap
	Reservations          []ComputeReservation
}
