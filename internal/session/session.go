package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// State is a session's state.
type State string

// States.
const (
	StateStarting State = "starting"
	StateReady    State = "ready"
	StateClosing  State = "closing"
	StateClosed   State = "closed"
	StateCrashed  State = "crashed"
)

// Access is what a call does with a session; it decides the lease rules.
type Access int

const (
	// Read observes (snapshot, screenshot, network query, get). It needs no lease, renews the
	// caller's own lease, and is refused on a session leased to another live owner only when
	// private reads are configured.
	Read Access = iota
	// Drive changes the session (navigate, act, tab changes, load state). It needs the lease:
	// it acquires a free one, renews the caller's own, reclaims an abandoned one and is refused
	// while another live owner holds it. Driving calls run one at a time.
	Drive
	// Credentials reads credentials (cookie export, save state). It follows the Drive rules:
	// another owner's session never hands out its cookies.
	Credentials
)

// Kinds of hold that keep a session from being reaped or evicted.
const (
	// HoldPaused: a human is in control. The lease's TTL is frozen meanwhile.
	HoldPaused = "paused"
	// HoldDownload: a download is in progress.
	HoldDownload = "download"
	// HoldLogin: a login wait is in progress.
	HoldLogin = "login"
)

// Session is one browser with its profile and lease.
type Session struct {
	m         *Manager
	id        string
	name      string
	cfg       Config
	profile   string
	createdBy string
	created   time.Time
	// tenant is the API key the session was made under ("" for this machine's callers). It
	// never changes once the session is registered.
	tenant string
	// cmd serializes driving calls (a one-slot semaphore, so waiting respects contexts).
	cmd chan struct{}
	// waiting counts callers blocked on cmd.
	waiting atomic.Int32
	// waitHook, when set (tests), is called when a caller starts waiting for cmd.
	waitHook func()
	// ready is closed when the launch finished, successfully or not.
	ready chan struct{}
	// done is closed (once, through finish) when the session is closed.
	done     chan struct{}
	doneOnce sync.Once
	// freed is closed (once) when the browser, the profile and the throwaway directory have been
	// let go (what a close could not free at once is then a leftover's: see leftovers.go).
	freed     chan struct{}
	freedOnce sync.Once
	// cancelLaunch cancels the launch of a session that is still starting.
	cancelLaunch context.CancelFunc

	// Guarded by mu.
	mu           sync.Mutex
	state        State
	sup          *supervisor.Supervisor
	binding      *profile.Binding
	ephemeral    *ephemeralDir
	downloadDir  string
	engine       string
	headless     bool
	lease        *Lease
	lastUsed     time.Time
	busy         int
	holds        map[string]int
	closeStarted bool
	closeReason  string
	// inStart is set once the launch is past its last check and starting the browser; a
	// close then waits for Create to finish (and tear the browser down) instead of racing it.
	inStart bool
	// lastHolder is the owner of the most recent lease, kept after the lease ends, so that a
	// close of an unleased session still tells someone.
	lastHolder string
	// crashReleased is set once onCrash has taken on freeing a crashed session.
	crashReleased bool
	crashErr      error
	closeRep      *launcher.CloseReport
	// cleanup undoes what Options.Prepare set up for the browser (see runCleanup).
	cleanup func()
	// launchNotices are the creator's notices from Options.Prepare.
	launchNotices []Notice
	// pause is the session's open pause, nil when it is not paused (see pause.go); pauseCh is
	// closed at the next pause or resume.
	pause   *pauseState
	pauseCh chan struct{}
	// private mirrors privateLocked for readers that may not take s.mu (event transformers and
	// capture hooks, which can run while s.mu is held).
	private atomic.Bool
	// privHooks are called when private changes (see OnPrivate). s.mu guards it.
	privHooks map[*func(bool)]struct{}
	// driveCancel cancels the driving call that holds cmd, if any.
	driveCancel context.CancelCauseFunc
	// reads are the agents' read calls that run, so a private pause can stop them.
	reads map[*readCall]struct{}

	// warm is the pooled browser Create took for the session, until launch uses it; resolved
	// is the binary the pool check resolved, reused by a cold start. warmed is set once the
	// session runs a pooled browser.
	warm     *warmEntry
	resolved *resolvedBin
	warmed   bool
}

