package replay

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Ext is the extension of a script file.
const Ext = ".json"

// Library is a folder of scripts: <root>/<name>.json, where a name's "/" is a sub-folder.
// Folders are created 0700 and files 0600; a name can never reach outside the root, and no
// folder or file on the way may be a symbolic link.
type Library struct {
	Root string
}

// Path returns the file of a script name.
func (l Library) Path(name string) (string, error) {
	if !ValidName(name) {
		return "", nameErr(name)
	}
	if l.Root == "" {
		return "", errors.New("replay: no script folder")
	}
	p := filepath.Join(l.Root, filepath.FromSlash(name)+Ext)
	rel, err := filepath.Rel(l.Root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", nameErr(name)
	}
	return p, nil
}

// noLinks fails when the root or any folder between it and p is a symbolic link, or not a
// folder. Missing folders are fine.
func (l Library) noLinks(p string) error {
	dir := filepath.Dir(p)
	for d := dir; ; d = filepath.Dir(d) {
		fi, err := os.Lstat(d)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		case fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir():
			return fmt.Errorf("replay: %s is not a plain folder", d)
		}
		if d == filepath.Clean(l.Root) || d == filepath.Dir(d) {
			return nil
		}
	}
}

// Read returns the bytes of a script file (REPLAY_NOT_FOUND when there is none).
func (l Library) Read(name string) ([]byte, string, error) {
	p, err := l.Path(name)
	if err != nil {
		return nil, "", err
	}
	if err := l.noLinks(p); err != nil {
		return nil, "", notFound(name)
	}
	// Opened without following a link, then checked as opened: a link swapped in after a
	// check is never read through.
	f, err := openNoFollow(p)
	if err != nil {
		return nil, "", notFound(name)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, "", notFound(name)
	}
	if fi.Size() > MaxBytes {
		return nil, "", action.New(CodeInvalid, fmt.Sprintf("the script is %d bytes; the limit is %d", fi.Size(), MaxBytes), "")
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > MaxBytes {
		return nil, "", action.New(CodeInvalid, "the script is larger than the limit", "")
	}
	return b, p, nil
}

// Has reports whether a script of that name exists.
func (l Library) Has(name string) bool {
	p, err := l.Path(name)
	if err != nil {
		return false
	}
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

func notFound(name string) error {
	return action.New(CodeNotFound, fmt.Sprintf("there is no replay script %q", name),
		"Save one with record(action=\"save\", name=…) from a session that did the task.")
}

// Write stores a script file. Without replace an existing script is never overwritten
// (REPLAY_EXISTS); with it the file is replaced in one rename.
func (l Library) Write(name string, b []byte, replace bool) (string, error) {
	p, err := l.Path(name)
	if err != nil {
		return "", err
	}
	if err := l.noLinks(p); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	if err := l.noLinks(p); err != nil {
		return "", err
	}
	if fi, err := os.Lstat(p); err == nil {
		if !replace {
			return "", action.New(CodeExists, fmt.Sprintf("a replay script %q exists", name),
				"Choose another name; a person can replace it with `reya-browser replay save … --force`.")
		}
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("replay: %s is not a plain file", p)
		}
	}
	if !replace {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				return "", action.New(CodeExists, fmt.Sprintf("a replay script %q exists", name), "Choose another name.")
			}
			return "", err
		}
		_, err = f.Write(b)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(p)
			return "", err
		}
		return p, nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".replay-*.tmp")
	if err != nil {
		return "", err
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o600)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), p)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return p, nil
}

// Delete removes a script file.
func (l Library) Delete(name string) error {
	p, err := l.Path(name)
	if err != nil {
		return err
	}
	if err := l.noLinks(p); err != nil {
		return notFound(name)
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return notFound(name)
	}
	return os.Remove(p)
}

// Info describes a stored script.
type Info struct {
	Name     string    `json:"name"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
	// Steps, Params and Description are filled in when the file parses; Problem says why not.
	Steps       int      `json:"steps,omitempty"`
	Params      []string `json:"params,omitempty"`
	Secrets     []string `json:"secrets,omitempty"`
	Description string   `json:"description,omitempty"`
	Problem     string   `json:"problem,omitempty"`
}

// List returns the scripts in the library, sorted by name. Files that are not scripts (names
// that do not fit, links) are skipped.
func (l Library) List() ([]Info, error) {
	var out []Info
	add := func(name, p string, fi fs.FileInfo) {
		if !ValidName(name) || !fi.Mode().IsRegular() {
			return
		}
		inf := Info{Name: name, Bytes: fi.Size(), Modified: fi.ModTime().UTC()}
		if b, _, err := l.Read(name); err != nil {
			inf.Problem = action.AsError(err).Message
		} else if s, err := Parse(b, 0); err != nil {
			inf.Problem = action.AsError(err).Message
		} else {
			inf.Steps, inf.Description, inf.Secrets = len(s.Steps), s.Description, s.SecretNames()
			for _, p := range s.Params {
				inf.Params = append(inf.Params, p.Name)
			}
		}
		out = append(out, inf)
	}
	root, err := os.Lstat(l.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if root.Mode()&fs.ModeSymlink != 0 || !root.IsDir() {
		return nil, fmt.Errorf("replay: %s is not a plain folder", l.Root)
	}
	top, err := os.ReadDir(l.Root)
	if err != nil {
		return nil, err
	}
	for _, d := range top {
		fi, err := d.Info()
		if err != nil {
			continue
		}
		switch {
		case fi.Mode().IsRegular() && strings.HasSuffix(d.Name(), Ext):
			add(strings.TrimSuffix(d.Name(), Ext), filepath.Join(l.Root, d.Name()), fi)
		case fi.IsDir() && fi.Mode()&fs.ModeSymlink == 0:
			sub, err := os.ReadDir(filepath.Join(l.Root, d.Name()))
			if err != nil {
				continue
			}
			for _, e := range sub {
				efi, err := e.Info()
				if err != nil || !efi.Mode().IsRegular() || !strings.HasSuffix(e.Name(), Ext) {
					continue
				}
				add(d.Name()+"/"+strings.TrimSuffix(e.Name(), Ext), filepath.Join(l.Root, d.Name(), e.Name()), efi)
			}
		}
	}
	// sort.Slice rather than a generic sort: one more instantiation of the generic sort costs
	// the binary more than it gains here.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
