//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// On Windows the daemon lock is a LockFileEx lock on one byte far past the end of the lock
// file. Windows does not say who holds such a lock, so the holder writes its pid at the start
// of the file, outside the locked byte, where others can read it; `stop` and `start` still check
// that pid against the state file and the process's start time before they trust it. The OS
// drops the lock when its holder exits, so it is never stale.
const lockOffset = 1 << 62

// lockSettle bounds how long a failed attempt keeps trying before reporting the lock held: a
// `status` that is asking takes the lock for an instant.
const lockSettle = 100 * time.Millisecond

func lockByte(f *os.File) error {
	ol := windows.Overlapped{Offset: uint32(lockOffset & 0xffffffff), OffsetHigh: uint32(lockOffset >> 32)}
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		return windows.ERROR_LOCK_VIOLATION
	}
	return err
}

func unlockByte(f *os.File) {
	ol := windows.Overlapped{Offset: uint32(lockOffset & 0xffffffff), OffsetHigh: uint32(lockOffset >> 32)}
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

// openLock opens the lock file, refusing a link or anything but a regular file with one name.
func openLock(path string, create bool) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to lock %s: it is a symlink", path)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("refusing to lock %s: it is not a regular file", path)
		}
	} else if !create {
		return nil, err
	}
	flag := os.O_RDWR
	if create {
		flag |= os.O_CREATE
	}
	f, err := osperm.OpenFilePrivate(path, flag) // created private; a reparse point is refused
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("refusing to lock %s: it is not a regular file", path)
	}
	if info.NumberOfLinks != 1 {
		_ = f.Close()
		return nil, fmt.Errorf("refusing to lock %s: it has %d hard links", path, info.NumberOfLinks)
	}
	return f, nil
}

// tryDaemonLock makes one attempt at the lock.
func tryDaemonLock(path string) (*daemonLock, bool, int, error) {
	daemonLocks.Lock()
	defer daemonLocks.Unlock()
	if daemonLocks.held[path] {
		return nil, true, os.Getpid(), nil
	}
	f, err := openLock(path, true)
	if err != nil {
		return nil, false, 0, err
	}
	deadline := time.Now().Add(lockSettle)
	for {
		err = lockByte(f)
		if err == nil || !errors.Is(err, windows.ERROR_LOCK_VIOLATION) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err == nil {
		if werr := writeHolder(f); werr != nil {
			unlockByte(f)
			_ = f.Close()
			return nil, false, 0, werr
		}
		daemonLocks.held[path] = true
		return &daemonLock{path: path, f: f}, false, 0, nil
	}
	defer f.Close()
	if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return nil, false, 0, err
	}
	return nil, true, readHolder(f), nil
}

// writeHolder records this process's pid at the start of the lock file.
func writeHolder(f *os.File) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0); err != nil {
		return err
	}
	return f.Sync()
}

// readHolder returns the pid the holder recorded, or 0.
func readHolder(f *os.File) int {
	b := make([]byte, 32)
	n, err := f.ReadAt(b, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b[:n])))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// queryLock reports whether someone holds the lock at path and the pid it recorded. It takes
// the lock for an instant to find out, and never creates the file.
func queryLock(path string) (pid int, held bool) {
	f, err := openLock(path, false)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if err := lockByte(f); err == nil {
		unlockByte(f)
		return 0, false
	}
	return readHolder(f), true
}
