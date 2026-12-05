package stealth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// PersonaFile is the persona's file name inside a profile directory.
const PersonaFile = "persona.json"

// maxPersonaBytes bounds the persona file we read.
const maxPersonaBytes = 1 << 20

// ErrNoPersona is returned by LoadPersona when the directory has no persona
// yet. errors.Is(err, fs.ErrNotExist) is also true for it.
var ErrNoPersona = fmt.Errorf("no persona: %w", fs.ErrNotExist)

// PersonaPath returns the persona file of a profile directory.
func PersonaPath(dir string) string { return filepath.Join(dir, PersonaFile) }

// LoadPersona reads and validates dir/persona.json. A missing file or
// directory gives ErrNoPersona; a file that is not valid JSON, is written by a newer version
// or fails Validate gives CodePersonaInvalid, and the file is left untouched.
// Fields this version does not know are kept and written back by SavePersona.
//
// The caller holds the profile's lock: the store does no locking of its own.
func LoadPersona(dir string) (*Persona, error) {
	path := PersonaPath(dir)
	if err := plainDir(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNoPersona
		}
		return nil, err
	}
	f, err := openRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoPersona
	}
	if errors.Is(err, errNotRegular) {
		return nil, action.New(CodePersonaInvalid, "refusing to read "+path+": it is not a regular file",
			"Remove it; a new persona is derived on the next launch.")
	}
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxPersonaBytes+1))
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	if len(raw) > maxPersonaBytes {
		return nil, invalidFile(path, fmt.Errorf("larger than %d bytes", maxPersonaBytes))
	}
	p, err := decodePersona(raw)
	if err != nil {
		return nil, invalidFile(path, err)
	}
	if err := p.validate(); err != nil {
		return nil, invalidFile(path, err)
	}
	return p, nil
}

var errNotRegular = errors.New("not a regular file")

// openRegular opens path for reading only if it is a regular file, without
// following a symlink and without blocking on a FIFO or device that takes
// its place: the open does not wait for a writer, and the opened file must be
// the regular file that was checked.
func openRegular(path string) (*os.File, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errNotRegular
	}
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow|oNonBlock, 0)
	if err != nil {
		return nil, err
	}
	got, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !got.Mode().IsRegular() || !os.SameFile(fi, got) {
		_ = f.Close()
		return nil, errNotRegular
	}
	return f, nil
}

func invalidFile(path string, err error) error {
	return action.Wrap(err, CodePersonaInvalid, "cannot use "+path+": "+err.Error(),
		"Fix the file, or delete it to derive a new persona; the browser profile next to it is not affected.")
}

func ioErr(err error, what string) error {
	return action.Wrap(err, CodePersonaIO, "could not "+what+": "+err.Error(),
		"Check the permissions of the profile directory.")
}

// knownFields are the top-level keys Persona decodes itself.
var knownFields = func() map[string]bool {
	m := map[string]bool{}
	for _, f := range []string{"version", "created_at", "updated_at", "pinned", "engine", "host", "locale",
		"accept_language", "timezone", "geo", "screen", "window", "proxy", "geo_policy", "input"} {
		m[f] = true
	}
	return m
}()

func knownFold(k string) bool {
	for f := range knownFields {
		if strings.EqualFold(f, k) {
			return true
		}
	}
	return false
}

func decodePersona(raw []byte) (*Persona, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("not a JSON object: %w", err)
	}
	if top == nil {
		return nil, errors.New("not a JSON object")
	}
	// The version decides how the rest is read, so it is checked first: a
	// newer file is refused with that reason, not with a decoding error.
	var version int
	if v, ok := top["version"]; !ok || json.Unmarshal(v, &version) != nil {
		return nil, errors.New("missing or malformed version")
	}
	if version > PersonaVersion {
		return nil, fmt.Errorf("written by a newer version (format %d; this program reads up to %d)", version, PersonaVersion)
	}
	p := new(Persona)
	if err := json.Unmarshal(raw, p); err != nil {
		return nil, err
	}
	for k, v := range top {
		// encoding/json fills a field from a key in any case; such a key
		// kept as unknown would be written back next to the real one and
		// win again on the next load.
		if !knownFields[k] && knownFold(k) {
			return nil, fmt.Errorf("key %q differs from a known field only in case", k)
		}
		if !knownFields[k] {
			if p.extra == nil {
				p.extra = map[string][]byte{}
			}
			p.extra[k] = slices.Clone(v)
		}
	}
	return p, nil
}

