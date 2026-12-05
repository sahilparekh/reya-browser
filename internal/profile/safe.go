package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher"
)

// plainDir checks that path is a directory and not a symlink. A missing directory returns an
// error for which errors.Is(err, fs.ErrNotExist) is true.
func plainDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return action.New(CodePathRefused, "refusing to use "+path+": it is a symlink",
			"Profiles must be plain directories inside Reya Browser's data directory; remove the link.")
	}
	if !fi.IsDir() {
		return action.New(CodePathRefused, "refusing to use "+path+": it is not a directory",
			"Move the file out of the way, or pick another profile name.")
	}
	return nil
}

// ensurePlainDir creates path (one level, mode 0700) if it is missing and checks that it is a
// plain directory.
func ensurePlainDir(path string) error {
	err := os.Mkdir(path, 0o700)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return ioErr(err, "create "+path)
	}
	return plainDir(path)
}

// strictlyInside reports whether dir lies strictly inside root, comparing the cleaned and the
// symlink-resolved spellings of both. Both must be absolute.
func strictlyInside(dir, root string) bool {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(root) {
		return false
	}
	for _, d := range spellings(dir) {
		for _, r := range spellings(root) {
			if r == string(filepath.Separator) {
				continue
			}
			rel, err := filepath.Rel(r, d)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// directChild reports whether dir is exactly root/<base> (one level below root), comparing
// cleaned and symlink-resolved spellings of root.
func directChild(dir, root string) bool {
	parent := filepath.Dir(filepath.Clean(dir))
	for _, p := range spellings(parent) {
		for _, r := range spellings(root) {
			if p == r {
				return true
			}
		}
	}
	return false
}

func spellings(p string) []string {
	out := []string{filepath.Clean(p)}
	if r, err := filepath.EvalSymlinks(p); err == nil && filepath.Clean(r) != out[0] {
		out = append(out, filepath.Clean(r))
	}
	return out
}

// removeTree deletes dir, which must be a plain directory lying exactly one level below root
// (root/<child>), where root passed launcher.CheckManagedRoot. dir itself must also pass that
// check (it is not, does not contain and is not inside a browser's default profile directory or
// the home directory). os.RemoveAll never follows symlinks inside the tree.
func removeTree(dir, root string) error {
	if err := launcher.CheckManagedRoot(root); err != nil {
		return err
	}
	if !directChild(dir, root) || !strictlyInside(dir, root) {
		return action.New(CodePathRefused, fmt.Sprintf("refusing to remove %s: it is not directly inside %s", dir, root),
			"Only directories Reya Browser created inside its own data directory are ever removed.")
	}
	if err := launcher.CheckManagedRoot(dir); err != nil {
		return err
	}
	if err := plainDir(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return ioErr(err, "remove "+dir)
	}
	return nil
}

// RemoveOwnedDir deletes dir with the same guards the profile store uses for its own
// directories: dir must be a plain directory (not a symlink) lying exactly one level below
// root, and root must pass launcher.CheckManagedRoot. The session manager uses it for the
// per-session directories of throwaway profiles.
func RemoveOwnedDir(dir, root string) error { return removeTree(dir, root) }

// treeSize sums the sizes of the regular files under dir without following symlinks.
func treeSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func ioErr(err error, what string) error {
	return action.Wrap(err, CodeIO, what+": "+err.Error(),
		"Check the permissions and free space of Reya Browser's data directory.")
}
