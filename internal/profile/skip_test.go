package profile

import (
	"runtime"
	"testing"
)

// unixLocks skips a test of Chrome's Singleton* lock symlinks: Chrome on Windows keeps a
// "lockfile" it holds open instead.
func unixLocks(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Chrome on Windows keeps no SingletonLock; it holds a lockfile open instead")
	}
}
