//go:build !unix

package display

import (
	"errors"
	"io/fs"
	"syscall"
)

func killPID(int, syscall.Signal) error { return errors.ErrUnsupported }

// ownedByUs cannot tell owners apart here; virtual displays are not started on these systems.
func ownedByUs(fs.FileInfo) bool { return true }

const lockThreadForChild = false

func sysProcAttr() *syscall.SysProcAttr { return nil }

func waitExited(int) error { return errors.ErrUnsupported }

func killGroup(int, syscall.Signal) error { return errors.ErrUnsupported }

func groupOf(int) (int, error) { return 0, errors.ErrUnsupported }
