package stealth

import (
	"runtime"

	"golang.org/x/sys/unix"
)

// osVersion returns the macOS product version (what Chrome reports as the
// client-hint platform version).
func osVersion() string {
	v, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return ""
	}
	return v
}

// machineArch reports arm64 on Apple silicon even when this program runs
// translated as amd64: Chrome reports "arm" there, native or translated.
func machineArch() string {
	if v, err := unix.SysctlUint32("hw.optional.arm64"); err == nil && v == 1 {
		return "arm64"
	}
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "amd64"
}
