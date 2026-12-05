//go:build !darwin && !linux && !windows

package secretlog

const openFlags = 0

// lockDir is a no-op where file locks are not used: one process writes the log at a time.
func lockDir(string) (func(), error) { return func() {}, nil }
