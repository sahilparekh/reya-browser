//go:build darwin

package launcher

import (
	"errors"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/proc"
	"golang.org/x/sys/unix"
)

const lockThreadForChild = false

// sysProcAttr puts the browser in its own process group. macOS has no
// parent-death signal; the browser exits when the debugging pipe closes.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// waitExited blocks until pid has exited, without reaping it: it waits for
// the kernel's process-exit notification, and checks the process table once
// a second in case the exit happened before the notification was armed.
func waitExited(pid int) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return pollExited(pid)
	}
	defer unix.Close(kq)
	var change unix.Kevent_t
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change.Fflags = unix.NOTE_EXIT
	events := make([]unix.Kevent_t, 1)
	timeout := unix.NsecToTimespec(int64(time.Second))
	armed := false
	for {
		var changes []unix.Kevent_t
		if !armed {
			changes = []unix.Kevent_t{change}
		}
		n, err := unix.Kevent(kq, changes, events, &timeout)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ESRCH):
			return nil // gone (or a zombie) before the notification was armed
		case err != nil:
			return pollExited(pid)
		}
		armed = true
		if n > 0 {
			if events[0].Flags&unix.EV_ERROR != 0 && events[0].Data != 0 {
				if syscall.Errno(events[0].Data) == unix.ESRCH {
					return nil
				}
				return pollExited(pid)
			}
			return nil
		}
		if exitedNow(pid) {
			return nil
		}
	}
}

func pollExited(pid int) error {
	for !exitedNow(pid) {
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

func exitedNow(pid int) bool {
	p, err := proc.Info(pid)
	return proc.IsNotFound(err) || (err == nil && p.Zombie)
}
