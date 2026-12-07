package record

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// Masker hides secret values in text. The runtime passes the agent channel's masker, so the
// log hides exactly what an agent would be shown hidden.
type Masker interface {
	MaskString(s string) string
	MaskBytes(b []byte) []byte
}

// ReadyMasker is a Masker that can stop working (its secret sources closed while the service
// stops). While Ready reports false, entries are withheld rather than written or read back.
type ReadyMasker interface {
	Masker
	Ready() bool
}

// Options configure a Store.
type Options struct {
	// Root is the recordings directory (normally <data>/recordings). Required.
	Root string
	// Masker hides secret values in everything written. Nil writes text as it is given, which
	// is only right for tests and for reading back what an earlier process wrote.
	Masker Masker
	// Bus receives action.done and record.limit events. Nil publishes nothing.
	Bus events.Bus
	// Retention removes recordings this long after their last write; 0 keeps them.
	Retention time.Duration
	// MaxSessionBytes caps one session's log and screenshots; 0 means 256 MiB.
	MaxSessionBytes int64
	// MaxFileBytes rotates actions.jsonl at this size; 0 means 64 MiB.
	MaxFileBytes int64
	// DOMRate and DOMBurst bound the DOM events one session stores: a token bucket of raw bytes
	// refilled at DOMRate per second (0: 256 KiB) holding at most DOMBurst (0: 16 seconds' worth,
	// at least 4 MiB). DOMMaxBytes caps a session's compressed DOM recording (0: 256 MiB).
	DOMRate, DOMBurst, DOMMaxBytes int64
	// ReadOnly opens an existing root without sweeping or creating anything (offline readers).
	ReadOnly bool
	// Logger receives diagnostics; never secret values.
	Logger *slog.Logger
	// Now replaces the clock (tests).
	Now func() time.Time
}

// Limits on what one entry keeps. Text is masked whole first, then cut.
const (
	maxArgString   = 2000
	maxResultText  = 300
	maxNoticeText  = 300
	maxNotices     = 20
	maxDataBytes   = 2048
	maxLineBytes   = 256 << 10
	maxThumbBytes  = 1 << 20
	sweepEvery     = 6 * time.Hour
	defaultSession = 256 << 20
	defaultFile    = 64 << 20
)

// Store holds the recordings of one data directory.
type Store struct {
	o   Options
	log *slog.Logger

	mu   sync.Mutex
	logs map[string]*sessionLog // live sessions, by id
	// ended holds the logs of sessions that ended within lateWindow: a command that finishes
	// just after its session ended (the close itself) is still written to that session's log.
	ended map[string]*sessionLog
	names map[string]string // session name → id of its latest log in this process
	// failed holds sessions whose log could not be opened, and when: no new directory is tried
	// for them until openRetry has passed.
	failed map[string]time.Time
	closed bool
	stop   chan struct{}
	wg     sync.WaitGroup
}

// sessionLog is the open log of one live session.
type sessionLog struct {
	mu      sync.Mutex
	dir     string
	meta    Meta
	f       *os.File
	size    int64 // of actions.jsonl
	bytes   int64 // everything written for the session
	seq     int64
	parts   int
	broken  bool // the open file is gone (a failed rotation): reopen before the next write
	limited bool
	ended   bool
	endedAt atomic.Int64 // unix nanoseconds; read under Store.mu or sessionLog.mu
	// domResync is set by ResyncDOM, without mu; the next DOM append acts on it.
	domResync atomic.Bool
	dom       *domStream // the DOM recording, once a batch arrived (dom.go)
	// stamps are the entries' stamps (Entry.Stamp), by sequence number less one. Entries
	// written by an earlier run of the program have none, and count as stale.
	stamps []uint64
}

// stampOf returns the stamp of the entry numbered seq, or zero when there is none. l.mu is held.
func (l *sessionLog) stampOf(seq int64) uint64 {
	if seq < 1 || seq > int64(len(l.stamps)) {
		return 0
	}
	return l.stamps[seq-1]
}

// lateWindow is how long after a session ended a command of it is still added to its log.
const lateWindow = time.Minute

// openRetry is how long a session whose log could not be opened is left alone.
const openRetry = time.Minute

// staleExport is the age at which a leftover temporary export file is removed.
const staleExport = time.Hour

