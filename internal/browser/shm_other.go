//go:build !linux

package browser

// shmSize is only meaningful on Linux.
func shmSize() int64 { return 0 }