// ID returns the generated id (s_xxxxxx).
func (s *Session) ID() string { return s.id }

// Name returns the session's name (its id when none was chosen).
func (s *Session) Name() string { return s.name }

// Profile returns the persistent profile's name, or "" for a throwaway profile.
func (s *Session) Profile() string { return s.profile }

// Config returns the configuration the session was created with.
func (s *Session) Config() Config { return s.cfg }

// Done is closed once the session is closed.
func (s *Session) Done() <-chan struct{} { return s.done }

// State returns the current state.
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Supervisor returns the session's browser supervisor (nil before launch).
func (s *Session) Supervisor() *supervisor.Supervisor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sup
}

// Hold keeps the session from being reaped or evicted until the returned function is called
// (once). HoldPaused also freezes the lease's TTL.
func (s *Session) Hold(kind string) (release func()) {
	now := s.m.now()
	s.mu.Lock()
	if s.holds[kind] == 0 && kind == HoldPaused && s.lease != nil {
		s.lease.frozen = max(s.lease.ExpiresAt.Sub(now), 0)
	}
	s.holds[kind]++
	s.mu.Unlock()
	var released bool
	return func() {
		now := s.m.now()
		s.mu.Lock()
		defer s.mu.Unlock()
		if released {
			return
		}
		released = true
		s.holds[kind]--
		if s.holds[kind] <= 0 {
			delete(s.holds, kind)
			if kind == HoldPaused && s.lease != nil {
				s.lease.ExpiresAt = now.Add(s.lease.frozen)
			}
		}
	}
}

func (s *Session) pausedLocked() bool { return s.holds[HoldPaused] > 0 }

// crashedLocked reports whether the session has crashed, or its browser has ended and the
// crash is about to be recorded. s.mu is held; the supervisor never calls back into the
// session, so asking it cannot deadlock.
func (s *Session) crashedLocked() bool {
	if s.state == StateCrashed {
		return true
	}
	if s.state != StateReady || s.sup == nil {
		return false
	}
	st := s.sup.State()
	return st == supervisor.StateCrashed || st == supervisor.StateExited
}

// finish closes done, once.
func (s *Session) finish() { s.doneOnce.Do(func() { close(s.done) }) }

// markFreed closes freed, once.
func (s *Session) markFreed() { s.freedOnce.Do(func() { close(s.freed) }) }

// setLeaseLocked installs a new lease. s.mu is held.
func (s *Session) setLeaseLocked(l *Lease) {
	s.lease = l
	s.lastHolder = l.Owner
}

// label is how messages name the session.
func (s *Session) label() string { return s.name }

// Info describes a session for agents. Proxy credentials and cookie values never appear here.
type Info struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	State         State      `json:"state"`
	Engine        string     `json:"engine"`
	EngineVersion string     `json:"engine_version,omitempty"`
	Headless      bool       `json:"headless"`
	Profile       string     `json:"profile,omitempty"`
	Ephemeral     bool       `json:"ephemeral"`
	PID           int        `json:"pid,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	LastUsedAt    time.Time  `json:"last_used_at"`
	IdleS         int        `json:"idle_s"`
	Tabs          int        `json:"tabs"`
	URL           string     `json:"url,omitempty"`
	Viewport      *Viewport  `json:"viewport,omitempty"`
	DownloadDir   string     `json:"download_dir,omitempty"`
	Restarts      int        `json:"restarts,omitempty"`
	Lease         *LeaseInfo `json:"lease"`
	// Error says why a crashed session ended.
	Error string `json:"error,omitempty"`
	// Input is how input reaches pages: off, fast or careful.
	Input string `json:"input,omitempty"`
	// Proxy is the upstream proxy, its credentials masked.
	Proxy string `json:"proxy,omitempty"`
	// Identity is the persona the session presents, when one is applied.
	Identity *IdentityInfo `json:"identity,omitempty"`
	// Paused describes the session's pause while a person has it; driving calls are refused.
	Paused *PauseInfo `json:"paused,omitempty"`
	// ScriptedSites are the sites the agent's own code ran on (eval, mock or modify routes):
	// secrets there are cleaned for or refused (secrets.scripted_sites). "*" means the sites
	// could not be told.
	ScriptedSites []string `json:"scripted_sites,omitempty"`
	// Key is the id of the API key the session was made under, when one was.
	Key string `json:"key,omitempty"`
	// Node is the node that runs the session, in a front's lists of sessions on several
	// services; empty for a session of the service that answers.
	Node string `json:"node,omitempty"`
}

// IdentityInfo describes the persona a session presents.
type IdentityInfo struct {
	Locale   string `json:"locale,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	// Window is the persona's window size, such as 1512x860.
	Window string `json:"window,omitempty"`
	// UserAgent is set when the browser's own user agent is replaced (no window).
	UserAgent string `json:"user_agent,omitempty"`
	// WorkerOverrides counts the overrides sent to workers; WorkerFailures those that failed,
	// and WorkerError says why the last one did.
	WorkerOverrides uint64 `json:"worker_overrides,omitempty"`
	WorkerFailures  uint64 `json:"worker_failures,omitempty"`
	WorkerError     string `json:"worker_error,omitempty"`
}

