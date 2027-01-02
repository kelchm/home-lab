package spec

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

var dnsLabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// NameSuffixFn generates a short lowercase hex suffix for auto-generated names.
// Tests may override this to produce deterministic names.
var NameSuffixFn = randomHex4

func randomHex4() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b[:])
}

// MergeRunFile applies values from a declarative rig.yaml file as defaults
// beneath explicit CLI flags. Values explicitly set via CLI flags (recorded in
// explicit via flag.FlagSet.Visit) always take precedence over rig.yaml,
// including zero values such as --gpu=0 or --vlan25=false.
func MergeRunFile(rf RunFile, dst *RunSpec, explicit map[string]bool) {
	set := func(names ...string) bool {
		for _, n := range names {
			if explicit[n] {
				return true
			}
		}
		return false
	}
	if !set("name") && dst.Name == "" && rf.Name != "" {
		dst.Name = rf.Name
	}
	if !set("n", "namespace") && dst.Namespace == "" && rf.Namespace != "" {
		dst.Namespace = rf.Namespace
	}
	if !set("image") && dst.Image == "" && rf.Image != "" {
		dst.Image = rf.Image
	}
	if !set("cpu") && dst.CPU == "" {
		if rf.Resources.CPU != "" {
			dst.CPU = string(rf.Resources.CPU)
		} else if rf.CPU != "" {
			dst.CPU = string(rf.CPU)
		}
	}
	if !set("mem") && dst.Mem == "" {
		switch {
		case rf.Resources.Mem != "":
			dst.Mem = string(rf.Resources.Mem)
		case rf.Resources.Memory != "":
			dst.Mem = string(rf.Resources.Memory)
		case rf.Mem != "":
			dst.Mem = string(rf.Mem)
		}
	}
	if !set("mem-limit") && dst.MemLimit == "" {
		if rf.Resources.MemLimit != "" {
			dst.MemLimit = string(rf.Resources.MemLimit)
		} else if rf.MemLimit != "" {
			dst.MemLimit = string(rf.MemLimit)
		}
	}
	if !set("gpu") && dst.GPU == 0 {
		if rf.Resources.GPU > 0 {
			dst.GPU = rf.Resources.GPU
		} else if rf.GPU > 0 {
			dst.GPU = rf.GPU
		}
	}
	if !set("scratch") && dst.Scratch == "" {
		if rf.Resources.Scratch != "" {
			dst.Scratch = string(rf.Resources.Scratch)
		} else if rf.Scratch != "" {
			dst.Scratch = string(rf.Scratch)
		}
	}
	if !set("scratch-mount") && dst.ScratchMount == "" {
		if rf.Resources.ScratchMount != "" {
			dst.ScratchMount = string(rf.Resources.ScratchMount)
		} else if rf.ScratchMount != "" {
			dst.ScratchMount = rf.ScratchMount
		}
	}
	if !set("for") && dst.For == "" {
		if rf.For != "" {
			dst.For = rf.For
		} else if rf.Timeout != "" {
			dst.For = rf.Timeout
		}
	}
	if !set("ttl") && dst.TTL == "" && rf.TTL != "" {
		dst.TTL = rf.TTL
	}
	if !set("pool") && dst.Pool == "" && rf.Pool != "" {
		dst.Pool = rf.Pool
	}
	if !set("queue") && dst.Queue == "" && rf.Queue != "" {
		dst.Queue = rf.Queue
	}
	if !set("priority") && dst.Priority == "" && rf.Priority != "" {
		dst.Priority = rf.Priority
	}
	if !set("vlan25") && !dst.VLAN25 && (rf.VLAN25 || strings.EqualFold(rf.Network, "storage-vlan25") || strings.EqualFold(rf.Network, "vlan25")) {
		dst.VLAN25 = true
	}
	if !set("kata") && !dst.Kata && rf.Kata {
		dst.Kata = true
	}
	if !set("owner") && dst.Owner == "" && rf.Owner != "" {
		dst.Owner = rf.Owner
	}
	if !set("why") && dst.Why == "" && rf.Why != "" {
		dst.Why = rf.Why
	}
	if len(rf.Env) > 0 {
		if dst.Env == nil {
			dst.Env = make(map[string]string, len(rf.Env))
		}
		for k, v := range rf.Env {
			if _, exists := dst.Env[k]; !exists {
				dst.Env[k] = v
			}
		}
	}
	if len(dst.Command) == 0 {
		if len(rf.Command) > 0 {
			dst.Command = append([]string(nil), rf.Command...)
		}
		if len(dst.Args) == 0 && len(rf.Args) > 0 {
			dst.Args = append([]string(nil), rf.Args...)
		}
	}
}

