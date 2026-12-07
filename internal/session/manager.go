// Package session runs browser sessions for agents: each session is its own browser process
// (package supervisor) on a persistent profile (package profile) or a throwaway one.
//
// The Manager creates, finds, lists and closes sessions, keeps a limit on how many run at once
// (evicting an idle, unowned one when needed), closes sessions left idle, and hands out leases
// so that agents never take over each other's browsers:
//
//   - A lease has an owner id, a TTL renewed by every call of its owner, and optionally the
//     owner's connection and pid. A closed connection or a dead pid ends it at once.
//   - Another caller's driving call, close or release is refused (SESSION_LEASED) while the
//     owner is alive; an abandoned lease is reclaimed by the next driving call. Only a human
//     may force a release.
//   - A call that names no session uses the caller's last session, or the per-caller default:
//     "default", or "default-2", "default-3" … when "default" is held by another live owner. It
//     never lands on another owner's session, nor on a persistent-profile session the caller
//     did not create or name.
package session

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// Defaults for Options.
const (
	DefaultMax          = 4
	DefaultIdleTimeout  = 30 * time.Minute
	DefaultEvictAfter   = 2 * time.Minute
	DefaultLeaseTTL     = 10 * time.Minute
	DefaultReapInterval = time.Minute
	// DefaultCloseTimeout leaves room for both polite steps of the browser's close: its grace
	// period after Browser.close, and the one more it gets when it has closed its end of the
	// connection and is writing out its profile (launcher.Browser.Close). With no more than one
	// grace period, such a browser would be killed in the middle of those writes, and on Windows a
	// process killed while a write is in flight is slow to finish its termination.
	DefaultCloseTimeout = 2 * launcher.DefaultCloseGrace
	// DefaultCmdWait bounds how long Close waits for a running command before closing anyway.
	DefaultCmdWait = 10 * time.Second
)

// DefaultName is the implicit session of a caller that names none.
const DefaultName = "default"