// InfoFor describes the session as c may see it: while a private pause holds, an agent does not
// learn which page the person has open.
func (s *Session) InfoFor(c Caller) Info {
	i := s.Info()
	if !c.Human && s.PrivatelyPaused() {
		i.URL = ""
	}
	return i
}

// Info describes the session.
func (s *Session) Info() Info {
	now := s.m.now()
	s.mu.Lock()
	i := Info{
		ID: s.id, Name: s.name, State: s.state, Engine: s.engine, Headless: s.headless,
		Profile: s.profile, Ephemeral: s.profile == "", CreatedAt: s.created, LastUsedAt: s.lastUsed,
		IdleS: int(max(now.Sub(s.lastUsed), 0) / time.Second), DownloadDir: s.downloadDir, Viewport: s.cfg.Viewport,
		Key: s.tenant,
	}
	if s.lease != nil {
		alive, how := liveness(s.lease, now, s.pausedLocked(), s.m.pidAlive)
		i.Lease = &LeaseInfo{Owner: s.lease.Owner, AcquiredAt: s.lease.AcquiredAt, ExpiresAt: s.lease.ExpiresAt, OwnerAlive: alive, Via: how}
	}
	if s.crashErr != nil {
		i.Error = errMessage(s.crashErr)
	}
	if s.pause != nil {
		p := s.pauseInfoLocked(now)
		i.Paused = &p
	}
	sup := s.sup
	s.mu.Unlock()
	if sup != nil {
		si := sup.Info()
		i.PID, i.EngineVersion, i.Restarts = si.PID, si.Version, si.Restarts
		i.Tabs, i.URL = pages(sup)
	}
	if d := s.m.o.Describe; d != nil {
		d(s, &i)
	}
	return i
}

// CreatedBy returns the owner that created the session.
func (s *Session) CreatedBy() string { return s.createdBy }

