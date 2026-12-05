//go:build unix

package selfupdate

import (
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"syscall"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

const safeExample = "~/.local/bin"

// unsafeEntry says why p may be changed by another account, or "".
func unsafeEntry(p string, fi fs.FileInfo) string {
	if osperm.TooOpen(p, fi, 0o002) {
		return fmt.Sprintf("is writable by everyone (%s)", osperm.Describe(fi))
	}
	if osperm.TooOpen(p, fi, 0o020) && !adminGroup(fi) {
		return fmt.Sprintf("is writable by its group (%s)", osperm.Describe(fi))
	}
	return foreignOwner(p, fi)
}

// adminGroup reports whether fi's group is one whose members can become root anyway: root's
// group (gid 0) and, on macOS, admin (gid 80; Homebrew makes /usr/local/bin writable by it).
func adminGroup(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && (st.Gid == 0 || runtime.GOOS == "darwin" && st.Gid == 80)
}

// foreignOwner says p belongs to an account other than this user and root, or "".
func foreignOwner(p string, fi fs.FileInfo) string {
	if !osperm.OwnedByOther(p, fi) {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if st.Uid == 0 {
			return ""
		}
		return fmt.Sprintf("belongs to uid %d, not to you (uid %d) or root", st.Uid, os.Getuid())
	}
	return "belongs to another user"
}
