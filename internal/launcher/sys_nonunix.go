//go:build !unix

package launcher

import (
	"errors"
	"syscall"
)

const lockThreadForChild = false

func sysProcAttr() *syscall.SysProcAttr { return nil }

func waitExited(int) error { return errors.ErrUnsupported }

func killGroup(int, syscall.Signal) error { return errors.ErrUnsupported }
