//go:build windows

package vault

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// Windows has no O_NOFOLLOW: openPrivateFile opens through osperm.OpenFilePrivate, which opens
// a reparse point itself and refuses it with ELOOP; the key file is refused by Lstat first.
const oNoFollow = 0

func isSymlinkLoop(err error) bool { return errors.Is(err, syscall.ELOOP) }

// fileOwner is not used on Windows: ownership is decided by the access list (privateOS).
func fileOwner(os.FileInfo) (uint32, bool) { return 0, false }

// errLocked reports that another process holds the lock.
var errLocked = errors.New("vault lock is held by another process")

// lockFile takes a non-blocking lock on a byte far past the end of f: exclusive for writers, shared for
// read-only openers. The lock file holds no data, so the lock never gets in the way of a read.
func lockFile(f *os.File, exclusive bool) error {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, osperm.LockOverlapped())
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_IO_PENDING):
		return errLocked
	default:
		return err
	}
}

func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, osperm.LockOverlapped())
}

// syncDirOS: a directory cannot be flushed on Windows (FlushFileBuffers needs write access,
// which a directory handle does not get); NTFS journals the rename itself.
func syncDirOS(string) (bool, error) { return true, nil }

// privateOS checks a vault file or directory by its access list: owned by this user (or
// SYSTEM or Administrators), and reachable by nobody else. A file others can reach but which is
// ours is made private, with a warning, as mode bits are tightened on Unix. f may be nil.
func privateOS(path string, f *os.File, fi os.FileInfo, log *slog.Logger) (bool, error) {
	foreign := osperm.OwnedByOther(path, fi)
	open := osperm.TooOpen(path, fi, 0o077)
	if f != nil {
		foreign, open = osperm.OwnedByOtherFile(f, fi), osperm.TooOpenFile(f, fi, 0o077)
	}
	if foreign {
		return true, newErr(CodePermissions, fmt.Sprintf("%s is owned by another user", filepath.Base(path)))
	}
	if open {
		var err error
		if f != nil {
			err = osperm.RestrictFile(f, 0o600)
		} else {
			err = osperm.Restrict(path, 0o700)
		}
		if err != nil {
			return true, wrapErr(err, CodePermissions, fmt.Sprintf("cannot restrict permissions of %s", filepath.Base(path)))
		}
		log.Warn("vault: tightened permissions that were too open", "path", path, "now", "private to this user")
	}
	return true, nil
}

// keyFileOS checks a key file by its access list: owned by this user, SYSTEM or Administrators,
// and readable by nobody else; its folder writable by nobody else.
func keyFileOS(f *os.File, fi os.FileInfo, dir string, di os.FileInfo) (bool, error) {
	switch {
	case osperm.OwnedByOtherFile(f, fi):
		return true, newErr(CodeKeyUnavailable, "the key file is owned by another user")
	case osperm.TooOpenFile(f, fi, 0o077):
		return true, newErr(CodeKeyUnavailable, "other users can read the key file; make it private to your account")
	case osperm.OwnedByOther(dir, di) || osperm.TooOpen(dir, di, 0o022):
		return true, newErr(CodeKeyUnavailable, "the key file is in a folder others can write")
	}
	return true, nil
}
