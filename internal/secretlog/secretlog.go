// Package secretlog keeps the log of secret use: which secret (by name) was used, requested,
// provided or refused, in which session, on which site, and when. It never holds a value: an
// entry has no field that could carry one, and every text field is passed through the caller's
// masker before it is written.
//
// The log is a JSON-lines file, readable only by its owner (0600, in a 0700 directory). It is
// capped in size: when the next entry would take the file past its cap it is rotated
// (secret-use.jsonl.1 … .N, the oldest dropped). Only the person at this machine reads it
// (`reya-browser secret log`); no agent tool or agent route serves it.
package secretlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// FileName is the log's file name in its directory.
const FileName = "secret-use.jsonl"

// lockName is the file writers lock around a rotation and an append.
const lockName = "secret-use.lock"

// Defaults for Options.
const (
	DefaultMaxBytes = 1 << 20
	DefaultKeep     = 3
)

// Actions.
const (
	// ActionUsed: the value was typed into a page (or answered a prompt, or a proxy login).
	ActionUsed = "used"
	// ActionRefused: a use was refused (wrong site, tainted page, plain text …).
	ActionRefused = "refused"
	// ActionRequested: an agent asked the person for the secret.
	ActionRequested = "requested"
	// ActionProvided: the person supplied the value for a request.
	ActionProvided = "provided"
	// ActionRequestTimeout: a request waited its time without an answer (it stays open).
	ActionRequestTimeout = "request_timeout"
	// ActionStrike records a secret's value found outside the secret's own sites, or in what an
	// agent sent; ActionLocked the strike that reached the limit; ActionUnlocked a person
	// clearing the count.
	ActionStrike   = "strike"
	ActionLocked   = "locked"
	ActionUnlocked = "unlocked"
)

// Entry is one line of the log.
type Entry struct {
	Time    time.Time `json:"time"`
	Action  string    `json:"action"`
	Name    string    `json:"name"`
	Session string    `json:"session,omitempty"`
	Site    string    `json:"site,omitempty"`
	// Detail is a short code or note (an error code for a refusal, "host" or "vault" for where a
	// provided value went).
	Detail string `json:"detail,omitempty"`
}

// Options configure Open.
type Options struct {
	// MaxBytes caps one file (DefaultMaxBytes when 0).
	MaxBytes int64
	// Keep is how many rotated files are kept (DefaultKeep when 0).
	Keep int
	// Mask hides secret values in text; nil leaves text as it is.
	Mask func(string) string
	// Now is the clock (tests).
	Now func() time.Time
}

// Log appends entries to the secret-use log of one directory.
type Log struct {
	dir string
	o   Options
	mu  sync.Mutex
}

// Open returns the log in dir. The directory is made (0700) when it is missing; nothing is
// written until the first entry.
func Open(dir string, o Options) (*Log, error) {
	if dir == "" {
		return nil, errors.New("secretlog: no directory")
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.Keep <= 0 {
		o.Keep = DefaultKeep
	}
	if o.Mask == nil {
		o.Mask = func(s string) string { return s }
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// The directory itself must be a directory of this user's, closed to others: a symbolic
	// link could send the log anywhere, and a looser one would let others replace its files.
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("secretlog: %s is not a directory (a symbolic link is refused)", dir)
	}
	if osperm.OwnedByOther(dir, fi) && runtime.GOOS == "windows" {
		return nil, fmt.Errorf("secretlog: %s belongs to another user", dir)
	}
	if osperm.NeedsRestrict(dir, fi, 0o700) {
		if err := osperm.Restrict(dir, 0o700); err != nil {
			return nil, fmt.Errorf("secretlog: %s cannot be closed to other users: %w", dir, err)
		}
	}
	return &Log{dir: dir, o: o}, nil
}

// Path returns the current log file.
func (l *Log) Path() string { return filepath.Join(l.dir, FileName) }

// clean makes a field one short masked line.
func (l *Log) clean(s string, n int) string {
	s = l.o.Mask(s)
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

// Append writes one entry. A nil Log drops it.
func (l *Log) Append(e Entry) error {
	if l == nil {
		return nil
	}
	if e.Time.IsZero() {
		e.Time = l.o.Now()
	}
	e.Time = e.Time.UTC().Truncate(time.Millisecond)
	e.Action, e.Name = l.clean(e.Action, 40), l.clean(e.Name, 80)
	e.Session, e.Site, e.Detail = l.clean(e.Session, 80), l.clean(e.Site, 200), l.clean(e.Detail, 120)
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	unlock, err := lockDir(l.dir)
	if err != nil {
		return err
	}
	defer unlock()
	path := l.Path()
	if fi, err := os.Lstat(path); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("secretlog: %s is not a regular file", path)
		}
		if fi.Size()+int64(len(line)) > l.o.MaxBytes {
			if err := l.rotate(); err != nil {
				return err
			}
		}
	}
	// One write per entry on an O_APPEND file: entries of several writers never interleave.
	// Created private; a final link is refused. A file that already existed is checked and,
	// if others could reach it, made private before this entry is written.
	f, err := osperm.OpenAppendPrivate(path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err == nil && osperm.OwnedByOtherFile(f, fi) {
		err = fmt.Errorf("secretlog: %s is owned by another user", path)
	}
	if err == nil && osperm.TooOpenFile(f, fi, 0o077) {
		err = osperm.RestrictFile(f, 0o600)
	}
	if err != nil {
		_ = f.Close()
		return err
	}
	_, werr := f.Write(line)
	cerr := f.Close()
	return errors.Join(werr, cerr)
}

// rotate shifts the files: .Keep is dropped, .n becomes .n+1, the current file becomes .1.
func (l *Log) rotate() error {
	base := l.Path()
	_ = os.Remove(fmt.Sprintf("%s.%d", base, l.o.Keep))
	for i := l.o.Keep - 1; i >= 1; i-- {
		from := fmt.Sprintf("%s.%d", base, i)
		if _, err := os.Lstat(from); err == nil {
			if err := os.Rename(from, fmt.Sprintf("%s.%d", base, i+1)); err != nil {
				return err
			}
		}
	}
	if err := os.Rename(base, base+".1"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Read returns every entry in dir's log, oldest first (rotated files first). keep is how many
// rotated files to look at (DefaultKeep when 0). A line that does not parse is skipped and
// counted.
func Read(dir string, keep int) (entries []Entry, skipped int, err error) {
	if keep <= 0 {
		keep = DefaultKeep
	}
	base := filepath.Join(dir, FileName)
	paths := []string{}
	for i := keep; i >= 1; i-- {
		paths = append(paths, fmt.Sprintf("%s.%d", base, i))
	}
	paths = append(paths, base)
	for _, p := range paths {
		b, rerr := os.ReadFile(p)
		if errors.Is(rerr, fs.ErrNotExist) {
			continue
		}
		if rerr != nil {
			return entries, skipped, rerr
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			var e Entry
			if len(bytes.TrimSpace(sc.Bytes())) == 0 {
				continue
			}
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				skipped++
				continue
			}
			entries = append(entries, e)
		}
	}
	return entries, skipped, nil
}
