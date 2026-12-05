//go:build !unix && !windows

package cft

import (
	"os"
	"os/exec"
)

// ownedByOther cannot tell owners apart here: everything counts as another's.
func ownedByOther(string, os.FileInfo) bool { return true }

func executableFile(_ string, fi os.FileInfo) bool { return fi.Mode().Perm()&0o100 != 0 }

const oNoFollow = 0

const oNonBlock = 0

func ownProcessGroup(*exec.Cmd) {}

func killProcessGroup(*exec.Cmd) {}
