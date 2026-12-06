//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// detach starts the daemon in a session of its own, so closing the terminal that ran `start`
// does not signal it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// signalProcess asks a daemon to stop (SIGTERM), or kills it.
// start is unused: Unix has no process handle to pin the identity verifiedIdentity checked.
func signalProcess(pid int, _ uint64, kill bool) error {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	return syscall.Kill(pid, sig)
}

// oNoFollow makes an open fail on a symlink.
const oNoFollow = syscall.O_NOFOLLOW

// errAddrInUseOS is the error a port in use gives, beside syscall.EADDRINUSE (the same here).
var errAddrInUseOS error = syscall.EADDRINUSE
