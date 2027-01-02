package procscan

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
)

func TestExtractPodUID(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantUID string
		wantOK  bool
	}{
		{
			name:    "cgroupfs burstable",
			content: "0::/kubepods/burstable/pod11111111-2222-3333-4444-555555555555/abc123\n",
			wantUID: "11111111-2222-3333-4444-555555555555",
			wantOK:  true,
		},
		{
			name:    "cgroupfs guaranteed",
			content: "0::/kubepods/podaaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee/def456\n",
			wantUID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			wantOK:  true,
		},
		{
			name:    "systemd slice normalizes underscores",
			content: "0::/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod12345678_9abc_def0_1234_56789abcdef0.slice/cri-containerd-foo.scope\n",
			wantUID: "12345678-9abc-def0-1234-56789abcdef0",
			wantOK:  true,
		},
		{
			name:    "ignores podruntime",
			content: "0::/podruntime/containerd\n",
			wantUID: "",
			wantOK:  false,
		},
		{
			name:    "ignores system slice",
			content: "0::/system.slice/kubelet.service\n",
			wantUID: "",
			wantOK:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uid, ok := ExtractPodUID(tc.content)
			if ok != tc.wantOK || uid != tc.wantUID {
				t.Fatalf("ExtractPodUID = (%q, %v), want (%q, %v)", uid, ok, tc.wantUID, tc.wantOK)
			}
		})
	}
}

func TestIsGPUDeviceTarget(t *testing.T) {
	positives := []string{
		"/dev/nvidia0",
		"/dev/nvidia1",
		"/dev/nvidia-uvm",
		"/dev/nvidia-uvm (deleted)",
		"/dev/nvidia0 (deleted)",
	}
	for _, target := range positives {
		if !IsGPUDeviceTarget(target) {
			t.Errorf("IsGPUDeviceTarget(%q) = false, want true", target)
		}
	}

	negatives := []string{
		"/dev/null",
		"/dev/nvidiactl",
		"/dev/nvidia-modeset",
		"/dev/dri/renderD128",
		"socket:[12345]",
	}
	for _, target := range negatives {
		if IsGPUDeviceTarget(target) {
			t.Errorf("IsGPUDeviceTarget(%q) = true, want false", target)
		}
	}
}

func TestIsPauseProcessAntiSpoofing(t *testing.T) {
	const tinyRSS = 512 << 10 // 512 KiB
	const bigRSS = 64 << 20   // 64 MiB

	// Genuine pause sandbox.
	if !IsPauseProcess([]byte("/pause\x00"), "pause\n", "/pause", false, tinyRSS, true) {
		t.Error("expected genuine /pause sandbox to be identified as pause process")
	}
	// Genuine containerd shim.
	if !IsPauseProcess([]byte("/usr/bin/containerd-shim-runc-v2\x00"), "containerd-shim-runc-v2\n", "/usr/bin/containerd-shim-runc-v2", false, 8<<20, true) {
		t.Error("expected genuine containerd-shim-runc-v2 to be excluded")
	}
	// Spoofed argv[0] with real comm != pause.
	if IsPauseProcess([]byte("/pause\x00"), "python3\n", "", false, tinyRSS, true) {
		t.Error("rogue workload spoofing argv[0]=/pause with comm=python3 must NOT be treated as pause")
	}
	// Spoofed argv[0] + comm while holding GPU FD.
	if IsPauseProcess([]byte("/pause\x00"), "pause\n", "", true, tinyRSS, true) {
		t.Error("rogue GPU workload spoofing /pause must NOT be treated as pause")
	}
	// Spoofed argv[0] + comm with RSS >= 32 MiB.
	if IsPauseProcess([]byte("/pause\x00"), "pause\n", "", false, bigRSS, true) {
		t.Error("rogue RAM workload spoofing /pause with 64 MiB RSS must NOT be treated as pause")
	}
	// Spoofed argv[0] + comm + tiny RSS, but /proc/<pid>/exe points to python3.
	if IsPauseProcess([]byte("/pause\x00"), "pause\n", "/usr/bin/python3", false, tinyRSS, true) {
		t.Error("rogue workload with exe=/usr/bin/python3 must NOT be treated as pause")
	}
	// Missing/unknown RSS must not blindly exempt.
	if IsPauseProcess([]byte("/pause\x00"), "pause\n", "", false, 0, false) {
		t.Error("process with unknown RSS must NOT be exempted as pause")
	}
	// Normal workload.
	if IsPauseProcess([]byte("/usr/bin/python3\x00train.py\x00"), "python3\n", "/usr/bin/python3", false, bigRSS, true) {
		t.Error("did not expect python3 workload to be identified as pause process")
	}
}

