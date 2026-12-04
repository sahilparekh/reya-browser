//go:build unix && !linux && !darwin

package launcher

import (
	"errors"
	"syscall"
)

const lockThreadForChild = false

func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// waitExited is not available here; the process is then marked exited only
// once it has been reaped.
func waitExited(int) error { return errors.ErrUnsupported }
