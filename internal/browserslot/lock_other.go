//go:build !darwin && !linux && !windows

package browserslot

// tryLock always succeeds where file locks are not used: each package keeps its own limit.
func tryLock(string, bool) (func(), bool, error) { return func() {}, true, nil }
