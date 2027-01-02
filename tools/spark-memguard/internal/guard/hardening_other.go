//go:build !linux

package guard

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
)

// HardeningResult reports the outcome of best-effort process hardening.
type HardeningResult struct {
	MlockApplied    bool
	MlockErr        error
	RealtimeApplied bool
	RealtimeErr     error
}

// ApplyHardening reports unsupported on non-Linux hosts (used for local dev/tests).
func ApplyHardening(mlock bool, realtime bool, _ int) HardeningResult {
	var res HardeningResult
	if mlock {
		res.MlockErr = errors.New("mlockall is only supported on Linux")
	}
	if realtime {
		res.RealtimeErr = errors.New("SCHED_FIFO is only supported on Linux")
	}
	return res
}

// OSSignaller sends POSIX signals to PIDs.
type OSSignaller struct{}

// Send delivers SIGTERM or SIGKILL to pid. ESRCH (already exited) is treated as nil.
func (OSSignaller) Send(pid int, sig policy.Signal) error {
	var sysSig syscall.Signal
	switch sig {
	case policy.SignalTerm:
		sysSig = syscall.SIGTERM
	case policy.SignalKill:
		sysSig = syscall.SIGKILL
	default:
		return fmt.Errorf("unsupported signal %q", sig)
	}
	err := syscall.Kill(pid, sysSig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
