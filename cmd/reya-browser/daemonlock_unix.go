//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// tryDaemonLock makes one attempt at the lock. The caller holds no daemon lock on path in this
// process (the registry says so), so closing a descriptor here drops nothing of ours.
func tryDaemonLock(path string) (*daemonLock, bool, int, error) {
	daemonLocks.Lock()
	defer daemonLocks.Unlock()
	if daemonLocks.held[path] {
		return nil, true, os.Getpid(), nil
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, 0, fmt.Errorf("refusing to lock %s: it is a symlink", path)
		}
		return nil, false, 0, err
	}
	if err := checkDaemonLockFile(f, path); err != nil {
		_ = f.Close()
		return nil, false, 0, err
	}
	lk := wholeFile(syscall.F_WRLCK)
	err = fcntl(f, syscall.F_SETLK, &lk)
	if err == nil {
		daemonLocks.held[path] = true
		return &daemonLock{path: path, f: f}, false, 0, nil
	}
	defer f.Close()
	if !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EACCES) {
		return nil, false, 0, err
	}
	pid, _ := holderOf(f)
	return nil, true, pid, nil
}

// checkDaemonLockFile refuses a lock file that is not a regular file with a single link: one
// hard-linked to a file elsewhere would tie that file's locks to the daemon's.
func checkDaemonLockFile(f *os.File, path string) error {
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

// queryLock asks the OS who holds the lock at path. The caller holds the registry mutex and
// does not hold this lock itself, so the descriptor opened here can be closed safely.
func queryLock(path string) (pid int, held bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	return holderOf(f)
}

// holderOf asks with F_GETLK, which takes no lock: it reports the first lock that would block
// a write lock on the whole file, and for a POSIX lock the pid of the process holding it.
func holderOf(f *os.File) (pid int, held bool) {
	lk := wholeFile(syscall.F_WRLCK)
	if err := fcntl(f, syscall.F_GETLK, &lk); err != nil || lk.Type == syscall.F_UNLCK {
		return 0, false
	}
	if lk.Pid <= 0 {
		return 0, true // a lock of another kind, whose holder the OS does not name
	}
	return int(lk.Pid), true
}

func wholeFile(typ int16) syscall.Flock_t {
	return syscall.Flock_t{Type: typ, Whence: io.SeekStart}
}

func fcntl(f *os.File, cmd int, lk *syscall.Flock_t) error {
	for {
		err := syscall.FcntlFlock(f.Fd(), cmd, lk)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
