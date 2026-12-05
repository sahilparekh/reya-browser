//go:build !(darwin || linux || windows)

package profile

import (
	"errors"
	"os"
)

var errUnsupported = errors.New("profile locking is only supported on macOS and Linux")

func tryLock(string) (*os.File, bool, error) { return nil, false, errUnsupported }

func lockHeld(string) bool { return false }

func unlock(f *os.File) { _ = f.Close() }

const oNoFollow = 0

// oNonBlock: other systems have no FIFO in this role.
const oNonBlock = 0
