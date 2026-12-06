package profile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Fingerprint choices for Clone.
const (
	FingerprintSame = "same"
	FingerprintNew  = "new"
)

// CloneOptions configures Clone.
type CloneOptions struct {
	// Fingerprint is FingerprintSame (default: keep the source's fingerprint id) or
	// FingerprintNew.
	Fingerprint string
	// NewFingerprint returns a fresh fingerprint id for FingerprintNew. Nil leaves the id empty,
	// so the stealth layer assigns one at first launch.
	NewFingerprint func() string
	// CarryState names state files beside the profile (see WriteState) that go with its data
	// into the copy: what Reya Browser keeps about the sites in that data. Missing ones are
	// skipped.
	CarryState []string
}

// skipCopy reports whether a file or directory of a profile is left out of a clone: the
// browser's lock files and caches, which are large, machine-specific and rebuilt on demand.
func skipCopy(name string) bool {
	switch name {
	case "RunningChromeVersion", "lockfile", "DevToolsActivePort", "Cache", "Code Cache", "GPUCache",
		"ShaderCache", "GrShaderCache", "GraphiteDawnCache", "Crashpad":
		return true
	}
	return strings.HasPrefix(name, "Singleton") ||
		(strings.HasPrefix(name, "Dawn") && strings.HasSuffix(name, "Cache"))
}

// Clone copies a profile that no session uses to a new name. The copy keeps the logins
// (cookies, local storage) and the login states, and leaves out caches and lock files. Its
// creation time is reset.
func (s *Store) Clone(name, to string, o CloneOptions) (_ Info, err error) {
	switch o.Fingerprint {
	case "", FingerprintSame, FingerprintNew:
	default:
		return Info{}, action.New(CodeOptionInvalid, fmt.Sprintf("unknown fingerprint choice %q", o.Fingerprint),
			`Use "same" (keep the source's fingerprint) or "new".`)
	}
	_, n, err := s.existing(name)
	if err != nil {
		return Info{}, err
	}
	toDir, toName, err := s.dir(to)
	if err != nil {
		return Info{}, err
	}
	if toName == n {
		return Info{}, exists(toName)
	}
	src, err := s.Acquire(n, "clone")
	if err != nil {
		return Info{}, err
	}
	defer src.Release()
	if _, err := ClearStaleSingleton(src.UserDataDir(), true); err != nil {
		return Info{}, err
	}
	m, err := src.Meta()
	if err != nil {
		return Info{}, err
	}

	// Reserve the destination: the directory, then the marker that hides it from List and Get
	// until the copy is complete, then its lock (a crash leaves an unlocked, marked directory,
	// which the next Open removes).
	if err := os.Mkdir(toDir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Info{}, exists(toName)
		}
		return Info{}, ioErr(err, "create "+toDir)
	}
	defer func() {
		if err != nil {
			if rerr := removeTree(toDir, s.root); rerr != nil {
				s.log.Warn("could not remove a half-made clone", "dir", toDir, "err", rerr)
			}
		}
	}()
	marker, err := os.OpenFile(filepath.Join(toDir, cloningMarker), os.O_WRONLY|os.O_CREATE|os.O_EXCL|oNoFollow, 0o600)
	if err != nil {
		return Info{}, ioErr(err, "create the clone marker in "+toDir)
	}
	_ = marker.Close()
	lock, held, err := tryLock(filepath.Join(toDir, LockFile))
	if err != nil || held {
		if err == nil {
			err = errors.New("the new profile's lock is held")
		}
		return Info{}, ioErr(err, "lock "+toDir)
	}
	defer unlock(lock)

	if err := copyTree(src.UserDataDir(), filepath.Join(toDir, UserDataDir)); err != nil {
		return Info{}, err
	}
	for _, st := range o.CarryState {
		if err := stateName(st); err != nil {
			return Info{}, err
		}
		from := filepath.Join(src.Dir(), st)
		fi, err := os.Lstat(from)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Info{}, ioErr(err, "read "+from)
		}
		if !fi.Mode().IsRegular() {
			return Info{}, action.New(CodePathRefused, "refusing to copy "+from+": it is not a regular file", "Remove it.")
		}
		if err := copyFile(from, filepath.Join(toDir, st)); err != nil {
			return Info{}, err
		}
	}
	m.Name = toName
	m.CreatedAt = s.now().UTC()
	m.LastUsedAt = time.Time{}
	m.LastSession = ""
	if o.Fingerprint == FingerprintNew {
		m.FingerprintID = ""
		if o.NewFingerprint != nil {
			m.FingerprintID = o.NewFingerprint()
		}
	}
	if err := writeMeta(toDir, m); err != nil {
		return Info{}, err
	}
	if err := os.Remove(filepath.Join(toDir, cloningMarker)); err != nil {
		return Info{}, ioErr(err, "finish the clone "+toDir)
	}
	return s.info(toName, m, false), nil
}

// copyTree copies the regular files and directories of src into dst (which must not exist),
// leaving out skipCopy entries and every symlink. Files are created with O_EXCL, mode 0600;
// directories with mode 0700.
func copyTree(src, dst string) error {
	if err := plainDir(src); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ensurePlainDir(dst)
		}
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return ioErr(err, "read "+path)
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if rel != "." && skipCopy(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			return nil
		case d.IsDir():
			if err := os.Mkdir(target, 0o700); err != nil {
				return ioErr(err, "create "+target)
			}
			return nil
		case d.Type().IsRegular():
			return copyFile(path, target)
		default:
			return nil // sockets, pipes, devices
		}
	})
}

func copyFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return ioErr(err, "read "+src)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|oNoFollow, 0o600)
	if err != nil {
		return ioErr(err, "create "+dst)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return ioErr(err, "copy "+src)
	}
	if err := out.Close(); err != nil {
		return ioErr(err, "copy "+src)
	}
	return nil
}

// sweepUnfinishedClones removes clone directories left behind by a crash: marked as unfinished
// and not locked by a clone in progress.
func (s *Store) sweepUnfinishedClones() {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if _, err := NormalizeName(e.Name()); err != nil {
			continue
		}
		dir := filepath.Join(s.root, e.Name())
		if _, err := os.Lstat(filepath.Join(dir, cloningMarker)); err != nil {
			continue
		}
		lock, held, err := tryLock(filepath.Join(dir, LockFile))
		if err != nil || held {
			continue
		}
		rerr := removeTree(dir, s.root)
		unlock(lock)
		if rerr != nil {
			s.log.Warn("could not remove an unfinished clone", "dir", dir, "err", rerr)
		} else {
			s.log.Info("removed an unfinished clone", "dir", dir)
		}
	}
}
