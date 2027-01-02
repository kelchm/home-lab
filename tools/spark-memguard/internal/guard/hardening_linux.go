//go:build linux

package guard

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/policy"
)

const (
	schedFIFO        = 1
	schedResetOnFork = 0x40000000
)

type schedParam struct {
	Priority int32
}

// HardeningResult reports the outcome of best-effort process hardening.
type HardeningResult struct {
	MlockApplied    bool
	MlockErr        error
	RealtimeApplied bool
	RealtimeErr     error
}

// ApplyHardening applies optional mlockall and best-effort SCHED_FIFO priority
// so spark-memguard cannot be paged out or starved during memory pressure.
func ApplyHardening(mlock bool, realtime bool, schedPriority int) HardeningResult {
	var res HardeningResult

	if mlock {
		if err := syscall.Mlockall(syscall.MCL_CURRENT | syscall.MCL_FUTURE); err != nil {
			res.MlockErr = err
		} else {
			res.MlockApplied = true
		}
	}

	if realtime {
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
			res.RealtimeErr = errno
		} else {
			res.RealtimeApplied = true
		}
	}

	return res
}

// OSSignaller sends real POSIX signals to container PIDs.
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
