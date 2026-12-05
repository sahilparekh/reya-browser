//go:build unix

package record

import (
	"os/signal"
	"syscall"
	"testing"
)

// limitFileSize caps the size of files this process writes, so a write past size fails part
// way; restore lifts the cap.
func limitFileSize(t *testing.T, size int64) (restore func() error) {
	signal.Ignore(syscall.SIGXFSZ)
	t.Cleanup(func() { signal.Reset(syscall.SIGXFSZ) })
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skip(err)
	}
	lim := old
	lim.Cur = uint64(size)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		t.Skip(err)
	}
	return func() error { return syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old) }
}
