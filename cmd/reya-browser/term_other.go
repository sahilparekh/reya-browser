//go:build !darwin && !linux && !windows

package main

import (
	"errors"
	"os"
)

func isTerminal(*os.File) bool { return false }

func readHidden(*os.File) ([]byte, error) {
	return nil, errors.New("hidden input is not supported here; pipe the value with --stdin")
}