// MarshalJSON writes the persona's fields in a fixed order, then any fields
// kept from a newer version in sorted order, so saving the same persona
// always gives the same bytes.
func (p *Persona) MarshalJSON() ([]byte, error) {
	type plain Persona
	raw, err := json.Marshal((*plain)(p))
	if err != nil {
		return nil, err
	}
	if len(p.extra) == 0 {
		return raw, nil
	}
	keys := make([]string, 0, len(p.extra))
	for k := range p.extra {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b bytes.Buffer
	b.Write(raw[:len(raw)-1])
	for _, k := range keys {
		kb, _ := json.Marshal(k)
		b.WriteByte(',')
		b.Write(kb)
		b.WriteByte(':')
		b.Write(p.extra[k])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// SavePersona validates p and writes it to dir/persona.json atomically
// (temporary file, fsync, rename, directory fsync), mode 0600. A missing
// profile directory is created (mode 0700); its parent must exist. It does not
// change p: callers set UpdatedAt when they change a persona.
//
// The caller holds the profile's lock: the store does no locking of its own.
func SavePersona(dir string, p *Persona) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return ioErr(err, "create the profile directory "+dir)
	}
	if err := plainDir(dir); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return action.Wrap(err, CodePersonaInvalid, "could not encode the persona: "+err.Error(), "")
	}
	return writeFileAtomic(PersonaPath(dir), append(raw, '\n'))
}

// LoadOrDerive loads the persona of dir, or derives one with Derive and saves
// it when there is none. created reports a new persona. A corrupt file is an
// error, never silently replaced.
func LoadOrDerive(dir string, host Host, o DeriveOptions) (p *Persona, created bool, err error) {
	p, err = LoadPersona(dir)
	if err == nil {
		return p, false, nil
	}
	if !errors.Is(err, ErrNoPersona) {
		return nil, false, err
	}
	if p, err = Derive(host, o); err != nil {
		return nil, false, err
	}
	if err := SavePersona(dir, p); err != nil {
		return nil, false, err
	}
	return p, true, nil
}

// plainDir checks that dir is a directory and not a symlink.
func plainDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return action.New(CodePersonaIO, fmt.Sprintf("profile directory %q is not an absolute path", dir), "")
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return ioErr(err, "use the profile directory "+dir)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return action.New(CodePersonaIO, "refusing to use "+dir+": it is not a plain directory",
			"Profiles must be plain directories; remove the link or file.")
	}
	return nil
}

// writeFileAtomic writes data to a temporary file next to path and renames
// it over path, so a crash leaves either the old or the new file. The rename
// replaces a symlink at path rather than following it.
func writeFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	removeStaleTemps(dir, filepath.Base(path))
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return ioErr(err, "write "+path)
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return ioErr(err, "write "+path)
	}
	if _, err = tmp.Write(data); err != nil {
		return ioErr(err, "write "+path)
	}
	if err = tmp.Sync(); err != nil {
		return ioErr(err, "write "+path)
	}
	if err = tmp.Close(); err != nil {
		return ioErr(err, "write "+path)
	}
	if err = os.Rename(name, path); err != nil {
		return ioErr(err, "write "+path)
	}
	syncDir(dir)
	return nil
}

// removeStaleTemps deletes temporary files an interrupted write of base
// left in dir. Writers hold the profile's lock, so none is in use.
func removeStaleTemps(dir, base string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := "." + base + ".tmp-"
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && !e.IsDir() {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// syncDir makes a rename in dir durable where the OS allows it.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
