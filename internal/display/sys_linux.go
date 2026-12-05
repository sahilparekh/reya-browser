//go:build linux

package display

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// The parent-death signal is tied to the thread that started the child, so the starting
// goroutine stays locked to its thread until the server exits.
const lockThreadForChild = true

// sysProcAttr puts Xvfb in its own process group and has the kernel end it (SIGTERM, so it
// still removes its socket and lock file) if the process that started it dies.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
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
