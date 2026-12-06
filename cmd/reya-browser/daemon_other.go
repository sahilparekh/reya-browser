//go:build !unix && !windows

package main

import (
	"errors"
	"os/exec"
	"syscall"
)

func detach(*exec.Cmd) {}

func signalProcess(int, uint64, bool) error {
	return errors.New("signalling the daemon is not supported on this system")
}

const oNoFollow = 0

// errAddrInUseOS is the error a port in use gives, beside syscall.EADDRINUSE (the same here).
var errAddrInUseOS error = syscall.EADDRINUSE
