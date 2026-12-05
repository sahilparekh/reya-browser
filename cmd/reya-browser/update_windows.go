//go:build windows

package main

// sessionLeader cannot tell on Windows a daemon `start` detached from one run in a terminal:
// there are no sessions to compare. It answers no, so `update` restarts only a daemon the
// Scheduled Task runs and leaves any other alone with how to restart it.
func sessionLeader(int) (bool, error) { return false, nil }
