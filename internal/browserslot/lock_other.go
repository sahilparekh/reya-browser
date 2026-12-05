//go:build !darwin && !linux && !windows

package browserslot

import "time"

// acquire is a no-op where file locks are not used: each package keeps its own limit.
func acquire(string, int, time.Duration) (func(), error) { return func() {}, nil }
