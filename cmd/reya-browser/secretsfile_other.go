//go:build !darwin && !linux && !windows

package main

import (
	"errors"
	"os"
)

func openSecretsFile(string) (*os.File, error) {
	return nil, errors.New("--secrets-file is not supported on this system")
}

func adoptSecretsFD(int) (*os.File, error) {
	return nil, errors.New("--secrets-fd is not supported on this system")
}
