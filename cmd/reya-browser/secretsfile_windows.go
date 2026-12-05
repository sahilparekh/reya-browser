//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// openSecretsFile opens the hand-over file and checks what was opened: a regular file (not a
// link: refused before opening, and the opened file must be the one looked at) owned by this
// user whose access list lets no one else in.
func openSecretsFile(path string) (*os.File, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("secrets file: %w", err)
	}
	if lfi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("secrets file %s is a symbolic link; give the file itself", path)
	}
	if !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("secrets file %s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("secrets file: %w", err)
	}
	refuse := func(why string) (*os.File, error) {
		_ = f.Close()
		return nil, fmt.Errorf("secrets file %s %s", path, why)
	}
	fi, err := f.Stat()
	switch {
	case err != nil:
		_ = f.Close()
		return nil, fmt.Errorf("secrets file: %w", err)
	case !fi.Mode().IsRegular() || !os.SameFile(lfi, fi):
		return refuse("changed while it was opened")
	case osperm.OwnedByOtherFile(f, fi):
		return refuse("belongs to another user")
	case osperm.TooOpenFile(f, fi, 0o077):
		return refuse("can be read or changed by other users; make it private to your account")
	}
	return f, nil
}

// adoptSecretsFD: inherited descriptors are a Unix hand-over; on Windows use --secrets-file.
func adoptSecretsFD(int) (*os.File, error) {
	return nil, errors.New("--secrets-fd is not supported on Windows; use --secrets-file with a file only you can read")
}
