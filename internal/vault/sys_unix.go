//go:build unix

package vault

import (
	"errors"
	"log/slog"
	"os"
	"syscall"
)

// oNoFollow makes open fail on a final symlink instead of following it.
const oNoFollow = syscall.O_NOFOLLOW

// isSymlinkLoop reports the error open returns for a symlink under O_NOFOLLOW.
func isSymlinkLoop(err error) bool { return errors.Is(err, syscall.ELOOP) }

func fileOwner(fi os.FileInfo) (uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// errLocked reports that another process holds the lock.
var errLocked = errors.New("vault lock is held by another process")

// lockFile takes a non-blocking advisory lock on f: exclusive for writers,
// shared for read-only openers.
func lockFile(f *os.File, exclusive bool) error {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return errLocked
		default:
			return err
		}
	}
}

func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// syncDirOS leaves syncing the directory to syncDir.
func syncDirOS(string) (bool, error) { return false, nil }

// privateOS leaves the checks to the mode-bit rules.
func privateOS(string, *os.File, os.FileInfo, *slog.Logger) (bool, error) { return false, nil }

// keyFileOS leaves the checks to keyFileAllowed.
func keyFileOS(*os.File, os.FileInfo, string, os.FileInfo) (bool, error) { return false, nil }
