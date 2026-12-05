//go:build darwin || linux

package selfupdate

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// Lock makes sure only one update of the binary at target runs at a time. It takes an advisory
// lock on the binary's directory, which (unlike the binary's own file) is the same file before
// and after the replacement, and leaves no file behind. The lock goes when the process ends.
func Lock(target string) (unlock func(), err error) {
	d, err := os.Open(filepath.Dir(target))
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		d.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(d.Fd()), syscall.LOCK_UN)
		d.Close()
	}, nil
}
