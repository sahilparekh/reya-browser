package profile

import (
	"errors"
	"io/fs"
	"os"
)

// renameChecked is the fallback of renameNoReplace for file systems without an exclusive
// rename: it checks that to is absent first (a small race remains).
func renameChecked(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: fs.ErrExist}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(from, to)
}
