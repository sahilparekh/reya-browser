package apikey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// maxFileBytes bounds what the store reads.
const maxFileBytes = 4 << 20

// lockWait bounds how long a change waits for another command's change to finish.
const lockWait = 5 * time.Second

// fileFormat is the store's file.
type fileFormat struct {
	Version int    `json:"version"`
	Keys    []*Key `json:"keys"`
}

const fileVersion = 1

// Store is the key file. Reads (Authenticate, Get, Active) notice a change of the file at once
// and read it again; changes (Create, Revoke, Rotate) are made under a file lock. It is safe for
// concurrent use.
type Store struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	stat    os.FileInfo // of the file last read; nil when it did not exist
	keys    map[string]*Key
	order   []*Key
	err     error  // why the file could not be read; keys are then all refused
	version uint64 // counts the reads that changed what the store holds
}

// Open returns the store at path without reading it.
func Open(path string) *Store {
	return &Store{path: path, now: time.Now, keys: map[string]*Key{}}
}

// Path is the store's file.
func (s *Store) Path() string { return s.path }

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

// Now is the store's clock.
func (s *Store) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now()
}

// Refresh reads the file again if it changed since it was last read. A file that cannot be read
// (wrong mode or owner, damaged) leaves the store refusing every key until it is fixed; the
// error says why.
func (s *Store) Refresh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshLocked()
}

func (s *Store) refreshLocked() error {
	fi, err := os.Lstat(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		if s.stat != nil || s.err != nil || len(s.keys) > 0 {
			s.stat, s.err, s.keys, s.order = nil, nil, map[string]*Key{}, nil
			s.version++
		}
		return nil
	}
	if err == nil && s.stat != nil && s.err == nil && os.SameFile(fi, s.stat) && fi.ModTime().Equal(s.stat.ModTime()) &&
		fi.Size() == s.stat.Size() && fi.Mode() == s.stat.Mode() &&
		// On Windows a change of the access list leaves time, size and mode as they were, so the
		// privacy of an unchanged file is checked again on every use.
		(runtime.GOOS != "windows" || checkPrivateFile(fi, s.path) == nil) {
		return nil
	}
	keys, order, rfi, rerr := readFile(s.path, fi, err)
	s.version++
	if rerr != nil {
		s.stat, s.err, s.keys, s.order = fi, rerr, map[string]*Key{}, nil
		return rerr
	}
	s.stat, s.err, s.keys, s.order = rfi, nil, keys, order
	return nil
}

// Err is why the file could not be read at the last refresh, or nil.
func (s *Store) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Version changes whenever a refresh found the file changed.
func (s *Store) Version() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// readFile reads and checks the key file. fi is from Lstat; the file is opened without following
// a link and checked again on the open handle, so a file swapped in between is never read. It
// returns the open file's information.
func readFile(path string, fi os.FileInfo, statErr error) (map[string]*Key, []*Key, os.FileInfo, error) {
	if statErr != nil {
		return nil, nil, nil, fmt.Errorf("apikey: %w", statErr)
	}
	if err := checkPrivateFile(fi, path); err != nil {
		return nil, nil, nil, err
	}
	f, err := os.OpenFile(path, openFlags, 0)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("apikey: %w", err)
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("apikey: %w", err)
	}
	if err := checkPrivateFile(ofi, path); err != nil {
		return nil, nil, nil, err
	}
	if !os.SameFile(fi, ofi) {
		return nil, nil, nil, fmt.Errorf("apikey: %s changed while it was read; try again", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("apikey: %w", err)
	}
	if len(b) > maxFileBytes {
		return nil, nil, nil, fmt.Errorf("apikey: %s is too large", path)
	}
	keys, order, err := parseFile(path, b)
	if err != nil {
		return nil, nil, nil, err
	}
	return keys, order, ofi, nil
}

// parseFile decodes and checks the key file's contents.
func parseFile(path string, b []byte) (map[string]*Key, []*Key, error) {
	var ff fileFormat
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ff); err != nil {
		return nil, nil, fmt.Errorf("apikey: %s is damaged: %v", path, err)
	}
	if ff.Version != fileVersion {
		return nil, nil, fmt.Errorf("apikey: %s has version %d; this build reads version %d", path, ff.Version, fileVersion)
	}
	keys := map[string]*Key{}
	order := make([]*Key, 0, len(ff.Keys))
	for i, k := range ff.Keys {
		if k == nil || len(k.ID) != idLen || !isHexLower(k.ID) || keys[k.ID] != nil {
			return nil, nil, fmt.Errorf("apikey: %s: entry %d has a missing, malformed or repeated id", path, i)
		}
		if k.Hash != "" {
			d, err := hex.DecodeString(k.Hash)
			if err != nil || len(d) != len(k.digest) {
				return nil, nil, fmt.Errorf("apikey: %s: key %s has a malformed digest", path, k.ID)
			}
			copy(k.digest[:], d)
		} else if k.Revoked == nil {
			return nil, nil, fmt.Errorf("apikey: %s: key %s has no digest and is not revoked", path, k.ID)
		}
		if k.Role != RoleAgent {
			return nil, nil, fmt.Errorf("apikey: %s: key %s has the unknown role %q", path, k.ID, clip(k.Role))
		}
		keys[k.ID] = k
		order = append(order, k)
	}
	return keys, order, nil
}

