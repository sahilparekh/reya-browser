//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// detach starts the daemon without a console and in a process group of its own, so closing
// the console that ran `start` neither ends nor interrupts it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
		HideWindow:    true,
	}
}

// signalProcess ends a daemon. Windows has no signal another console can send to a detached
// process, so a request to stop and a kill both terminate it; its browsers end with it (they
// run in a job object that closes when the daemon goes) and their profiles are swept at the
// next start. `stop` asks the daemon over its API first, which stops it gracefully.
//
// One handle is opened; the creation time read from it must equal start (the identity
// verifiedIdentity checked), and that same handle is terminated, so a pid reused in between is
// never hit. An unknown identity is refused.
func signalProcess(pid int, start uint64, _ bool) error {
	if start == 0 {
		return fmt.Errorf("pid %d: its start time is unknown, so it cannot be told apart from a reused pid", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return fmt.Errorf("pid %d: reading its start time: %w", pid, err)
	}
	if uint64(created.HighDateTime)<<32|uint64(created.LowDateTime) != start {
		return fmt.Errorf("pid %d is no longer the daemon that was checked", pid)
	}
	return windows.TerminateProcess(h, 1)
}

// oNoFollow: Windows has no O_NOFOLLOW; openLogFile refuses a link with Lstat before opening.
const oNoFollow = 0

// errAddrInUseOS is the error Windows gives for a port in use (syscall.EADDRINUSE is a
// stand-in value there that sockets never return).
var errAddrInUseOS error = windows.WSAEADDRINUSE
