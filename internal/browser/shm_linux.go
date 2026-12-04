//go:build linux

package browser

import "golang.org/x/sys/unix"

// shmSize returns the size of /dev/shm in bytes, or 0 if it is missing or unreadable.
func shmSize() int64 {
	var st unix.Statfs_t
	if err := unix.Statfs("/dev/shm", &st); err != nil {
		return 0
	}
	return int64(st.Blocks) * int64(st.Bsize)
}