// CompileRunJob validates a RunSpec against all Phase 1 guardrails and compiles
// it into a native batch/v1 Job.
func CompileRunJob(in RunSpec) (*Job, error) {
	s := in
	if s.Namespace == "" {
		s.Namespace = DefaultNamespace
	}
	if err := validateDNSLabel("namespace", s.Namespace); err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.Image) == "" {
		return nil, fmt.Errorf("--image is required")
	}
	if s.CPU == "" {
		s.CPU = DefaultRunCPU
	}
	if s.Mem == "" {
		s.Mem = DefaultRunMemory
	}
	if s.For == "" {
		s.For = DefaultRunFor
	}
	if s.TTL == "" {
		s.TTL = DefaultRunTTL
	}
	if s.Pool == "" {
		s.Pool = PoolAuto
	}
	if s.Priority == "" {
		s.Priority = "default"
	}
	if s.Scratch != "" && s.ScratchMount == "" {
		s.ScratchMount = DefaultScratchMount
	}

	name, err := resolveWorkloadName(s.Name, "rig-run", s.Image)
	if err != nil {
		return nil, err
	}

	deadlineSec, err := parseDeadlineSeconds("--for", s.For)
	if err != nil {
		return nil, err
	}
	ttlSec, err := parseTTLSeconds("--ttl", s.TTL)
	if err != nil {
		return nil, err
	}

	priorityClass, err := ResolvePriorityClass(s.Priority)
	if err != nil {
		return nil, err
	}

	pool, runtimeClass, err := resolvePoolAndRuntime(s.Pool, s.GPU, s.Scratch, s.Kata)
	if err != nil {
		return nil, err
	}

	queue, err := resolveQueue(s.Queue, pool, s.GPU, s.Scratch)
	if err != nil {
		return nil, err
	}

	resources, err := buildResources(s.CPU, s.Mem, s.MemLimit, s.GPU)
	if err != nil {
		return nil, err
	}
	if err := validateQueueBounds(queue, s.CPU, s.Mem, s.MemLimit, s.GPU); err != nil {
		return nil, err
	}

	envCopy, err := prepareEnv(s.Env, s.GPU, s.Scratch, s.ScratchMount)
	if err != nil {
		return nil, err
	}

	volumes, mounts, err := buildScratchVolume(s.Scratch, s.ScratchMount)
	if err != nil {
		return nil, err
	}

	labels, annotations, err := buildMetadata("batch", pool, queue, s.VLAN25, s.Owner, s.Why)
	if err != nil {
		return nil, err
	}

	nodeSelector, tolerations := buildPlacement(pool)

	container := Container{
		Name:         "main",
		Image:        s.Image,
		Command:      s.Command,
		Args:         s.Args,
		Env:          sortedEnvVars(envCopy),
		Resources:    resources,
		VolumeMounts: mounts,
	}

	return &Job{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Metadata: ObjectMeta{
			Name:        name,
			Namespace:   s.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: JobSpec{
			ActiveDeadlineSeconds:   deadlineSec,
			TTLSecondsAfterFinished: int32Ptr(ttlSec),
			BackoffLimit:            int32Ptr(0),
			Template: PodTemplateSpec{
				Metadata: PodTemplateMeta{
					Labels:      cloneMap(labels),
					Annotations: cloneMap(annotations),
				},
				Spec: PodSpec{
					RestartPolicy:                "Never",
					PriorityClassName:            priorityClass,
					RuntimeClassName:             runtimeClass,
					AutomountServiceAccountToken: boolPtr(false),
					EnableServiceLinks:           boolPtr(false),
					NodeSelector:                 nodeSelector,
					Tolerations:                  tolerations,
					Containers:                   []Container{container},
					Volumes:                      volumes,
				},
			},
		},
	}, nil
}

