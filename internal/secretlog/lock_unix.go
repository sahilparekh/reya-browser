//go:build darwin || linux

package secretlog

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// openFlags refuse to follow a symbolic link in place of the log file.
const openFlags = unix.O_NOFOLLOW | unix.O_CLOEXEC

// lockDir holds an exclusive lock on the directory's lock file, so that writers in other
// processes (the service and a second command with its own engine) never rotate under each
// other. The returned function releases it.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE|openFlags, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
