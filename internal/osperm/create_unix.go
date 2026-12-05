//go:build unix

package osperm

import (
	"os"
	"syscall"
)

// OpenFilePrivate opens path with flag (os.O_* values), never following a final symbolic link
// (O_NOFOLLOW), creating it with mode 0600 when flag has O_CREATE.
func OpenFilePrivate(path string, flag int) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW, 0o600)
}