// Options configures a Manager.
type Options struct {
	// Known, if set, counts the changes to the set of values the service hides (package
	// epoch): a notice queued for an agent before a change is not handed to it after. Nil
	// hands over every notice.
	Known *epoch.Clock
	// Profiles is the persistent profile store. Required.
	Profiles *profile.Store
	// EphemeralRoot holds the throwaway profiles, one directory per session (normally
	// <cache>/ephemeral). Required; it must pass launcher.CheckManagedRoot.
	EphemeralRoot string
	// DownloadsRoot holds the per-session download directories. Empty leaves downloads to the
	// browser's defaults.
	DownloadsRoot string
	// RunDir is the daemon's run directory, for the browsers' run records. Empty disables them.
	RunDir string
	// Bus receives session.*, lease.* and browser events. Nil drops them. Events are published
	// with the manager's or a session's lock held, and a publish runs the bus's transformers in
	// place: they must not call a Manager or Session method that locks (use SessionByID and
	// PrivatelyPaused, which take no lock).
	Bus events.Bus
	// Resolve returns the browser binary for an engine ("chrome", "cloak"). Required. The path
	// comes from the operator's configuration or discovery, never from an agent.
	Resolve func(ctx context.Context, engine string) (browser.Binary, error)
	// Launch is the template for every launch: extra arguments, environment, timeouts. The
	// manager fills in the binary, profile, window and managed roots.
	Launch launcher.Options
	// Restart is the restart policy after a crash. Empty means never: a crashed session stays
	// crashed and the agent is told.
	Restart supervisor.RestartPolicy
	// Supervise adjusts the supervisor options of every session (health checks, hooks).
	Supervise func(*supervisor.Options)
	// OnRegister runs when a session is registered, before any caller can find it (it is
	// listed from then on, while it starts); OnUnregister runs once it is no longer listed.
	// OnRegister runs under the manager's lock and must not call back into the manager.
	OnRegister   func(id, name string)
	OnUnregister func(id string)
	// Prepare runs for every launch once the profile is ready and Supervise has run, just before
	// the browser starts. It may change the launch (p.Supervisor.Launch) and queue notices for
	// the creator. A non-nil error stops the launch. The cleanup it returns (if any) runs once,
	// after the session's browser is gone for good or the launch failed.
	Prepare func(ctx context.Context, p *Prep) (cleanup func(), err error)
	// Describe adds what other layers know to a session's Info (it runs without the session's
	// lock held).
	Describe func(s *Session, i *Info)

	// Defaults fill in what a create leaves open (engine, headless, viewport).
	Defaults Config
	// Max is how many sessions may run at once (DefaultMax if 0).
	Max int
	// IdleTimeout closes a session after this long without calls, unless a live owner holds
	// it (DefaultIdleTimeout if 0; negative: never).
	IdleTimeout time.Duration
	// EvictAfter is how long a session must have been idle to be evicted at the limit
	// (DefaultEvictAfter if 0).
	EvictAfter time.Duration
	// LeaseTTL is the default lease time (DefaultLeaseTTL if 0; capped at MaxLeaseTTL).
	LeaseTTL time.Duration
	// ReapInterval is the idle reaper's tick (DefaultReapInterval if 0; negative: no reaper
	// goroutine, call Reap yourself).
	ReapInterval time.Duration
	// CloseTimeout bounds the polite part of a close (DefaultCloseTimeout if 0); after it the
	// browser is killed.
	CloseTimeout time.Duration
	// CmdWait bounds how long a close waits for a running command (DefaultCmdWait if 0).
	CmdWait time.Duration
	// PrivateReads refuses reads of a session leased to another live owner.
	PrivateReads bool
	// AgentForce lets non-human callers force a release (single-user setups).
	AgentForce bool
	// PausesPrivate refuses agents' reads too while a session is paused (every pause is then
	// private).
	PausesPrivate bool
	// MaxPause bounds a pause (0: none). The reaper lifts an agent's own pause that outlived
	// it; any other pause stays but stops keeping the session from the idle policy.
	MaxPause time.Duration
	// Pool is the warm pool of started browsers (off when Pool.Size is 0); see pool.go. It
	// starts with StartPool.
	Pool PoolOptions

	// Now is the clock (tests). Nil means time.Now.
	Now func() time.Time
	// PIDAlive reports whether a pid runs (tests). Nil means a process-table lookup.
	PIDAlive func(int) bool
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Manager owns every session of the daemon.
type Manager struct {
	o        Options
	log      *slog.Logger
	now      func() time.Time
	pidAlive func(int) bool

	// Lock order: mu before any session's s.mu, never the other way round. Code that holds a
	// session's lock must not take mu, neither directly nor through what it calls: an event it
	// publishes runs the bus's transformers in place, so they read sessions only through ids
	// below (see Options.Bus).
	mu       sync.Mutex
	byID     map[string]*Session
	byName   map[string]*Session
	stopping bool
	// ids holds the registered sessions by id like byID, for readers that must not take mu
	// (SessionByID, PrivatelyPaused).
	ids sync.Map // string → *Session
	// poolIDs are the session ids reserved by the warm pool's browsers.
	poolIDs map[string]bool
	// pool is the warm pool; nil when it is off.
	pool *pool

	// nmu guards the per-owner maps. It is a leaf lock: nothing else is taken while it is held.
	nmu      sync.Mutex
	lastUsed map[string]string
	pending  map[string][]Notice

	// lmu guards the leftover throwaway profiles (see leftovers.go). It is a leaf lock.
	lmu          sync.Mutex
	leftovers    map[string]*leftover
	leftoverStop bool
	// leftoverRun is held by the one round of looks at the leftovers under way.
	leftoverRun sync.Mutex
	// closeSup closes a session's supervisor (tests); nil means Supervisor.Close.
	closeSup func(sup *supervisor.Supervisor, ctx context.Context, force bool) (launcher.CloseReport, error)
	// recheckHook rewrites what a look again at a session's browser found (tests); nil changes
	// nothing.
	recheckHook func(rep launcher.CloseReport, err error) (launcher.CloseReport, error)

	bg         sync.WaitGroup
	stopReaper chan struct{}
	stopOnce   sync.Once
}

// New returns a Manager and starts its idle reaper.
func New(o Options) (*Manager, error) {
	if o.Profiles == nil {
		return nil, errors.New("session: a profile store is required")
	}
	if o.Resolve == nil {
		return nil, errors.New("session: a browser resolver is required")
	}
	if err := launcher.CheckManagedRoot(o.EphemeralRoot); err != nil {
		return nil, err
	}
	o.EphemeralRoot = filepath.Clean(o.EphemeralRoot)
	if err := ensureRoot(o.EphemeralRoot); err != nil {
		return nil, err
	}
	if o.DownloadsRoot != "" {
		if err := launcher.CheckManagedRoot(o.DownloadsRoot); err != nil {
			return nil, err
		}
		o.DownloadsRoot = filepath.Clean(o.DownloadsRoot)
		if err := ensureRoot(o.DownloadsRoot); err != nil {
			return nil, err
		}
	}
	if o.Max <= 0 {
		o.Max = DefaultMax
	}
	o.IdleTimeout = orDefault(o.IdleTimeout, DefaultIdleTimeout)
	o.EvictAfter = orDefault(o.EvictAfter, DefaultEvictAfter)
	o.LeaseTTL = min(orDefault(o.LeaseTTL, DefaultLeaseTTL), MaxLeaseTTL)
	o.Defaults.LeaseTTL = min(o.Defaults.LeaseTTL, MaxLeaseTTL)
	o.ReapInterval = orDefault(o.ReapInterval, DefaultReapInterval)
	o.CloseTimeout = orDefault(o.CloseTimeout, DefaultCloseTimeout)
	o.CmdWait = orDefault(o.CmdWait, DefaultCmdWait)
	if err := o.Defaults.validate(); err != nil {
		return nil, err
	}
	if o.Pool.Size < 0 {
		return nil, errors.New("session: the pool size must not be negative")
	}
	if o.Pool.Size > 0 && o.Prepare != nil && o.Pool.Prepare == nil {
		return nil, errors.New("session: a pool needs its own preparation when launches are prepared")
	}
	m := &Manager{
		o: o, log: o.Logger, now: o.Now, pidAlive: o.PIDAlive,
		byID: map[string]*Session{}, byName: map[string]*Session{}, poolIDs: map[string]bool{},
		lastUsed: map[string]string{}, pending: map[string][]Notice{},
		stopReaper: make(chan struct{}),
	}
	if o.Pool.Size > 0 {
		m.pool = newPool(o.Pool)
	}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.pidAlive == nil {
		m.pidAlive = defaultPIDAlive
	}
	if o.ReapInterval > 0 {
		m.bg.Add(1)
		go m.reaper(o.ReapInterval)
	}
	return m, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// ensureRoot creates a managed root (mode 0700) and refuses a symlink.
func ensureRoot(root string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return action.Wrap(err, CodeConfigInvalid, "cannot create "+root+": "+err.Error(),
			"Check the permissions of Reya Browser's data and cache directories.")
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return action.New(CodeConfigInvalid, "refusing to use "+root+": it is not a plain directory",
			"Replace the symlink with a real directory.")
	}
	return nil
}

func (m *Manager) roots() []string { return []string{m.o.Profiles.Root(), m.o.EphemeralRoot} }

// Limit returns the session limit.
func (m *Manager) Limit() int { return m.o.Max }

func (m *Manager) publish(session, typ string, data map[string]any) {
	if m.o.Bus == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte(`{}`)
	}
	m.o.Bus.Publish(events.Event{Session: session, Type: typ, Data: raw})
}

// notify queues a notice for owner's next call.
func (m *Manager) notify(owner string, n Notice) {
	if owner == "" {
		return
	}
	n.stamp = m.o.Known.Now()
	m.nmu.Lock()
	defer m.nmu.Unlock()
	q := append(m.pending[owner], n)
	if len(q) > maxPending {
		q = q[len(q)-maxPending:]
	}
	m.pending[owner] = q
}

