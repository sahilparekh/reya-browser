//go:build windows

package tabs

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// openUploadFlags: Windows has no O_NOFOLLOW; Check refuses links with Lstat before the open
// and compares the opened file with the checked one after it.
const openUploadFlags = os.O_RDONLY

// links returns the number of names of the open file (hard links). An unknown count is
// reported as 2, so the file is refused rather than trusted.
func links(f *os.File, _ os.FileInfo) uint64 {
	var info windows.ByHandleFileInformation
	if f == nil || windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) != nil {
		return 2
	}
	return uint64(info.NumberOfLinks)
}

// systemDenied are refused even inside a root: the Windows folder and the machine-wide program
// data.
func systemDenied() []string {
	var out []string
	for _, env := range []string{"SystemRoot", "windir", "ProgramData"} {
		if v := os.Getenv(env); v != "" && filepath.IsAbs(v) {
			out = append(out, filepath.Clean(v))
		}
	}
	return out
}
