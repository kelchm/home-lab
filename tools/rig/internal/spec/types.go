package spec

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Cluster and guardrail constants aligned with home-lab Phase 1/2 manifests.
const (
	DefaultNamespace          = "compute"
	DefaultBuildNamespace     = "build-jobs"
	DefaultRunCPU             = "2"
	DefaultRunMemory          = "8Gi"
	DefaultRunFor             = "4h"
	DefaultRunTTL             = "24h"
	DefaultShellCPU           = "2"
	DefaultShellMemory        = "8Gi"
	DefaultShellFor           = "2h"
	DefaultBuildCPU           = "4"
	DefaultBuildMemory        = "24Gi"
	DefaultBuildFor           = "2h"
	DefaultBuildTTL           = "24h"
	DefaultBuildScratch       = "150Gi"
	DefaultBuildImage           = "docker.io/moby/buildkit:v0.35.2-rootless@sha256:0d706fe3ed5604c894881c3c2b15a15f786f90520c3e40d3954b93c03db52585"
	DefaultBuildCacheLock       = "spark-1-buildkit"
	DefaultBuildHostNode        = "k8s-prod-spark-1"
	DefaultBuildCacheMount      = "/home/user/.local/share/buildkit"
	DefaultBuildHostCachePath   = "/var/mnt/spark-data/buildkit"
	DefaultBuildDockerMount     = "/home/user/.docker"
	DefaultBuildKitConfigDir    = "/etc/buildkit"
	DefaultBuildKitConfigPath   = "/etc/buildkit/buildkitd.toml"
	DefaultBuildKitFlags        = "--config /etc/buildkit/buildkitd.toml --oci-worker-no-process-sandbox"
	DefaultScratchMount         = "/scratch"
	ScratchStorageClassName     = "spark-nvme-scratch"
	LegacySparkBuilderName      = "spark-builder"
	LegacySparkBuilderNamespace = "build"

	LabelAppName    = "app.kubernetes.io/name"
	LabelManagedBy  = "app.kubernetes.io/managed-by"
	LabelPool       = "compute.home.kelch.io/pool"
	LabelKind       = "compute.home.kelch.io/kind"
	LabelOwner      = "compute.home.kelch.io/owner"
	LabelBuildCache = "build.home.kelch.io/cache-lock"
	LabelKueueQueue = "kueue.x-k8s.io/queue-name"
	LabelVLAN25     = "storage.home.kelch.io/s3-direct"
	AnnotationWhy   = "compute.home.kelch.io/why"

	PriorityInteractive = "compute-interactive"
	PriorityDefault     = "workload-default"
	PriorityBatch       = "compute-batch"

	QueueCore           = "core"
	QueueSpark          = "spark"
	QueueSparkExclusive = "spark-exclusive"

	PoolAuto  = "auto"
	PoolCore  = "core"
	PoolSpark = "spark"

	RuntimeNvidia = "nvidia"
	RuntimeKata   = "kata"

	// Per-Spark nominalQuota bounds of the spark-residual ClusterQueue (#2195).
	SparkResidualMaxMemoryBytes int64 = 28 * GiB
	SparkResidualMaxCPUMillis   int64 = 16 * 1000
	SparkResidualMaxGPU         int   = 1

	// DefaultBuildKitConfigTOML mirrors the exact 3-tier GC policy from
	// sparks/build/buildkit-job-template.yaml (#2196) and
	// kubernetes/apps/build/spark-builder/app/buildkitd.toml (#2174) so Talos
	// ThinLTO and Zig cache mounts survive multi-day gaps instead of being
	// pruned at 48 hours / 512 MB.
	DefaultBuildKitConfigTOML = `[worker.oci]
  gc = true
  maxUsedSpace = "150GB"

# Replace BuildKit's default GC rules, whose first rule prunes stale cache
# mounts and source checkouts after 48 hours whenever total cache exceeds
# 512 MB, regardless of worker maxUsedSpace.
[[worker.oci.gcpolicy]]
  keepDuration = "1440h"
  maxUsedSpace = "150GB"

[[worker.oci.gcpolicy]]
  maxUsedSpace = "150GB"

[[worker.oci.gcpolicy]]
  all = true
  maxUsedSpace = "150GB"
`
)

