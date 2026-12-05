//go:build windows

package cft

import (
	"os"
	"os/exec"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// ownedByOther reads the owner from the file's security descriptor; an unreadable one counts
// as another user's.
func ownedByOther(path string, fi os.FileInfo) bool { return osperm.OwnedByOther(path, fi) }

// executableFile: Windows has no execute bit. The executable's name is fixed by the platform
// (chrome.exe for win64 and win-arm64), so a regular file there is enough.
func executableFile(string, os.FileInfo) bool { return true }

// Windows has no O_NOFOLLOW or FIFOs in this role; callers check with Lstat and on the open
// file.
const oNoFollow = 0

const oNonBlock = 0

// The browser is never run to learn its version on Windows (the version resource is read
// instead), so there is no probe process to group or kill.
func ownProcessGroup(*exec.Cmd) {}

func killProcessGroup(*exec.Cmd) {}