// TakeNotices returns and clears the notices queued for owner. Transports call it on every
// call so that notices about an owner's sessions reach it even on calls that do not touch a
// session; the manager's own entry points include them already.
func (m *Manager) TakeNotices(owner string) []Notice {
	m.nmu.Lock()
	defer m.nmu.Unlock()
	q := m.pending[owner]
	delete(m.pending, owner)
	// A notice queued before the service learned a value it hides is dropped, whatever it
	// says: it names sessions and gives reasons that were written without the value.
	fresh := q[:0]
	for _, n := range q {
		if m.o.Known.Fresh(n.stamp) {
			fresh = append(fresh, n)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	return fresh
}

func (m *Manager) setLastUsed(owner, id string) {
	m.nmu.Lock()
	m.lastUsed[owner] = id
	m.nmu.Unlock()
}

func (m *Manager) lastUsedOf(owner string) string {
	m.nmu.Lock()
	defer m.nmu.Unlock()
	return m.lastUsed[owner]
}

// watchConn ends a lease as soon as its owner's connection closes. The session itself stays
// open (a human may still be finishing a login in it); the reaper closes it later.
func (m *Manager) watchConn(s *Session, l *Lease) {
	if l.Conn == nil {
		return
	}
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		select {
		case <-l.gone:
			return
		case <-l.Conn.Done():
		}
		s.mu.Lock()
		if s.lease != l {
			s.mu.Unlock()
			return
		}
		s.lease = nil
		l.end()
		s.mu.Unlock()
		m.publish(s.id, EventLeaseRelease, map[string]any{"name": s.name, "owner": l.Owner, "reason": ReasonOwnerGone})
	}()
}

// lookup finds a session by id, then by name.
func (m *Manager) lookup(ref string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lookupLocked(ref)
}

func (m *Manager) lookupLocked(ref string) *Session {
	if s := m.byID[ref]; s != nil {
		return s
	}
	return m.byName[nameKey(ref)]
}

// nameKey is the key of a session name: names differ only in case on case-insensitive file
// systems (macOS), where two of them would share a download directory.
func nameKey(name string) string { return strings.ToLower(name) }

func notFoundErr(ref string) error {
	return action.New(CodeNotFound, fmt.Sprintf("there is no session %q", clip(ref, 80)),
		`List the sessions with session(action="list"), or create it with session(action="create", name=…).`)
}

// isDefaultName reports whether name is an implicit default session name.
func isDefaultName(name string) bool {
	if name == DefaultName {
		return true
	}
	rest, ok := strings.CutPrefix(name, DefaultName+"-")
	if !ok || rest == "" || rest[0] == '0' || len(rest) > 6 {
		return false
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func defaultName(i int) string {
	if i <= 1 {
		return DefaultName
	}
	return fmt.Sprintf("%s-%d", DefaultName, i)
}

// Resolve finds the session a call should use. With ref, it is the session with that id or
// name (a default name is created on demand). Without, it is the caller's last session if it is
// still open and nobody else holds it, else the caller's default session: "default", or
// "default-2" … when another live owner holds "default". An unnamed call never lands on another
// owner's session, nor on a persistent-profile session the caller did not create. Notices
// queued for the caller are returned too.
func (m *Manager) Resolve(ctx context.Context, c Caller, ref string) (*Session, []Notice, error) {
	if err := c.validate(); err != nil {
		return nil, nil, err
	}
	notices := m.TakeNotices(c.Owner)
	if ref != "" {
		for attempt := 0; attempt < 3; attempt++ {
			if s := m.lookup(ref); s != nil {
				if !s.visibleTo(c) {
					return nil, notices, notFoundErr(ref)
				}
				if err := s.waitReady(ctx); err != nil {
					return nil, notices, err
				}
				return s, notices, nil
			}
			if !isDefaultName(ref) {
				return nil, notices, notFoundErr(ref)
			}
			s, n, err := m.Create(ctx, c, Config{Name: ref})
			notices = append(notices, n...)
			if action.CodeOf(err) == CodeExists {
				continue // created concurrently by someone else: look it up again
			}
			return s, notices, err
		}
		return nil, notices, notFoundErr(ref)
	}

	for attempt := 0; attempt < 8; attempt++ {
		s, name, holder := m.pickUnnamed(c)
		if s != nil {
			if err := s.waitReady(ctx); err != nil {
				return nil, notices, err
			}
			if s.State() == StateClosed {
				continue // its launch failed; pick again
			}
			return s, notices, nil
		}
		s, n, err := m.Create(ctx, c, Config{Name: name})
		notices = append(notices, n...)
		if action.CodeOf(err) == CodeExists {
			continue
		}
		if err != nil {
			return nil, notices, err
		}
		if name != DefaultName {
			notices = append(notices, Notice{Type: EventCreated, Session: name,
				Text: fmt.Sprintf("'%s' is in use by %s; you got your own session %s", DefaultName, holder, name)})
		}
		return s, notices, nil
	}
	return nil, notices, action.New(CodeLimit, "could not find or create a session for this call",
		`Create one explicitly with session(action="create", name=…).`)
}

// pickUnnamed chooses the session for an unnamed call: the caller's last one, else the first
// usable default. When none is usable it returns the name to create and who holds "default".
func (m *Manager) pickUnnamed(c Caller) (*Session, string, string) {
	now := m.now()
	last := m.lastUsedOf(c.Owner)
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.byID[last]; s != nil {
		s.mu.Lock()
		ok := s.visibleTo(c) && s.usableLocked(c, now) &&
			(s.profile == "" || s.createdBy == c.Owner || (s.lease != nil && s.lease.Owner == c.Owner))
		s.mu.Unlock()
		if ok {
			return s, "", ""
		}
	}
	holder := ""
	for i := 1; ; i++ {
		name := defaultName(i)
		s := m.byName[nameKey(name)]
		if s == nil {
			return nil, name, holder
		}
		s.mu.Lock()
		ok := s.visibleTo(c) && s.usableLocked(c, now) && s.state != StateCrashed &&
			(s.profile == "" || s.createdBy == c.Owner)
		if i == 1 && s.lease != nil && s.visibleTo(c) {
			holder = s.lease.Owner
		}
		s.mu.Unlock()
		if ok {
			return s, "", ""
		}
		if holder == "" {
			holder = "another owner"
		}
	}
}

// Use resolves the session for a call (see Resolve) and runs fn with its browser under the
// lease rules of access (see Session.Do). It is what tool handlers call.
func (m *Manager) Use(ctx context.Context, c Caller, ref string, access Access, fn func(ctx context.Context, s *Session, inst *supervisor.Instance) error) ([]Notice, error) {
	s, notices, err := m.Resolve(ctx, c, ref)
	if err != nil {
		return notices, err
	}
	var call func(context.Context, *supervisor.Instance) error
	if fn != nil {
		call = func(ctx context.Context, inst *supervisor.Instance) error { return fn(ctx, s, inst) }
	}
	n, err := s.Do(ctx, c, access, call)
	return append(notices, n...), err
}

// find returns the session named by ref, or the caller's last session when ref is empty. It
// never creates one.
func (m *Manager) find(c Caller, ref string) (*Session, error) {
	if ref == "" {
		ref = m.lastUsedOf(c.Owner)
		if ref == "" {
			return nil, action.New(CodeNotFound, "this caller has no current session",
				`Name one with session=…, or list them with session(action="list").`)
		}
	}
	s := m.lookup(ref)
	if s == nil || !s.visibleTo(c) {
		return nil, notFoundErr(ref)
	}
	return s, nil
}

// Get describes a session (the caller's current one when ref is empty). It is a read: it
// renews the caller's own lease and needs no lease otherwise.
func (m *Manager) Get(ctx context.Context, c Caller, ref string) (Info, []Notice, error) {
	if err := c.validate(); err != nil {
		return Info{}, nil, err
	}
	notices := m.TakeNotices(c.Owner)
	s, err := m.find(c, ref)
	if err != nil {
		return Info{}, notices, err
	}
	if err := s.waitReady(ctx); err != nil {
		return Info{}, notices, err
	}
	now := m.now()
	s.mu.Lock()
	n, err := s.checkLeaseLocked(c, Read, now, 0)
	s.mu.Unlock()
	if err != nil {
		return Info{}, notices, err
	}
	return s.InfoFor(c), append(notices, n...), nil
}

// CanRead reports whether the caller may read a session now and describes it, without any of
// Get's side effects: it takes no notices, waits for no start, and neither renews nor takes a
// lease. Readers that keep delivering a session's data, such as event streams, ask it again
// before each delivery so a lease taken later under private reads still stops them. An empty ref
// is refused: a stream names its session.
func (m *Manager) CanRead(c Caller, ref string) (Info, error) {
	if err := c.validate(); err != nil {
		return Info{}, err
	}
	if ref == "" {
		return Info{}, notFoundErr(ref)
	}
	s := m.lookup(ref)
	if s == nil || !s.visibleTo(c) {
		return Info{}, notFoundErr(ref)
	}
	now := m.now()
	s.mu.Lock()
	err := s.pauseRefusalLocked(context.Background(), c, Read, now)
	if l := s.lease; err == nil && l != nil && l.Owner != c.Owner && m.o.PrivateReads {
		if alive, how := liveness(l, now, s.pausedLocked(), m.pidAlive); alive {
			err = leasedError(s.label(), l, how, now.Sub(s.lastUsed), s.urlLocked(), false)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return Info{}, err
	}
	return s.InfoFor(c), nil
}

// hiddenOwner stands for a lease owner that private reads hide.
const hiddenOwner = "another owner"

// ListResult is the answer to List.
type ListResult struct {
	Sessions []Info `json:"sessions"`
	Limit    int    `json:"limit"`
	Running  int    `json:"running"`
	// Unreachable names the nodes a front could not ask, in a list of sessions on several
	// services: their sessions are missing from Sessions.
	Unreachable []string `json:"unreachable_nodes,omitempty"`
}

// List describes every session, oldest first. With private reads, the lease owner and the URL
// of a session leased to another live owner are hidden from c.
func (m *Manager) List(c Caller) ListResult {
	m.mu.Lock()
	all := make([]*Session, 0, len(m.byID))
	for _, s := range m.byID {
		all = append(all, s)
	}
	m.mu.Unlock()
	sort.Slice(all, func(i, j int) bool {
		if !all[i].created.Equal(all[j].created) {
			return all[i].created.Before(all[j].created)
		}
		return all[i].id < all[j].id
	})
	res := ListResult{Sessions: make([]Info, 0, len(all)), Limit: m.o.Max}
	for _, s := range all {
		if !s.visibleTo(c) {
			continue
		}
		i := s.InfoFor(c)
		if i.State == StateReady || i.State == StateStarting {
			res.Running++
		}
		if m.o.PrivateReads && i.Lease != nil && i.Lease.Owner != c.Owner && i.Lease.OwnerAlive {
			i.Lease.Owner = hiddenOwner
			i.URL = ""
		}
		res.Sessions = append(res.Sessions, i)
	}
	return res
}

// Sessions returns every registered session.
func (m *Manager) Sessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.byID))
	for _, s := range m.byID {
		out = append(out, s)
	}
	return out
}

// newID returns a fresh s_xxxxxx id.
func newID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var b [6]byte
	_, _ = rand.Read(b[:])
	out := []byte("s_")
	for _, c := range b {
		out = append(out, alphabet[int(c)%len(alphabet)])
	}
	return string(out)
}

