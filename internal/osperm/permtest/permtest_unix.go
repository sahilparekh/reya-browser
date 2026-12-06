//go:build !windows

package permtest

import (
	"io/fs"
	"os"
)

// Chmod is os.Chmod.
func Chmod(path string, mode fs.FileMode) error { return os.Chmod(path, mode) }

func perm(_ string, fi fs.FileInfo) fs.FileMode { return fi.Mode().Perm() }

func describe(string) string { return "" }
