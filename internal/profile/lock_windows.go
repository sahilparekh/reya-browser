//go:build windows

package profile

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// lockMu serializes every lock attempt and probe in this process, as on Unix: LockFileEx
// conflicts between two handles of the same process as much as between processes.
var lockMu sync.Mutex

// lockOffset places the locked byte far beyond any content, so a lock never keeps anyone
// from reading or writing the file itself.
const lockOffset = 1 << 30 // OffsetHigh: byte 2^62

func lockRange(f *os.File, flags uint32) error {
	ol := windows.Overlapped{OffsetHigh: lockOffset}
	return windows.LockFileEx(windows.Handle(f.Fd()), flags|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
}

func unlockRange(f *os.File) error {
	ol := windows.Overlapped{OffsetHigh: lockOffset}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

func isLockViolation(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING)
}

// tryLock opens path (creating it) and takes an exclusive, non-blocking LockFileEx lock on
// it. held is true when another handle holds the lock. The OS drops the lock when its holder
// exits, so it is never stale. A symlink, a non-regular file or a file with other names is
// refused.
func tryLock(path string) (f *os.File, held bool, err error) {
	lockMu.Lock()
	defer lockMu.Unlock()
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("refusing to lock %s: it is a symlink", path)
	}
	f, err = osperm.OpenFilePrivate(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, false, err
	}
	if err := checkLockFile(f, path); err != nil {
		_ = f.Close()
		return nil, false, err
	}
	err = lockRange(f, windows.LOCKFILE_EXCLUSIVE_LOCK)
	switch {
	case err == nil:
		return f, false, nil
	case isLockViolation(err):
		_ = f.Close()
		return nil, true, nil
	default:
		_ = f.Close()
		return nil, false, err
	}
}

// checkLockFile refuses an open lock file that is not a regular file with a single link.
func checkLockFile(f *os.File, path string) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("refusing to lock %s: it is not a regular file", path)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 {
		return fmt.Errorf("refusing to lock %s: it has %d hard links", path, info.NumberOfLinks)
	}
	return nil
}

// lockHeld reports whether path exists and is locked by another handle. It never creates the
// file; the probe takes a shared lock for a moment.
func lockHeld(path string) bool {
	lockMu.Lock()
	defer lockMu.Unlock()
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	err = lockRange(f, 0)
	if err == nil {
		_ = unlockRange(f)
		return false
	}
	return isLockViolation(err)
}

func unlock(f *os.File) {
	_ = unlockRange(f)
	_ = f.Close()
}

// oNoFollow does not exist on Windows; callers check with Lstat first and compare the opened
// file with the checked one.
const oNoFollow = 0

// oNonBlock: Windows has no FIFO in this role.
const oNonBlock = 0