// Meta describes one recording (meta.json).
type Meta struct {
	V       int        `json:"v"`
	Session string     `json:"session"`
	Name    string     `json:"name,omitempty"`
	Profile string     `json:"profile,omitempty"`
	Created time.Time  `json:"created"`
	Ended   *time.Time `json:"ended,omitempty"`
	Entries int64      `json:"entries"`
	Bytes   int64      `json:"bytes"`
	Limited bool       `json:"limited,omitempty"`
	Network bool       `json:"network,omitempty"`
	// DOM describes the session's DOM recording, when it has one.
	DOM *DOMMeta `json:"dom,omitempty"`
	// Live is set on recordings of sessions this process still runs; Dir is where it is.
	Live bool   `json:"live,omitempty"`
	Dir  string `json:"-"`
}

// SessionRef names the session an entry belongs to.
type SessionRef struct {
	ID, Name, Profile string
}

var idPattern = regexp.MustCompile(`^s_[a-z0-9]{1,32}$`)

// Open opens (and creates) the recordings directory and starts the retention sweep.
func Open(o Options) (*Store, error) {
	if o.Root == "" {
		return nil, errors.New("record: root is required")
	}
	if o.MaxSessionBytes <= 0 {
		o.MaxSessionBytes = defaultSession
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = defaultFile
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Store{o: o, log: o.Logger, logs: map[string]*sessionLog{}, ended: map[string]*sessionLog{}, names: map[string]string{},
		failed: map[string]time.Time{}, stop: make(chan struct{})}
	if o.ReadOnly {
		return s, nil
	}
	if err := os.MkdirAll(o.Root, 0o700); err != nil {
		return nil, fmt.Errorf("record: %w", err)
	}
	s.sweepTemps()
	if o.Retention > 0 {
		s.wg.Add(1)
		go s.sweeper()
	}
	return s, nil
}

// Root returns the recordings directory.
func (s *Store) Root() string { return s.o.Root }

// Close ends every open log and stops the sweep.
func (s *Store) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.stop)
	ids := make([]string, 0, len(s.logs))
	for id := range s.logs {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.End(id)
	}
	s.wg.Wait()
}

func (s *Store) sweeper() {
	defer s.wg.Done()
	s.Sweep()
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.Sweep()
		}
	}
}

// sweepTemps removes temporary export files (".export-*.zip") older than staleExport, left in
// the root by a process that stopped while it built a trace.
func (s *Store) sweepTemps() {
	if s.o.ReadOnly {
		return
	}
	old, _ := filepath.Glob(filepath.Join(s.o.Root, ".export-*.zip"))
	for _, p := range old {
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && s.o.Now().Sub(fi.ModTime()) > staleExport {
			_ = os.Remove(p)
		}
	}
}

// Sweep removes recordings whose last write is older than the retention period, and returns
// how many it removed. Recordings of live sessions are kept. Stale temporary export files go too.
func (s *Store) Sweep() int {
	s.sweepTemps()
	if s.o.Retention <= 0 || s.o.ReadOnly {
		return 0
	}
	ents, err := os.ReadDir(s.o.Root)
	if err != nil {
		return 0
	}
	cutoff := s.o.Now().Add(-s.o.Retention)
	live := map[string]bool{}
	s.mu.Lock()
	for _, l := range s.logs {
		live[filepath.Base(l.dir)] = true
	}
	s.mu.Unlock()
	removed := 0
	for _, e := range ents {
		if !e.IsDir() || live[e.Name()] || !idPattern.MatchString(strings.SplitN(e.Name(), ".", 2)[0]) {
			continue
		}
		dir := filepath.Join(s.o.Root, e.Name())
		if newest(dir).After(cutoff) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			s.log.Warn("an expired recording could not be removed", "dir", e.Name(), "err", err)
			continue
		}
		removed++
	}
	return removed
}

// newest is the latest modification time of a recording's top-level files.
func newest(dir string) time.Time {
	var t time.Time
	if fi, err := os.Stat(dir); err == nil {
		t = fi.ModTime()
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && fi.ModTime().After(t) {
			t = fi.ModTime()
		}
	}
	return t
}

