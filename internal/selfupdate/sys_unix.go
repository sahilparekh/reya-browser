//go:build darwin || linux

package selfupdate

import (
	"errors"
	"os/exec"
	"syscall"
)

// ownGroup runs cmd in a process group of its own and makes its cancellation kill the whole
// group, so a child it left behind cannot outlive the check.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// openNoFollow opens a file without following a final symlink and without waiting on a FIFO.
const openNoFollow = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// isDiskFull reports an out-of-space error.
func isDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }

// isBusy reports an error a rename may give for a moment only; renames here do not.
func isBusy(error) bool { return false }
