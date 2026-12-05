//go:build !unix && !windows

package vault

import "errors"

func mkfifo(string) error { return errors.New("no FIFOs on this system") }
