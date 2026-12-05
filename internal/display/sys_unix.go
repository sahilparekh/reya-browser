//go:build unix

package display

import (
	"io/fs"
	"os"
	"syscall"
)

// killPID sends sig to the process pid.
func killPID(pid int, sig syscall.Signal) error {
	if pid <= 1 {
		return syscall.EINVAL
	}
	return syscall.Kill(pid, sig)
}

// ownedByUs reports whether a file belongs to this process's user.
func ownedByUs(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// killGroup sends sig to the process group pgid.
func killGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return syscall.EINVAL
	}
	return syscall.Kill(-pgid, sig)
}

// groupOf returns the process group of pid.
func groupOf(pid int) (int, error) { return syscall.Getpgid(pid) }
