package proc

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Names of the files Chrome keeps in a user-data-dir while it runs.
const (
	// LockFileName is a symlink whose target is "<hostname>-<pid>" of the owning browser.
	LockFileName = "SingletonLock"
	// SocketFileName is a symlink to the browser's singleton socket.
	SocketFileName = "SingletonSocket"
	// CookieFileName is a symlink holding the singleton cookie.
	CookieFileName = "SingletonCookie"
	// VersionFileName records the version of the running browser.
	VersionFileName = "RunningChromeVersion"
	// WindowsLockFileName is the file Chrome on Windows keeps open, unshared, while it runs.
	// There is no SingletonLock there.
	WindowsLockFileName = "lockfile"
)

// LockFiles lists every file ClearStaleLocks removes, in removal order.
var LockFiles = []string{LockFileName, SocketFileName, CookieFileName, VersionFileName}

// Lock is the parsed target of a SingletonLock symlink.
type Lock struct {
	Host string `json:"host"`
	PID  int    `json:"pid"`
	Raw  string `json:"raw"` // the symlink target as read
}

// LockOwner reads dir's SingletonLock. ok is false (with a nil error) when there is no lock.
// A lock that exists but cannot be parsed returns an error and the raw target in Lock.Raw.
func LockOwner(dir string) (owner Lock, ok bool, err error) {
	raw, err := os.Readlink(filepath.Join(dir, LockFileName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Lock{}, false, nil
		}
		return Lock{}, true, err
	}
	l, err := parseLock(raw)
	return l, true, err
}

func parseLock(raw string) (Lock, error) {
	i := strings.LastIndexByte(raw, '-')
	if i <= 0 || i == len(raw)-1 {
		return Lock{Raw: raw}, fmt.Errorf("malformed %s target %q", LockFileName, raw)
	}
	pid, err := strconv.Atoi(raw[i+1:])
	if err != nil || pid <= 0 {
		return Lock{Raw: raw}, fmt.Errorf("malformed %s target %q", LockFileName, raw)
	}
	return Lock{Host: raw[:i], PID: pid, Raw: raw}, nil
}

// LockStatus is the outcome of ClearStaleLocks.
type LockStatus string

// LockStatus values.
const (
	// LockAbsent: there was no SingletonLock. Orphaned companion files, if any, were removed.
	LockAbsent LockStatus = "absent"
	// LockCleared: the lock was stale and the lock files were removed.
	LockCleared LockStatus = "cleared"
	// LockHeld: a live process on this host owns the lock and runs with this user-data-dir.
	LockHeld LockStatus = "held"
	// LockedByOtherHost: the lock names another hostname (a shared or synced directory). It is
	// kept, because we cannot tell whether that browser is alive.
	LockedByOtherHost LockStatus = "locked_by_other_host"
)

// LockOptions configures ClearStaleLocks.
type LockOptions struct {
	// AllowOtherHost treats a lock naming another hostname as stale. Set it only when the caller
	// holds its own exclusive lock on the profile (for example a copied or imported profile).
	AllowOtherHost bool
}

// LockResult reports what ClearStaleLocks found and did.
type LockResult struct {
	Status  LockStatus `json:"status"`
	Owner   Lock       `json:"owner"`             // zero when absent
	Removed []string   `json:"removed,omitempty"` // file names that were removed
}

// ClearStaleLocks removes SingletonLock, SingletonSocket, SingletonCookie and
// RunningChromeVersion from dir when the lock is stale: it names this host and its pid is dead,
// or the pid now belongs to a program that is clearly not a browser (the pid was reused). A lock
// whose live owner runs with this dir, looks like a Chromium-family browser, or cannot be
// inspected is kept (LockHeld), and so is one naming another host
// (LockedByOtherHost) unless opts.AllowOtherHost is set. Files are unlinked, never followed.
func ClearStaleLocks(dir string, opts LockOptions) (LockResult, error) {
	return clearStaleLocks(osSys{}, dir, opts, os.Hostname)
}

func clearStaleLocks(sys system, dir string, opts LockOptions, hostname func() (string, error)) (LockResult, error) {
	if onWindows {
		return clearWindowsLock(dir)
	}
	lockPath := filepath.Join(dir, LockFileName)
	fi, err := os.Lstat(lockPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		removed, rerr := removeLockFiles(dir)
		return LockResult{Status: LockAbsent, Removed: removed}, rerr
	case err != nil:
		return LockResult{}, err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		// Chrome only ever writes a symlink here; anything else cannot belong to a live browser.
		removed, rerr := removeLockFiles(dir)
		return LockResult{Status: LockCleared, Removed: removed}, rerr
	}
	owner, _, err := LockOwner(dir)
	if err != nil {
		if owner.Raw == "" {
			return LockResult{}, err
		}
		// Unparseable target: no browser can be identified as its owner.
		removed, rerr := removeLockFiles(dir)
		return LockResult{Status: LockCleared, Owner: owner, Removed: removed}, rerr
	}
	res := LockResult{Owner: owner}
	me, err := hostname()
	if err != nil {
		return res, fmt.Errorf("hostname: %w", err)
	}
	if owner.Host != me {
		if !opts.AllowOtherHost {
			res.Status = LockedByOtherHost
			return res, nil
		}
	} else if lockAlive(sys, dir, owner.PID) {
		res.Status = LockHeld
		return res, nil
	}
	res.Status = LockCleared
	res.Removed, err = removeLockFiles(dir)
	return res, err
}

// lockAlive reports whether the lock owner pid should be treated as a live browser holding the
// lock. It errs on the side of keeping the lock: a pid whose argv cannot be read, one started
// with this user-data-dir, and one whose executable looks like a Chromium-family browser all
// count as alive. The last case covers a browser started by hand with another spelling of the
// dir (a relative path, or different letter case on a case-insensitive volume). Only a dead pid,
// or a live pid that is clearly some other program (the pid was reused), makes the lock stale.
func lockAlive(sys system, dir string, pid int) bool {
	p, err := sys.info(pid)
	switch {
	case IsNotFound(err):
		return false
	case err != nil:
		return true
	case p.Zombie:
		return false
	case p.Args == nil && p.Cmdline == "":
		return true
	}
	return NewDirMatcher(dir).Match(p) || looksLikeBrowser(p)
}

func removeLockFiles(dir string) ([]string, error) {
	var removed []string
	var errs []error
	for _, name := range LockFiles {
		err := os.Remove(filepath.Join(dir, name))
		switch {
		case err == nil:
			removed = append(removed, name)
		case errors.Is(err, fs.ErrNotExist):
		default:
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

// clearWindowsLock handles Chrome's Windows lock: a live browser holds "lockfile" open without
// sharing it, so it cannot be removed. A lock that removes is stale; one that will not is held
// (the owner is not named). Any other leftover lock files go with a stale lock.
func clearWindowsLock(dir string) (LockResult, error) {
	path := filepath.Join(dir, WindowsLockFileName)
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		removed, rerr := removeLockFiles(dir)
		return LockResult{Status: LockAbsent, Removed: removed}, rerr
	case err != nil:
		return LockResult{}, err
	}
	if fi.Mode().IsRegular() {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			// A sharing violation (or anything else that keeps it) means a browser has it open.
			return LockResult{Status: LockHeld}, nil
		}
	}
	removed, rerr := removeLockFiles(dir)
	if !fi.Mode().IsRegular() {
		if err := os.Remove(path); err != nil {
			rerr = errors.Join(rerr, err)
		}
	}
	return LockResult{Status: LockCleared, Removed: append([]string{WindowsLockFileName}, removed...)}, rerr
}
