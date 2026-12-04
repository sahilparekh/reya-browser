//go:build darwin || linux

package profile

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
)

// lockMu serializes every lock attempt and probe in this process. flock conflicts between two
// open files of the same process as much as between processes, so without it a probe from one
// store (or a dashboard listing profiles) could make another store's acquire fail for a moment.
var lockMu sync.Mutex

// tryLock opens path (creating it with mode 0600, never following a symlink) and takes an
// exclusive, non-blocking flock on it. held is true when another open file holds the lock: a
// second daemon on the same data directory, or another binding in this process. The OS drops
// the lock when its holder exits, so it is never stale.
//
// The file must be a regular file with exactly one link: a lock file hard-linked to a file
// elsewhere would let the holder's diagnostics overwrite that file.
func tryLock(path string) (f *os.File, held bool, err error) {
	lockMu.Lock()
	defer lockMu.Unlock()
	f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|oNoFollow, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, fmt.Errorf("refusing to lock %s: it is a symlink", path)
		}
		return nil, false, err
	}
	if err := checkLockFile(f, path); err != nil {
		_ = f.Close()
		return nil, false, err
	}
	err = flock(f, syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case err == nil:
		return f, false, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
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
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return fmt.Errorf("refusing to lock %s: it has %d hard links", path, st.Nlink)
	}
	return nil
}

// lockHeld reports whether path exists and is flocked by another open file. It never creates
// the file. The probe takes a shared lock for a moment: it never conflicts with another probe,
// never with an acquire in this process (lockMu), and an acquire in another process that meets
// it retries briefly (see acquireRetries).
func lockHeld(path string) bool {
	lockMu.Lock()
	defer lockMu.Unlock()
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	err = flock(f, syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		_ = flock(f, syscall.LOCK_UN)
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK)
}

func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func unlock(f *os.File) {
	_ = flock(f, syscall.LOCK_UN)
	_ = f.Close()
}

// oNoFollow makes an open fail on a symlink.
const oNoFollow = syscall.O_NOFOLLOW

// oNonBlock keeps opening a FIFO from waiting for a writer.
const oNonBlock = syscall.O_NONBLOCK
