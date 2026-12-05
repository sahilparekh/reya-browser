//go:build darwin

package session

import "golang.org/x/sys/unix"

// freeMemory estimates the memory available to new processes: the share of physical memory the
// kernel reports as available (kern.memorystatus_level, a percentage), in bytes.
func freeMemory() (uint64, bool) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil || total == 0 {
		return 0, false
	}
	level, err := unix.SysctlUint32("kern.memorystatus_level")
	if err != nil || level > 100 {
		return 0, false
	}
	return total / 100 * uint64(level), true
}
