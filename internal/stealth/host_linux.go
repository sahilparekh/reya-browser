package stealth

import (
	"runtime"

	"golang.org/x/sys/unix"
)

func uname() (unix.Utsname, bool) {
	var u unix.Utsname
	return u, unix.Uname(&u) == nil
}

// osVersion returns the kernel release; Chrome on Linux reports its first
// three numbers as the client-hint platform version.
func osVersion() string {
	u, ok := uname()
	if !ok {
		return ""
	}
	return unix.ByteSliceToString(u.Release[:])
}

// machineArch returns the kernel's machine type, which is what the browser
// runs on, whatever this program was built for.
func machineArch() string {
	if u, ok := uname(); ok {
		if a, ok := archFromMachine(unix.ByteSliceToString(u.Machine[:])); ok {
			return a
		}
	}
	return runtime.GOARCH
}
