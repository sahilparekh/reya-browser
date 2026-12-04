package main

import (
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The daemon lock makes one daemon per data directory. It is a POSIX record lock (fcntl), not
// an flock, because the OS tells anyone who asks which process holds it: `stop` and `start`
// check that pid before they trust the state file or signal anything. The OS drops the lock
// when its holder exits, so it is never stale, and asking who holds it takes no lock, so a
// `status` never gets in the way of a daemon that is starting.
//
// POSIX locks belong to a process, not to an open file: a second lock in the same process
// succeeds, and closing any descriptor of the file drops them all. So this process keeps a
// registry of the daemon locks it holds, answers for them itself, and never opens such a file
// while it holds its lock.
var daemonLocks = struct {
	sync.Mutex
	held map[string]bool
}{held: map[string]bool{}}

// lockWait and lockPoll bound how long a daemon retries a lock that looks taken but whose
// holder the OS does not name (an flock from another tool on macOS, or a holder that is just
// exiting). A lock held by a live daemon is reported at once.
const (
	lockWait = 2 * time.Second
	lockPoll = 25 * time.Millisecond
)

// daemonLock is a held daemon lock.
type daemonLock struct {
	path string
	f    *os.File
	once sync.Once
}

// acquireDaemonLock takes the daemon lock at path. held is true, with a nil lock, when a
// daemon holds it; holder is that daemon's pid, or 0 when the OS does not say.
func acquireDaemonLock(path string) (l *daemonLock, held bool, holder int, err error) {
	path = filepath.Clean(path)
	deadline := time.Now().Add(lockWait)
	for {
		l, held, holder, err = tryDaemonLock(path)
		if err != nil || !held || holder > 0 || time.Now().After(deadline) {
			return l, held, holder, err
		}
		time.Sleep(lockPoll)
	}
}

// Unlock releases the lock. It is safe to call more than once.
func (l *daemonLock) Unlock() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		daemonLocks.Lock()
		defer daemonLocks.Unlock()
		_ = l.f.Close() // closing the descriptor drops the POSIX lock
		delete(daemonLocks.held, l.path)
	})
}

// lockHolder reports whether a daemon holds the lock at path and its pid (0 when the OS does
// not say). It never creates the file and takes no lock.
func lockHolder(path string) (pid int, held bool) {
	path = filepath.Clean(path)
	daemonLocks.Lock()
	defer daemonLocks.Unlock()
	if daemonLocks.held[path] {
		return os.Getpid(), true
	}
	return queryLock(path)
}
