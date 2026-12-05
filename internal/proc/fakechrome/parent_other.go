//go:build !windows

package fakechrome

// parentGone: Unix changes an orphan's parent pid, which the caller checks.
func parentGone(int) bool { return false }