// CompileShellPod validates a ShellSpec and compiles it into an ephemeral,
// interactive, TTL-bounded core/v1 Pod (restartPolicy: Never).
func CompileShellPod(in ShellSpec) (*Pod, error) {
	s := in
	if s.Namespace == "" {
		s.Namespace = DefaultNamespace
	}
	if err := validateDNSLabel("namespace", s.Namespace); err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.Image) == "" {
		return nil, fmt.Errorf("--image is required")
	}
	if s.CPU == "" {
		s.CPU = DefaultShellCPU
	}
	if s.Mem == "" {
		s.Mem = DefaultShellMemory
	}
	if s.For == "" {
		s.For = DefaultShellFor
	}
	if s.Pool == "" {
		s.Pool = PoolAuto
	}
	if s.Priority == "" {
		s.Priority = "interactive"
	}
	if s.Scratch != "" && s.ScratchMount == "" {
		s.ScratchMount = DefaultScratchMount
	}
	if len(s.Command) == 0 {
		s.Command = []string{"/bin/sh"}
	}

	name, err := resolveWorkloadName(s.Name, "rig-shell", s.Image)
	if err != nil {
		return nil, err
	}

	deadlineSec, err := parseDeadlineSeconds("--for", s.For)
	if err != nil {
		return nil, err
	}

	priorityClass, err := ResolvePriorityClass(s.Priority)
	if err != nil {
		return nil, err
	}

	pool, runtimeClass, err := resolvePoolAndRuntime(s.Pool, s.GPU, s.Scratch, s.Kata)
	if err != nil {
		return nil, err
	}

	queue, err := resolveQueue(s.Queue, pool, s.GPU, s.Scratch)
	if err != nil {
		return nil, err
	}

	resources, err := buildResources(s.CPU, s.Mem, s.MemLimit, s.GPU)
	if err != nil {
		return nil, err
	}
	if err := validateQueueBounds(queue, s.CPU, s.Mem, s.MemLimit, s.GPU); err != nil {
		return nil, err
	}

	envCopy, err := prepareEnv(s.Env, s.GPU, s.Scratch, s.ScratchMount)
	if err != nil {
		return nil, err
	}

	volumes, mounts, err := buildScratchVolume(s.Scratch, s.ScratchMount)
	if err != nil {
		return nil, err
	}

	labels, annotations, err := buildMetadata("interactive", pool, queue, s.VLAN25, s.Owner, s.Why)
	if err != nil {
		return nil, err
	}

	nodeSelector, tolerations := buildPlacement(pool)

	container := Container{
		Name:         "main",
		Image:        s.Image,
		Command:      s.Command,
		Env:          sortedEnvVars(envCopy),
		Resources:    resources,
		VolumeMounts: mounts,
		Stdin:        true,
		StdinOnce:    true,
		TTY:          true,
	}

	return &Pod{
		APIVersion: "v1",
		Kind:       "Pod",
		Metadata: ObjectMeta{
			Name:        name,
			Namespace:   s.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: PodSpec{
			ActiveDeadlineSeconds:        int64Ptr(deadlineSec),
			RestartPolicy:                "Never",
			PriorityClassName:            priorityClass,
			RuntimeClassName:             runtimeClass,
			AutomountServiceAccountToken: boolPtr(false),
			EnableServiceLinks:           boolPtr(false),
			NodeSelector:                 nodeSelector,
			Tolerations:                  tolerations,
			Containers:                   []Container{container},
			Volumes:                      volumes,
		},
	}, nil
}

