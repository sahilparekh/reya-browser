//go:build unix

package cft

import (
	"os"
	"os/exec"
	"syscall"
)

func ownedByOther(_ string, fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) != os.Geteuid()
}

// executableFile reports whether the regular file fi describes may be run by its owner.
func executableFile(_ string, fi os.FileInfo) bool { return fi.Mode().Perm()&0o100 != 0 }

const oNoFollow = syscall.O_NOFOLLOW

const oNonBlock = syscall.O_NONBLOCK

// ownProcessGroup starts cmd in a process group of its own, and makes a
// context cancellation kill the whole group.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

// killProcessGroup kills whatever is left of cmd's process group after it
// exited (helpers that kept running).
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil && cmd.Process.Pid > 0 {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
