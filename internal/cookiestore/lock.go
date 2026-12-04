package cookiestore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrProfileInUse means a browser is (or may be) running on the profile.
// Reading its cookie database then could see a half-written file, and the
// browser may rewrite it at any moment.
var ErrProfileInUse = errors.New("cookiestore: the profile is in use by a running browser")

// CheckNotRunning returns nil when no browser holds userDataDir, and an
// error wrapping ErrProfileInUse when one does. It reads the browser's
// SingletonLock, a symbolic link whose target is "<hostname>-<pid>": the
// lock counts when that process is alive on this host. A lock written by
// another host (a shared folder) cannot be checked and counts as held. A
// stale lock (the process is gone) does not count. A reused process id can
// make a stale lock look held; the error says how to clear it.
func CheckNotRunning(userDataDir string) error {
	p := filepath.Join(userDataDir, "SingletonLock")
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: its lock could not be read (%v)", ErrProfileInUse, err)
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%w: it has a lock file that is not a link", ErrProfileInUse)
	}
	target, err := os.Readlink(p)
	if err != nil {
		return fmt.Errorf("%w: its lock could not be read (%v)", ErrProfileInUse, err)
	}
	i := strings.LastIndexByte(target, '-')
	pid, perr := strconv.Atoi(target[i+1:])
	if i <= 0 || perr != nil {
		return fmt.Errorf("%w: its lock %q is not one a browser writes", ErrProfileInUse, target)
	}
	host := target[:i]
	if me, err := os.Hostname(); err != nil || !sameHost(host, me) {
		return fmt.Errorf("%w: it is locked by host %q", ErrProfileInUse, host)
	}
	if processAlive(pid) {
		return fmt.Errorf("%w: process %d holds it (close that browser; if no browser runs, remove %s)", ErrProfileInUse, pid, p)
	}
	return nil
}

// sameHost compares host names, ignoring case and a domain suffix that
// only one side has.
func sameHost(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if a == b {
		return true
	}
	short := func(s string) string {
		if i := strings.IndexByte(s, '.'); i > 0 {
			return s[:i]
		}
		return s
	}
	return short(a) == short(b) && (!strings.Contains(a, ".") || !strings.Contains(b, "."))
}
