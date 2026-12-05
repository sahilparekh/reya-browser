//go:build !unix && !windows

package cluster

import (
	"io/fs"
	"os"
)

const openFlags = os.O_RDONLY

func isLoop(error) bool { return false }

func checkOwner(fs.FileInfo, string) error { return nil }
