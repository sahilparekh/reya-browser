//go:build unix

package proc

import (
	"errors"
	"fmt"
	"syscall"
)

func sendSignal(pid int, sig syscall.Signal) error {
	err := syscall.Kill(pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	return err
}
