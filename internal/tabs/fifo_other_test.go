//go:build !unix

package tabs

import "errors"

func mkfifo(string) error { return errors.New("no FIFOs on this system") }
