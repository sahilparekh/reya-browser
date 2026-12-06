//go:build windows

package selfupdate

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// lockName is the lock file Lock keeps beside the binary. Windows cannot lock a directory, so
// the lock is on this file; it stays behind, empty.
const lockName = ".reya-browser-update.lock"

// Lock makes sure only one update of the binary at target runs at a time, with an exclusive
// LockFileEx lock on a file in the binary's directory. The lock goes when the process ends.
func Lock(target string) (unlock func(), err error) {
	f, err := osperm.OpenFilePrivate(filepath.Join(filepath.Dir(target), lockName), os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, osperm.LockOverlapped())
	if err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, osperm.LockOverlapped())
		f.Close()
	}, nil
}
