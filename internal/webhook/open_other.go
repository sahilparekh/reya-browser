//go:build !unix

package webhook

import (
	"os"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// openNoFollow opens a file for reading without following a final symbolic link: on Windows a
// reparse point is refused (an error matching syscall.ELOOP), as O_NOFOLLOW does on Unix.
func openNoFollow(path string) (*os.File, error) { return osperm.OpenFilePrivate(path, os.O_RDONLY) }