// FlexString accepts a JSON/YAML string, number, or boolean as a string.
type FlexString string

func (f *FlexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = FlexString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err == nil {
		*f = FlexString(n.String())
		return nil
	}
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		*f = FlexString(strconv.FormatBool(b))
		return nil
	}
	return fmt.Errorf("expected string, number, or boolean, got %s", trimmed)
}

// FlexStringSlice accepts a list of strings, numbers, or booleans (for example
// `command: [sleep, 300]`) and normalizes each element to a string.
type FlexStringSlice []string

func (fs *FlexStringSlice) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		*fs = nil
		return nil
	}
	var raw []FlexString
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := make([]string, len(raw))
	for i, v := range raw {
		out[i] = string(v)
	}
	*fs = out
	return nil
}

// FlexEnv accepts env as either a mapping {KEY: VAL} or a list ["KEY=VAL"].
type FlexEnv map[string]string

func (e *FlexEnv) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "{") {
		raw := make(map[string]FlexString)
		if err := json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("env map: %w", err)
		}
		out := make(map[string]string, len(raw))
		for k, v := range raw {
			out[k] = string(v)
		}
		*e = out
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []FlexString
		if err := json.Unmarshal(data, &list); err != nil {
			return fmt.Errorf("env list: %w", err)
		}
		out := make(map[string]string, len(list))
		for _, item := range list {
			kv := string(item)
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return fmt.Errorf("invalid env entry %q (expected KEY=VAL)", kv)
			}
			out[strings.TrimSpace(k)] = v
		}
		*e = out
		return nil
	}
	return fmt.Errorf("env must be a map or list of KEY=VAL strings")
}

// RunFileResources holds the nested resources block in rig.yaml.
type RunFileResources struct {
	CPU          FlexString `json:"cpu,omitempty"`
	Mem          FlexString `json:"mem,omitempty"`
	Memory       FlexString `json:"memory,omitempty"`
	MemLimit     FlexString `json:"memLimit,omitempty"`
	GPU          int        `json:"gpu,omitempty"`
	Scratch      FlexString `json:"scratch,omitempty"`
	ScratchMount FlexString `json:"scratchMount,omitempty"`
}

// RunFile represents a concise declarative rig.yaml workload specification.
type RunFile struct {
	APIVersion   string           `json:"apiVersion,omitempty"`
	Kind         string           `json:"kind,omitempty"`
	Name         string           `json:"name,omitempty"`
	Namespace    string           `json:"namespace,omitempty"`
	Image        string           `json:"image,omitempty"`
	Resources    RunFileResources `json:"resources,omitempty"`
	CPU          FlexString       `json:"cpu,omitempty"`
	Mem          FlexString       `json:"mem,omitempty"`
	MemLimit     FlexString       `json:"memLimit,omitempty"`
	GPU          int              `json:"gpu,omitempty"`
	Scratch      FlexString       `json:"scratch,omitempty"`
	ScratchMount string           `json:"scratchMount,omitempty"`
	For          string           `json:"for,omitempty"`
	Timeout      string           `json:"timeout,omitempty"`
	TTL          string           `json:"ttl,omitempty"`
	Pool         string           `json:"pool,omitempty"`
	Queue        string           `json:"queue,omitempty"`
	Priority     string           `json:"priority,omitempty"`
	VLAN25       bool             `json:"vlan25,omitempty"`
	Network      string           `json:"network,omitempty"`
	Kata         bool             `json:"kata,omitempty"`
	Owner        string           `json:"owner,omitempty"`
	Why          string           `json:"why,omitempty"`
	Env          FlexEnv          `json:"env,omitempty"`
	Command      FlexStringSlice  `json:"command,omitempty"`
	Args         FlexStringSlice  `json:"args,omitempty"`
}

