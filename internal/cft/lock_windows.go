//go:build windows

package cft

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// tryFileLock takes an exclusive lock on a byte far past the end of f without blocking (LockFileEx). It
// reports false when another open file holds it. Directories cannot carry byte-range locks on
// Windows; for a directory it reports true: a build that a running browser uses cannot be
// renamed or removed there anyway, because its executable and libraries are open.
func tryFileLock(f *os.File) (bool, error) {
	return lockFile(f, windows.LOCKFILE_EXCLUSIVE_LOCK)
}

// trySharedLock takes a shared lock on a byte far past the end of f without blocking.
func trySharedLock(f *os.File) (bool, error) { return lockFile(f, 0) }

func lockFile(f *os.File, flags uint32) (bool, error) {
	if fi, err := f.Stat(); err != nil {
		return false, err
	} else if fi.IsDir() {
		return true, nil
	}
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, osperm.LockOverlapped())
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	return err == nil, err
}

func unlockFile(f *os.File) {
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, osperm.LockOverlapped())
}
