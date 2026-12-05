//go:build windows

package secretlog

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// openFlags: Windows has no O_NOFOLLOW; the log directory is private and checked when opened.
const openFlags = 0

// lockDir holds an exclusive lock on the directory's lock file, so that writers in other
// processes never rotate under each other. It waits for the lock. The returned function
// releases it.
func lockDir(dir string) (func(), error) {
	f, err := osperm.OpenFilePrivate(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, new(windows.Overlapped)); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, new(windows.Overlapped))
		_ = f.Close()
	}, nil
}
