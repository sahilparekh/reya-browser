//go:build windows

package browserslot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// acquire takes the first free slot lock in dir, polling until one frees up or wait passes.
func acquire(dir string, slots int, wait time.Duration) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		for i := range slots {
			p := filepath.Join(dir, fmt.Sprintf("slot-%d.lock", i))
			f, err := osperm.OpenFilePrivate(p, os.O_RDWR|os.O_CREATE)
			if err != nil {
				return nil, err
			}
			h := windows.Handle(f.Fd())
			err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, osperm.LockOverlapped())
			if err == nil {
				return func() {
					_ = windows.UnlockFileEx(h, 0, 1, 0, osperm.LockOverlapped())
					_ = f.Close()
				}, nil
			}
			_ = f.Close()
			if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) && !errors.Is(err, windows.ERROR_IO_PENDING) {
				return nil, err
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no free slot in %s after %s", dir, wait)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
