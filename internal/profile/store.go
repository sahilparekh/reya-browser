// Package profile keeps the named, persistent browser profiles that stay logged in across runs.
//
// On disk every profile is a directory under the store's root (normally <data>/profiles):
//
//	<root>/<name>/            0700
//	  profile.json            metadata, written atomically, 0600
//	  .lock                   flocked while a session uses the profile
//	  user-data/              the browser's --user-data-dir
//
// Names are validated (NormalizeName) and can never contain a path separator or a dot, so they
// cannot leave the root. Symlinks are refused wherever the store reads or writes, and
// directories are only removed when they lie directly inside the root, which itself must pass
// launcher.CheckManagedRoot.
//
// A profile is used by at most one live session, enforced at three layers: the store's
// in-process binding map, an exclusive flock on .lock (which also covers a second daemon on the
// same data directory and is dropped by the OS on a crash, so it is never stale), and the
// browser's own SingletonLock (a live browser started outside Reya Browser).
package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
)

// Event types published on the bus.
const (
	EventLocksCleared = "profile.locks_cleared"
	EventForceClosed  = "profile.force_closed"
	EventOrphansSwept = "profile.orphans_swept"
)

// Engines a profile may record.
var engines = []string{"chrome", "cloak"}

// Options configures a Store.
type Options struct {
	// Root is the directory holding the profiles, normally <data>/profiles. It must be absolute
	// and pass launcher.CheckManagedRoot; it is created (mode 0700) if missing and must not be a
	// symlink.
	Root string
	// Bus receives profile.* events. Nil drops them.
	Bus events.Bus
	// Now is the clock (tests). Nil means time.Now.
	Now func() time.Time
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Store manages the profiles under one root.
type Store struct {
	root string
	bus  events.Bus
	now  func() time.Time
	log  *slog.Logger

	mu    sync.Mutex
	bound map[string]*Binding
}

// Info describes a profile.
type Info struct {
	Name          string        `json:"name"`
	CreatedAt     time.Time     `json:"created_at"`
	LastUsedAt    time.Time     `json:"last_used_at,omitzero"`
	Engine        string        `json:"engine"`
	EngineVersion string        `json:"engine_version,omitempty"`
	FingerprintID string        `json:"fingerprint_id,omitempty"`
	Keychain      string        `json:"keychain"`
	InUseBy       string        `json:"in_use_by,omitempty"`
	SizeBytes     *int64        `json:"size_bytes,omitempty"`
	Domains       []DomainState `json:"domains"`
	Notes         string        `json:"notes"`
	// Proxy is the profile's own proxy, its user info masked.
	Proxy string `json:"proxy,omitempty"`
}

// Open opens (and if needed creates) the store at o.Root.
func Open(o Options) (*Store, error) {
	root := filepath.Clean(o.Root)
	if err := launcher.CheckManagedRoot(o.Root); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, ioErr(err, "create "+root)
	}
	if err := plainDir(root); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(root); err == nil && osperm.TooOpen(root, fi, 0o077) {
		if err := osperm.Restrict(root, 0o700); err != nil {
			return nil, ioErr(err, "tighten permissions on "+root)
		}
	}
	s := &Store{root: root, bus: o.Bus, now: o.Now, log: o.Logger, bound: map[string]*Binding{}}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	s.sweepUnfinishedClones()
	return s, nil
}

// Root returns the directory holding the profiles.
func (s *Store) Root() string { return s.root }

// dir validates name and returns the profile's directory and normalized name.
func (s *Store) dir(name string) (string, string, error) {
	n, err := NormalizeName(name)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(s.root, n), n, nil
}

// existing returns the directory of an existing, complete profile.
func (s *Store) existing(name string) (string, string, error) {
	dir, n, err := s.dir(name)
	if err != nil {
		return "", "", err
	}
	if err := plainDir(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", notFound(n)
		}
		return "", "", err
	}
	if _, err := os.Lstat(filepath.Join(dir, cloningMarker)); err == nil {
		return "", "", notFound(n)
	}
	return dir, n, nil
}

func notFound(name string) error {
	return action.New(CodeNotFound, fmt.Sprintf("there is no profile named %q", name),
		`List the profiles with profile(action="list"), or create it with profile(action="create", name=…).`)
}

// UserDataDir returns the --user-data-dir of an existing profile.
func (s *Store) UserDataDir(name string) (string, error) {
	dir, _, err := s.existing(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, UserDataDir), nil
}