// open returns the live log of a session, creating its directory on first use.
func (s *Store) open(ref SessionRef) (*sessionLog, error) {
	if !idPattern.MatchString(ref.ID) {
		return nil, fmt.Errorf("record: bad session id %q", ref.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.o.ReadOnly {
		return nil, action.New(CodeUnavailable, "recording is closed", "")
	}
	if l := s.logs[ref.ID]; l != nil {
		return l, nil
	}
	if l := s.ended[ref.ID]; l != nil && s.o.Now().Sub(time.Unix(0, l.endedAt.Load())) < lateWindow {
		return l, nil
	}
	if at, ok := s.failed[ref.ID]; ok {
		if s.o.Now().Sub(at) < openRetry {
			return nil, action.New(CodeUnavailable, "this session's recording could not be opened", "Check that the data folder is writable.")
		}
		delete(s.failed, ref.ID)
	}
	if !s.maskerReady() {
		return nil, action.New(CodeUnavailable, "recording is closed", "")
	}
	l, err := s.create(ref)
	if err != nil {
		s.failed[ref.ID] = s.o.Now()
		s.log.Warn("a session's recording could not be opened", "session", ref.ID, "err", err)
		return nil, err
	}
	s.logs[ref.ID] = l
	if ref.Name != "" {
		s.names[strings.ToLower(ref.Name)] = ref.ID
	}
	return l, nil
}

// create makes a session's recording directory, its log file and meta.json. A directory it made
// is removed again when a later step fails.
func (s *Store) create(ref SessionRef) (*sessionLog, error) {
	// Ids are random; a directory left by an earlier process under the same id is kept apart.
	dir := filepath.Join(s.o.Root, ref.ID)
	for i := 2; ; i++ {
		if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
			break
		}
		dir = filepath.Join(s.o.Root, ref.ID+"."+strconv.Itoa(i))
	}
	if err := os.MkdirAll(filepath.Join(dir, "thumbs"), 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "actions.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	l := &sessionLog{dir: dir, f: f,
		meta: Meta{V: Version, Session: ref.ID, Name: ref.Name, Profile: ref.Profile, Created: s.o.Now().UTC()}}
	l.meta.Name = s.maskString(l.meta.Name)
	l.meta.Profile = s.maskString(l.meta.Profile)
	if err := writeJSONFile(filepath.Join(dir, "meta.json"), l.meta); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return l, nil
}

// maskerReady reports whether the masker works (always, for one that cannot stop).
func (s *Store) maskerReady() bool {
	if r, ok := s.o.Masker.(ReadyMasker); ok {
		return r.Ready()
	}
	return true
}

// Append writes e to its session's log: it assigns the id and sequence number, writes the
// screenshots set with SetThumbs, masks every string, and publishes action.done. It returns
// the stored entry's id. A session past its size limit is not logged (CodeLimit); the first
// such refusal also publishes record.limit, and reports first=true.
func (s *Store) Append(ref SessionRef, e *Entry) (id string, first bool, err error) {
	l, err := s.open(ref)
	if err != nil {
		return "", false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended && s.o.Now().Sub(time.Unix(0, l.endedAt.Load())) >= lateWindow {
		return "", false, action.New(CodeUnavailable, "the session's recording has ended", "")
	}
	if l.limited {
		return "", false, limitErr()
	}
	if l.bytes >= s.o.MaxSessionBytes {
		l.limited, l.meta.Limited = true, true
		_ = writeJSONFile(filepath.Join(l.dir, "meta.json"), l.meta)
		s.publish(ref.ID, "", EventLimit, map[string]any{"bytes": l.bytes, "limit": s.o.MaxSessionBytes})
		return "", true, limitErr()
	}
	l.seq++
	e.V, e.Seq, e.Session = Version, l.seq, ref.ID
	e.ID = fmt.Sprintf("a_%06d", l.seq)
	if e.TS.IsZero() {
		e.TS = s.o.Now()
	}
	e.TS = e.TS.UTC()
	s.writeThumbs(l, e)
	line := s.encode(e)
	write := s.writeLine
	if l.ended {
		write = s.writeLate
	}
	if err := write(l, line); err != nil {
		l.seq--
		return "", false, err
	}
	l.meta.Entries = l.seq
	for int64(len(l.stamps)) < l.seq-1 {
		l.stamps = append(l.stamps, 0)
	}
	l.stamps = append(l.stamps[:l.seq-1], e.Stamp)
	if l.ended {
		l.meta.Bytes = l.bytes
		_ = writeJSONFile(filepath.Join(l.dir, "meta.json"), l.meta)
	}
	s.markAction(l, e)
	s.publishAt(e.Stamp, ref.ID, e.Tab, EventActionDone, Summarize(e))
	return e.ID, false, nil
}

func limitErr() error {
	return action.New(CodeLimit, "this session's recording reached its size limit; later commands are not logged",
		"Ask the user to raise record.max_session_mb, or start a new session.")
}

// writeThumbs stores the entry's screenshots and records their paths.
func (s *Store) writeThumbs(l *sessionLog, e *Entry) {
	for _, t := range []struct {
		which string
		data  []byte
		set   func(string)
	}{
		{"before", e.thumbBytes.before, func(p string) { e.thumbs().Before = p }},
		{"after", e.thumbBytes.after, func(p string) { e.thumbs().After = p }},
	} {
		if len(t.data) == 0 {
			continue
		}
		if len(t.data) > maxThumbBytes {
			e.Notes = append(e.Notes, t.which+" screenshot left out: larger than 1 MiB")
			continue
		}
		rel := filepath.ToSlash(filepath.Join("thumbs", e.ID+"."+t.which+".jpg"))
		if err := os.WriteFile(filepath.Join(l.dir, rel), t.data, 0o600); err != nil {
			e.Notes = append(e.Notes, t.which+" screenshot could not be saved")
			continue
		}
		l.bytes += int64(len(t.data))
		t.set(rel)
	}
	e.thumbBytes = thumbData{}
}

func (e *Entry) thumbs() *Thumbs {
	if e.Thumbs == nil {
		e.Thumbs = &Thumbs{}
	}
	return e.Thumbs
}

func (s *Store) writeLine(l *sessionLog, line []byte) error {
	if l.broken {
		if err := s.reopen(l); err != nil {
			return err
		}
	}
	if l.size > 0 && l.size+int64(len(line)) > s.o.MaxFileBytes {
		if err := s.rotate(l); err != nil {
			return err
		}
	}
	return appendLine(l, l.f, line)
}

// writeLate adds a line to the log of a session that has ended.
func (s *Store) writeLate(l *sessionLog, line []byte) error {
	f, err := os.OpenFile(filepath.Join(l.dir, "actions.jsonl"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	err = appendLine(l, f, line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// appendLine writes one line to f. A write that fails part-way is cut off again, so the next
// line does not join a partial one; if that fails too, a newline ends the partial line.
func appendLine(l *sessionLog, f *os.File, line []byte) error {
	n, err := f.Write(line)
	if err == nil {
		l.size += int64(n)
		l.bytes += int64(n)
		return nil
	}
	if n > 0 {
		if terr := f.Truncate(l.size); terr != nil {
			if m, _ := f.Write([]byte{'\n'}); m == 1 {
				n++
			}
			l.size += int64(n)
			l.bytes += int64(n)
		}
	}
	return err
}

// reopen opens actions.jsonl again after a rotation left the log without a file.
func (s *Store) reopen(l *sessionLog) error {
	cur := filepath.Join(l.dir, "actions.jsonl")
	f, err := os.OpenFile(cur, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	l.f, l.size, l.broken = f, fi.Size(), false
	return nil
}

// rotate moves actions.jsonl to the next actions.N.jsonl and starts a new one. A rotation that
// fails part-way leaves the log writable: the current file is reopened.
func (s *Store) rotate(l *sessionLog) error {
	if err := l.f.Close(); err != nil {
		l.broken = true
		return err
	}
	cur := filepath.Join(l.dir, "actions.jsonl")
	if err := os.Rename(cur, filepath.Join(l.dir, fmt.Sprintf("actions.%d.jsonl", l.parts+1))); err != nil {
		// Keep writing to the current file, past its size, rather than not at all.
		l.broken = true
		if rerr := s.reopen(l); rerr != nil {
			return rerr
		}
		return nil
	}
	l.parts++
	f, err := os.OpenFile(cur, os.O_WRONLY|os.O_CREATE|os.O_APPEND|os.O_EXCL, 0o600)
	if err != nil {
		l.broken = true
		return err
	}
	l.f, l.size = f, 0
	return nil
}

// encode masks every string of e and returns its JSON line. The line is masked once more as
// bytes; if that leaves it unreadable, only a stub that says so is stored.
func (s *Store) encode(e *Entry) []byte {
	s.sanitize(e)
	b, err := marshal(e)
	if err == nil && len(b) > maxLineBytes {
		// Drop the bulky parts first.
		e.Args, e.Targets = json.RawMessage(`{"_omitted":"too large to keep"}`), nil
		if e.Result != nil {
			e.Result.Data, e.Result.Text = nil, ""
		}
		b, err = marshal(e)
	}
	if err == nil && !s.maskerReady() {
		err = errors.New("the masker is not working")
	}
	if err == nil && s.o.Masker != nil {
		if b = s.maskEntry(e); b == nil {
			err = errors.New("masked line is not an entry")
		}
	}
	if err != nil || len(b) > maxLineBytes {
		b = withheld(e)
	}
	return append(b, '\n')
}

// maskEntry encodes e and masks the whole line once more as bytes, and returns nil when the
// masked line no longer decodes as an entry. The store's own fields (version, ids, sequence
// number, time, duration, outcome, step, sizes, screenshot paths) are set aside while the line
// is masked and put back afterwards: they are not text anyone wrote, and a run of digits in them
// that happens to be a piece of a typed secret (its last four characters "9931" inside a
// timestamp's fraction, a duration or a size) would otherwise become a label, turning the line
// into one that no longer decodes, and the entry would be missing from what is read back.
func (s *Store) maskEntry(e *Entry) []byte {
	c := *e
	c.V, c.ID, c.Seq, c.Session, c.TS, c.MS, c.OK = 0, "", 0, "", time.Time{}, 0, false
	c.Parent, c.Step, c.Private, c.Thumbs = "", nil, false, nil
	if r := e.Result; r != nil {
		rc := *r
		rc.Changed, rc.TextBytes, rc.DataBytes = false, 0, 0
		if sn := r.Snapshot; sn != nil {
			snc := *sn
			snc.Refs, snc.Bytes, snc.Truncated = 0, 0, false
			rc.Snapshot = &snc
		}
		rc.Artifacts = slices.Clone(r.Artifacts)
		for i := range rc.Artifacts {
			rc.Artifacts[i].Bytes = 0
		}
		c.Result = &rc
	}
	b, err := marshal(&c)
	if err != nil {
		return nil
	}
	b = s.o.Masker.MaskBytes(b)
	var out Entry
	if !json.Valid(b) || json.Unmarshal(b, &out) != nil {
		return nil
	}
	out.V, out.ID, out.Seq, out.Session, out.TS, out.MS, out.OK = e.V, e.ID, e.Seq, e.Session, e.TS, e.MS, e.OK
	out.Parent, out.Step, out.Private, out.Thumbs = e.Parent, e.Step, e.Private, e.Thumbs
	if (out.Result == nil) != (e.Result == nil) {
		return nil
	}
	if r, o := e.Result, out.Result; r != nil {
		o.Changed, o.TextBytes, o.DataBytes = r.Changed, r.TextBytes, r.DataBytes
		if (o.Snapshot == nil) != (r.Snapshot == nil) || len(o.Artifacts) != len(r.Artifacts) {
			return nil
		}
		if r.Snapshot != nil {
			o.Snapshot.Refs, o.Snapshot.Bytes, o.Snapshot.Truncated = r.Snapshot.Refs, r.Snapshot.Bytes, r.Snapshot.Truncated
		}
		for i := range r.Artifacts {
			o.Artifacts[i].Bytes = r.Artifacts[i].Bytes
		}
	}
	if b, err = marshal(&out); err != nil {
		return nil
	}
	return b
}

// withheld is the line kept for an entry that could not be checked for secret values: its
// numbering, time, tool and outcome only.
func withheld(e *Entry) []byte {
	stub := Entry{V: e.V, ID: e.ID, Seq: e.Seq, Session: e.Session, TS: e.TS, Tool: e.Tool, MS: e.MS, OK: e.OK,
		Notes: []string{"entry withheld: it could not be checked for secret values"}}
	if !toolName.MatchString(stub.Tool) {
		stub.Tool = "unknown"
	}
	if !idPattern.MatchString(stub.Session) {
		stub.Session = ""
	}
	b, _ := marshal(stub)
	return b
}

// toolName is what a tool name looks like; anything else is not kept in a withheld entry.
var toolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// remask masks a stored line again for reading: a value the masker learned after the line was
// written is hidden too (the store's own fields are left as they are, see maskEntry). It returns
// nil for a line that is not JSON, and a withheld entry for one that the masker leaves
// unreadable, when the masker does not work, or for a line that does not decode as an entry (one
// an older build wrote with a label in its timestamp): an entry that was written is never
// missing from what is read back.
func (s *Store) remask(line []byte) []byte {
	if !json.Valid(line) {
		return nil
	}
	var e Entry
	if err := json.Unmarshal(line, &e); err != nil {
		var h struct {
			V       int    `json:"v"`
			ID      string `json:"id"`
			Seq     int64  `json:"seq"`
			Session string `json:"session"`
			Tool    string `json:"tool"`
			MS      int64  `json:"ms"`
			OK      bool   `json:"ok"`
		}
		_ = json.Unmarshal(line, &h)
		return withheld(&Entry{V: h.V, ID: h.ID, Seq: h.Seq, Session: h.Session, Tool: h.Tool, MS: h.MS, OK: h.OK})
	}
	if s.o.Masker == nil {
		return line
	}
	if s.maskerReady() {
		if b := s.maskEntry(&e); b != nil {
			return b
		}
	}
	return withheld(&e)
}

// marshal encodes v as JSON without HTML escaping, so stored text keeps the spelling the masker
// knows (and placeholders stay readable).
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (s *Store) maskString(v string) string {
	if v == "" || s.o.Masker == nil {
		return v
	}
	return s.o.Masker.MaskString(v)
}

// clipped masks v whole, then cuts it to n runes.
func (s *Store) clipped(v string, n int) string {
	v = s.maskString(v)
	if utf8.RuneCountInString(v) <= n {
		return v
	}
	r := []rune(v)
	return string(r[:n]) + "…"
}

// sanitize masks every string of e in place, and caps long text.
func (s *Store) sanitize(e *Entry) {
	e.Source = s.clipped(e.Source, 32)
	e.Caller = s.clipped(e.Caller, 200)
	e.Replay = s.clipped(e.Replay, 64)
	e.Tool, e.Action = s.clipped(e.Tool, 64), s.clipped(e.Action, 64)
	e.Tab = s.clipped(e.Tab, 64)
	e.URLBefore, e.URLAfter = s.clipped(e.URLBefore, 2000), s.clipped(e.URLAfter, 2000)
	e.TitleAfter = s.clipped(e.TitleAfter, 300)
	e.Args = s.maskJSON(e.Args, maxArgString, 0)
	if e.Error != nil {
		e.Error.Code = s.clipped(e.Error.Code, 64)
		e.Error.Message = s.clipped(e.Error.Message, 1000)
		e.Error.Hint = s.clipped(e.Error.Hint, 1000)
	}
	if r := e.Result; r != nil {
		if len(r.Notices) > maxNotices {
			r.Notices = r.Notices[:maxNotices]
		}
		for i := range r.Notices {
			r.Notices[i].Type = s.clipped(r.Notices[i].Type, 64)
			r.Notices[i].Text = s.clipped(r.Notices[i].Text, maxNoticeText)
		}
		r.Text = s.clipped(r.Text, maxResultText)
		r.Data = s.maskJSON(r.Data, maxArgString, maxDataBytes)
		for i := range r.Artifacts {
			r.Artifacts[i].Kind = s.clipped(r.Artifacts[i].Kind, 64)
			r.Artifacts[i].Path = s.clipped(r.Artifacts[i].Path, 1000)
		}
		if sn := r.Snapshot; sn != nil {
			sn.Kind = s.clipped(sn.Kind, 16)
		}
	}
	for i := range e.Targets {
		t := &e.Targets[i]
		t.Desc, t.Ref = s.clipped(t.Desc, 300), s.clipped(t.Ref, 32)
		t.Role, t.Name = s.clipped(t.Role, 64), s.clipped(t.Name, 300)
		t.Locators = s.maskJSON(t.Locators, 500, 8<<10)
	}
	for i := range e.Notes {
		e.Notes[i] = s.clipped(e.Notes[i], 500)
	}
}

// maskJSON returns raw with every string, object key and number masked (numbers by their
// text), strings cut to maxString runes after masking. With maxBytes > 0 a result longer than
// that is dropped (nil). JSON that does not parse is dropped too: what cannot be checked is not
// kept.
func (s *Store) maskJSON(raw json.RawMessage, maxString, maxBytes int) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return json.RawMessage(`{"_omitted":"could not be checked for secret values"}`)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case string:
			return s.clipped(t, maxString)
		case json.Number:
			if m := s.maskString(string(t)); m != string(t) {
				return m
			}
			return t
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, x := range t {
				out[s.clipped(k, 200)] = walk(x)
			}
			return out
		}
		return v
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(walk(v)); err != nil {
		return nil
	}
	out := bytes.TrimRight(buf.Bytes(), "\n")
	if maxBytes > 0 && len(out) > maxBytes {
		return nil
	}
	return json.RawMessage(out)
}

func (s *Store) publish(session, tab, typ string, data any) {
	s.publishAt(0, session, tab, typ, data)
}

// publishAt is publish for an event that tells of something captured at stamp (Entry.Stamp);
// zero leaves the stamp to the bus.
func (s *Store) publishAt(stamp uint64, session, tab, typ string, data any) {
	if s.o.Bus == nil {
		return
	}
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	s.o.Bus.Publish(events.Event{Session: session, Tab: tab, Type: typ, Data: b, Stamp: stamp})
}

// stampsOf returns the stamps of the entries numbered seqs in the log of session id, in the
// same order. A session that is not live in this process has none: every stamp is zero.
func (s *Store) stampsOf(id string, seqs []int64) []uint64 {
	out := make([]uint64, len(seqs))
	s.mu.Lock()
	l := s.logs[id]
	s.mu.Unlock()
	if l == nil {
		return out
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, q := range seqs {
		out[i] = l.stampOf(q)
	}
	return out
}

// End closes a session's log and records when it ended. Later appends for it are refused.
func (s *Store) End(id string) {
	now := s.o.Now().UTC()
	s.mu.Lock()
	l := s.logs[id]
	delete(s.logs, id)
	for k, x := range s.ended {
		if e := x.endedAt.Load(); e != 0 && now.Sub(time.Unix(0, e)) >= lateWindow {
			delete(s.ended, k)
		}
	}
	if l != nil {
		l.endedAt.CompareAndSwap(0, now.UnixNano())
		s.ended[id] = l
	}
	s.mu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return
	}
	l.ended = true
	_ = l.f.Close()
	s.endDOM(l)
	l.meta.Ended, l.meta.Bytes = &now, l.bytes
	if _, err := os.Stat(filepath.Join(l.dir, "network.har")); err == nil {
		l.meta.Network = true
	}
	if err := writeJSONFile(filepath.Join(l.dir, "meta.json"), l.meta); err != nil {
		s.log.Warn("a recording's meta file could not be written", "session", id, "err", err)
	}
}

// Has reports whether a live session has a log in this process.
func (s *Store) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logs[id] != nil
}

// SaveNetwork writes a live session's network log to network.har in its recording, through
// write. It does nothing for a session that logged nothing.
func (s *Store) SaveNetwork(id string, write func(io.Writer) error) error {
	s.mu.Lock()
	l := s.logs[id]
	s.mu.Unlock()
	if l == nil {
		return nil
	}
	// The log's lock is taken only to move the file into place: entries are written and read
	// meanwhile. l.dir does not change.
	final := filepath.Join(l.dir, "network.har")
	tmp, err := os.CreateTemp(l.dir, ".network-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	bw := bufio.NewWriterSize(tmp, 64<<10)
	if err := write(bw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return err
	}
	fi, _ := tmp.Stat()
	if err := tmp.Close(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return nil
	}
	if err := os.Rename(name, final); err != nil {
		return err
	}
	if fi != nil {
		l.bytes += fi.Size()
	}
	l.meta.Network = true
	return nil
}

// ---- reading ----

// Find returns the recording of a session by id or name: the live one of this process first,
// then the newest one on disk.
func (s *Store) Find(ref string) (Meta, bool) {
	if ref == "" {
		return Meta{}, false
	}
	s.mu.Lock()
	id := ref
	if l := s.logs[ref]; l == nil {
		if x, ok := s.names[strings.ToLower(ref)]; ok {
			id = x
		}
	}
	if l := s.logs[id]; l != nil {
		s.mu.Unlock()
		return l.snapshot(), true
	}
	s.mu.Unlock()
	var best Meta
	found := false
	for _, m := range s.List() {
		if m.Session == ref || m.Session == id || strings.EqualFold(m.Name, ref) {
			if !found || m.Created.After(best.Created) {
				best, found = m, true
			}
		}
	}
	return best, found
}

func (l *sessionLog) snapshot() Meta {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.meta
	m.Bytes, m.Entries, m.Limited, m.Live, m.Dir = l.bytes, l.seq, l.limited, true, l.dir
	if d := l.dom; d != nil {
		dm := cloneDOMMeta(d.meta)
		dm.Bytes = d.bytes()
		m.DOM = dm
	}
	return m
}

// List returns every recording, newest first.
func (s *Store) List() []Meta {
	ents, err := os.ReadDir(s.o.Root)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	live := map[string]*sessionLog{}
	for _, l := range s.logs {
		live[l.dir] = l
	}
	s.mu.Unlock()
	var out []Meta
	for _, e := range ents {
		if !e.IsDir() || !idPattern.MatchString(strings.SplitN(e.Name(), ".", 2)[0]) {
			continue
		}
		dir := filepath.Join(s.o.Root, e.Name())
		if l := live[dir]; l != nil {
			out = append(out, l.snapshot())
			continue
		}
		var m Meta
		b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
		if err != nil || json.Unmarshal(b, &m) != nil || m.Session == "" {
			continue
		}
		m.Dir = dir
		if m.Ended == nil {
			// The process that wrote it stopped without closing it: count what is there.
			m.Entries, m.Bytes = countEntries(dir)
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

func countEntries(dir string) (n, size int64) {
	for _, p := range logParts(dir) {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), maxLineBytes+1)
		for sc.Scan() {
			n++
		}
		if fi, err := f.Stat(); err == nil {
			size += fi.Size()
		}
		_ = f.Close()
	}
	return n, size
}

// openParts opens a recording's log files, oldest first. For a log this process writes, they are
// listed and opened under its lock, so a rotation meanwhile cannot hide a part (an open file
// stays readable after it is renamed).
func (s *Store) openParts(dir string) []*os.File {
	var l *sessionLog
	s.mu.Lock()
	for _, x := range s.logs {
		if x.dir == dir {
			l = x
		}
	}
	for _, x := range s.ended {
		if l == nil && x.dir == dir {
			l = x
		}
	}
	s.mu.Unlock()
	if l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
	}
	var out []*os.File
	for _, p := range logParts(dir) {
		if f, err := os.Open(p); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// logParts lists a recording's log files, oldest first.
func logParts(dir string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, "actions.*.jsonl"))
	type part struct {
		n    int
		path string
	}
	var parts []part
	for _, m := range matches {
		base := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), "actions."), ".jsonl")
		if n, err := strconv.Atoi(base); err == nil {
			parts = append(parts, part{n, m})
		}
	}
	slices.SortFunc(parts, func(a, b part) int { return a.n - b.n })
	out := make([]string, 0, len(parts)+1)
	for _, p := range parts {
		out = append(out, p.path)
	}
	return append(out, filepath.Join(dir, "actions.jsonl"))
}

// Query selects entries.
type Query struct {
	// After returns entries with a sequence number greater than this.
	After int64
	// Last keeps only the last N matching entries (0: all, up to Limit).
	Last int
	// Limit caps the entries returned (0: 1000).
	Limit int
	// Fresh, if set, is asked about each entry's stamp (Entry.Stamp): an entry it does not
	// call fresh is left out and counted in Page.Hidden, whatever it holds. Readers for agents
	// set it; an entry logged before the service learned a value it hides is not shown to
	// them. It is asked after the entry was masked for the read.
	Fresh func(stamp uint64) bool
}

// Page is a read result.
type Page struct {
	Session string  `json:"session"`
	Entries []Entry `json:"entries"`
	// Next is the sequence number to pass as After to continue.
	Next int64 `json:"next"`
	More bool  `json:"more,omitempty"`
	// Hidden counts the entries the read left out because they were not fresh (Query.Fresh).
	Hidden int `json:"hidden,omitempty"`
}

// Read returns entries of a recording (Find's ref: an id or a name).
func (s *Store) Read(ref string, q Query) (Page, error) {
	m, ok := s.Find(ref)
	if !ok {
		return Page{}, action.New(CodeUnavailable, fmt.Sprintf("there is no recording of session %q", ref),
			"Check the session name; recordings are kept for record.retention_days.")
	}
	if q.Limit <= 0 || q.Limit > 1000 {
		q.Limit = 1000
	}
	pg := Page{Session: m.Session, Next: q.After}
	// Lines are picked by their number first; only the ones returned are masked again.
	var picked [][]byte
	var seqs []int64
	for _, f := range s.openParts(m.Dir) {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), maxLineBytes+1)
		for !pg.More && sc.Scan() {
			var h struct {
				Seq int64 `json:"seq"`
			}
			if json.Unmarshal(sc.Bytes(), &h) != nil || h.Seq <= q.After {
				continue
			}
			if q.Last <= 0 && len(picked) >= q.Limit {
				pg.More = true
				break
			}
			picked, seqs = append(picked, bytes.Clone(sc.Bytes())), append(seqs, h.Seq)
			if q.Last > 0 && len(picked) > q.Last {
				picked, seqs = picked[1:], seqs[1:]
			}
		}
		_ = f.Close()
	}
	var stamps []uint64
	if q.Fresh != nil {
		stamps = s.stampsOf(m.Session, seqs)
	}
	last := q.After
	for i, line := range picked {
		last = max(last, seqs[i])
		var e Entry
		if b := s.remask(line); b != nil && json.Unmarshal(b, &e) == nil {
			if q.Fresh != nil {
				e.Stamp = stamps[i]
				if !q.Fresh(e.Stamp) {
					pg.Hidden++
					continue
				}
			}
			pg.Entries = append(pg.Entries, e)
		}
	}
	if len(picked) > 0 {
		pg.Next = last
	}
	if pg.Entries == nil {
		pg.Entries = []Entry{}
	}
	return pg, nil
}

// Thumb returns a stored screenshot of a recording by its relative path from an entry.
func (s *Store) Thumb(ref, rel string) ([]byte, error) {
	m, ok := s.Find(ref)
	if !ok {
		return nil, action.New(CodeUnavailable, "there is no recording of that session", "")
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if !strings.HasPrefix(clean, "thumbs/") || strings.Contains(clean, "..") || !strings.HasSuffix(clean, ".jpg") {
		return nil, action.New(CodeUnavailable, "no such screenshot", "")
	}
	return os.ReadFile(filepath.Join(m.Dir, filepath.FromSlash(clean)))
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
