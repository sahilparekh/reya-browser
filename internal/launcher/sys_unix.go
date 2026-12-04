//go:build unix

package launcher

import "syscall"

// killGroup sends sig to the process group pgid.
func killGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return syscall.EINVAL
	}
	return syscall.Kill(-pgid, sig)
}