// CreateOptions configures Create.
type CreateOptions struct {
	// Engine is "chrome" (default) or "cloak".
	Engine string
	// FingerprintID is the stealth layer's fingerprint id for this profile, if any.
	FingerprintID string
	// Keychain is KeychainMock (default) or KeychainReal.
	Keychain string
	// AuthCookies names the login cookies per site, for login checks.
	AuthCookies map[string][]string
	// Notes is free text.
	Notes string
}

// Create makes a new, empty profile.
func (s *Store) Create(name string, o CreateOptions) (Info, error) {
	dir, n, err := s.dir(name)
	if err != nil {
		return Info{}, err
	}
	engine := o.Engine
	if engine == "" {
		engine = "chrome"
	}
	if !slices.Contains(engines, engine) {
		return Info{}, action.New(CodeOptionInvalid, fmt.Sprintf("unknown engine %q", engine), `Use "chrome" or "cloak".`)
	}
	keychain := o.Keychain
	if keychain == "" {
		keychain = KeychainMock
	}
	if keychain != KeychainMock && keychain != KeychainReal {
		return Info{}, action.New(CodeOptionInvalid, fmt.Sprintf("unknown keychain mode %q", keychain), `Use "mock" or "real".`)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Info{}, exists(n)
		}
		return Info{}, ioErr(err, "create "+dir)
	}
	m := Meta{
		Name: n, CreatedAt: s.now().UTC(), Engine: engine, FingerprintID: o.FingerprintID,
		Keychain: keychain, AuthCookies: o.AuthCookies, Notes: o.Notes,
	}
	if err := s.fill(dir, m); err != nil {
		if rerr := removeTree(dir, s.root); rerr != nil {
			s.log.Warn("could not remove a half-created profile", "dir", dir, "err", rerr)
		}
		return Info{}, err
	}
	return s.info(n, m, false), nil
}

// fill creates user-data/ and writes the metadata of a new profile.
func (s *Store) fill(dir string, m Meta) error {
	if err := ensurePlainDir(filepath.Join(dir, UserDataDir)); err != nil {
		return err
	}
	return writeMeta(dir, m)
}

func exists(name string) error {
	return action.New(CodeExists, fmt.Sprintf("a profile named %q already exists", name),
		"Use it as it is, or pick another name.")
}

// List returns every complete profile, sorted by name. It reads only metadata (no cookies).
func (s *Store) List() ([]Info, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, ioErr(err, "list "+s.root)
	}
	out := []Info{}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		n := e.Name()
		if _, err := NormalizeName(n); err != nil || n != strings.ToLower(n) {
			continue
		}
		dir := filepath.Join(s.root, n)
		if _, err := os.Lstat(filepath.Join(dir, cloningMarker)); err == nil {
			continue
		}
		m, err := readMeta(dir, n)
		if err != nil {
			s.log.Warn("skipping a profile with unreadable metadata", "profile", n, "err", err)
			continue
		}
		out = append(out, s.info(n, m, false))
	}
	return out, nil
}

// Get returns one profile, including its size on disk.
func (s *Store) Get(name string) (Info, error) {
	dir, n, err := s.existing(name)
	if err != nil {
		return Info{}, err
	}
	m, err := readMeta(dir, n)
	if err != nil {
		return Info{}, err
	}
	return s.info(n, m, true), nil
}

// Meta returns a profile's metadata.
func (s *Store) Meta(name string) (Meta, error) {
	dir, n, err := s.existing(name)
	if err != nil {
		return Meta{}, err
	}
	return readMeta(dir, n)
}

func (s *Store) info(name string, m Meta, size bool) Info {
	i := Info{
		Name: name, CreatedAt: m.CreatedAt, LastUsedAt: m.LastUsedAt, Engine: m.Engine,
		EngineVersion: m.EngineVersion, FingerprintID: m.FingerprintID, Keychain: m.Keychain,
		Domains: slices.Clone(m.Domains), Notes: m.Notes,
	}
	if m.Proxy != nil && m.Proxy.Off {
		i.Proxy = "off"
	} else if m.Proxy != nil {
		i.Proxy = proxy.MaskURL(m.Proxy.URL)
	}
	if i.Domains == nil {
		i.Domains = []DomainState{}
	}
	i.InUseBy = s.InUseBy(name)
	if size {
		n := treeSize(filepath.Join(s.root, name))
		i.SizeBytes = &n
	}
	return i
}

// InUseBy says who holds the profile: a session id of this process, "pid <n>" for another
// process holding its lock, or "" when it is free. It does not look for browsers started
// outside Reya Browser (Acquire does).
func (s *Store) InUseBy(name string) string {
	n, err := NormalizeName(name)
	if err != nil {
		return ""
	}
	// The store mutex keeps the probe from overlapping an acquire through this store.
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.bound[n]; b != nil {
		return b.holder
	}
	lock := filepath.Join(s.root, n, LockFile)
	if lockHeld(lock) {
		return describeHolder(lock)
	}
	return ""
}

