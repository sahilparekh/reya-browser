//go:build !unix && !windows

package main

import (
	"errors"
	"os/exec"
)

func detach(*exec.Cmd) {}

func signalProcess(int, uint64, bool) error {
	return errors.New("signalling the daemon is not supported on this system")
}

const oNoFollow = 0
