//go:build !darwin && !linux && !windows

package selfupdate

import (
	"errors"
	"os/exec"
	"syscall"
)

func ownGroup(*exec.Cmd) {}

const openNoFollow = 0

func isDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }

func isBusy(error) bool { return false }
