//go:build unix

package proc

import (
	"errors"
	"fmt"
	"syscall"
)

// sendSignal signals pid. Unix has no handle to pin the identity to; the caller re-checked it.
func sendSignal(pid int, _ uint64, sig syscall.Signal) error {
	err := syscall.Kill(pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	return err
}
