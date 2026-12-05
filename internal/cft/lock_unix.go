//go:build unix

package cft

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryFileLock takes an exclusive advisory lock on f without blocking. It
// reports false when another open file (in this or another process) holds it.
func tryFileLock(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func unlockFile(f *os.File) { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }

// trySharedLock takes a shared advisory lock on f without blocking. It
// reports false when another open file holds it exclusively.
func trySharedLock(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}