// CompileBuildJob validates a BuildSpec and compiles a Kueue-queued rootless
// BuildKit batch/v1 Job in build-jobs (24Gi Burstable, compute-interactive,
// queue: spark, appArmorProfile/seccompProfile Unconfined, and cache-lock
// podAntiAffinity aligned with #2195/#2196).
func CompileBuildJob(in BuildSpec) (*Job, error) {
	s := in
	if s.Namespace == "" {
		s.Namespace = DefaultBuildNamespace
	}
	if err := ValidateDNSLabel("namespace", s.Namespace); err != nil {
		return nil, err
	}
	if s.Image == "" {
		s.Image = DefaultBuildImage
	}
	if s.CPU == "" {
		s.CPU = DefaultBuildCPU
	}
	if s.Mem == "" {
		s.Mem = DefaultBuildMemory
	}
	if s.For == "" {
		s.For = DefaultBuildFor
	}
	if s.TTL == "" {
		s.TTL = DefaultBuildTTL
	}
	if s.Pool == "" {
		s.Pool = PoolSpark
	}
	if s.Priority == "" {
		s.Priority = "interactive"
	}
	if s.CacheLock == "" {
		s.CacheLock = DefaultBuildCacheLock
	}
	if err := ValidateDNSLabel("cache-lock", s.CacheLock); err != nil {
		return nil, err
	}
	if s.Platform == "" {
		s.Platform = "linux/arm64"
	}
	if s.Push && strings.TrimSpace(s.Tag) == "" {
		return nil, fmt.Errorf("--push requires --tag")
	}
	s.Context = strings.TrimSpace(s.Context)
	if len(s.Command) == 0 || s.Context != "" {
		if err := validateBuildContext(s.Context); err != nil {
			return nil, err
		}
	}

	name, err := resolveWorkloadName(s.Name, "rig-build", s.Tag)
	if err != nil {
		return nil, err
	}

	deadlineSec, err := parseDeadlineSeconds("--for", s.For)
	if err != nil {
		return nil, err
	}
	ttlSec, err := parseTTLSeconds("--ttl", s.TTL)
	if err != nil {
		return nil, err
	}

	priorityClass, err := ResolvePriorityClass(s.Priority)
	if err != nil {
		return nil, err
	}

	scratchForPool := ""
	if s.CachePVC == "" && s.Scratch != "" && !strings.EqualFold(s.Scratch, "none") && s.Scratch != "0" {
		scratchForPool = s.Scratch
	}
	pool, _, err := resolvePoolAndRuntime(s.Pool, 0, scratchForPool, false)
	if err != nil {
		return nil, err
	}

	queue, err := resolveQueue(s.Queue, pool, 0, scratchForPool)
	if err != nil {
		return nil, err
	}

	resources, err := buildResources(s.CPU, s.Mem, s.MemLimit, 0)
	if err != nil {
		return nil, err
	}
	if err := validateQueueBounds(queue, s.CPU, s.Mem, s.MemLimit, 0); err != nil {
		return nil, err
	}

	envCopy, err := prepareEnv(s.Env, 0, "", "")
	if err != nil {
		return nil, err
	}
	if envCopy == nil {
		envCopy = make(map[string]string)
	}
	if _, exists := envCopy["XDG_RUNTIME_DIR"]; !exists {
		envCopy["XDG_RUNTIME_DIR"] = "/run/user/1000"
	}
	if _, exists := envCopy["BUILDKITD_FLAGS"]; !exists {
		envCopy["BUILDKITD_FLAGS"] = DefaultBuildKitFlags
	}

	var (
		volumes                 []Volume
		initContainers          []Container
		podSecContext           *PodSecurityContext
		useDefaultHostPathCache bool
	)
	mounts := []VolumeMount{
		{Name: "buildkit-cache", MountPath: DefaultBuildCacheMount},
		{Name: "buildkit-config", MountPath: DefaultBuildKitConfigDir, ReadOnly: true},
	}
	switch {
	case s.CachePVC != "":
		if err := ValidateDNSLabel("cache-pvc", s.CachePVC); err != nil {
			return nil, err
		}
		volumes = []Volume{
			{
				Name: "buildkit-cache",
				PersistentVolumeClaim: &PVCVolumeSource{
					ClaimName: s.CachePVC,
				},
			},
		}
		podSecContext = &PodSecurityContext{FSGroup: int64Ptr(1000)}
	case strings.EqualFold(s.Scratch, "none") || s.Scratch == "0":
		volumes = []Volume{
			{
				Name:     "buildkit-cache",
				EmptyDir: &EmptyDirVolumeSource{},
			},
		}
		podSecContext = &PodSecurityContext{FSGroup: int64Ptr(1000)}
	case strings.TrimSpace(s.Scratch) != "":
		if _, err := ParseMemoryBytes(s.Scratch); err != nil {
			return nil, fmt.Errorf("invalid --scratch %q: %w", s.Scratch, err)
		}
		volumes = []Volume{
			{
				Name: "buildkit-cache",
				Ephemeral: &EphemeralVolumeSource{
					VolumeClaimTemplate: &PersistentVolumeClaimTemplate{
						Spec: PersistentVolumeClaimSpec{
							AccessModes:      []string{"ReadWriteOnce"},
							StorageClassName: ScratchStorageClassName,
							Resources: ResourceRequirements{
								Requests: map[string]string{"storage": s.Scratch},
							},
						},
					},
				},
			},
		}
		podSecContext = &PodSecurityContext{FSGroup: int64Ptr(1000)}
	default:
		if pool == PoolCore {
			return nil, fmt.Errorf("default Spark hostPath cache (%s) requires --pool spark; use --scratch none or --cache-pvc on core", DefaultBuildHostCachePath)
		}
		if s.CacheLock != DefaultBuildCacheLock {
			return nil, fmt.Errorf("--cache-lock %q cannot be overridden when using the default shared Spark hostPath cache (%s); use %q or override the cache with --cache-pvc or --scratch", s.CacheLock, DefaultBuildHostCachePath, DefaultBuildCacheLock)
		}
		useDefaultHostPathCache = true
		volumes = []Volume{
			{
				Name: "buildkit-cache",
				HostPath: &HostPathVolumeSource{
					Path: DefaultBuildHostCachePath,
					Type: "DirectoryOrCreate",
				},
			},
		}
		// Match #2196: rootless BuildKit (UID 1000) cannot write to a freshly
		// created hostPath directory owned by root.
		initContainers = append(initContainers, Container{
			Name:    "buildkit-cache-owner",
			Image:   s.Image,
			Command: []string{"chown", "1000:1000", "/cache"},
			SecurityContext: &SecurityContext{
				Privileged:               boolPtr(false),
				RunAsUser:                int64Ptr(0),
				AllowPrivilegeEscalation: boolPtr(false),
			},
			Resources: ResourceRequirements{
				Requests: map[string]string{
					"cpu":               "100m",
					"memory":            "64Mi",
					"ephemeral-storage": "256Mi",
				},
				Limits: map[string]string{
					"memory":            "256Mi",
					"ephemeral-storage": "1Gi",
				},
			},
			VolumeMounts: []VolumeMount{
				{Name: "buildkit-cache", MountPath: "/cache"},
			},
		})
	}

	// Self-contained 3-tier buildkitd.toml (#2174/#2196) mounted at /etc/buildkit
	// so rig build requires zero external ConfigMap prerequisites and never
	// prunes Talos ThinLTO / Zig cache mounts with BuildKit's 48h/512MB default.
	volumes = append(volumes, Volume{
		Name:     "buildkit-config",
		EmptyDir: &EmptyDirVolumeSource{},
	})
	initContainers = append(initContainers, Container{
		Name:    "init-buildkit-config",
		Image:   s.Image,
		Command: []string{"/bin/sh", "-eu", "-c", `printf '%s' "$BUILDKITD_TOML" > /etc/buildkit/buildkitd.toml`},
		Env: []EnvVar{
			{Name: "BUILDKITD_TOML", Value: DefaultBuildKitConfigTOML},
		},
		SecurityContext: &SecurityContext{
			Privileged:               boolPtr(false),
			RunAsNonRoot:             boolPtr(true),
			RunAsUser:                int64Ptr(1000),
			RunAsGroup:               int64Ptr(1000),
			AllowPrivilegeEscalation: boolPtr(false),
		},
		Resources: ResourceRequirements{
			Requests: map[string]string{
				"cpu":               "100m",
				"memory":            "64Mi",
				"ephemeral-storage": "256Mi",
			},
			Limits: map[string]string{
				"memory":            "256Mi",
				"ephemeral-storage": "1Gi",
			},
		},
		VolumeMounts: []VolumeMount{
			{Name: "buildkit-config", MountPath: DefaultBuildKitConfigDir},
		},
	})

	if strings.TrimSpace(s.RegistrySecret) != "" {
		if err := ValidateDNSLabel("registry-secret", s.RegistrySecret); err != nil {
			return nil, err
		}
		volumes = append(volumes, Volume{
			Name: "docker-config",
			Secret: &SecretVolumeSource{
				SecretName: s.RegistrySecret,
				Items: []KeyToPath{
					{Key: ".dockerconfigjson", Path: "config.json"},
				},
			},
		})
		mounts = append(mounts, VolumeMount{
			Name:      "docker-config",
			MountPath: DefaultBuildDockerMount,
			ReadOnly:  true,
		})
		if _, exists := envCopy["DOCKER_CONFIG"]; !exists {
			envCopy["DOCKER_CONFIG"] = DefaultBuildDockerMount
		}
	}

	cmd, args := buildBuildKitCommand(s)

	labels, annotations, err := buildMetadata("build", pool, queue, s.VLAN25, s.Owner, s.Why)
	if err != nil {
		return nil, err
	}
	podLabels := cloneMap(labels)
	podLabels[LabelBuildCache] = s.CacheLock

	nodeSelector, tolerations := buildPlacement(pool)
	if useDefaultHostPathCache {
		if nodeSelector == nil {
			nodeSelector = make(map[string]string)
		}
		// Pin shared hostPath cache builds to spark-1 where /var/mnt/spark-data/buildkit
		// lives, matching #2196 even after spark-2 joins Kueue in Phase 3.
		nodeSelector["kubernetes.io/hostname"] = DefaultBuildHostNode
		nodeSelector["kubernetes.io/arch"] = "arm64"
	}

	container := Container{
		Name:         "buildkit",
		Image:        s.Image,
		Command:      cmd,
		Args:         args,
		Env:          sortedEnvVars(envCopy),
		Resources:    resources,
		VolumeMounts: mounts,
		SecurityContext: &SecurityContext{
			Privileged:   boolPtr(false),
			RunAsNonRoot: boolPtr(true),
			RunAsUser:    int64Ptr(1000),
			RunAsGroup:   int64Ptr(1000),
			SeccompProfile: &SeccompProfile{
				Type: "Unconfined",
			},
			AppArmorProfile: &AppArmorProfile{
				Type: "Unconfined",
			},
		},
	}

	antiAffinityTerms := []PodAffinityTerm{
		{
			LabelSelector: &LabelSelector{
				MatchLabels: map[string]string{
					LabelBuildCache: s.CacheLock,
				},
			},
			NamespaceSelector: &LabelSelector{},
			TopologyKey:       "kubernetes.io/hostname",
		},
	}
	if useDefaultHostPathCache {
		// Prevent BoltDB corruption while legacy build/spark-builder-0 is running (#2196).
		antiAffinityTerms = append(antiAffinityTerms, PodAffinityTerm{
			LabelSelector: &LabelSelector{
				MatchLabels: map[string]string{
					LabelAppName: LegacySparkBuilderName,
				},
			},
			Namespaces:  []string{LegacySparkBuilderNamespace},
			TopologyKey: "kubernetes.io/hostname",
		})
	}
	affinity := &Affinity{
		PodAntiAffinity: &PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: antiAffinityTerms,
		},
	}

	return &Job{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Metadata: ObjectMeta{
			Name:        name,
			Namespace:   s.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: JobSpec{
			ActiveDeadlineSeconds:   deadlineSec,
			TTLSecondsAfterFinished: int32Ptr(ttlSec),
			BackoffLimit:            int32Ptr(0),
			Template: PodTemplateSpec{
				Metadata: PodTemplateMeta{
					Labels:      podLabels,
					Annotations: cloneMap(annotations),
				},
				Spec: PodSpec{
					RestartPolicy:                "Never",
					PriorityClassName:            priorityClass,
					AutomountServiceAccountToken: boolPtr(false),
					EnableServiceLinks:           boolPtr(false),
					SecurityContext:              podSecContext,
					NodeSelector:                 nodeSelector,
					Tolerations:                  tolerations,
					Affinity:                     affinity,
					InitContainers:               initContainers,
					Containers:                   []Container{container},
					Volumes:                      volumes,
				},
			},
		},
	}, nil
}

