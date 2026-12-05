package profile

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// maxStateBytes bounds a state file kept beside a profile.
const maxStateBytes = 1 << 20

// stateName checks the name of a state file: a plain file name in the profile's directory,
// outside the browser's user data.
func stateName(name string) error {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") || name == UserDataDir || name == MetaFile {
		return action.New(CodeOptionInvalid, "invalid profile state file name "+name, "Use a plain file name.")
	}
	return nil
}

// WriteState stores a small file of Reya Browser's own state beside the profile (not in the
// browser's user data), atomically and readable by the owner only. The binding holds the
// profile's lock, so no other process writes it meanwhile.
func (b *Binding) WriteState(name string, data []byte) error {
	if err := stateName(name); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(b.dir, name), data)
}

// RemoveState deletes a state file; a missing one is not an error.
func (b *Binding) RemoveState(name string) error {
	if err := stateName(name); err != nil {
		return err
	}
	p := filepath.Join(b.dir, name)
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ioErr(err, "remove "+p)
	}
	return nil
}

// ReadState reads a state file written by WriteState; a missing one reads as nil. It never
// follows a symlink and refuses anything but a regular file.
func (b *Binding) ReadState(name string) ([]byte, error) {
	if err := stateName(name); err != nil {
		return nil, err
	}
	p := filepath.Join(b.dir, name)
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, ioErr(err, "read "+p)
	}
	if !fi.Mode().IsRegular() {
		return nil, action.New(CodePathRefused, "refusing to use "+p+": it is not a regular file", "Remove it.")
	}
	f, err := os.OpenFile(p, os.O_RDONLY|oNoFollow|oNonBlock, 0)
	if err != nil {
		return nil, ioErr(err, "read "+p)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil {
		return nil, ioErr(err, "read "+p)
	}
	if len(data) > maxStateBytes {
		return nil, action.New(CodeIO, p+" is too large", "Remove it.")
	}
	return data, nil
}