// checkPrivateFile refuses a symbolic link, anything but a regular file, a file other users may
// read or write, and a file of another user.
func checkPrivateFile(fi os.FileInfo, path string) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("apikey: %s is a symbolic link", path)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("apikey: %s is not a regular file", path)
	case osperm.TooOpen(path, fi, 0o077):
		return fmt.Errorf("apikey: %s is open to other users (%s); make it 0600", path, osperm.Describe(fi))
	}
	return checkOwner(fi, path)
}

// Authenticate checks a presented key. It returns the key when it is valid now, or why it is
// not. The work done is the same whether or not the id exists.
func (s *Store) Authenticate(tok string) (Key, Failure) {
	s.mu.Lock()
	_ = s.refreshLocked()
	broken := s.err != nil
	id, _ := parse(tok)
	k := s.keys[id]
	var cp Key
	if k != nil {
		cp = *k
	}
	now := s.now()
	s.mu.Unlock()
	var f Failure
	if k != nil {
		f = check(tok, &cp, now)
	} else {
		f = check(tok, nil, now)
	}
	if broken && f == "" {
		f = FailStore
	}
	if f != "" {
		return Key{}, f
	}
	return cp, ""
}

// Get returns the key with id, whatever its status.
func (s *Store) Get(id string) (Key, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.refreshLocked()
	if k := s.keys[id]; k != nil && s.err == nil {
		return *k, true
	}
	return Key{}, false
}

// Valid reports whether the key with id is active now, at generation gen (or any generation
// when gen is negative).
func (s *Store) Valid(id string, gen int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.refreshLocked()
	k := s.keys[id]
	return s.err == nil && k != nil && k.Status(s.now()) == StatusActive && (gen < 0 || k.Generation == gen)
}

// All returns every key the file holds, in the order they were made.
func (s *Store) All() ([]Key, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refreshLocked(); err != nil {
		return nil, err
	}
	out := make([]Key, 0, len(s.order))
	for _, k := range s.order {
		out = append(out, *k)
	}
	return out, nil
}

// ActiveCount is the number of keys active now.
func (s *Store) ActiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.refreshLocked()
	n := 0
	now := s.now()
	for _, k := range s.order {
		if k.Status(now) == StatusActive {
			n++
		}
	}
	return n
}

// Create makes a key. It returns the key's record and the whole key, which is shown once.
func (s *Store) Create(sp Spec) (Key, string, error) {
	var out Key
	var whole string
	err := s.change(func(ff *fileFormat, now time.Time) error {
		if err := sp.normalize(now); err != nil {
			return err
		}
		active := 0
		for _, k := range ff.Keys {
			if k.Status(now) == StatusActive {
				active++
				if k.Name == sp.Name {
					return fmt.Errorf("apikey: a key named %q exists; revoke it first or pick another name", sp.Name)
				}
			}
		}
		if active >= MaxActive {
			return fmt.Errorf("apikey: %d keys are active, the most the service keeps; revoke one first", active)
		}
		var id string
		for {
			var err error
			if id, whole, err = Generate(); err != nil {
				return err
			}
			if !hasID(ff.Keys, id) {
				break
			}
		}
		d := digestOf(whole)
		k := &Key{ID: id, Name: sp.Name, Role: sp.Role, Hash: hex.EncodeToString(d[:]), Created: now.UTC().Truncate(time.Second),
			Expires: sp.Expires, Generation: 1, Restrict: sp.Restrict}
		ff.Keys = append(ff.Keys, k)
		prune(ff, now)
		out = *k
		return nil
	})
	if err != nil {
		return Key{}, "", err
	}
	return out, whole, nil
}

// Revoke ends a key (by id or name) at once. A revoked key keeps its record, without its
// digest, so lists still show it.
func (s *Store) Revoke(ref string) (Key, error) {
	var out Key
	err := s.change(func(ff *fileFormat, now time.Time) error {
		k, err := find(ff.Keys, ref, now)
		if err != nil {
			return err
		}
		if k.Revoked != nil {
			return fmt.Errorf("apikey: key %s (%s) is already revoked", k.ID, k.Name)
		}
		t := now.UTC().Truncate(time.Second)
		k.Revoked, k.Hash = &t, ""
		out = *k
		return nil
	})
	return out, err
}

// Rotate gives a key (by id or name) a new secret, keeping its id, name, role, expiry and
// restrictions. The old secret stops working at once. It returns the new whole key.
func (s *Store) Rotate(ref string) (Key, string, error) {
	var out Key
	var whole string
	err := s.change(func(ff *fileFormat, now time.Time) error {
		k, err := find(ff.Keys, ref, now)
		if err != nil {
			return err
		}
		if st := k.Status(now); st != StatusActive {
			return fmt.Errorf("apikey: key %s (%s) is %s; make a new one instead", k.ID, k.Name, st)
		}
		_, w, err := Generate()
		if err != nil {
			return err
		}
		// The new secret goes with the same id.
		whole = Prefix + k.ID + w[len(Prefix)+idLen:]
		d := digestOf(whole)
		t := now.UTC().Truncate(time.Second)
		k.Hash, k.Rotated = hex.EncodeToString(d[:]), &t
		k.Generation++
		out = *k
		return nil
	})
	if err != nil {
		return Key{}, "", err
	}
	return out, whole, nil
}

