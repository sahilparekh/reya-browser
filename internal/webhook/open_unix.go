//go:build unix

package webhook

import (
	"os"
	"syscall"
)

// openNoFollow opens a file for reading, refusing a symbolic link at the last path element.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
