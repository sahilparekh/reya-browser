//go:build !unix && !windows

package apikey

import (
	"io/fs"
	"os"
)

// openFlags open the key file (links are refused by the checks before and after opening).
const openFlags = os.O_RDONLY

// checkOwner cannot tell owners apart on this system.
func checkOwner(fs.FileInfo, string) error { return nil }
