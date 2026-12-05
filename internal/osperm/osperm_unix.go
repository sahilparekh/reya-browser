//go:build unix

package osperm

import (
	"io/fs"
	"os"
	"syscall"
)

// TooOpen reports whether users other than the owner have any of the permission bits in mask
// (for example 0o077: any access; 0o022: write access) on the file fi describes.
func TooOpen(_ string, fi fs.FileInfo, mask fs.FileMode) bool {
	return fi.Mode().Perm()&mask != 0
}

// TooOpenFile is TooOpen for an open file.
func TooOpenFile(_ *os.File, fi fs.FileInfo, mask fs.FileMode) bool {
	return fi.Mode().Perm()&mask != 0
}

// OwnedByOther reports whether the file fi describes belongs to a user other than this
// process's (false when the owner is unknown).
func OwnedByOther(_ string, fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) != os.Getuid()
}

// OwnedByOtherFile is OwnedByOther for an open file.
func OwnedByOtherFile(_ *os.File, fi fs.FileInfo) bool { return OwnedByOther("", fi) }

// Restrict makes path private to its owner: chmod to mode.
func Restrict(path string, mode fs.FileMode) error { return os.Chmod(path, mode) }

// RestrictFile is Restrict for an open file.
func RestrictFile(f *os.File, mode fs.FileMode) error { return f.Chmod(mode) }

// NeedsRestrict reports whether Restrict(path, mode) would change anything: the mode is not
// exactly mode.
func NeedsRestrict(_ string, fi fs.FileInfo, mode fs.FileMode) bool { return fi.Mode().Perm() != mode }

func isSharingViolation(error) bool { return false }