func validateBuildContext(raw string) error {
	ctx := strings.TrimSpace(raw)
	if ctx == "" {
		return fmt.Errorf("--context is required and must be a remote Git URL (https://... or git://...); for local docker buildx contexts, use scripts/build/spark-buildkit-session.sh")
	}
	if strings.ContainsAny(ctx, " \t\r\n") {
		return fmt.Errorf("invalid --context %q: expected a valid remote Git URL (https://... or git://...); for local docker buildx contexts, use scripts/build/spark-buildkit-session.sh", raw)
	}
	u, err := url.Parse(ctx)
	if err != nil {
		return fmt.Errorf("invalid --context %q: %w; for local docker buildx contexts, use scripts/build/spark-buildkit-session.sh", raw, err)
	}
	if u.Scheme != "https" && u.Scheme != "git" {
		return fmt.Errorf("invalid --context %q: rig build requires a remote Git URL (https://... or git://...); for local docker buildx contexts, use scripts/build/spark-buildkit-session.sh", raw)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("invalid --context %q: remote Git URL must include a non-empty host; for local docker buildx contexts, use scripts/build/spark-buildkit-session.sh", raw)
	}
	if strings.Trim(u.Path, "/") == "" {
		return fmt.Errorf("invalid --context %q: remote Git URL must include a repository path; for local docker buildx contexts, use scripts/build/spark-buildkit-session.sh", raw)
	}
	return nil
}

