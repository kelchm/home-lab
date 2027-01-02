//go:build !linux

package guard

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
	"github.com/kelchm/home-lab/tools/spark-memguard/internal/procscan"
)

// ApplyMlock reports unsupported on non-Linux hosts (used for local dev/tests).
func ApplyMlock(enabled bool) (bool, error) {
	if !enabled {
		return false, nil
	}
	return false, errors.New("mlockall is only supported on Linux")
}

// applyRealtimeOnPinnedThread reports unsupported on non-Linux hosts.
func applyRealtimeOnPinnedThread(_ int) (bool, error) {
	return false, errors.New("SCHED_FIFO is only supported on Linux")
}

// OSSignaller sends POSIX signals to PIDs after verifying pod membership.
type OSSignaller struct {
	ProcRoot string
}

// Send verifies pod membership and delivers SIGTERM or SIGKILL to pid.
// ESRCH (already exited) is treated as nil.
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
	if expectedPodUID != "" || s.ProcRoot != "" {
		if err := procscan.VerifyPIDForSignal(s.ProcRoot, pid, expectedPodUID); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}
	}
	err := syscall.Kill(pid, sysSig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