// RunSpec captures validated user intent for `rig run`.
type RunSpec struct {
	Name         string
	Namespace    string
	Image        string
	CPU          string
	Mem          string
	MemLimit     string
	GPU          int
	Scratch      string
	ScratchMount string
	For          string
	TTL          string
	Pool         string
	Queue        string
	Priority     string
	VLAN25       bool
	Kata         bool
	Owner        string
	Why          string
	Env          map[string]string
	Command      []string
	Args         []string
}

// ShellSpec captures validated user intent for `rig shell`.
type ShellSpec struct {
	Name         string
	Namespace    string
	Image        string
	CPU          string
	Mem          string
	MemLimit     string
	GPU          int
	Scratch      string
	ScratchMount string
	For          string
	Pool         string
	Queue        string
	Priority     string
	VLAN25       bool
	Kata         bool
	Owner        string
	Why          string
	Env          map[string]string
	Command      []string
}

// BuildSpec captures validated user intent for `rig build`.
type BuildSpec struct {
	Name           string
	Namespace      string
	Image          string
	CPU            string
	Mem            string
	MemLimit       string
	For            string
	TTL            string
	Pool           string
	Queue          string
	Priority       string
	CacheLock      string
	CachePVC       string
	Scratch        string
	Context        string
	Dockerfile     string
	Tag            string
	Platform       string
	Push           bool
	RegistrySecret string
	BuildArgs      map[string]string
	VLAN25         bool
	Owner          string
	Why            string
	Env            map[string]string
	Command        []string
}

// Kubernetes manifest types (batch/v1 Job and core/v1 Pod), intentionally tiny
// and schema-exact for Kubernetes v1.36.

type ObjectMeta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type Job struct {
	APIVersion string     `json:"apiVersion"`
	Kind       string     `json:"kind"`
	Metadata   ObjectMeta `json:"metadata"`
	Spec       JobSpec    `json:"spec"`
}

type JobSpec struct {
	ActiveDeadlineSeconds   int64           `json:"activeDeadlineSeconds"`
	TTLSecondsAfterFinished *int32          `json:"ttlSecondsAfterFinished,omitempty"`
	BackoffLimit            *int32          `json:"backoffLimit,omitempty"`
	Template                PodTemplateSpec `json:"template"`
}

type PodTemplateSpec struct {
	Metadata PodTemplateMeta `json:"metadata,omitempty"`
	Spec     PodSpec         `json:"spec"`
}

type PodTemplateMeta struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type Pod struct {
	APIVersion string     `json:"apiVersion"`
	Kind       string     `json:"kind"`
	Metadata   ObjectMeta `json:"metadata"`
	Spec       PodSpec    `json:"spec"`
}

type PodSpec struct {
	ActiveDeadlineSeconds        *int64              `json:"activeDeadlineSeconds,omitempty"`
	RestartPolicy                string              `json:"restartPolicy"`
	PriorityClassName            string              `json:"priorityClassName,omitempty"`
	RuntimeClassName             string              `json:"runtimeClassName,omitempty"`
	AutomountServiceAccountToken *bool               `json:"automountServiceAccountToken,omitempty"`
	EnableServiceLinks           *bool               `json:"enableServiceLinks,omitempty"`
	SecurityContext              *PodSecurityContext `json:"securityContext,omitempty"`
	NodeSelector                 map[string]string   `json:"nodeSelector,omitempty"`
	Tolerations                  []Toleration        `json:"tolerations,omitempty"`
	Affinity                     *Affinity           `json:"affinity,omitempty"`
	InitContainers               []Container         `json:"initContainers,omitempty"`
	Containers                   []Container         `json:"containers"`
	Volumes                      []Volume            `json:"volumes,omitempty"`
}

type PodSecurityContext struct {
	FSGroup *int64 `json:"fsGroup,omitempty"`
}

type Toleration struct {
	Key      string `json:"key,omitempty"`
	Operator string `json:"operator,omitempty"`
	Value    string `json:"value,omitempty"`
	Effect   string `json:"effect,omitempty"`
}

type Affinity struct {
	PodAntiAffinity *PodAntiAffinity `json:"podAntiAffinity,omitempty"`
}

