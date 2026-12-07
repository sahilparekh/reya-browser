package secretlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// StrikesFile is the file that counts, per secret, the times its value was found where no
// secret had been typed or in what an agent sent (see Strikes).
const StrikesFile = "secret-strikes.json"

// Strikes counts strikes against secrets by name, in one small file that outlives sessions and
// the service: a strike is recorded when a secret's whole value turns up in a place the tool
// never typed it, or in the arguments of a tool call. A count at the configured limit locks the
// secret until a person clears it. The file is read and rewritten whole under the directory's
// lock, so the service and a command with its own engine count together. Nothing an agent can
// call reads, lowers or clears a count.
type Strikes struct {
	dir string

	mu     sync.Mutex
	loaded bool
	mod    time.Time
	size   int64
	doc    strikeDoc
}

// StrikeCount is one secret's count.
type StrikeCount struct {
	Name  string    `json:"-"`
	Count int       `json:"count"`
	Last  time.Time `json:"last"`
	// Where says where the last strike was seen ("output", "input", "request", "log",
	// "before", "name", "cookie").
	Where string `json:"where,omitempty"`
}

type strikeDoc struct {
	Version int                    `json:"version"`
	Secrets map[string]StrikeCount `json:"secrets"`
}

// OpenStrikes returns the counter kept in dir. Nothing is read or created until it is used.
func OpenStrikes(dir string) *Strikes { return &Strikes{dir: dir} }

func (s *Strikes) path() string { return filepath.Join(s.dir, StrikesFile) }

// Path returns the file the counts are kept in.
func (s *Strikes) Path() string { return s.path() }

// readLocked loads the file when it changed since the last read. A file that is missing counts
// nothing; one that cannot be read or parsed is an error, and callers treat every secret as
// locked until a person clears the counts.
func (s *Strikes) readLocked() error {
	fi, err := os.Lstat(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		s.loaded, s.mod, s.size, s.doc = true, time.Time{}, 0, strikeDoc{}
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", StrikesFile)
	}
	if s.loaded && fi.ModTime().Equal(s.mod) && fi.Size() == s.size {
		return nil
	}
	b, err := os.ReadFile(s.path())
	if err != nil {
		return err
	}
	var d strikeDoc
	if err := json.Unmarshal(b, &d); err != nil {
		s.loaded = false
		return fmt.Errorf("%s cannot be read: %w", StrikesFile, err)
	}
	s.loaded, s.mod, s.size, s.doc = true, fi.ModTime(), fi.Size(), d
	return nil
}

func (s *Strikes) writeLocked(d strikeDoc) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	d.Version = 1
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, StrikesFile+".*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(b, '\n'))
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), s.path())
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return werr
	}
	s.loaded = false
	return nil
}

// Add records one strike against name and returns the new count.
func (s *Strikes) Add(name, where string, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return 0, err
	}
	unlock, err := lockDir(s.dir)
	if err != nil {
		return 0, err
	}
	defer unlock()
	s.loaded = false
	if err := s.readLocked(); err != nil {
		return 0, err
	}
	d := strikeDoc{Secrets: map[string]StrikeCount{}}
	for k, v := range s.doc.Secrets {
		d.Secrets[k] = v
	}
	c := d.Secrets[name]
	c.Count, c.Last, c.Where = c.Count+1, now.UTC(), where
	d.Secrets[name] = c
	if err := s.writeLocked(d); err != nil {
		return 0, err
	}
	return c.Count, nil
}

// Count returns the strikes recorded against name. An error means the file could not be read:
// the caller treats the secret as locked.
func (s *Strikes) Count(name string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.readLocked(); err != nil {
		return 0, err
	}
	return s.doc.Secrets[name].Count, nil
}

// List returns every count, by name.
func (s *Strikes) List() ([]StrikeCount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.readLocked(); err != nil {
		return nil, err
	}
	out := make([]StrikeCount, 0, len(s.doc.Secrets))
	for k, v := range s.doc.Secrets {
		v.Name = k
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Clear removes the count of name, or every count when name is "*" (which also replaces a file
// that could not be read). It returns the names cleared.
func (s *Strikes) Clear(name string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockDir(s.dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	s.loaded = false
	rerr := s.readLocked()
	if rerr != nil && name != "*" {
		return nil, rerr
	}
	var cleared []string
	d := strikeDoc{Secrets: map[string]StrikeCount{}}
	if rerr == nil {
		for k, v := range s.doc.Secrets {
			if name == "*" || k == name {
				cleared = append(cleared, k)
				continue
			}
			d.Secrets[k] = v
		}
	}
	sort.Strings(cleared)
	if len(cleared) == 0 && rerr == nil {
		return nil, nil
	}
	if err := s.writeLocked(d); err != nil {
		return nil, err
	}
	return cleared, nil
}
