//go:build windows

package proc

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/windows"
)

// sendSignal ends pid with TerminateProcess. Windows has no signal a browser helper answers, so
// SIGTERM and SIGKILL do the same; reports keep the signal names. One handle is opened, the
// process's creation time is read from that handle and compared with start (the identity
// recorded when the pid was found), and that same handle is terminated, so a pid reused between
// the check and the kill cannot be hit. An unknown identity (start 0) is never signalled.
func sendSignal(pid int, start uint64, _ syscall.Signal) error {
	if start == 0 {
		return fmt.Errorf("pid %d: identity unknown; not signalled", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	got, err := creationTime(h)
	if err != nil {
		return fmt.Errorf("pid %d: reading its creation time: %w", pid, err)
	}
	if got != start {
		// Another process holds the pid now; the one we found is gone.
		return fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	if err := windows.TerminateProcess(h, 1); err != nil {
		var code uint32
		if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
			if terminated(h) {
				return fmt.Errorf("pid %d: %w", pid, errNotFound)
			}
			return fmt.Errorf("pid %d has exit code %d but has not finished terminating: %w", pid, code, err)
		}
		return err
	}
	return nil
}

// creationTime is the process's creation time as a FILETIME in one integer, the value
// Process.Start holds on Windows.
func creationTime(h windows.Handle) (uint64, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, err
	}
	return uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime), nil
}