// holderInfo is what a binding writes into .lock, for diagnostics.
type holderInfo struct {
	PID    int    `json:"pid"`
	Holder string `json:"holder"`
}

// describeHolder reads the diagnostics another process left in a lock file.
func describeHolder(lock string) string {
	f, err := os.OpenFile(lock, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return "another process"
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	var h holderInfo
	if json.Unmarshal(buf[:n], &h) != nil || h.PID <= 0 {
		return "another process"
	}
	return "pid " + strconv.Itoa(h.PID)
}

// Binding is a profile reserved for one holder (a session): it holds the store's in-process
// entry and the flock on the profile's .lock until Release.
type Binding struct {
	s        *Store
	name     string
	dir      string
	holder   string
	f        *os.File
	once     sync.Once
	released chan struct{}
}

// Acquire reserves the profile for holder (normally a session id). It fails with
// PROFILE_IN_USE when a session of this process, another process holding the lock, or a live
// browser started outside Reya Browser uses it. The caller must Release the binding.
func (s *Store) Acquire(name, holder string) (*Binding, error) {
	dir, n, err := s.existing(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.bound[n]; b != nil {
		return nil, inUse(n, "session "+b.holder,
			"Use that session, create a session with another profile, or close it first.")
	}
	if err := ensurePlainDir(filepath.Join(dir, UserDataDir)); err != nil {
		return nil, err
	}
	lock := filepath.Join(dir, LockFile)
	f, held, err := tryLockRetry(lock)
	if err != nil {
		return nil, ioErr(err, "lock "+lock)
	}
	if held {
		return nil, inUse(n, "another Reya Browser process ("+describeHolder(lock)+")",
			"Use the session in that process, or stop it first.")
	}
	raw, _ := json.Marshal(holderInfo{PID: os.Getpid(), Holder: holder})
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt(raw, 0)
	}
	b := &Binding{s: s, name: n, dir: dir, holder: holder, f: f, released: make(chan struct{})}
	s.bound[n] = b
	return b, nil
}

func inUse(name, by, hint string) error {
	return action.New(CodeInUse, fmt.Sprintf("profile %q is in use by %s", name, by), hint)
}

// Name returns the profile's name.
func (b *Binding) Name() string { return b.name }

// Dir returns the profile's directory.
func (b *Binding) Dir() string { return b.dir }

// UserDataDir returns the browser's --user-data-dir for this profile.
func (b *Binding) UserDataDir() string { return filepath.Join(b.dir, UserDataDir) }

// Holder returns who holds the binding.
func (b *Binding) Holder() string { return b.holder }

// Meta reads the profile's metadata.
func (b *Binding) Meta() (Meta, error) { return readMeta(b.dir, b.name) }

// Release gives the profile back. It is safe to call more than once.
func (b *Binding) Release() {
	b.once.Do(func() {
		b.s.mu.Lock()
		if b.s.bound[b.name] == b {
			delete(b.s.bound, b.name)
		}
		b.s.mu.Unlock()
		unlock(b.f)
		close(b.released)
	})
}

// update edits the metadata while the binding is held.
func (b *Binding) update(edit func(*Meta)) error {
	select {
	case <-b.released:
		return action.New(CodeIO, "the profile binding was released", "")
	default:
	}
	m, err := readMeta(b.dir, b.name)
	if err != nil {
		return err
	}
	edit(&m)
	return writeMeta(b.dir, m)
}

// RecordLaunch records a launch: the engine (first launch only), the highest engine version
// that opened the profile (the browser upgrades a profile it opens), the session and the time.
func (b *Binding) RecordLaunch(engine, version, session string) error {
	now := b.s.now().UTC()
	return b.update(func(m *Meta) {
		if m.Engine == "" {
			m.Engine = engine
		}
		if version != "" && (m.EngineVersion == "" || Major(version) >= Major(m.EngineVersion)) {
			m.EngineVersion = bareVersion(version)
		}
		m.LastSession = session
		m.LastUsedAt = now
	})
}

// SetProxy stores the profile's own proxy (or that it runs without one: Off); nil removes the
// setting, so the configured default applies again. The caller checks the setting: it
// must hold placeholders and names only.
func (b *Binding) SetProxy(p *ProxySetting) error {
	return b.update(func(m *Meta) {
		if p == nil {
			m.Proxy = nil
			return
		}
		c := *p
		m.Proxy = &c
	})
}

// Touch records that the profile was just used (a session on it closed).
func (b *Binding) Touch() error {
	now := b.s.now().UTC()
	return b.update(func(m *Meta) { m.LastUsedAt = now })
}

// Major returns the major version of a browser version string such as "131.0.6778.85" or a
// product string such as "Chrome/131.0.6778.85", or 0 when there is none.
func Major(v string) int {
	v = bareVersion(v)
	end := 0
	for end < len(v) && v[end] >= '0' && v[end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(v[:end])
	if err != nil {
		return 0
	}
	return n
}

// bareVersion drops a "Product/" prefix.
func bareVersion(v string) string {
	if i := strings.LastIndexByte(v, '/'); i >= 0 {
		return v[i+1:]
	}
	return strings.TrimSpace(v)
}

// CheckEngine refuses a launch that would damage the profile: a browser whose major version is
// below the one recorded (the browser cannot open a profile written by a newer version and
// shows a blocking dialog), or another engine unless force (the fingerprint changes). Unknown
// versions pass.
func CheckEngine(m Meta, engine, version string, force bool) error {
	if have, want := Major(version), Major(m.EngineVersion); have > 0 && want > 0 && have < want {
		return action.New(CodeVersionDowngrade,
			fmt.Sprintf("profile %q was last opened by browser version %s, newer than this browser (%s)", m.Name, m.EngineVersion, bareVersion(version)),
			"Use the newer browser. Cloning will not help: the browser cannot open profiles written by a newer version.")
	}
	if engine != "" && m.Engine != "" && engine != m.Engine && !force {
		return action.New(CodeEngineMismatch,
			fmt.Sprintf("profile %q belongs to the %s engine, not %s", m.Name, m.Engine, engine),
			"Create the session with the profile's own engine. Switching engines changes the browser fingerprint; a human can force it.")
	}
	return nil
}

// DeleteOptions configures Delete.
type DeleteOptions struct {
	// Confirm must be true: deletion cannot be undone.
	Confirm bool
}

// DeleteResult reports a deletion.
type DeleteResult struct {
	Deleted    string `json:"deleted"`
	BytesFreed int64  `json:"bytes_freed"`
}

// Delete removes a profile that no session uses. It needs o.Confirm.
func (s *Store) Delete(name string, o DeleteOptions) (DeleteResult, error) {
	dir, n, err := s.existing(name)
	if err != nil {
		return DeleteResult{}, err
	}
	if !o.Confirm {
		return DeleteResult{}, action.New(CodeConfirmRequired,
			fmt.Sprintf("deleting profile %q removes its logins and cannot be undone", n),
			"Repeat the call with confirm=true (CLI: --yes) if that is really intended.")
	}
	b, err := s.Acquire(n, "delete")
	if err != nil {
		return DeleteResult{}, err
	}
	defer b.Release()
	if _, err := ClearStaleSingleton(b.UserDataDir(), true); err != nil {
		return DeleteResult{}, err
	}
	size := treeSize(dir)
	if err := removeTree(dir, s.root); err != nil {
		return DeleteResult{}, err
	}
	return DeleteResult{Deleted: n, BytesFreed: size}, nil
}

// Rename gives a profile that no session uses a new name.
func (s *Store) Rename(name, to string) (Info, error) {
	dir, n, err := s.existing(name)
	if err != nil {
		return Info{}, err
	}
	toDir, toName, err := s.dir(to)
	if err != nil {
		return Info{}, err
	}
	if toName == n {
		return s.Get(n)
	}
	b, err := s.Acquire(n, "rename")
	if err != nil {
		return Info{}, err
	}
	defer b.Release()
	if _, err := ClearStaleSingleton(b.UserDataDir(), true); err != nil {
		return Info{}, err
	}
	m, err := readMeta(dir, n)
	if err != nil {
		return Info{}, err
	}
	if _, err := os.Lstat(toDir); err == nil {
		// Checked first as well: on Windows a refused directory move may report access denied
		// rather than that the target exists.
		return Info{}, exists(toName)
	}
	if runtime.GOOS == "windows" {
		// Windows refuses to move a folder while a file inside it is open, and the binding's
		// lock file is inside: let go of it first. The refusal then guards the move instead:
		// whoever takes the profile in between holds its lock file open, and the move fails.
		b.Release()
	}
	if err := renameNoReplace(dir, toDir); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Info{}, exists(toName)
		}
		return Info{}, ioErr(err, "rename "+dir)
	}
	m.Name = toName
	if err := writeMeta(toDir, m); err != nil {
		return Info{}, err
	}
	return s.info(toName, m, false), nil
}

func (s *Store) publish(session, typ string, data map[string]any) {
	if s.bus == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte(`{}`)
	}
	s.bus.Publish(events.Event{Session: session, Type: typ, Data: raw})
}
