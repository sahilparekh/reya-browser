//go:build windows

package geo

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// lockDir takes an exclusive lock on path, so two processes sharing a cache
// directory do not fetch at once. It polls until ctx ends. The byte locked
// lies far past the file's end (osperm.LockOverlapped), so the lock keeps no
// one from reading the file.
func lockDir(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	for {
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, osperm.LockOverlapped())
		if err == nil {
			return func() {
				_ = windows.UnlockFileEx(h, 0, 1, 0, osperm.LockOverlapped())
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) && !errors.Is(err, windows.ERROR_IO_PENDING) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
