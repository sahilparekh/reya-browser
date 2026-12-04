//go:build !unix

package cft

import (
	"os"
	"os/exec"
)

func ownedByOther(os.FileInfo) bool { return false }

const oNoFollow = 0

const oNonBlock = 0

func ownProcessGroup(*exec.Cmd) {}

func killProcessGroup(*exec.Cmd) {}
