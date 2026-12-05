//go:build !(darwin || linux || windows)

package main

import "errors"

func tryDaemonLock(string) (*daemonLock, bool, int, error) {
	return nil, false, 0, errors.New("the daemon is only supported on macOS and Linux")
}

func queryLock(string) (int, bool) { return 0, false }