// Create starts a new session leased to the caller. At the limit it evicts the least recently
// used session that is idle, not held by a live owner and not paused, downloading or waiting
// for a login; when there is none it fails with SESSION_LIMIT, naming every holder.
func (m *Manager) Create(ctx context.Context, c Caller, cfg Config) (*Session, []Notice, error) {
	if err := c.validate(); err != nil {
		return nil, nil, err
	}
	notices := m.TakeNotices(c.Owner)
	cfg = m.withDefaults(cfg)
	if err := cfg.validate(); err != nil {
		return nil, notices, err
	}
	if cfg.ForceEngine && !c.Human {
		return nil, notices, configErr("only a person can open a profile with another engine than the one it was made with",
			"Leave engine out to use the profile's own engine, or ask the user to open it with force_engine.")
	}
	if cfg.LeaseTTL > MaxLeaseTTL {
		cfg.LeaseTTL = MaxLeaseTTL
		notices = append(notices, Notice{Type: EventCreated, Session: cfg.Name,
			Text: fmt.Sprintf("the lease time was capped at %s", roundDur(MaxLeaseTTL))})
	}
	now := m.now()
	lctx, cancelLaunch := context.WithCancel(ctx)
	defer cancelLaunch()
	s := &Session{
		m: m, cfg: cfg, createdBy: c.Owner, tenant: c.Tenant, created: now,
		cmd: make(chan struct{}, 1), ready: make(chan struct{}), done: make(chan struct{}),
		freed: make(chan struct{}), cancelLaunch: cancelLaunch,
		state: StateStarting, lastUsed: now, holds: map[string]int{},
		headless: cfg.Headless != nil && *cfg.Headless,
	}

	if cfg.Profile != "" {
		pname, err := profile.NormalizeName(cfg.Profile)
		if err != nil {
			return nil, notices, err
		}
		s.profile = pname
	}

	m.takeWarm(lctx, s)
	victim, err := m.claim(s, c, now)
	if err != nil {
		if s.warm != nil {
			m.giveBack(s.warm) // untouched: it still serves the next create
			s.warm = nil
		}
		return nil, notices, err
	}
	ok := false
	defer func() {
		if !ok {
			m.abandon(s)
		}
	}()

	if victim != nil {
		m.closeSession(ctx, victim, ReasonEvicted, nil)
	}
	if s.profile != "" {
		b, err := m.bindProfile(lctx, s, cfg)
		if err != nil {
			return nil, notices, err
		}
		s.mu.Lock()
		s.binding = b
		s.mu.Unlock()
	}
	if err := m.launch(lctx, s); err != nil {
		if cerr := m.closedWhileStarting(s); cerr != nil {
			err = cerr
		}
		return nil, notices, err
	}

	s.mu.Lock()
	if s.closeStarted {
		// Closed (Shutdown, KillProfile) while the browser was starting: the close left the
		// teardown to us. Stop the browser before reporting the failure; abandon frees the rest.
		s.mu.Unlock()
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.o.CloseTimeout)
		m.release(cctx, s, true)
		cancel()
		return nil, notices, m.closedWhileStarting(s)
	}
	ok = true
	s.state = StateReady
	sup := s.sup
	if s.lease != nil {
		m.watchConn(s, s.lease)
	}
	s.mu.Unlock()
	close(s.ready)
	m.setLastUsed(c.Owner, s.id)
	created := map[string]any{"name": s.name, "profile": s.profile, "ephemeral": s.profile == "", "owner": c.Owner}
	if s.warmed {
		created["warm"] = true // its browser came from the warm pool
	}
	m.publish(s.id, EventCreated, created)
	m.publish(s.id, EventLeaseAcquire, map[string]any{"name": s.name, "owner": c.Owner})
	m.publish(s.id, EventReady, map[string]any{"name": s.name, "pid": sup.Info().PID})
	m.bg.Add(1)
	go m.watch(s, sup)
	notices = append(notices, Notice{Type: EventCreated, Session: s.name,
		Text: fmt.Sprintf("session %q created (%s) and leased to you", s.name, profileLabel(s.profile))})
	notices = append(notices, s.takeLaunchNotices()...)
	return s, notices, nil
}

