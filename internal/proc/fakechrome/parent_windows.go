//go:build windows

package fakechrome

import "golang.org/x/sys/windows"

// parentGone reports whether the parent has exited: Windows never changes a process's parent
// pid, so an orphan has to ask.
func parentGone(parent int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(parent))
	if err != nil {
		return true
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code != 259
}
