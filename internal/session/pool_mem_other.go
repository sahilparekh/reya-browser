//go:build !linux && !darwin

package session

// freeMemory is unknown here: the pool does not shrink for memory.
func freeMemory() (uint64, bool) { return 0, false }
