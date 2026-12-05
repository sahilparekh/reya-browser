//go:build !unix && !windows

package osperm

import (
	"errors"
	"io/fs"
	"os"
)

// Systems that are neither Unix nor Windows cannot tell owners apart: every file counts as open
// to others and owned by someone else, and Restrict fails, so callers refuse rather than trust it.

func TooOpen(string, fs.FileInfo, fs.FileMode) bool       { return true }
func TooOpenFile(*os.File, fs.FileInfo, fs.FileMode) bool { return true }
func OwnedByOther(string, fs.FileInfo) bool               { return true }
func OwnedByOtherFile(*os.File, fs.FileInfo) bool         { return true }
func Restrict(string, fs.FileMode) error                  { return errors.ErrUnsupported }
func RestrictFile(*os.File, fs.FileMode) error            { return errors.ErrUnsupported }

func NeedsRestrict(string, fs.FileInfo, fs.FileMode) bool { return true }

func isSharingViolation(error) bool { return false }
