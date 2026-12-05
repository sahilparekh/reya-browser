// Package osperm answers "can another user reach this file?" and "make this file mine alone" in a
// way that holds on every supported system.
//
// On macOS and Linux the answer is the file's owner and its mode bits, exactly as the callers
// checked them before this package existed: TooOpen is mode&mask != 0, OwnedByOther compares the
// owner uid with this process's, and Restrict is chmod.
//
// On Windows mode bits mean nothing (Go reports 0666 or 0444 for every file), so the answer comes
// from the file's security descriptor instead. A file is private when its owner is the current
// user (or SYSTEM, or the Administrators group, which can take any file anyway) and its access
// list grants nothing to anyone else: no allow entry that applies to the object (or, for a
// directory, that what is created inside inherits) names a SID other than the current user, SYSTEM
// or Administrators, and the access list is not missing (a null DACL lets everybody in). Restrict writes a protected access list that grants full control to exactly
// those three, inherited by everything created inside a directory, so files written into a
// restricted directory start private.
//
// Every check fails closed: a security descriptor that cannot be read counts as too open and as
// owned by someone else.
package osperm

import (
	"fmt"
	"io/fs"
	"runtime"
)

// Describe names what makes fi too open, for error messages: "mode 0644" on Unix, the access
// list on Windows.
func Describe(fi fs.FileInfo) string {
	if runtime.GOOS == "windows" {
		return "its access list lets other users in"
	}
	return fmt.Sprintf("mode %#o", fi.Mode().Perm())
}
