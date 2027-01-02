package procscan

import (
	"bufio"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// PodProcessState aggregates process, GPU-holder, and cgroup WorkingSet data
// observed locally on the node for a single pod UID.
type PodProcessState struct {
	UID                string
	ContainerPIDs      []int
	PausePIDs          []int
	GPUDevicePIDs      []int
	HasGPU             bool
	WorkingSetBytes    uint64
	MemoryCurrentBytes uint64
	InactiveFileBytes  uint64
}

// ScanResult is the local process and cgroup snapshot for a tick.
type ScanResult struct {
	Pods                    map[string]*PodProcessState
	TotalKubepodsWorkingSet uint64
}

// Scanner inspects procfs and cgroup v2 files without spawning external commands.
type Scanner struct {
	ProcRoot   string
	CgroupRoot string
	SelfPID    int
}

// NewScanner creates a Scanner with defaults for standard Linux mounts.
func NewScanner(procRoot, cgroupRoot string, selfPID int) *Scanner {
	if procRoot == "" {
		procRoot = "/proc"
	}
	if cgroupRoot == "" {
		cgroupRoot = "/sys/fs/cgroup/kubepods"
	}
	if selfPID == 0 {
		selfPID = os.Getpid()
	}
	return &Scanner{
		ProcRoot:   procRoot,
		CgroupRoot: cgroupRoot,
		SelfPID:    selfPID,
	}
}

// Scan reads /proc/<pid>/cgroup, /proc/<pid>/cmdline, /proc/<pid>/comm,
// /proc/<pid>/fd, and pod cgroup memory.current + memory.stat files.
func (s *Scanner) Scan() ScanResult {
	res := ScanResult{
		Pods: make(map[string]*PodProcessState),
	}

	s.scanCgroups(&res)
	s.scanProc(&res)

	for _, pod := range res.Pods {
		sort.Ints(pod.ContainerPIDs)
		sort.Ints(pod.PausePIDs)
		sort.Ints(pod.GPUDevicePIDs)
	}

	return res
}

func (s *Scanner) ensurePod(res *ScanResult, uid string) *PodProcessState {
	pod, ok := res.Pods[uid]
	if !ok {
		pod = &PodProcessState{UID: uid}
		res.Pods[uid] = pod
	}
	return pod
}

func (s *Scanner) scanCgroups(res *ScanResult) {
	if s.CgroupRoot == "" {
		return
	}

	rootWS, _, _, rootErr := ReadCgroupWorkingSet(s.CgroupRoot)

	var sumPodWS uint64
	_ = filepath.WalkDir(s.CgroupRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if path == s.CgroupRoot {
			return nil
		}

		name := d.Name()
		uid, ok := extractPodUIDFromSegment(name)
		if !ok {
			return nil
		}

		ws, current, inactiveFile, readErr := ReadCgroupWorkingSet(path)
		if readErr == nil {
			pod := s.ensurePod(res, uid)
			pod.WorkingSetBytes = ws
			pod.MemoryCurrentBytes = current
			pod.InactiveFileBytes = inactiveFile
			sumPodWS += ws
		}
		// Pod cgroup found; do not descend into individual container child cgroups
		// since pod memory.current already aggregates all containers in the pod.
		return filepath.SkipDir
	})

	if rootErr == nil {
		res.TotalKubepodsWorkingSet = rootWS
	} else {
		res.TotalKubepodsWorkingSet = sumPodWS
	}
}

func (s *Scanner) scanProc(res *ScanResult) {
	entries, err := os.ReadDir(s.ProcRoot)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == s.SelfPID {
			continue
		}

		pidDir := filepath.Join(s.ProcRoot, entry.Name())
		cgroupBytes, err := os.ReadFile(filepath.Join(pidDir, "cgroup"))
		if err != nil {
			continue
		}
		uid, ok := ExtractPodUID(string(cgroupBytes))
		if !ok {
			continue
		}

		pod := s.ensurePod(res, uid)
		cmdline, _ := os.ReadFile(filepath.Join(pidDir, "cmdline"))
		commBytes, _ := os.ReadFile(filepath.Join(pidDir, "comm"))
		if IsPauseProcess(cmdline, string(commBytes)) {
			pod.PausePIDs = append(pod.PausePIDs, pid)
			continue
		}

		pod.ContainerPIDs = append(pod.ContainerPIDs, pid)

		if hasGPUFD(filepath.Join(pidDir, "fd")) {
			pod.HasGPU = true
			pod.GPUDevicePIDs = append(pod.GPUDevicePIDs, pid)
		}
	}
}