// closedWhileStarting returns the error for a Create whose session was closed before it was
// ready, or nil when it was not.
func (m *Manager) closedWhileStarting(s *Session) error {
	s.mu.Lock()
	closed, reason := s.closeStarted, s.closeReason
	s.mu.Unlock()
	if !closed {
		return nil
	}
	if reason == ReasonStopping {
		return action.New(CodeShuttingDown, fmt.Sprintf("the service stopped while session %q was starting", s.name),
			"Retry after it has restarted.")
	}
	return action.New(CodeNotFound, fmt.Sprintf("session %q was closed (%s) while it was starting", s.name, reason),
		`Create it again with session(action="create").`)
}

func profileLabel(p string) string {
	if p == "" {
		return "throwaway profile"
	}
	return "profile " + p
}

func (m *Manager) withDefaults(cfg Config) Config {
	d := m.o.Defaults
	if cfg.Headless == nil && d.Headless != nil {
		h := *d.Headless
		cfg.Headless = &h
	}
	if cfg.Viewport == nil && d.Viewport != nil {
		v := *d.Viewport
		cfg.Viewport = &v
	}
	if cfg.LeaseTTL == 0 {
		cfg.LeaseTTL = d.LeaseTTL
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = d.IdleTimeout
	}
	return cfg
}

// claim registers s under a free slot, leased to its creator, evicting a session if needed.
func (m *Manager) claim(s *Session, c Caller, now time.Time) (victim *Session, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return nil, action.New(CodeShuttingDown, "the service is stopping", "Retry after it has restarted.")
	}
	if err := m.checkLimitsLocked(s, c); err != nil {
		return nil, err
	}
	if w := s.warm; w != nil {
		s.id = w.id // reserved by the pool for its browser
	} else {
		for {
			s.id = newID()
			if m.byID[s.id] == nil && m.byName[s.id] == nil && !m.poolIDs[s.id] {
				break
			}
		}
	}
	s.name = s.cfg.Name
	if s.name == "" {
		s.name = s.id
	}
	if m.byName[nameKey(s.name)] != nil || m.byID[nameKey(s.name)] != nil {
		return nil, action.New(CodeExists, fmt.Sprintf("a session named %q already exists", s.name),
			fmt.Sprintf(`Use it (session=%q), or pick another name.`, s.name))
	}
	if s.profile != "" {
		for _, o := range m.byID {
			o.mu.Lock()
			busy := o.profile == s.profile && o.state != StateClosed && !o.crashedLocked()
			owner := ""
			if o.lease != nil {
				owner = o.lease.Owner
			}
			o.mu.Unlock()
			if busy && !o.visibleTo(c) {
				return nil, action.New(profile.CodeInUse, fmt.Sprintf("profile %q is in use", s.profile),
					"Create a session with another profile, or ask the operator.")
			}
			if busy {
				by := fmt.Sprintf("session %q", o.name)
				if owner != "" {
					by += " (leased to " + owner + ")"
				}
				return nil, action.New(profile.CodeInUse, fmt.Sprintf("profile %q is in use by %s", s.profile, by),
					fmt.Sprintf(`Use that session (session=%q) if it is yours, or create a session with another profile.`, o.name))
			}
		}
	}
	running := 0
	for _, o := range m.byID {
		o.mu.Lock()
		if o.state == StateStarting || o.state == StateReady {
			running++
		}
		o.mu.Unlock()
	}
	if err := m.checkSharesLocked(c); err != nil {
		// An API key at its share makes room among its own idle sessions only.
		if victim = m.evictableLocked(now, c); victim == nil {
			return nil, err
		}
	} else if running >= m.o.Max {
		victim = m.evictableLocked(now, c)
		if victim == nil {
			return nil, m.limitErrLocked(c, now)
		}
	}
	s.setLeaseLocked(newLease(c, s.leaseTTL(), now))
	m.byID[s.id] = s
	m.ids.Store(s.id, s)
	m.byName[nameKey(s.name)] = s
	delete(m.poolIDs, s.id) // a pooled browser's id is the session's now
	if m.o.OnRegister != nil {
		m.o.OnRegister(s.id, s.name)
	}
	return victim, nil
}

// evictableLocked picks the least recently used session that may be evicted for c and marks it
// closing. A caller evicts only sessions of its own tenant: an API key its own, this machine's
// callers those of no key; an operator any. m.mu is held.
func (m *Manager) evictableLocked(now time.Time, c Caller) *Session {
	var best *Session
	var bestUsed time.Time
	for _, o := range m.byID {
		o.mu.Lock()
		ok := o.state == StateReady && o.busy == 0 && len(o.holds) == 0 && now.Sub(o.lastUsed) >= m.o.EvictAfter &&
			(c.Human || o.tenant == c.Tenant)
		if ok && o.lease != nil {
			alive, _ := liveness(o.lease, now, false, m.pidAlive)
			ok = !alive
		}
		if ok && (best == nil || o.lastUsed.Before(bestUsed)) {
			best, bestUsed = o, o.lastUsed
		}
		o.mu.Unlock()
	}
	if best != nil {
		best.mu.Lock()
		best.state = StateClosing
		best.closeReason = ReasonEvicted
		best.mu.Unlock()
	}
	return best
}

