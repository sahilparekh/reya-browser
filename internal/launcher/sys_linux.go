//go:build linux

package launcher

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// The parent-death signal is tied to the thread that started the child, so
// the starting goroutine stays locked to its thread until the browser exits.
const lockThreadForChild = true

// sysProcAttr puts the browser in its own process group and has the kernel
// kill it if the daemon dies without closing it.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

// waitExited blocks until pid has exited, without reaping it.
func waitExited(pid int) error {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}
