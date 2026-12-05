//go:build !windows

package fakebrowser

import (
	"os"
	"syscall"
)

// debugPipes returns the debugging pipe on fds 3 and 4, kept from helpers.
func debugPipes() (in, out *os.File) {
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	return os.NewFile(3, "cdp-in"), os.NewFile(4, "cdp-out")
}

// parentGone: an orphan's parent pid changes on Unix, which the caller checks.
func parentGone(int) bool { return false }
