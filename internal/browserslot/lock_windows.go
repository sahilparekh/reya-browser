//go:build windows

package browserslot

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// tryLock takes the lock on the file at p without waiting: exclusive, or shared with other shared
// holders. ok is false when another holder has it.
func tryLock(p string, exclusive bool) (release func(), ok bool, err error) {
	f, err := osperm.OpenFilePrivate(p, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, false, err
	}
	h := windows.Handle(f.Fd())
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err = windows.LockFileEx(h, flags, 0, 1, 0, osperm.LockOverlapped())
	if err == nil {
		return func() {
			_ = windows.UnlockFileEx(h, 0, 1, 0, osperm.LockOverlapped())
			_ = f.Close()
		}, true, nil
	}
	_ = f.Close()
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return nil, false, nil
	}
	return nil, false, err
}
