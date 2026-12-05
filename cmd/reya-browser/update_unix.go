//go:build darwin || linux

package main

import "golang.org/x/sys/unix"

// sessionLeader reports whether pid leads a session of its own, as a daemon `start` detached
// does; one run in a terminal belongs to the terminal's session.
func sessionLeader(pid int) (bool, error) {
	sid, err := unix.Getsid(pid)
	if err != nil {
		return false, err
	}
	return sid == pid, nil
}