// ExtractPodUID parses /proc/<pid>/cgroup content and returns the normalized
// Kubernetes pod UID (hyphenated) if the process belongs to a kubepods pod cgroup.
func ExtractPodUID(cgroupContent string) (string, bool) {
	scanner := bufio.NewScanner(strings.NewReader(cgroupContent))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		// Format: hierarchy-ID:controller-list:cgroup-path
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		cgPath := parts[2]
		for _, seg := range strings.Split(cgPath, "/") {
			if uid, ok := extractPodUIDFromSegment(seg); ok {
				return uid, true
			}
		}
	}
	return "", false
}

func extractPodUIDFromSegment(seg string) (string, bool) {
	if seg == "" || strings.HasPrefix(seg, "podruntime") {
		return "", false
	}

	// cgroupfs format: pod<uid>
	if strings.HasPrefix(seg, "pod") && !strings.HasSuffix(seg, ".slice") {
		uid := strings.TrimPrefix(seg, "pod")
		if len(uid) >= 8 {
			return uid, true
		}
		return "", false
	}

	// systemd slice format: kubepods-burstable-pod<uid_underscores>.slice
	// or kubepods-pod<uid_underscores>.slice
	if strings.HasSuffix(seg, ".slice") {
		trimmed := strings.TrimSuffix(seg, ".slice")
		idx := strings.Index(trimmed, "-pod")
		if idx >= 0 {
			raw := trimmed[idx+4:]
			if len(raw) >= 8 && !strings.HasPrefix(raw, "runtime") {
				return strings.ReplaceAll(raw, "_", "-"), true
			}
		}
	}

	return "", false
}

// IsPauseProcess identifies Kubernetes pod sandbox pause containers and
// containerd shims so spark-memguard never signals them (avoiding orphaned shims).
func IsPauseProcess(cmdline []byte, comm string) bool {
	c := strings.TrimSpace(comm)
	if c == "pause" || strings.HasPrefix(c, "containerd-shim") {
		return true
	}
	if len(cmdline) == 0 {
		return false
	}
	argv0 := cmdline
	if idx := bytes.IndexByte(cmdline, 0); idx >= 0 {
		argv0 = cmdline[:idx]
	}
	base := filepath.Base(strings.TrimSpace(string(argv0)))
	return base == "pause" || strings.HasPrefix(base, "containerd-shim")
}

// IsGPUDeviceTarget returns true if a /proc/<pid>/fd symlink target points to
// an active NVIDIA compute GPU or UVM device (/dev/nvidia0, /dev/nvidia-uvm).
func IsGPUDeviceTarget(target string) bool {
	clean := strings.TrimSuffix(strings.TrimSpace(target), " (deleted)")
	if clean == "/dev/nvidia-uvm" || clean == "/dev/nvidia-uvm-tools" {
		return true
	}
	if strings.HasPrefix(clean, "/dev/nvidia") {
		suffix := strings.TrimPrefix(clean, "/dev/nvidia")
		if suffix == "" {
			return false
		}
		for i := 0; i < len(suffix); i++ {
			if suffix[i] < '0' || suffix[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func hasGPUFD(fdDir string) bool {
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
		if err != nil {
			continue
		}
		if IsGPUDeviceTarget(target) {
			return true
		}
	}
	return false
}

// ReadCgroupWorkingSet computes WorkingSet = max(0, memory.current - inactive_file)
// for a cgroup v2 directory.
func ReadCgroupWorkingSet(dir string) (workingSet, current, inactiveFile uint64, err error) {
	curBytes, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, 0, 0, err
	}
	current, err = strconv.ParseUint(strings.TrimSpace(string(curBytes)), 10, 64)
	if err != nil {
		return 0, 0, 0, err
	}

	statBytes, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err == nil {
		scanner := bufio.NewScanner(bytes.NewReader(statBytes))
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) == 2 && fields[0] == "inactive_file" {
				if v, parseErr := strconv.ParseUint(fields[1], 10, 64); parseErr == nil {
					inactiveFile = v
				}
				break
			}
		}
	}

	if current > inactiveFile {
		workingSet = current - inactiveFile
	}
	return workingSet, current, inactiveFile, nil
}