func buildBuildKitCommand(s BuildSpec) ([]string, []string) {
	if len(s.Command) > 0 {
		return s.Command, nil
	}
	args := []string{
		"build",
		"--frontend", "dockerfile.v0",
		"--opt", "platform=" + s.Platform,
	}
	if s.Context != "" {
		args = append(args, "--opt", "context="+s.Context)
	}
	if s.Dockerfile != "" {
		args = append(args, "--opt", "filename="+s.Dockerfile)
	}
	if len(s.BuildArgs) > 0 {
		keys := make([]string, 0, len(s.BuildArgs))
		for k := range s.BuildArgs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--opt", fmt.Sprintf("build-arg:%s=%s", k, s.BuildArgs[k]))
		}
	}
	if s.Tag != "" {
		pushVal := "false"
		if s.Push {
			pushVal = "true"
		}
		args = append(args, "--output", fmt.Sprintf("type=image,name=%s,push=%s", s.Tag, pushVal))
	}
	return []string{"buildctl-daemonless.sh"}, args
}

// ResolvePriorityClass maps friendly priority aliases to cluster PriorityClass names
// and rejects restricted inference/system classes.
func ResolvePriorityClass(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "interactive", PriorityInteractive:
		return PriorityInteractive, nil
	case "default", "", PriorityDefault:
		return PriorityDefault, nil
	case "batch", PriorityBatch:
		return PriorityBatch, nil
	case "inference-primary", "inference-secondary", "compute-reservation-control",
		"system-node-critical", "system-cluster-critical":
		return "", fmt.Errorf("priority class %q is restricted by cluster guardrails; use interactive, default, or batch", raw)
	default:
		return "", fmt.Errorf("invalid --priority %q (allowed: interactive, default, batch)", raw)
	}
}

func resolvePoolAndRuntime(rawPool string, gpu int, scratch string, kata bool) (string, string, error) {
	if gpu < 0 {
		return "", "", fmt.Errorf("--gpu must be >= 0, got %d", gpu)
	}
	pool := strings.ToLower(strings.TrimSpace(rawPool))
	switch pool {
	case "", PoolAuto:
		pool = PoolAuto
	case PoolCore, PoolSpark:
	default:
		return "", "", fmt.Errorf("invalid --pool %q (allowed: auto, core, spark)", rawPool)
	}

	if kata {
		if gpu > 0 {
			return "", "", fmt.Errorf("--kata cannot be combined with --gpu")
		}
		if pool == PoolSpark {
			return "", "", fmt.Errorf("--kata runs on x86 KVM core nodes and cannot be combined with --pool spark")
		}
		if scratch != "" {
			return "", "", fmt.Errorf("--kata cannot be combined with Spark --scratch volumes")
		}
		if pool == PoolAuto {
			pool = PoolCore
		}
		return pool, RuntimeKata, nil
	}

	if gpu > 0 {
		if pool == PoolCore {
			return "", "", fmt.Errorf("--gpu requires Spark nodes and cannot be combined with --pool core")
		}
		return PoolSpark, RuntimeNvidia, nil
	}

	if scratch != "" {
		if pool == PoolCore {
			return "", "", fmt.Errorf("--scratch uses %s on Spark nodes and cannot be combined with --pool core", ScratchStorageClassName)
		}
		return PoolSpark, "", nil
	}

	return pool, "", nil
}

func resolveQueue(rawQueue, resolvedPool string, gpu int, scratch string) (string, error) {
	q := strings.TrimSpace(rawQueue)
	if q == "" {
		if resolvedPool == PoolSpark || gpu > 0 || scratch != "" {
			return QueueSpark, nil
		}
		return QueueCore, nil
	}
	if err := ValidateDNSLabel("queue", q); err != nil {
		return "", err
	}
	if err := validatePoolQueue(resolvedPool, q); err != nil {
		return "", err
	}
	return q, nil
}

