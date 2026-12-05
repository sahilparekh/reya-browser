//go:build !darwin && !linux

package selfupdate

import "os/exec"

func ownGroup(*exec.Cmd) {}

const openNoFollow = 0
