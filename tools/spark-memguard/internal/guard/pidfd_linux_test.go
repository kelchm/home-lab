//go:build linux

package guard

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/procscan"
)

func TestOSSignallerPidfdVerifiesCgroupBeforeSignalling(t *testing.T) {
	// Spawn a harmless sleep child process we own.
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Skipf("unable to spawn /bin/sleep: %v", err)
	}
	pid := cmd.Process.Pid
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	procRoot := t.TempDir()
	pidDir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(pidDir, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}

	wantUID := "11111111-2222-3333-4444-555555555555"
	otherUID := "99999999-8888-7777-6666-555555555555"

	writeProcMeta := func(uid string) {
		if err := os.WriteFile(filepath.Join(pidDir, "cgroup"), []byte("0::/kubepods/burstable/pod"+uid+"/c\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pidDir, "cmdline"), []byte("/bin/sleep\x0030\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pidDir, "comm"), []byte("sleep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pidDir, "status"), []byte(fmt.Sprintf("Name:\tsleep\nVmRSS:\t%d kB\n", 1024)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	signaller := OSSignaller{ProcRoot: procRoot}

	// Mismatched cgroup pod UID (simulating PID reuse) MUST abort before signaling!
	writeProcMeta(otherUID)
	if err := signaller.Send(pid, wantUID, policy.SignalKill); !errors.Is(err, procscan.ErrPIDCgroupMismatch) {
		t.Fatalf("expected ErrPIDCgroupMismatch on reused PID, got %v", err)
	}

	// Matching pod UID delivers SIGKILL cleanly via pidfd_open + pidfd_send_signal.
	writeProcMeta(wantUID)
	if err := signaller.Send(pid, wantUID, policy.SignalKill); err != nil {
		t.Fatalf("OSSignaller.Send failed on matching PID %d: %v", pid, err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected child process to be terminated by SIGKILL via pidfd_send_signal")
	}
}