type PodAntiAffinity struct {
	RequiredDuringSchedulingIgnoredDuringExecution []PodAffinityTerm `json:"requiredDuringSchedulingIgnoredDuringExecution,omitempty"`
}

type PodAffinityTerm struct {
	LabelSelector     *LabelSelector `json:"labelSelector,omitempty"`
	Namespaces        []string       `json:"namespaces,omitempty"`
	NamespaceSelector *LabelSelector `json:"namespaceSelector,omitempty"`
	TopologyKey       string         `json:"topologyKey"`
}

type LabelSelector struct {
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

type Container struct {
	Name            string               `json:"name"`
	Image           string               `json:"image"`
	Command         []string             `json:"command,omitempty"`
	Args            []string             `json:"args,omitempty"`
	Env             []EnvVar             `json:"env,omitempty"`
	Resources       ResourceRequirements `json:"resources"`
	VolumeMounts    []VolumeMount        `json:"volumeMounts,omitempty"`
	SecurityContext *SecurityContext     `json:"securityContext,omitempty"`
	Stdin           bool                 `json:"stdin,omitempty"`
	StdinOnce       bool                 `json:"stdinOnce,omitempty"`
	TTY             bool                 `json:"tty,omitempty"`
}

type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type ResourceRequirements struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type VolumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

type SecurityContext struct {
	RunAsNonRoot             *bool            `json:"runAsNonRoot,omitempty"`
	RunAsUser                *int64           `json:"runAsUser,omitempty"`
	RunAsGroup               *int64           `json:"runAsGroup,omitempty"`
	Privileged               *bool            `json:"privileged,omitempty"`
	AllowPrivilegeEscalation *bool            `json:"allowPrivilegeEscalation,omitempty"`
	SeccompProfile           *SeccompProfile  `json:"seccompProfile,omitempty"`
	AppArmorProfile          *AppArmorProfile `json:"appArmorProfile,omitempty"`
}

type SeccompProfile struct {
	Type string `json:"type"`
}

type AppArmorProfile struct {
	Type string `json:"type"`
}

type Volume struct {
	Name                  string                 `json:"name"`
	Ephemeral             *EphemeralVolumeSource `json:"ephemeral,omitempty"`
	PersistentVolumeClaim *PVCVolumeSource       `json:"persistentVolumeClaim,omitempty"`
	HostPath              *HostPathVolumeSource  `json:"hostPath,omitempty"`
	Secret                *SecretVolumeSource    `json:"secret,omitempty"`
	EmptyDir              *EmptyDirVolumeSource  `json:"emptyDir,omitempty"`
}

type HostPathVolumeSource struct {
	Path string `json:"path"`
	Type string `json:"type,omitempty"`
}

type SecretVolumeSource struct {
	SecretName string      `json:"secretName"`
	Items      []KeyToPath `json:"items,omitempty"`
}

type KeyToPath struct {
	Key  string `json:"key"`
	Path string `json:"path"`
}

type EphemeralVolumeSource struct {
	VolumeClaimTemplate *PersistentVolumeClaimTemplate `json:"volumeClaimTemplate"`
}

type PersistentVolumeClaimTemplate struct {
	Spec PersistentVolumeClaimSpec `json:"spec"`
}

type PersistentVolumeClaimSpec struct {
	AccessModes      []string             `json:"accessModes"`
	StorageClassName string               `json:"storageClassName,omitempty"`
	Resources        ResourceRequirements `json:"resources"`
}

type PVCVolumeSource struct {
	ClaimName string `json:"claimName"`
}

type EmptyDirVolumeSource struct{}

func sortedEnvVars(m map[string]string) []EnvVar {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]EnvVar, 0, len(keys))
	for _, k := range keys {
		out = append(out, EnvVar{Name: k, Value: m[k]})
	}
	return out
}

func boolPtr(v bool) *bool    { return &v }
func int32Ptr(v int32) *int32 { return &v }
func int64Ptr(v int64) *int64 { return &v }

func intToString(v int) string { return strconv.Itoa(v) }
