package profile

import (
	"os"
	"sync"
	"time"
)

// acquireRetries and acquireBackoff bound how long an acquire keeps trying a lock that looks
// held. Another process probing whether a profile is in use holds a shared lock for a moment;
// an acquire that meets such a probe succeeds on a later try instead of reporting the profile
// in use. A lock that is really held is reported after about acquireRetries*acquireBackoff.
const (
	acquireRetries = 8
	acquireBackoff = 3 * time.Millisecond
)

// tryLockRetry is tryLock with a short bounded retry while the lock looks held.
func tryLockRetry(path string) (f *os.File, held bool, err error) {
	for i := 0; ; i++ {
		f, held, err = tryLock(path)
		if err != nil || !held || i == acquireRetries {
			return f, held, err
		}
		time.Sleep(acquireBackoff)
	}
}

// FileLock is an exclusive flock on a lock file, held until Unlock (or until the process exits:
// the OS drops it, so it is never stale).
type FileLock struct {
	f    *os.File
	once sync.Once
}

// TryLock takes an exclusive, non-blocking lock on path, creating the file (mode 0600) if it is
// missing and refusing a symlink. held is true, with a nil lock, when another open file holds it
// (another daemon, or another holder in this process).
func TryLock(path string) (l *FileLock, held bool, err error) {
	f, held, err := tryLock(path)
	if err != nil || held {
		return nil, held, err
	}
	return &FileLock{f: f}, false, nil
}

// Unlock releases the lock. It is safe to call more than once.
func (l *FileLock) Unlock() {
	if l == nil {
		return
	}
	l.once.Do(func() { unlock(l.f) })
}

// LockHeld reports whether path exists and is locked by another open file. It never creates
// the file.
func LockHeld(path string) bool { return lockHeld(path) }
