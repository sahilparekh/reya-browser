//go:build !unix && !windows

package osperm

import (
	"errors"
	"os"
)

// OpenFilePrivate fails on systems where privacy cannot be established.
func OpenFilePrivate(string, int) (*os.File, error) { return nil, errors.ErrUnsupported }
