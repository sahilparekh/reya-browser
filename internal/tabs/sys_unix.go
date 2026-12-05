//go:build unix

package tabs

import (
	"os"
	"syscall"
)

// openUploadFlags open an upload without following a final symlink and without waiting on a
// FIFO.
const openUploadFlags = os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// links returns the number of names of a file (1 where unknown).
func links(_ *os.File, fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}

// systemDenied are refused even inside a root.
func systemDenied() []string {
	return []string{"/etc", "/private/etc", "/proc", "/sys", "/dev", "/var/run", "/private/var/run"}
}