func validatePoolQueue(resolvedPool, queue string) error {
	switch resolvedPool {
	case PoolSpark:
		if queue != QueueSpark && queue != QueueSparkExclusive {
			return fmt.Errorf("--queue %q is incompatible with --pool spark (use --queue %s or --queue %s)", queue, QueueSpark, QueueSparkExclusive)
		}
	case PoolCore:
		if queue != QueueCore {
			return fmt.Errorf("--queue %q is incompatible with --pool core (use --queue %s)", queue, QueueCore)
		}
	}
	return nil
}

func validateQueueBounds(queue, cpu, mem, memLimit string, gpu int) error {
	isSparkQueue := queue == QueueSpark || queue == QueueSparkExclusive || queue == "spark-residual"
	if !isSparkQueue {
		return nil
	}
	memBytes, err := ParseMemoryBytes(mem)
	if err != nil {
		return fmt.Errorf("invalid --mem %q: %w", mem, err)
	}
	if strings.TrimSpace(memLimit) != "" {
		limBytes, err := ParseMemoryBytes(memLimit)
		if err != nil {
			return fmt.Errorf("invalid --mem-limit %q: %w", memLimit, err)
		}
		if limBytes > memBytes {
			return fmt.Errorf("--mem-limit %q cannot exceed --mem %q on Spark queue %q (Kueue memory admission requires limits.memory == requests.memory on Spark queues; set --mem %s instead)", memLimit, mem, queue, strings.TrimSpace(memLimit))
		}
	}
	if queue != QueueSpark && queue != "spark-residual" {
		return nil
	}
	cpuMillis, err := ParseCPUMillis(cpu)
	if err != nil {
		return fmt.Errorf("invalid --cpu %q: %w", cpu, err)
	}
	if memBytes > SparkResidualMaxMemoryBytes {
		return fmt.Errorf("--mem %q exceeds the 28Gi spark-residual limit for queue %q; use --queue %s for larger Spark workloads", mem, queue, QueueSparkExclusive)
	}
	if cpuMillis > SparkResidualMaxCPUMillis {
		return fmt.Errorf("--cpu %q exceeds the 16 CPU spark-residual limit for queue %q; use --queue %s for larger Spark workloads", cpu, queue, QueueSparkExclusive)
	}
	if gpu > SparkResidualMaxGPU {
		return fmt.Errorf("--gpu %d exceeds the 1 GPU spark-residual limit for queue %q; use --queue %s for larger Spark workloads", gpu, queue, QueueSparkExclusive)
	}
	return nil
}

func buildResources(cpu, mem, memLimit string, gpu int) (ResourceRequirements, error) {
	if _, err := ParseCPUMillis(cpu); err != nil {
		return ResourceRequirements{}, fmt.Errorf("invalid --cpu %q: %w", cpu, err)
	}
	memBytes, err := ParseMemoryBytes(mem)
	if err != nil {
		return ResourceRequirements{}, fmt.Errorf("invalid --mem %q: %w", mem, err)
	}
	if memBytes < MinMemoryBytes {
		return ResourceRequirements{}, fmt.Errorf("--mem %q is below the 64Mi cluster guardrail minimum", mem)
	}
	if memBytes > MaxMemoryBytes {
		return ResourceRequirements{}, fmt.Errorf("--mem %q exceeds the 112Gi cluster guardrail maximum", mem)
	}

	limitMem := mem
	if strings.TrimSpace(memLimit) != "" {
		limBytes, err := ParseMemoryBytes(memLimit)
		if err != nil {
			return ResourceRequirements{}, fmt.Errorf("invalid --mem-limit %q: %w", memLimit, err)
		}
		if limBytes < memBytes {
			return ResourceRequirements{}, fmt.Errorf("--mem-limit %q must be >= --mem %q", memLimit, mem)
		}
		if limBytes > MaxMemoryBytes {
			return ResourceRequirements{}, fmt.Errorf("--mem-limit %q exceeds the 112Gi cluster guardrail maximum", memLimit)
		}
		limitMem = strings.TrimSpace(memLimit)
	}

	// Never set limits.cpu so compute pods stay Burstable QoS instead of
	// Guaranteed (-997), preserving GLM-5.3-Flash OOM protection on Sparks.
	reqs := map[string]string{
		"cpu":    strings.TrimSpace(cpu),
		"memory": strings.TrimSpace(mem),
	}
	lims := map[string]string{
		"memory": limitMem,
	}
	if gpu > 0 {
		g := intToString(gpu)
		reqs["nvidia.com/gpu"] = g
		lims["nvidia.com/gpu"] = g
	}
	return ResourceRequirements{
		Requests: reqs,
		Limits:   lims,
	}, nil
}