func hasID(keys []*Key, id string) bool {
	for _, k := range keys {
		if k.ID == id {
			return true
		}
	}
	return false
}

// find returns the key with the id ref, or the one key not revoked named ref.
func find(keys []*Key, ref string, now time.Time) (*Key, error) {
	ref = strings.TrimSpace(ref)
	for _, k := range keys {
		if k.ID == ref {
			return k, nil
		}
	}
	var named []*Key
	for _, k := range keys {
		if k.Name == strings.ToLower(ref) && k.Revoked == nil {
			named = append(named, k)
		}
	}
	switch len(named) {
	case 0:
		return nil, fmt.Errorf("apikey: no key has the id or name %q", clip(ref))
	case 1:
		return named[0], nil
	}
	// An expired key and a newer one of the same name: the active one.
	for _, k := range named {
		if k.Status(now) == StatusActive {
			return k, nil
		}
	}
	return nil, fmt.Errorf("apikey: several keys are named %q; use the id", clip(ref))
}

// prune drops the oldest revoked or expired records past maxRecords.
func prune(ff *fileFormat, now time.Time) {
	extra := len(ff.Keys) - maxRecords
	if extra <= 0 {
		return
	}
	idx := make([]int, 0, len(ff.Keys))
	for i, k := range ff.Keys {
		if k.Status(now) != StatusActive {
			idx = append(idx, i)
		}
	}
	sort.SliceStable(idx, func(a, b int) bool { return ff.Keys[idx[a]].Created.Before(ff.Keys[idx[b]].Created) })
	drop := map[int]bool{}
	for _, i := range idx[:min(extra, len(idx))] {
		drop[i] = true
	}
	kept := ff.Keys[:0]
	for i, k := range ff.Keys {
		if !drop[i] {
			kept = append(kept, k)
		}
	}
	ff.Keys = kept
}

// change runs f on the file's contents under the store's lock file and writes the result.
func (s *Store) change(f func(*fileFormat, time.Time) error) error {
	dir := filepath.Dir(s.path)
	if err := checkPrivateDir(dir); err != nil {
		return err
	}
	lock, err := lockFile(s.path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	ff := &fileFormat{Version: fileVersion}
	fi, serr := os.Lstat(s.path)
	switch {
	case serr == nil:
		_, order, _, err := readFile(s.path, fi, nil)
		if err != nil {
			return err
		}
		ff.Keys = order
	case !errors.Is(serr, fs.ErrNotExist):
		return fmt.Errorf("apikey: %w", serr)
	}
	if err := f(ff, s.Now()); err != nil {
		return err
	}
	if err := writeFile(s.path, ff); err != nil {
		return err
	}
	s.mu.Lock()
	_ = s.refreshLocked()
	s.mu.Unlock()
	return nil
}

func lockFile(path string) (*profile.FileLock, error) {
	deadline := time.Now().Add(lockWait)
	for {
		l, held, err := profile.TryLock(path)
		if err != nil {
			return nil, fmt.Errorf("apikey: lock: %w", err)
		}
		if !held {
			return l, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("apikey: another command is changing the keys; try again")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// writeFile replaces the file atomically with mode 0600.
func writeFile(path string, ff *fileFormat) error {
	b, err := json.MarshalIndent(ff, "", "  ")
	if err != nil {
		return fmt.Errorf("apikey: %w", err)
	}
	b = append(b, '\n')
	tf, err := osperm.CreateTempPrivate(filepath.Dir(path), ".api-keys-*")
	if err != nil {
		return fmt.Errorf("apikey: %w", err)
	}
	tmp := tf.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := tf.Write(b); err != nil {
		_ = tf.Close()
		return fmt.Errorf("apikey: %w", err)
	}
	if err := tf.Sync(); err != nil {
		_ = tf.Close()
		return fmt.Errorf("apikey: %w", err)
	}
	if err := tf.Close(); err != nil {
		return fmt.Errorf("apikey: %w", err)
	}
	if err := osperm.Replace(tmp, path); err != nil {
		return fmt.Errorf("apikey: %w", err)
	}
	ok = true
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// checkPrivateDir refuses a directory that is a symbolic link, is open to group or others, or
// belongs to another user.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("apikey: %w", err)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("apikey: %s is a symbolic link", dir)
	case !fi.IsDir():
		return fmt.Errorf("apikey: %s is not a directory", dir)
	case osperm.TooOpen(dir, fi, 0o077):
		return fmt.Errorf("apikey: %s is open to other users (%s); make it 0700", dir, osperm.Describe(fi))
	}
	return checkOwner(fi, dir)
}