// limitErrLocked builds SESSION_LIMIT naming every holder. m.mu is held.
func (m *Manager) limitErrLocked(c Caller, now time.Time) error {
	var holders []string
	for _, o := range m.byID {
		o.mu.Lock()
		if (o.state == StateStarting || o.state == StateReady) && o.visibleTo(c) {
			h := o.name
			switch {
			case o.lease != nil:
				h += " (leased to " + o.lease.Owner + ")"
			case len(o.holds) > 0:
				h += " (held: " + strings.Join(holdKinds(o.holds), ", ") + ")"
			default:
				h += fmt.Sprintf(" (idle %s)", roundDur(now.Sub(o.lastUsed)))
			}
			holders = append(holders, h)
		}
		o.mu.Unlock()
	}
	slices.Sort(holders)
	msg := fmt.Sprintf("%d sessions are running, the limit", m.o.Max)
	if len(holders) > 0 {
		msg += ": " + strings.Join(holders, "; ")
	}
	return action.New(CodeLimit, msg,
		`Close one of yours with session(action="close", session=…), or reuse one you hold.`)
}

func holdKinds(h map[string]int) []string {
	out := make([]string, 0, len(h))
	for k := range h {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// bindProfile reserves the session's persistent profile. A session of ours that has just
// crashed on the profile may still be letting it go: the bind waits for that (bounded) rather
// than failing with PROFILE_IN_USE.
func (m *Manager) bindProfile(ctx context.Context, s *Session, cfg Config) (*profile.Binding, error) {
	if cfg.CreateProfile {
		if _, err := m.o.Profiles.Create(s.profile, profile.CreateOptions{Engine: cfg.Engine}); err != nil &&
			action.CodeOf(err) != profile.CodeExists {
			return nil, err
		}
	}
	b, err := m.acquireProfile(ctx, s)
	if action.CodeOf(err) != profile.CodeInUse {
		return b, err
	}
	var freeing []<-chan struct{}
	m.mu.Lock()
	for _, o := range m.byID {
		if o == s || o.profile != s.profile {
			continue
		}
		o.mu.Lock()
		if o.crashedLocked() || o.closeStarted {
			freeing = append(freeing, o.freed)
		}
		o.mu.Unlock()
	}
	m.mu.Unlock()
	if len(freeing) == 0 {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, m.o.CloseTimeout)
	defer cancel()
	for _, ch := range freeing {
		select {
		case <-ch:
		case <-wctx.Done():
			return nil, err
		}
	}
	return m.acquireProfile(ctx, s)
}

// acquireProfile binds s's named profile. A profile still held after the close of its last
// session, because that browser's processes were still finishing their termination (leftovers.go),
// is looked at once, at once: it is taken when they have finished since.
func (m *Manager) acquireProfile(ctx context.Context, s *Session) (*profile.Binding, error) {
	b, err := m.o.Profiles.Acquire(s.profile, s.id)
	if action.CodeOf(err) != profile.CodeInUse || m.profileLeftover(s.profile) == nil {
		return b, err
	}
	if err := m.settleProfile(ctx, s.profile, err); err != nil {
		return nil, err
	}
	return m.o.Profiles.Acquire(s.profile, s.id)
}

// abandon removes a session whose creation failed.
func (m *Manager) abandon(s *Session) {
	s.mu.Lock()
	w := s.warm
	s.warm = nil
	s.mu.Unlock()
	if w != nil {
		// Taken from the pool but never launched: ended, as the session's id goes too.
		m.endWarm(w, true)
		m.returned()
	}
	s.runCleanup()
	s.mu.Lock()
	b, eph := s.binding, s.ephemeral
	s.binding, s.ephemeral = nil, nil
	if s.lease != nil {
		s.lease.end()
		s.lease = nil
	}
	s.state = StateClosed
	s.mu.Unlock()
	if b != nil {
		b.Release()
	}
	if eph != nil {
		eph.remove(m.log)
	}
	m.unregister(s)
	select {
	case <-s.ready:
	default:
		close(s.ready)
	}
	s.markFreed()
	s.finish()
}

func (m *Manager) unregister(s *Session) {
	m.mu.Lock()
	was := m.byID[s.id] == s
	if was {
		delete(m.byID, s.id)
	}
	m.ids.CompareAndDelete(s.id, s)
	if k := nameKey(s.name); m.byName[k] == s {
		delete(m.byName, k)
	}
	m.mu.Unlock()
	if was && m.o.OnUnregister != nil {
		m.o.OnUnregister(s.id)
	}
	m.nmu.Lock()
	for owner, id := range m.lastUsed {
		if id == s.id {
			delete(m.lastUsed, owner)
		}
	}
	m.nmu.Unlock()
}

// ReleaseResult is the answer to Release.
type ReleaseResult struct {
	Session string     `json:"session"`
	Lease   *LeaseInfo `json:"lease"`
}

// Release gives up the lease on a session; the session stays open. The owner may always
// release. Another caller may release an abandoned lease, or a live one with force when it is
// a human (or when agents may force).
func (m *Manager) Release(ctx context.Context, c Caller, ref string, force bool) (ReleaseResult, []Notice, error) {
	if err := c.validate(); err != nil {
		return ReleaseResult{}, nil, err
	}
	notices := m.TakeNotices(c.Owner)
	s, err := m.find(c, ref)
	if err != nil {
		return ReleaseResult{}, notices, err
	}
	if err := s.waitReady(ctx); err != nil {
		return ReleaseResult{}, notices, err
	}
	now := m.now()
	s.mu.Lock()
	l := s.lease
	res := ReleaseResult{Session: s.name}
	if l == nil {
		s.mu.Unlock()
		return res, notices, nil
	}
	reason := ReasonRequested
	if l.Owner != c.Owner {
		alive, how := liveness(l, now, s.pausedLocked(), m.pidAlive)
		if alive {
			if !force || !(c.Human || m.o.AgentForce) {
				err := leasedError(s.label(), l, how, now.Sub(s.lastUsed), s.urlLocked(), force)
				s.mu.Unlock()
				return res, notices, err
			}
			reason = "forced"
		} else {
			reason = ReasonOwnerGone
		}
	}
	s.lease = nil
	l.end()
	s.mu.Unlock()
	// Notices are queued before the event is published, so whoever reacts to the event finds them.
	if l.Owner != c.Owner {
		m.notify(l.Owner, Notice{Type: EventLeaseRelease, Session: s.name,
			Text: fmt.Sprintf("your lease on session %q was released by %s", s.name, c.Owner),
			Data: map[string]any{"by": c.Owner, "reason": reason}})
	}
	m.publish(s.id, EventLeaseRelease, map[string]any{"name": s.name, "owner": l.Owner, "by": c.Owner, "reason": reason})
	return res, notices, nil
}

// Renew renews the caller's lease (setting a new TTL when ttl > 0, capped at MaxLeaseTTL), or
// acquires a free or abandoned one. A crashed or closed session is refused.
func (m *Manager) Renew(ctx context.Context, c Caller, ref string, ttl time.Duration) (LeaseInfo, []Notice, error) {
	if err := c.validate(); err != nil {
		return LeaseInfo{}, nil, err
	}
	notices := m.TakeNotices(c.Owner)
	if ttl < 0 {
		return LeaseInfo{}, notices, configErr("the lease time must not be negative", "Omit it for the session's lease time.")
	}
	s, err := m.find(c, ref)
	if err != nil {
		return LeaseInfo{}, notices, err
	}
	if err := s.waitReady(ctx); err != nil {
		return LeaseInfo{}, notices, err
	}
	// The owner renews at once, even while its own command runs. Anyone else may acquire or
	// reclaim the lease, which follows the driving rules: wait for the running command first.
	s.mu.Lock()
	own := s.lease != nil && s.lease.Owner == c.Owner
	s.mu.Unlock()
	if !own {
		if err := s.lockCmd(ctx); err != nil {
			return LeaseInfo{}, notices, err
		}
		defer s.unlockCmd()
	}
	now := m.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.state {
	case StateClosing, StateClosed, StateStarting:
		return LeaseInfo{}, notices, closedErr(s.label())
	case StateCrashed:
		return LeaseInfo{}, notices, crashedErr(s.label(), s.crashErr)
	}
	n, err := s.checkLeaseLocked(c, Drive, now, ttl)
	if err != nil {
		return LeaseInfo{}, notices, err
	}
	l := s.lease
	alive, how := liveness(l, now, s.pausedLocked(), m.pidAlive)
	info := LeaseInfo{Owner: l.Owner, AcquiredAt: l.AcquiredAt, ExpiresAt: l.ExpiresAt, OwnerAlive: alive, Via: how}
	if ttl > MaxLeaseTTL {
		info.Note = fmt.Sprintf("the lease time was capped at %s", roundDur(MaxLeaseTTL))
	}
	return info, append(notices, n...), nil
}

// CloseResult is the answer to Close.
type CloseResult struct {
	Closed string `json:"closed"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Close closes a session (the caller's current one when ref is empty). Another caller is
// refused while the owner is alive, unless force is set by a human (or agents may force).
func (m *Manager) Close(ctx context.Context, c Caller, ref string, force bool) (CloseResult, []Notice, error) {
	if err := c.validate(); err != nil {
		return CloseResult{}, nil, err
	}
	notices := m.TakeNotices(c.Owner)
	s, err := m.find(c, ref)
	if err != nil {
		return CloseResult{}, notices, err
	}
	if err := s.waitReady(ctx); err != nil {
		return CloseResult{}, notices, err
	}
	now := m.now()
	s.mu.Lock()
	if err := s.closeRefusalLocked(c, now); err != nil {
		s.mu.Unlock()
		return CloseResult{}, notices, err
	}
	if l := s.lease; l != nil && l.Owner != c.Owner {
		alive, how := liveness(l, now, s.pausedLocked(), m.pidAlive)
		if alive && !(force && (c.Human || m.o.AgentForce)) {
			err := leasedError(s.label(), l, how, now.Sub(s.lastUsed), s.urlLocked(), force)
			s.mu.Unlock()
			return CloseResult{}, notices, err
		}
	}
	s.mu.Unlock()
	reason := m.closeSession(ctx, s, ReasonRequested, &c)
	return CloseResult{Closed: s.id, Name: s.name, Reason: reason}, notices, nil
}

// closeSession closes s and frees everything it holds. A second call waits for the first and
// returns its reason. by is the caller asking, if any (its own notice is not queued).
func (m *Manager) closeSession(ctx context.Context, s *Session, reason string, by *Caller) string {
	s.mu.Lock()
	if s.closeStarted {
		// A starting session that is not yet starting its browser has nothing to wait for:
		// its Create stops at the launch's last check.
		wait := s.state != StateStarting || s.inStart
		s.mu.Unlock()
		if wait {
			select {
			case <-s.done:
			case <-ctx.Done():
			}
		}
		s.mu.Lock()
		r := s.closeReason
		s.mu.Unlock()
		return r
	}
	s.closeStarted = true
	if s.state == StateStarting {
		// Create owns a starting session's teardown. Stop its launch; if the browser is already
		// being started, wait (bounded by ctx) until Create has stopped it again.
		s.closeReason = reason
		cancel, inStart := s.cancelLaunch, s.inStart
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if inStart {
			select {
			case <-s.done:
			case <-ctx.Done():
			}
		}
		return reason
	}
	if s.state == StateClosing && s.closeReason != "" {
		reason = s.closeReason // marked for eviction
	}
	if s.state != StateCrashed {
		s.state = StateClosing
	}
	s.closeReason = reason
	// Who hears about the close: the lease owner, else the last one, else the creator.
	lastOwner, notifyOwner := "", s.lastHolder
	if s.lease != nil {
		lastOwner = s.lease.Owner
		notifyOwner = lastOwner
		s.lease.end()
		s.lease = nil
	}
	if notifyOwner == "" {
		notifyOwner = s.createdBy
	}
	endPause := s.endPauseLocked()
	s.mu.Unlock()
	endPause()

	// Let a running command finish (bounded), so that closing never tears a browser from under
	// a command that is about to complete.
	wctx, cancel := context.WithTimeout(ctx, m.o.CmdWait)
	locked := s.lockCmd(wctx) == nil
	cancel()

	// The context bounds only the polite steps: once it ends the browser is killed, and the
	// cleanup still runs to the end.
	cctx, cancel := context.WithTimeout(ctx, m.o.CloseTimeout)
	m.release(cctx, s, false)
	cancel()

	s.mu.Lock()
	s.state = StateClosed
	s.mu.Unlock()
	m.unregister(s)
	s.finish()
	if locked {
		s.unlockCmd()
	}
	if notifyOwner != "" && (by == nil || by.Owner != notifyOwner) {
		m.notify(notifyOwner, Notice{Type: EventClosed, Session: s.name,
			Text: fmt.Sprintf("session %q was closed (%s)", s.name, reason), Data: map[string]any{"reason": reason}})
	}
	m.publish(s.id, EventClosed, map[string]any{"name": s.name, "reason": reason, "owner": lastOwner})
	if b, ok := m.o.Bus.(interface{ CloseSession(string) }); ok && m.o.Bus != nil {
		b.CloseSession(s.id)
	}
	m.log.Info("session closed", "session", s.id, "name", s.name, "reason", reason)
	m.kickLeftovers()
	return reason
}

// release closes the browser and frees the profile and the throwaway directory. ctx bounds the
// polite part of the browser close.
func (m *Manager) release(ctx context.Context, s *Session, force bool) {
	s.mu.Lock()
	sup, b, eph := s.sup, s.binding, s.ephemeral
	s.binding, s.ephemeral = nil, nil
	s.mu.Unlock()
	gone := true
	var rep launcher.CloseReport
	if sup != nil {
		closeSup := m.closeSup
		if closeSup == nil {
			closeSup = (*supervisor.Supervisor).Close
		}
		var err error
		rep, err = closeSup(sup, ctx, force)
		gone = rep.ConfirmedGone
		s.mu.Lock()
		s.closeRep = &rep
		s.mu.Unlock()
		if err != nil {
			m.log.Warn("the session's browser could not be confirmed gone", "session", s.id, "err", err)
		}
	}
	s.runCleanup()
	var held *profile.Binding
	if b != nil {
		if err := b.Touch(); err != nil {
			m.log.Warn("could not update the profile's metadata", "profile", b.Name(), "err", err)
		}
		if gone || !rep.CleanupDeferred {
			// The profile lock is released even if a browser process could not be confirmed
			// gone (some process may still run): the browser's own lock file still guards the
			// directory at the next launch.
			b.Release()
		} else {
			// The browser has stopped, but some of its processes are still finishing their
			// termination and may hold its files (on Windows, the lock file among them): the
			// profile stays in use until they are gone (leftovers.go), so that no new browser
			// starts on those files.
			held = b
		}
	}
	if eph != nil && gone {
		eph.remove(m.log)
		eph = nil
	}
	if eph != nil || held != nil {
		// Kept, and looked at again later: a process still finishing its termination usually
		// has finished by then.
		hook := m.recheckHook
		m.keepLeftover(s.id, eph, held, rep, func(ctx context.Context) (launcher.CloseReport, error) {
			rep, _, err := sup.CloseAgain(ctx)
			if hook != nil {
				return hook(rep, err)
			}
			return rep, err
		})
	}
	s.markFreed()
}

// watch turns a browser that ended on its own into a crashed session.
func (m *Manager) watch(s *Session, sup *supervisor.Supervisor) {
	defer m.bg.Done()
	for {
		ch := sup.Changed()
		switch sup.State() {
		case supervisor.StateCrashed, supervisor.StateExited:
			m.onCrash(s, sup)
			return
		case supervisor.StateClosed:
			return
		}
		select {
		case <-ch:
		case <-s.done:
			return
		}
	}
}

// crashLocked records that a ready session's browser has ended: the state becomes crashed and
// the owner's notice is queued in the same step, so every call that sees the crash can hand
// the notice out. It reports whether it changed anything. s.mu is held (the notice queue's
// lock is a leaf, so taking it here is safe).
func (m *Manager) crashLocked(s *Session, sup *supervisor.Supervisor) bool {
	if s.state != StateReady {
		return false
	}
	s.state = StateCrashed
	s.crashErr = sup.Err()
	owner := s.lastHolder
	if s.lease != nil {
		owner = s.lease.Owner
	}
	if owner == "" {
		owner = s.createdBy
	}
	m.notify(owner, Notice{Type: EventCrashed, Session: s.name,
		Text: fmt.Sprintf("session %q crashed: %s; close it and create it again", s.name, crashMessage(s.crashErr))})
	return true
}

func crashMessage(err error) string {
	if err == nil {
		return "the browser ended unexpectedly"
	}
	return errMessage(err)
}

// onCrash turns a browser that ended on its own into a crashed session (if a call has not
// done so already), frees what it held and announces the crash. The watch goroutine runs it
// once per session.
func (m *Manager) onCrash(s *Session, sup *supervisor.Supervisor) {
	s.mu.Lock()
	m.crashLocked(s, sup)
	if s.state != StateCrashed || s.crashReleased {
		s.mu.Unlock()
		return
	}
	s.crashReleased = true
	msg := crashMessage(s.crashErr)
	s.mu.Unlock()
	// Calls get SESSION_CRASHED, with the owner's notice already queued, from here on. Free the
	// profile before announcing the crash, so that whoever reacts to it can use the profile
	// again at once. A create on the profile in the meantime waits for the release
	// (bindProfile). What remains is the moment between the browser's end and the crash being
	// noticed, which claim and bindProfile also treat as a crash; another process trying the
	// profile then may briefly get PROFILE_IN_USE.
	ctx, cancel := context.WithTimeout(context.Background(), m.o.CloseTimeout)
	m.release(ctx, s, true)
	cancel()
	m.publish(s.id, EventCrashed, map[string]any{"name": s.name, "error": msg})
	m.log.Warn("session crashed", "session", s.id, "name", s.name, "err", msg)
}

// Shutdown closes every session in parallel and stops the reaper. New sessions are refused
// from the start. A session still being created is stopped: one whose browser is starting is
// waited for (bounded by ctx) while its Create stops that browser again; one that has not
// reached that point fails at the launch's last check, so no browser starts after Shutdown.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	m.stopping = true
	all := make([]*Session, 0, len(m.byID))
	for _, s := range m.byID {
		all = append(all, s)
	}
	m.mu.Unlock()
	m.stopOnce.Do(func() { close(m.stopReaper) })
	m.stopPool()
	var wg sync.WaitGroup
	for _, s := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.closeSession(ctx, s, ReasonStopping, nil)
		}()
	}
	wg.Wait()
	m.stopLeftovers(ctx)
	m.bg.Wait()
}