func prepareEnv(in map[string]string, gpu int, scratch, scratchMount string) (map[string]string, error) {
	out := make(map[string]string, len(in)+1)
	for k, v := range in {
		if strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("environment variable name cannot be empty")
		}
		if k == "NVIDIA_VISIBLE_DEVICES" && gpu == 0 {
			lower := strings.ToLower(strings.TrimSpace(v))
			if lower != "" && lower != "void" && lower != "none" {
				return nil, fmt.Errorf("NVIDIA_VISIBLE_DEVICES=%q requires --gpu >= 1 (blocked by compute-pod-guardrails)", v)
			}
		}
		out[k] = v
	}
	if scratch != "" {
		if _, exists := out["SCRATCH_DIR"]; !exists {
			out["SCRATCH_DIR"] = scratchMount
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func buildScratchVolume(scratch, scratchMount string) ([]Volume, []VolumeMount, error) {
	if strings.TrimSpace(scratch) == "" {
		return nil, nil, nil
	}
	if _, err := ParseMemoryBytes(scratch); err != nil {
		return nil, nil, fmt.Errorf("invalid --scratch %q: %w", scratch, err)
	}
	mount := strings.TrimSpace(scratchMount)
	if mount == "" {
		mount = DefaultScratchMount
	}
	if !strings.HasPrefix(mount, "/") {
		return nil, nil, fmt.Errorf("--scratch-mount %q must be an absolute path", mount)
	}
	vols := []Volume{
		{
			Name: "scratch",
			Ephemeral: &EphemeralVolumeSource{
				VolumeClaimTemplate: &PersistentVolumeClaimTemplate{
					Spec: PersistentVolumeClaimSpec{
						AccessModes:      []string{"ReadWriteOnce"},
						StorageClassName: ScratchStorageClassName,
						Resources: ResourceRequirements{
							Requests: map[string]string{"storage": strings.TrimSpace(scratch)},
						},
					},
				},
			},
		},
	}
	mounts := []VolumeMount{
		{Name: "scratch", MountPath: mount},
	}
	return vols, mounts, nil
}

func buildMetadata(kind, pool, queue string, vlan25 bool, owner, why string) (map[string]string, map[string]string, error) {
	labels := map[string]string{
		LabelManagedBy:  "rig",
		LabelKind:       kind,
		LabelPool:       pool,
		LabelKueueQueue: queue,
	}
	if vlan25 {
		labels[LabelVLAN25] = "true"
	}
	if strings.TrimSpace(owner) != "" {
		if err := validateDNSLabel("owner", owner); err != nil {
			return nil, nil, err
		}
		labels[LabelOwner] = owner
	}
	var annotations map[string]string
	if strings.TrimSpace(why) != "" {
		annotations = map[string]string{
			AnnotationWhy: strings.TrimSpace(why),
		}
	}
	return labels, annotations, nil
}

func buildPlacement(pool string) (map[string]string, []Toleration) {
	switch pool {
	case PoolSpark:
		return map[string]string{
			"nvidia.com/gpu.present": "true",
		}, []Toleration{
			{
				Key:      "nvidia.com/gpu",
				Operator: "Exists",
				Effect:   "NoSchedule",
			},
		}
	case PoolCore:
		return map[string]string{
			"kubernetes.io/arch": "amd64",
		}, nil
	default:
		return nil, nil
	}
}

func parseDeadlineSeconds(flagName, raw string) (int64, error) {
	d, err := ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", flagName, raw, err)
	}
	sec := int64(d.Seconds())
	if sec < 1 {
		return 0, fmt.Errorf("%s %q must be at least 1s", flagName, raw)
	}
	return sec, nil
}

func parseTTLSeconds(flagName, raw string) (int32, error) {
	d, err := ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", flagName, raw, err)
	}
	sec := int64(d.Seconds())
	if sec < 0 || sec > 2147483647 {
		return 0, fmt.Errorf("%s %q out of range", flagName, raw)
	}
	return int32(sec), nil
}

func resolveWorkloadName(explicit, prefix, hint string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		if err := validateDNSLabel("name", explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	slug := slugFromImage(hint)
	suffix := NameSuffixFn()
	base := prefix
	if slug != "" {
		base = prefix + "-" + slug
	}
	maxBase := 63 - 1 - len(suffix)
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-")
	}
	return base + "-" + suffix, nil
}

func slugFromImage(ref string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "@"); idx >= 0 {
		s = s[:idx]
	}
	s = path.Base(s)
	if idx := strings.Index(s, ":"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.ToLower(s)
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 20 {
		slug = strings.TrimRight(slug[:20], "-")
	}
	return slug
}

// ValidateDNSLabel enforces strict RFC 1123 DNS label syntax (lowercase
// alphanumeric and '-', max 63 chars, never starting or ending with '-').
func ValidateDNSLabel(field, val string) error {
	if !dnsLabelRe.MatchString(val) {
		return fmt.Errorf("invalid %s %q: must be a lowercase DNS-1123 label (a-z, 0-9, '-', max 63 chars)", field, val)
	}
	return nil
}

func validateDNSLabel(field, val string) error {
	return ValidateDNSLabel(field, val)
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
