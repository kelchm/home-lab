//go:build linux

package guard

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/procscan"
)

const (
	schedFIFO        = 1
	schedResetOnFork = 0x40000000

	// Linux unified syscall numbers (identical on linux/amd64 and linux/arm64).
	sysPidfdSendSignal = 424
	sysPidfdOpen       = 434
)

type schedParam struct {
	Priority int32
}

// ApplyMlock locks currently mapped pages in RAM using mlockall(MCL_CURRENT).
// MCL_FUTURE is intentionally omitted because locking future Go heap/stack
// reservations inflates RSS and can trigger OOMKill under a 128Mi limit.
func ApplyMlock(enabled bool) (bool, error) {
	if !enabled {
		return false, nil
	}
	if err := syscall.Mlockall(syscall.MCL_CURRENT); err != nil {
		return false, err
	}
	return true, nil
}

// applyRealtimeOnPinnedThread applies best-effort SCHED_FIFO priority to the
// calling OS thread. Callers MUST pin the goroutine with runtime.LockOSThread()
// before invoking this function so SCHED_FIFO governs the guard loop thread.
func applyRealtimeOnPinnedThread(schedPriority int) (bool, error) {
	if schedPriority < 1 {
		schedPriority = 1
	}
	if schedPriority > 99 {
		schedPriority = 99
	}
	param := schedParam{Priority: int32(schedPriority)}
	_, _, errno := syscall.Syscall(
		syscall.SYS_SCHED_SETSCHEDULER,
		0,
		uintptr(schedFIFO|schedResetOnFork),
		uintptr(unsafe.Pointer(&param)),
	)
	if errno != 0 {
		return false, errno
	}
	return true, nil
}

// OSSignaller delivers POSIX signals to container PIDs using pidfd_open,
// cgroup re-verification while the pidfd pins the process, and pidfd_send_signal.
type OSSignaller struct {
	ProcRoot string
}

// Send delivers SIGTERM or SIGKILL to pid only after opening a pidfd and
// verifying /proc/<pid>/cgroup still belongs to expectedPodUID and is not a
// pause sandbox. ESRCH (already exited) is treated as nil.
func (s OSSignaller) Send(pid int, expectedPodUID string, sig policy.Signal) error {
	var sysSig syscall.Signal
	switch sig {
	case policy.SignalTerm:
		sysSig = syscall.SIGTERM
	case policy.SignalKill:
		sysSig = syscall.SIGKILL
	default:
		return fmt.Errorf("unsupported signal %q", sig)
	}

	pidfd, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if errno != 0 {
		if errno == syscall.ESRCH {
			return nil
		}
		return fmt.Errorf("pidfd_open(%d): %w", pid, errno)
	}
	defer func() {
		_ = syscall.Close(int(pidfd))
	}()

	// Re-verify cgroup membership, comm/cmdline readability, and pause-sandbox
	// exclusion while pidfd pins this exact kernel process instance.
	if err := procscan.VerifyPIDForSignal(s.ProcRoot, pid, expectedPodUID); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}

	_, _, errno = syscall.Syscall6(sysPidfdSendSignal, pidfd, uintptr(sysSig), 0, 0, 0, 0)
	if errno != 0 {
		if errno == syscall.ESRCH {
			return nil
		}
		return fmt.Errorf("pidfd_send_signal(%d, %s): %w", pid, sig, errno)
	}
	return nil
}
