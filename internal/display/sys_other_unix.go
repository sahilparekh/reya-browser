//go:build unix && !linux

package display

import (
	"errors"
	"syscall"
)

const lockThreadForChild = false

// sysProcAttr puts Xvfb in its own process group. There is no parent-death signal here; a server
// left behind is reaped by the next Manager (see reap.go).
func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// waitExited is not available here; the process counts as exited once it has been reaped.
func waitExited(int) error { return errors.ErrUnsupported }
