package procscan

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

const (
	// MaxPauseRSSBytes is the maximum resident set size for a genuine pause
	// sandbox or containerd shim process (32 MiB). A workload that renames its
	// argv[0]/comm to "pause" while holding real RAM cannot spoof exemption.
	MaxPauseRSSBytes uint64 = 32 << 20
)

var (
	// ErrPIDCgroupMismatch indicates the PID no longer belongs to the expected pod UID.
	ErrPIDCgroupMismatch = errors.New("pid cgroup pod UID mismatch")
	// ErrPIDIsPauseSandbox indicates the PID is a pause sandbox or containerd shim.
	ErrPIDIsPauseSandbox = errors.New("pid is a pause sandbox or shim")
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

// ReadKubepodsWorkingSet reads only the top-level kubepods cgroup WorkingSet
// (2 files, no /proc walk) so idle ticks keep the rolling baseline cheap.
func (s *Scanner) ReadKubepodsWorkingSet() (uint64, error) {
	if s.CgroupRoot == "" {
		return 0, os.ErrNotExist
	}
	ws, _, _, err := ReadCgroupWorkingSet(s.CgroupRoot)
	return ws, err
}

// Scan reads /proc/<pid>/cgroup, /proc/<pid>/cmdline, /proc/<pid>/comm,
// /proc/<pid>/status, /proc/<pid>/fd, and pod cgroup memory.current + memory.stat files.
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

		// Require comm, cmdline, and status reads to succeed without error;
		// skipping on ambiguous read errors prevents misclassifying a pause
		// sandbox or exiting process as a killable workload container.
		cmdline, err := os.ReadFile(filepath.Join(pidDir, "cmdline"))
		if err != nil {
			continue
		}
		commBytes, err := os.ReadFile(filepath.Join(pidDir, "comm"))
		if err != nil {
			continue
		}
		rssBytes, rssKnown, err := ReadProcessRSSBytes(filepath.Join(pidDir, "status"))
		if err != nil {
			continue
		}

		hasGPU := hasGPUFD(filepath.Join(pidDir, "fd"))
		exeTarget, _ := os.Readlink(filepath.Join(pidDir, "exe"))

		pod := s.ensurePod(res, uid)
		if IsPauseProcess(cmdline, string(commBytes), exeTarget, hasGPU, rssBytes, rssKnown) {
			pod.PausePIDs = append(pod.PausePIDs, pid)
			continue
		}

		pod.ContainerPIDs = append(pod.ContainerPIDs, pid)

		if hasGPU {
			pod.HasGPU = true
			pod.GPUDevicePIDs = append(pod.GPUDevicePIDs, pid)
		}
	}
}

// VerifyPIDForSignal re-verifies that pid still belongs to expectedPodUID,
// that its comm/cmdline/status files are readable without ambiguous errors,
// and that it is not a pause sandbox or containerd shim. Callers on Linux
// invoke this while holding an open pidfd to eliminate PID reuse races.
func VerifyPIDForSignal(procRoot string, pid int, expectedPodUID string) error {
	if procRoot == "" {
		procRoot = "/proc"
	}
	pidDir := filepath.Join(procRoot, strconv.Itoa(pid))

	cgroupBytes, err := os.ReadFile(filepath.Join(pidDir, "cgroup"))
	if err != nil {
		if isProcessGoneErr(err) {
			return syscall.ESRCH
		}
		return fmt.Errorf("read cgroup for pid %d: %w", pid, err)
	}
	if expectedPodUID != "" {
		uid, ok := ExtractPodUID(string(cgroupBytes))
		if !ok || uid != expectedPodUID {
			return fmt.Errorf("%w: pid %d has pod UID %q, want %q", ErrPIDCgroupMismatch, pid, uid, expectedPodUID)
		}
	}

	cmdline, err := os.ReadFile(filepath.Join(pidDir, "cmdline"))
	if err != nil {
		if isProcessGoneErr(err) {
			return syscall.ESRCH
		}
		return fmt.Errorf("read cmdline for pid %d: %w", pid, err)
	}
	commBytes, err := os.ReadFile(filepath.Join(pidDir, "comm"))
	if err != nil {
		if isProcessGoneErr(err) {
			return syscall.ESRCH
		}
		return fmt.Errorf("read comm for pid %d: %w", pid, err)
	}
	rssBytes, rssKnown, err := ReadProcessRSSBytes(filepath.Join(pidDir, "status"))
	if err != nil {
		if isProcessGoneErr(err) {
			return syscall.ESRCH
		}
		return fmt.Errorf("read status for pid %d: %w", pid, err)
	}

	hasGPU := hasGPUFD(filepath.Join(pidDir, "fd"))
	exeTarget, _ := os.Readlink(filepath.Join(pidDir, "exe"))
	if IsPauseProcess(cmdline, string(commBytes), exeTarget, hasGPU, rssBytes, rssKnown) {
		return fmt.Errorf("%w: pid %d", ErrPIDIsPauseSandbox, pid)
	}
	return nil
}

func isProcessGoneErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// ReadProcessRSSBytes parses VmRSS from a /proc/<pid>/status file into bytes.
func ReadProcessRSSBytes(statusPath string) (rssBytes uint64, known bool, err error) {
	raw, err := os.ReadFile(statusPath)
	if err != nil {
		return 0, false, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false, nil
		}
		kib, parseErr := strconv.ParseUint(fields[1], 10, 64)
		if parseErr != nil {
			return 0, false, nil
		}
		return kib * 1024, true, nil
	}
	return 0, false, nil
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

// IsPauseProcess identifies genuine Kubernetes pod sandbox pause containers
// and containerd shims while preventing rogue GPU/RAM workloads from exempting
// themselves by spoofing argv[0] or comm.
func IsPauseProcess(cmdline []byte, comm string, exeTarget string, hasGPU bool, rssBytes uint64, rssKnown bool) bool {
	if hasGPU || !rssKnown || rssBytes >= MaxPauseRSSBytes {
		return false
	}

	c := strings.TrimSpace(comm)
	argv0 := extractArgv0(cmdline)
	if argv0 == "" {
		return false
	}

	exeBase := ""
	if exeTarget != "" {
		cleanExe := strings.TrimSuffix(strings.TrimSpace(exeTarget), " (deleted)")
		exeBase = filepath.Base(cleanExe)
	}

	if c == "pause" {
		if argv0 != "/pause" && !(strings.HasPrefix(argv0, "/") && filepath.Base(argv0) == "pause") {
			return false
		}
		if exeBase != "" && exeBase != "pause" {
			return false
		}
		return true
	}

	if strings.HasPrefix(c, "containerd-shim") {
		if !strings.HasPrefix(filepath.Base(argv0), "containerd-shim") {
			return false
		}
		if exeBase != "" && !strings.HasPrefix(exeBase, "containerd-shim") {
			return false
		}
		return true
	}

	return false
}

func extractArgv0(cmdline []byte) string {
	if len(cmdline) == 0 {
		return ""
	}
	argv0 := cmdline
	if idx := bytes.IndexByte(cmdline, 0); idx >= 0 {
		argv0 = cmdline[:idx]
	}
	return strings.TrimSpace(string(argv0))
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
