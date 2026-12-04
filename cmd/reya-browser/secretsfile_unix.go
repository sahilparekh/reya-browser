//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openSecretsFile opens the hand-over file without following a symlink and without blocking on
// a FIFO or device, then checks what was opened: a regular file owned by this user that no one
// else may read or write.
func openSecretsFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("secrets file %s is a symbolic link; give the file itself", path)
		}
		return nil, fmt.Errorf("secrets file: %w", &os.PathError{Op: "open", Path: path, Err: err})
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("secrets file: %w", err)
	}
	refuse := func(why string) (*os.File, error) {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("secrets file %s %s", path, why)
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return refuse("is not a regular file")
	case int(st.Uid) != os.Getuid():
		return refuse("belongs to another user")
	case st.Mode&0o077 != 0:
		return refuse("can be read or changed by other users; run chmod 600 on it")
	}
	// Reads of a regular file never block; clear the flag so the file behaves as usual.
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("secrets file: %w", err)
	}
	return os.NewFile(uintptr(fd), path), nil
}