// pages returns the number of open tabs and the first tab's URL, without waiting for a
// restarting browser.
func pages(sup *supervisor.Supervisor) (int, string) {
	if sup.State() != supervisor.StateRunning {
		return 0, ""
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	inst, err := sup.Instance(ctx)
	if err != nil || inst == nil || inst.Targets == nil {
		return 0, ""
	}
	n, url := 0, ""
	for _, p := range inst.Targets.Pages() {
		if p.Subtype != "" {
			continue
		}
		if n == 0 {
			url = p.URL
		}
		n++
	}
	return n, url
}

// lockCmd takes the driving-call slot, waiting at most until ctx ends.
func (s *Session) lockCmd(ctx context.Context) error {
	select {
	case s.cmd <- struct{}{}:
		return nil
	default:
	}
	s.waiting.Add(1)
	defer s.waiting.Add(-1)
	if s.waitHook != nil {
		s.waitHook()
	}
	select {
	case s.cmd <- struct{}{}:
		return nil
	case <-ctx.Done():
		return action.Wrap(ctx.Err(), CodeLeased, fmt.Sprintf("session %q is busy with another command", s.label()),
			"Retry when the running command has finished.")
	case <-s.done:
		return closedErr(s.label())
	}
}

func (s *Session) unlockCmd() { <-s.cmd }

// waitReady waits until the launch finished.
func (s *Session) waitReady(ctx context.Context) error {
	select {
	case <-s.ready:
		return nil
	case <-ctx.Done():
		return action.Wrap(ctx.Err(), CodeNotFound, fmt.Sprintf("session %q is still starting", s.label()),
			"Retry in a few seconds.")
	}
}

func closedErr(label string) error {
	return action.New(CodeNotFound, fmt.Sprintf("session %q is closed or closing", label),
		`List the sessions with session(action="list"), or create a new one.`)
}

func crashedErr(label string, cause error) error {
	msg := fmt.Sprintf("session %q has crashed", label)
	if cause != nil {
		msg += ": " + errMessage(cause)
	}
	return action.Wrap(cause, CodeCrashed, msg,
		`Close it with session(action="close") and create it again; a persistent profile keeps its logins. Its tabs and page state are gone.`)
}

func errMessage(err error) string {
	var ae *action.Error
	if errors.As(err, &ae) {
		return ae.Message
	}
	return err.Error()
}

// checkLeaseLocked applies the lease rules for caller and access. It may acquire, renew or
// reclaim the lease and returns notices for the caller. s.mu is held.
func (s *Session) checkLeaseLocked(c Caller, access Access, now time.Time, ttl time.Duration) ([]Notice, error) {
	l := s.lease
	if l != nil && l.Owner == c.Owner {
		s.renewLocked(c, now, ttl)
		return nil, nil
	}
	if l == nil {
		if access == Read {
			return nil, nil
		}
		s.acquireLocked(c, now, ttl)
		return nil, nil
	}
	alive, how := liveness(l, now, s.pausedLocked(), s.m.pidAlive)
	if alive {
		if access == Read && !s.m.o.PrivateReads {
			return nil, nil
		}
		return nil, leasedError(s.label(), l, how, now.Sub(s.lastUsed), s.urlLocked(), false)
	}
	if access == Read {
		return nil, nil
	}
	prev := l.Owner
	l.end()
	s.acquireLocked(c, now, ttl)
	s.m.notify(prev, Notice{Type: EventLeaseReclaim, Session: s.name,
		Text: fmt.Sprintf("your lease on session %q ended (%s) and %s took it over", s.name, how, c.Owner),
		Data: map[string]any{"previous_owner": prev, "why": how}})
	s.m.publish(s.id, EventLeaseReclaim, map[string]any{"name": s.name, "owner": c.Owner, "previous_owner": prev, "why": how})
	return []Notice{{Type: EventLeaseReclaim, Session: s.name,
		Text: fmt.Sprintf("you took over session %q from %s, whose lease had ended (%s); the page is as they left it", s.name, prev, how),
		Data: map[string]any{"previous_owner": prev, "why": how}}}, nil
}

// urlLocked returns the first tab's URL for messages. s.mu is held; the supervisor and the
// target registry never call back into the session, so this cannot deadlock.
func (s *Session) urlLocked() string {
	if s.sup == nil {
		return ""
	}
	_, u := pages(s.sup)
	return u
}

func (s *Session) acquireLocked(c Caller, now time.Time, ttl time.Duration) {
	if ttl <= 0 {
		ttl = s.leaseTTL()
	}
	ttl = min(ttl, MaxLeaseTTL)
	l := newLease(c, ttl, now)
	if s.pausedLocked() {
		l.frozen = ttl
	}
	s.setLeaseLocked(l)
	s.m.publish(s.id, EventLeaseAcquire, map[string]any{"name": s.name, "owner": c.Owner})
	s.m.watchConn(s, l)
}

func (s *Session) renewLocked(c Caller, now time.Time, ttl time.Duration) {
	l := s.lease
	if ttl > 0 {
		l.TTL = min(ttl, MaxLeaseTTL)
	}
	if c.PID > 0 {
		l.PID = c.PID
	}
	if c.Conn != nil && c.Conn != l.Conn {
		// The same owner came back on a new connection: follow it.
		l.end()
		nl := newLease(c, l.TTL, l.AcquiredAt)
		nl.PID = l.PID
		s.setLeaseLocked(nl)
		l = nl
		s.m.watchConn(s, l)
	}
	l.ExpiresAt = now.Add(l.TTL)
	if s.pausedLocked() {
		l.frozen = l.TTL
	}
	s.m.publish(s.id, EventLeaseRenew, map[string]any{"name": s.name, "owner": c.Owner})
}

func (s *Session) leaseTTL() time.Duration {
	if s.cfg.LeaseTTL > 0 {
		return min(s.cfg.LeaseTTL, MaxLeaseTTL)
	}
	return s.m.o.LeaseTTL
}

func (s *Session) idleTimeout() time.Duration {
	if s.cfg.IdleTimeout != 0 {
		return s.cfg.IdleTimeout
	}
	return s.m.o.IdleTimeout
}

// usableLocked reports whether caller may use the session without naming it: it is open and
// nobody else holds a live lease on it.
func (s *Session) usableLocked(c Caller, now time.Time) bool {
	if s.state == StateClosing || s.state == StateClosed {
		return false
	}
	if s.lease == nil || s.lease.Owner == c.Owner {
		return true
	}
	alive, _ := liveness(s.lease, now, s.pausedLocked(), s.m.pidAlive)
	return !alive
}

// Do runs fn with the session's running browser, after applying the lease rules for caller and
// access. Driving and credential calls run one at a time, and the lease check happens while
// the slot is held, so a takeover never interleaves with the previous owner's command.
func (s *Session) Do(ctx context.Context, c Caller, access Access, fn func(ctx context.Context, inst *supervisor.Instance) error) ([]Notice, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	if access != Read {
		if err := s.lockCmd(ctx); err != nil {
			return nil, err
		}
		defer s.unlockCmd()
	}
	now := s.m.now()
	s.mu.Lock()
	switch s.state {
	case StateClosing, StateClosed, StateStarting:
		s.mu.Unlock()
		return nil, closedErr(s.label())
	case StateCrashed:
		// The crash notice was queued when the state changed: the caller's first call that
		// meets the crash carries it.
		err := crashedErr(s.label(), s.crashErr)
		s.mu.Unlock()
		return s.m.TakeNotices(c.Owner), err
	}
	if err := s.pauseRefusalLocked(ctx, c, access, now); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	notices, err := s.checkLeaseLocked(c, access, now, 0)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if access != Read {
		// A pause that starts while this call runs stops it (see pause.go).
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		s.driveCancel = cancel
		defer func() {
			s.mu.Lock()
			s.driveCancel = nil
			s.mu.Unlock()
			cancel(nil)
		}()
	} else if !c.Human {
		// A private pause that starts while this read runs stops it: it returns nothing of the
		// page the person then has.
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		rc := &readCall{cancel: cancel, bypass: bypassFor(ctx)}
		if s.reads == nil {
			s.reads = map[*readCall]struct{}{}
		}
		s.reads[rc] = struct{}{}
		defer func() {
			s.mu.Lock()
			delete(s.reads, rc)
			s.mu.Unlock()
			cancel(nil)
		}()
	}
	s.busy++
	s.lastUsed = now
	sup := s.sup
	// Only a session the caller holds becomes its current one: a read of someone else's
	// session must never make later unnamed calls land on it.
	holds := s.lease != nil && s.lease.Owner == c.Owner
	s.mu.Unlock()
	if holds {
		s.m.setLastUsed(c.Owner, s.id)
	}

	defer func() {
		now := s.m.now()
		s.mu.Lock()
		s.busy--
		s.lastUsed = now
		s.mu.Unlock()
	}()
	inst, err := sup.Instance(ctx)
	if err != nil {
		if st := sup.State(); st == supervisor.StateCrashed || st == supervisor.StateExited {
			// The browser ended before the watch goroutine noticed: record the crash now (the
			// watch goroutine still frees and announces it), and hand out the notice.
			s.mu.Lock()
			s.m.crashLocked(s, sup)
			cerr := s.crashErr
			s.mu.Unlock()
			if cerr == nil {
				cerr = err
			}
			return append(notices, s.m.TakeNotices(c.Owner)...), crashedErr(s.label(), cerr)
		}
		return notices, err
	}
	if fn == nil {
		return notices, nil
	}
	err = fn(ctx, inst)
	if StoppedByPause(ctx) != nil && (err != nil || access == Read) {
		// A read a private pause stopped fails whatever it returned: what it saw last may
		// already be the person's page.
		err = s.stoppedErr(c)
	}
	return notices, err
}
