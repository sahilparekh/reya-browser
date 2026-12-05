//go:build windows

package selfupdate

import (
	"errors"
	"os/exec"

	"golang.org/x/sys/windows"
)

// ownGroup leaves cmd's cancellation as exec sets it: killing the process. Windows has no
// process groups to signal.
func ownGroup(*exec.Cmd) {}

// openNoFollow: Windows has no O_NOFOLLOW; callers check the opened file's type.
const openNoFollow = 0

// isDiskFull reports an out-of-space error.
func isDiskFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL)
}

// isBusy reports an error a rename gives while another program (a virus scanner, the indexer,
// a process still starting from the file) has the file open: worth retrying for a moment.
func isBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
