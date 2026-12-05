//go:build !darwin && !linux

package selfupdate

import (
	"fmt"
	"runtime"
)

// Lock is not supported here: self-update runs on macOS and Linux only.
func Lock(string) (func(), error) {
	return nil, fmt.Errorf("self-update is not supported on %s", runtime.GOOS)
}