func TestScannerDetectsGPUHoldersPauseExclusionSpoofingAndReadErrors(t *testing.T) {
	procRoot := t.TempDir()
	cgRoot := t.TempDir()

	gpuUID := "11111111-1111-1111-1111-111111111111"
	cpuUID := "22222222-2222-2222-2222-222222222222"

	writeCgroup := func(rel string, current, inactiveFile uint64) {
		dir := filepath.Join(cgRoot, rel)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte(strconv.FormatUint(current, 10)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stat := "anon 1000\nfile 2000\ninactive_file " + strconv.FormatUint(inactiveFile, 10) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeCgroup(filepath.Join("burstable", "pod"+gpuUID), 500<<20, 200<<20) // WorkingSet = 300 MiB
	writeCgroup(filepath.Join("burstable", "pod"+cpuUID), 10<<30, 2<<30)    // WorkingSet = 8 GiB

	makeProc := func(pid int, cgroup, cmdline, comm string, rssKiB uint64, fdTargets []string) {
		pdir := filepath.Join(procRoot, strconv.Itoa(pid))
		fdDir := filepath.Join(pdir, "fd")
		if err := os.MkdirAll(fdDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cgroup"), []byte(cgroup), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(cmdline), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "comm"), []byte(comm), 0o600); err != nil {
			t.Fatal(err)
		}
		status := fmt.Sprintf("Name:\t%sState:\tS (sleeping)\nVmRSS:\t%d kB\n", comm, rssKiB)
		if err := os.WriteFile(filepath.Join(pdir, "status"), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
		for i, target := range fdTargets {
			if err := os.Symlink(target, filepath.Join(fdDir, strconv.Itoa(i))); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Genuine pause container + GPU workload container + rogue GPU spoofer in gpuUID.
	makeProc(1001, "0::/kubepods/burstable/pod"+gpuUID+"/sandbox\n", "/pause\x00", "pause\n", 512, nil)
	makeProc(1002, "0::/kubepods/burstable/pod"+gpuUID+"/app\n", "/usr/bin/python3\x00cuda.py\x00", "python3\n", 262144, []string{"/dev/null", "/dev/nvidia-uvm"})
	makeProc(1003, "0::/kubepods/burstable/pod"+gpuUID+"/spoof\n", "/pause\x00", "pause\n", 512, []string{"/dev/nvidia0"})

	// Pause container + CPU build container + PID missing comm (must be skipped).
	makeProc(2001, "0::/kubepods/burstable/pod"+cpuUID+"/sandbox\n", "/pause\x00", "pause\n", 512, nil)
	makeProc(2002, "0::/kubepods/burstable/pod"+cpuUID+"/build\n", "/usr/bin/clang++\x00", "clang++\n", 1048576, []string{"/dev/null"})
	makeProc(2003, "0::/kubepods/burstable/pod"+cpuUID+"/broken\n", "/pause\x00", "pause\n", 512, nil)
	if err := os.Remove(filepath.Join(procRoot, "2003", "comm")); err != nil {
		t.Fatal(err)
	}

	scanner := NewScanner(procRoot, cgRoot, 99999)
	res := scanner.Scan()

	gpuPod := res.Pods[gpuUID]
	if gpuPod == nil {
		t.Fatalf("missing gpu pod %s", gpuUID)
	}
	if !gpuPod.HasGPU {
		t.Error("expected gpuPod.HasGPU = true")
	}
	if !reflect.DeepEqual(gpuPod.ContainerPIDs, []int{1002, 1003}) {
		t.Errorf("gpuPod.ContainerPIDs = %v, want [1002 1003]", gpuPod.ContainerPIDs)
	}
	if !reflect.DeepEqual(gpuPod.PausePIDs, []int{1001}) {
		t.Errorf("gpuPod.PausePIDs = %v, want [1001]", gpuPod.PausePIDs)
	}
	if gpuPod.WorkingSetBytes != 300<<20 {
		t.Errorf("gpuPod.WorkingSetBytes = %d, want %d", gpuPod.WorkingSetBytes, 300<<20)
	}

	cpuPod := res.Pods[cpuUID]
	if cpuPod == nil {
		t.Fatalf("missing cpu pod %s", cpuUID)
	}
	if cpuPod.HasGPU {
		t.Error("expected cpuPod.HasGPU = false")
	}
	// PID 2003 had unreadable comm and MUST be skipped, not placed in ContainerPIDs.
	if !reflect.DeepEqual(cpuPod.ContainerPIDs, []int{2002}) {
		t.Errorf("cpuPod.ContainerPIDs = %v, want [2002]", cpuPod.ContainerPIDs)
	}
	if cpuPod.WorkingSetBytes != 8<<30 {
		t.Errorf("cpuPod.WorkingSetBytes = %d, want %d", cpuPod.WorkingSetBytes, 8<<30)
	}

	wantTotalWS := uint64(300<<20) + uint64(8<<30)
	if res.TotalKubepodsWorkingSet != wantTotalWS {
		t.Errorf("TotalKubepodsWorkingSet = %d, want %d", res.TotalKubepodsWorkingSet, wantTotalWS)
	}
}

func TestVerifyPIDForSignalDetectsPIDReuseAndPauseSandbox(t *testing.T) {
	procRoot := t.TempDir()
	wantUID := "11111111-1111-1111-1111-111111111111"
	otherUID := "99999999-9999-9999-9999-999999999999"

	writeProc := func(pid int, uid, cmdline, comm string, rssKiB uint64) {
		pdir := filepath.Join(procRoot, strconv.Itoa(pid))
		if err := os.MkdirAll(filepath.Join(pdir, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cgroup"), []byte("0::/kubepods/burstable/pod"+uid+"/c\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(cmdline), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "comm"), []byte(comm), 0o600); err != nil {
			t.Fatal(err)
		}
		status := fmt.Sprintf("Name:\t%sVmRSS:\t%d kB\n", comm, rssKiB)
		if err := os.WriteFile(filepath.Join(pdir, "status"), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeProc(4001, wantUID, "/usr/bin/worker\x00", "worker\n", 524288)
	writeProc(4002, otherUID, "/usr/bin/glm\x00", "glm\n", 524288)
	writeProc(4003, wantUID, "/pause\x00", "pause\n", 512)

	if err := VerifyPIDForSignal(procRoot, 4001, wantUID); err != nil {
		t.Fatalf("expected matching workload PID to pass verification, got %v", err)
	}
	if err := VerifyPIDForSignal(procRoot, 4002, wantUID); !errors.Is(err, ErrPIDCgroupMismatch) {
		t.Fatalf("expected ErrPIDCgroupMismatch for reused PID, got %v", err)
	}
	if err := VerifyPIDForSignal(procRoot, 4003, wantUID); !errors.Is(err, ErrPIDIsPauseSandbox) {
		t.Fatalf("expected ErrPIDIsPauseSandbox for pause PID, got %v", err)
	}
}
