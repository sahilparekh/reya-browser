package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// The warm pool keeps browsers started ahead of time, so that creating a session can hand one
// out at once instead of waiting for a browser to start.
//
// Only a throwaway-profile session whose launch would be exactly the pool's is served from it:
// the default engine, binary and version, headless, the default window, no proxy, no own locale
// or time zone, no download folder decided at launch, and nothing the layer above (Options.Pool.Key)
// rules out. A persistent profile never is: its directory is its identity. Everything else is
// launched as before.
//
// A pooled browser is a launched browser and nothing more: no target is attached, no hook or
// isolated world exists, no page was touched, and no secret reached it (the session's own
// preparation, which resolves secrets, runs when it is handed out). Its throwaway profile and
// run record carry the id the session will have, so locks, sweeps and records treat it as a
// session's browser. Pooled browsers count against Options.Max together with the sessions: the
// pool fills only the room the sessions leave, gives a browser up before a new one would exceed
// the limit, holds back while any session's browser starts, and empties when free memory runs
// low. Only one service on a run directory should run a pool (StartPool): its status file is
// there.

// Warm pool defaults.
const (
	// DefaultPoolMaxAge replaces a pooled browser this long after it started.
	DefaultPoolMaxAge = 10 * time.Minute
	// DefaultPoolRefillDelay is how long the pool waits after a session's browser started (warm or
	// not) before it launches again, so the new session's first steps have the machine.
	DefaultPoolRefillDelay = 2 * time.Second
	// DefaultPoolTick is how often the pool checks its browsers and its size.
	DefaultPoolTick = 5 * time.Second

	poolPingEvery   = 30 * time.Second
	poolPingTimeout = 5 * time.Second
	poolRetryMin    = 5 * time.Second
	poolRetryMax    = 5 * time.Minute
	// poolLaunchGap spaces the pool's launches while it fills.
	poolLaunchGap = 500 * time.Millisecond
	// poolMemorySlack is the least free memory above the minimum the pool wants before it grows
	// again (about one idle browser), so that it does not start and drop browsers in turn; once
	// a launch has shown what a browser takes, it wants that much when it is more.
	poolMemorySlack = 256 << 20
	// poolMemoryCostMax bounds the learnt cost of a browser (what else ran meanwhile counts too).
	poolMemoryCostMax = 1 << 30
)

// Why a create did not get a pooled browser (the label values of the pool's miss counts).
const (
	PoolMissProfile  = "profile"  // a persistent profile
	PoolMissSettings = "settings" // its launch would differ from the pool's
	PoolMissEmpty    = "empty"    // no pooled browser was ready
	PoolMissChanged  = "changed"  // the browser or the settings changed since the pooled ones started
	PoolMissUnusable = "unusable" // the pooled browser could not be handed out; a new one was started
)

// Why a pooled browser was ended (the label values of the pool's discard counts).
const (
	PoolDropMaxAge  = "max_age"
	PoolDropCrashed = "crashed"
	PoolDropHealth  = "unresponsive"
	PoolDropShrink  = "shrink" // the limit, memory or the defaults left no room for it
	PoolDropChanged = "changed"
	PoolDropStop    = "stopping"
)

// Why the pool holds fewer browsers than its size (PoolStatus.Limited).
const (
	PoolLimitSessions = "limit"    // the sessions use the room
	PoolLimitMemory   = "memory"   // free memory is below the minimum
	PoolLimitDefaults = "defaults" // the default session settings are not poolable (headed, proxied …)
	PoolLimitStopping = "stopping"
)

// ErrWarmMismatch is what Options.Prepare returns (wrapped) when the session's launch would not
// be the warm browser's: the manager then starts a new browser instead.
var ErrWarmMismatch = errors.New("the session's launch differs from the warm browser's")

// errWarmUnusable marks a failed hand-out that a cold start replaces.
var errWarmUnusable = errors.New("warm browser unusable")

// PoolOptions configures the warm pool.
type PoolOptions struct {
	// Size is how many browsers the pool keeps ready; 0 turns it off.
	Size int
	// MaxAge replaces a pooled browser this long after it started (DefaultPoolMaxAge if 0).
	MaxAge time.Duration
	// MinFreeMemory, in bytes: below it the pool gives its browsers up, one at a time, and
	// launches none; it grows again once there is room above it for one more browser. 0 turns
	// the check off.
	MinFreeMemory uint64
	// Key returns the layer above's part of a create's launch (for the pool's own browsers it is
	// asked about the defaults). A non-empty miss says the create's launch can never be the
	// pool's (one of the Pool* miss reasons); key distinguishes launches that differ only by
	// settings this package does not see.
	Key func(cfg Config) (key, miss string)
	// Prepare readies a pooled browser's launch as Options.Prepare readies a session's, for a
	// throwaway session with the default settings and without the parts a session decides when
	// it is handed out. It must not resolve secrets. payload reaches Options.Prepare as Prep.Warm
	// at hand-out; cleanup runs once the browser is gone.
	Prepare func(ctx context.Context, w *WarmPrep) (payload any, cleanup func(), err error)

	// RefillDelay, Tick and FreeMemory replace the defaults and the system's free memory (tests).
	RefillDelay time.Duration
	Tick        time.Duration
	FreeMemory  func() (uint64, bool)
}

// WarmPrep is what PoolOptions.Prepare gets.
type WarmPrep struct {
	// ID is the session id the browser will have.
	ID string
	// Binary is the browser binary being launched.
	Binary browser.Binary
	// Launch is the launch, which Prepare completes; its profile directory exists and is empty.
	Launch *launcher.Options
	// Viewport is the default window size, nil when the persona decides it.
	Viewport *Viewport
}

// PoolStatus describes the warm pool.
type PoolStatus struct {
	// Size is the configured size; Target what the pool aims for now; Ready and Starting are its
	// browsers.
	Size     int `json:"size"`
	Target   int `json:"target"`
	Ready    int `json:"ready"`
	Starting int `json:"starting"`
	// Limited says why Target is below Size (one of the PoolLimit* values).
	Limited string `json:"limited,omitempty"`
	MaxAgeS int    `json:"max_age_s"`
	// Hits counts sessions that got a pooled browser; Misses the creates that did not, by reason.
	Hits   uint64            `json:"hits"`
	Misses map[string]uint64 `json:"misses"`
	// Launched and Failed count the pool's own launches; Discarded the browsers it ended, by
	// reason.
	Launched  uint64            `json:"launched"`
	Failed    uint64            `json:"failed"`
	Discarded map[string]uint64 `json:"discarded"`
	// LastError is the last failed launch's message.
	LastError string `json:"last_error,omitempty"`
	// PID is the process that runs the pool; UpdatedAt when the status was written.
	PID       int       `json:"pid"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// PoolStatusFile is the file in the run directory where a running pool keeps its status.
const PoolStatusFile = "pool.json"

// ReadPoolStatus reads the pool status a service wrote into its run directory.
func ReadPoolStatus(runDir string) (PoolStatus, bool) {
	data, err := os.ReadFile(filepath.Join(runDir, PoolStatusFile))
	if err != nil {
		return PoolStatus{}, false
	}
	var st PoolStatus
	if json.Unmarshal(data, &st) != nil {
		return PoolStatus{}, false
	}
	return st, true
}

// warmEntry is one pooled browser.
type warmEntry struct {
	id      string
	key     string
	engine  string
	bin     browser.Binary
	eph     *ephemeralDir
	lo      launcher.Options // as launched (its CDP options aside)
	pre     *supervisor.Prelaunched
	payload any
	cleanup func()
	born    time.Time
	pinged  time.Time
}

// resolvedBin is the binary resolved for a create's pool check, reused by its cold start.
type resolvedBin struct {
	engine string
	bin    browser.Binary
}

type pool struct {
	o PoolOptions

	// mu is a leaf lock: nothing else is taken while it is held (the manager's and the
	// sessions' locks are taken before or after it, never under it).
	mu          sync.Mutex
	ready       []*warmEntry // oldest first
	starting    int
	cancelStart context.CancelFunc
	cold        int // sessions' own browsers starting
	lent        int // taken by creates that have not launched or given them back yet
	notBefore   time.Time
	failures    int
	closed      bool
	started     bool
	limited     string
	target      int
	st          PoolStatus // counters
	memCost     uint64     // what the last launch took from free memory (0: not known)
	lastStatus  []byte     // the status last written, without its time
	lastFile    []byte     // the file as last written

	wake chan struct{}
	stop chan struct{}
	done chan struct{}
	wg   sync.WaitGroup // discards
}

func newPool(o PoolOptions) *pool {
	if o.MaxAge <= 0 {
		o.MaxAge = DefaultPoolMaxAge
	}
	if o.RefillDelay <= 0 {
		o.RefillDelay = DefaultPoolRefillDelay
	}
	if o.Tick <= 0 {
		o.Tick = DefaultPoolTick
	}
	if o.FreeMemory == nil {
		o.FreeMemory = freeMemory
	}
	return &pool{o: o, wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
		st: PoolStatus{Size: o.Size, MaxAgeS: int(o.MaxAge / time.Second), Misses: map[string]uint64{}, Discarded: map[string]uint64{}}}
}

func (p *pool) poke() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *pool) miss(reason string) {
	p.mu.Lock()
	p.st.Misses[reason]++
	p.mu.Unlock()
}

// StartPool starts the warm pool (when PoolOptions.Size is set): call it once the orphan sweep
// is done, and only in the one service that owns the run directory's pool (the daemon). A
// status file left there by an earlier run is removed first, so a pool that is now off is not
// reported. It does nothing the second time, or once Shutdown has begun.
func (m *Manager) StartPool() {
	p := m.pool
	if p == nil {
		if m.o.RunDir != "" {
			_ = os.Remove(filepath.Join(m.o.RunDir, PoolStatusFile))
		}
		return
	}
	p.mu.Lock()
	if p.started || p.closed {
		p.mu.Unlock()
		return
	}
	p.started = true
	p.mu.Unlock()
	if m.o.RunDir != "" {
		_ = os.Remove(filepath.Join(m.o.RunDir, PoolStatusFile))
	}
	go m.poolLoop()
}

// PoolStatus describes the warm pool; ok is false when it is off.
func (m *Manager) PoolStatus() (PoolStatus, bool) {
	p := m.pool
	if p == nil {
		return PoolStatus{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.statusLocked(), true
}

func (p *pool) statusLocked() PoolStatus {
	st := p.st
	st.Misses, st.Discarded = cloneCounts(p.st.Misses), cloneCounts(p.st.Discarded)
	st.Target, st.Limited, st.Ready, st.Starting = p.target, p.limited, len(p.ready), p.starting
	st.PID = os.Getpid()
	return st
}

func cloneCounts(m map[string]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// engineOf is the engine a create without a profile runs.
func (m *Manager) engineOf(engine string) string {
	if engine == "" {
		engine = m.o.Defaults.Engine
	}
	if engine == "" {
		engine = browser.EngineChrome
	}
	return engine
}

// poolMiss says why a create (its config with the defaults filled in) can never get a pooled
// browser, or "" when it may. Only what is decided at launch counts: names, leases, idle
// timeouts, input modes and permission policies are the session's, applied after the launch.
func (m *Manager) poolMiss(cfg Config) string {
	d := m.o.Defaults
	switch {
	case cfg.Profile != "" || cfg.CreateProfile:
		return PoolMissProfile
	case m.engineOf(cfg.Engine) != m.engineOf(""):
		return PoolMissSettings
	case cfg.Headless == nil || !*cfg.Headless || d.Headless == nil || !*d.Headless:
		// A headed browser would sit on the person's screen (or a virtual display) while idle.
		return PoolMissSettings
	case !sameViewport(cfg.Viewport, d.Viewport):
		return PoolMissSettings
	case cfg.DownloadDir != "" || m.o.DownloadsRoot != "":
		// The download folder is written into the profile before the launch, by session name.
		return PoolMissSettings
	case (cfg.Proxy != "" && cfg.Proxy != ProxyOff) || cfg.ProxySecret != "":
		return PoolMissSettings
	case cfg.Locale != "" || cfg.Timezone != "":
		return PoolMissSettings
	}
	return ""
}

func sameViewport(a, b *Viewport) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// warmKey identifies a launch: the binary, the window, the launch template and the layer above's
// part. Pooled browsers serve only creates with their own key. It is a hash: the template's
// environment may hold values that are not to be kept around in the clear.
func (m *Manager) warmKey(engine string, bin browser.Binary, headless bool, vp *Viewport, upper string) string {
	lo := m.o.Launch
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode([]any{engine, bin.Path, bin.Version, bin.Channel, headless, vp, upper,
		lo.ExtraArgs, lo.AllowUnsafeArgs, lo.EngineArgs, lo.Env, lo.UnsetEnv, lo.RealKeychain,
		lo.Window, lo.Position, lo.StartTimeout, lo.MaxMessage})
	return hex.EncodeToString(h.Sum(nil))
}

// sameLaunch reports whether two launches start the same browser the same way. Every field
// counts, those a new field of launcher.Options adds included, except the ones listed here:
// the loggers, and the connection's policy, audit log and notice hook, which Adopt replaces. A
// function-valued field that is set makes the launches differ.
func sameLaunch(a, b launcher.Options) bool {
	for _, o := range []*launcher.Options{&a, &b} {
		o.Logger, o.InUse = nil, nil
		o.CDP.Policy, o.CDP.Audit, o.CDP.OnNotice, o.CDP.Logger = nil, nil, nil, nil
		emptyToNil(reflect.ValueOf(o).Elem())
	}
	return reflect.DeepEqual(a, b)
}

// emptyToNil makes the empty slices and maps of the struct v nil, so that an empty list and no
// list compare equal.
func emptyToNil(v reflect.Value) {
	for i := range v.NumField() {
		f := v.Field(i)
		if !v.Type().Field(i).IsExported() {
			continue
		}
		switch f.Kind() {
		case reflect.Slice, reflect.Map:
			if f.Len() == 0 && !f.IsNil() {
				f.SetZero()
			}
		case reflect.Struct:
			emptyToNil(f)
		}
	}
}

// upperKey asks the layer above about cfg.
func (m *Manager) upperKey(cfg Config) (string, string) {
	if m.o.Pool.Key == nil {
		return "", ""
	}
	return m.o.Pool.Key(cfg)
}

// takeWarm gives s (registered by nobody yet) a pooled browser when one matches its launch.
// It counts the misses; the hit is counted once the browser is handed out.
func (m *Manager) takeWarm(ctx context.Context, s *Session) {
	p := m.pool
	if p == nil {
		return
	}
	cfg := s.cfg
	if miss := m.poolMiss(cfg); miss != "" {
		p.miss(miss)
		return
	}
	upper, miss := m.upperKey(cfg)
	if miss != "" {
		p.miss(miss)
		return
	}
	p.mu.Lock()
	empty := len(p.ready) == 0 || p.closed
	p.mu.Unlock()
	if empty {
		p.miss(PoolMissEmpty)
		return
	}
	engine := m.engineOf(cfg.Engine)
	bin, err := m.o.Resolve(ctx, engine)
	if err != nil {
		p.miss(PoolMissEmpty) // the start that follows reports the error
		return
	}
	s.resolved = &resolvedBin{engine: engine, bin: bin}
	key := m.warmKey(engine, bin, true, cfg.Viewport, upper)

	var stale []*warmEntry
	var w *warmEntry
	p.mu.Lock()
	keep := p.ready[:0]
	for _, e := range p.ready {
		switch {
		case e.key != key:
			stale = append(stale, e)
		case w == nil && e.pre.Alive() && time.Since(e.born) < p.o.MaxAge:
			w = e
		default:
			keep = append(keep, e)
		}
	}
	clear(p.ready[len(keep):])
	p.ready = keep
	switch {
	case w != nil:
		p.lent++ // the pool does not replace it until the create used it or gave it back
	case len(stale) > 0:
		p.st.Misses[PoolMissChanged]++
	default:
		p.st.Misses[PoolMissEmpty]++
	}
	p.mu.Unlock()
	for _, e := range stale {
		m.dropWarm(e, PoolDropChanged)
	}
	if w == nil {
		p.poke() // let the pool look at what it holds
	}
	s.warm = w
}

// giveBack returns a pooled browser that a create took but never used (its claim failed).
func (m *Manager) giveBack(w *warmEntry) {
	p := m.pool
	p.mu.Lock()
	p.lent--
	if p.closed {
		p.st.Discarded[PoolDropStop]++
		p.mu.Unlock()
		m.endWarm(w, false)
		return
	}
	i, _ := slices.BinarySearchFunc(p.ready, w.born, func(e *warmEntry, t time.Time) int { return e.born.Compare(t) })
	p.ready = slices.Insert(p.ready, i, w)
	p.mu.Unlock()
}

// coldStart is called as a session's own browser starts: an in-flight pool launch is cancelled,
// and a pooled browser is given up when the browsers would exceed the session limit. The
// function it returns ends the start; the pool then waits RefillDelay before it launches again.
func (m *Manager) coldStart() func() {
	p := m.pool
	if p == nil {
		return func() {}
	}
	p.mu.Lock()
	p.cold++
	if p.cancelStart != nil {
		p.cancelStart()
	}
	p.mu.Unlock()
	m.poolMakeRoom()
	return func() {
		p.mu.Lock()
		p.cold--
		p.notBefore = later(p.notBefore, time.Now().Add(p.o.RefillDelay))
		p.mu.Unlock()
		p.poke()
	}
}

// returned ends a loan of takeWarm that did not go back to the pool: the browser was handed out
// or ended.
func (m *Manager) returned() {
	p := m.pool
	p.mu.Lock()
	p.lent--
	p.mu.Unlock()
	p.poke()
}

// warmed ends a hand-out: the pool waits RefillDelay before it replaces the browser.
func (m *Manager) warmed() {
	p := m.pool
	p.mu.Lock()
	p.st.Hits++
	p.notBefore = later(p.notBefore, time.Now().Add(p.o.RefillDelay))
	p.mu.Unlock()
	p.poke()
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// liveSessions counts the sessions whose browser starts or runs.
func (m *Manager) liveSessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, o := range m.byID {
		o.mu.Lock()
		if o.state == StateStarting || o.state == StateReady {
			n++
		}
		o.mu.Unlock()
	}
	return n
}

// poolMakeRoom gives pooled browsers up, oldest first, while the sessions and the pool together
// exceed the session limit.
func (m *Manager) poolMakeRoom() {
	p := m.pool
	room := m.o.Max - m.liveSessions()
	var drop []*warmEntry
	p.mu.Lock()
	for len(p.ready) > 0 && len(p.ready)+p.starting > max(room, 0) {
		drop = append(drop, p.ready[0])
		p.ready = slices.Delete(p.ready, 0, 1)
	}
	p.mu.Unlock()
	for _, e := range drop {
		m.dropWarm(e, PoolDropShrink)
	}
}

// poolTarget is how many browsers the pool should hold now, and why it is fewer than its size;
// free is the free memory it saw (ok false when it did not look or could not tell).
func (m *Manager) poolTarget(have int) (want int, why string, free uint64, ok bool) {
	p := m.pool
	d := m.withDefaults(Config{})
	if m.poolMiss(d) != "" {
		return 0, PoolLimitDefaults, 0, false
	}
	if _, miss := m.upperKey(d); miss != "" {
		return 0, PoolLimitDefaults, 0, false
	}
	want = p.o.Size
	if room := m.o.Max - m.liveSessions(); room < want {
		want, why = max(room, 0), PoolLimitSessions
	}
	if floor := p.o.MinFreeMemory; floor > 0 {
		if free, ok = p.o.FreeMemory(); ok {
			p.mu.Lock()
			need := max(uint64(poolMemorySlack), p.memCost)
			p.mu.Unlock()
			switch {
			case free < floor:
				// One browser at a time: what it frees shows before the next goes.
				want, why = min(want, max(have-1, 0)), PoolLimitMemory
			case free < floor+need && have < want:
				want, why = have, PoolLimitMemory // hold: no growth until there is room for one more
			}
		}
	}
	return want, why, free, ok
}

// freeMemory is the free memory, when the pool checks it.
func (p *pool) freeMemory() (uint64, bool) {
	if p.o.MinFreeMemory == 0 {
		return 0, false
	}
	return p.o.FreeMemory()
}

// poolLoop keeps the pool at its target: it checks the browsers' health and age, gives up what
// is too many, and launches one browser at a time to fill it.
func (m *Manager) poolLoop() {
	p := m.pool
	defer close(p.done)
	t := time.NewTicker(p.o.Tick)
	defer t.Stop()
	// due fires when a launch the pool still wants may begin (after the launch gap, the refill
	// delay or a back-off), so that it does not wait for the next tick.
	due := time.NewTimer(time.Hour)
	defer due.Stop()
	for {
		m.poolStep()
		p.mu.Lock()
		wait := time.Until(p.notBefore)
		pending := !p.closed && len(p.ready)+p.starting < p.target
		p.mu.Unlock()
		var dueC <-chan time.Time
		if pending && wait > 0 {
			due.Reset(wait)
			dueC = due.C
		} else {
			due.Stop()
		}
		select {
		case <-p.stop:
			return
		case <-p.wake:
		case <-t.C:
		case <-dueC:
		}
	}
}

func (m *Manager) poolStep() {
	p := m.pool
	now := time.Now()
	// Health: crashed, too old or not answering.
	var check []*warmEntry
	var drop []*warmEntry
	var why []string
	p.mu.Lock()
	keep := p.ready[:0]
	for _, e := range p.ready {
		switch {
		case !e.pre.Alive():
			drop, why = append(drop, e), append(why, PoolDropCrashed)
		case now.Sub(e.born) >= p.o.MaxAge:
			drop, why = append(drop, e), append(why, PoolDropMaxAge)
		default:
			keep = append(keep, e)
			if now.Sub(e.pinged) >= poolPingEvery {
				check = append(check, e)
			}
		}
	}
	clear(p.ready[len(keep):])
	p.ready = keep
	p.mu.Unlock()
	for _, e := range check {
		ctx, cancel := context.WithTimeout(context.Background(), poolPingTimeout)
		err := e.pre.Ping(ctx)
		cancel()
		p.mu.Lock()
		if err == nil {
			e.pinged = time.Now()
		} else if i := slices.Index(p.ready, e); i >= 0 {
			p.ready = slices.Delete(p.ready, i, i+1)
			drop, why = append(drop, e), append(why, PoolDropHealth)
		}
		p.mu.Unlock()
	}
	for i, e := range drop {
		m.dropWarm(e, why[i])
	}

	// Size: give up the oldest beyond the target.
	p.mu.Lock()
	have := len(p.ready) + p.starting
	p.mu.Unlock()
	want, limited, before, measured := m.poolTarget(have)
	drop = drop[:0]
	p.mu.Lock()
	if p.closed {
		want, limited = 0, PoolLimitStopping
	}
	p.target, p.limited = want, limited
	for len(p.ready) > 0 && len(p.ready)+p.starting > want {
		drop = append(drop, p.ready[0])
		p.ready = slices.Delete(p.ready, 0, 1)
	}
	fill := !p.closed && len(p.ready)+p.starting < want && p.starting == 0 && p.cold == 0 && p.lent == 0 &&
		!now.Before(p.notBefore)
	var ctx context.Context
	if fill {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		p.starting, p.cancelStart = 1, cancel
	}
	p.mu.Unlock()
	for _, e := range drop {
		m.dropWarm(e, PoolDropShrink)
	}
	m.writePoolStatus()
	if !fill {
		return
	}

	e, err := m.warmOne(ctx)
	if err == nil && measured {
		// What the browser took, to know how much room the next one needs.
		if after, ok := p.freeMemory(); ok && after < before {
			p.mu.Lock()
			p.memCost = min(before-after, poolMemoryCostMax)
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	cancelled := ctx.Err() != nil
	p.cancelStart()
	p.starting, p.cancelStart = 0, nil
	switch {
	case err == nil && !p.closed:
		p.ready = append(p.ready, e)
		p.st.Launched++
		p.failures = 0
		p.notBefore = later(p.notBefore, time.Now().Add(poolLaunchGap))
	case err == nil:
		p.st.Launched++
	case cancelled:
		// A session's browser started (or the service stops): not the pool's failure.
	default:
		p.st.Failed++
		p.failures++
		p.st.LastError = errMessage(err)
		backoff := min(poolRetryMin<<min(p.failures-1, 10), poolRetryMax)
		p.notBefore = later(p.notBefore, time.Now().Add(backoff))
	}
	closed := p.closed
	p.mu.Unlock()
	if err == nil && closed {
		m.dropWarm(e, PoolDropStop)
	}
	if err != nil && !cancelled {
		m.log.Warn("the warm pool could not start a browser", "err", err)
	}
	m.writePoolStatus()
	p.poke() // look again at once: fill the next, or check what changed meanwhile
}

// reservePoolID reserves a session id for a pooled browser.
func (m *Manager) reservePoolID() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return "", errors.New("the service is stopping")
	}
	for {
		id := newID()
		if m.byID[id] == nil && m.byName[id] == nil && !m.poolIDs[id] {
			m.poolIDs[id] = true
			return id, nil
		}
	}
}

func (m *Manager) releasePoolID(id string) {
	m.mu.Lock()
	delete(m.poolIDs, id)
	m.mu.Unlock()
}

// warmOne starts one pooled browser with the default settings.
func (m *Manager) warmOne(ctx context.Context) (_ *warmEntry, err error) {
	d := m.withDefaults(Config{})
	upper, miss := m.upperKey(d)
	if miss != "" {
		return nil, fmt.Errorf("the default session settings are not poolable (%s)", miss)
	}
	engine := m.engineOf(d.Engine)
	bin, err := m.o.Resolve(ctx, engine)
	if err != nil {
		return nil, err
	}
	id, err := m.reservePoolID()
	if err != nil {
		return nil, err
	}
	e := &warmEntry{id: id, engine: engine, bin: bin, key: m.warmKey(engine, bin, true, d.Viewport, upper)}
	defer func() {
		if err != nil {
			if e.cleanup != nil {
				e.cleanup()
			}
			if e.eph != nil {
				e.eph.remove(m.log)
			}
			m.releasePoolID(id)
		}
	}()
	if e.eph, err = newEphemeralDir(m.o.EphemeralRoot, id); err != nil {
		return nil, err
	}
	lo := m.baseLaunch(bin, engine, id, true, d.Viewport)
	lo.UserDataDir, lo.RemoveUserDataDir, lo.RealKeychain = e.eph.userData(), true, false
	if m.o.Pool.Prepare != nil {
		if e.payload, e.cleanup, err = m.o.Pool.Prepare(ctx, &WarmPrep{ID: id, Binary: bin, Launch: &lo, Viewport: d.Viewport}); err != nil {
			return nil, err
		}
		if e.payload == nil {
			return nil, errors.New("session: the pool's preparation returned nothing to hand over")
		}
	}
	e.lo = lo
	if e.pre, err = supervisor.Prelaunch(ctx, id, m.o.RunDir, lo, m.log); err != nil {
		return nil, err
	}
	e.born, e.pinged = time.Now(), time.Now()
	m.log.Debug("warm browser ready", "id", id, "pid", e.pre.Browser().PID())
	return e, nil
}

// dropWarm ends a pooled browser in the background (Shutdown waits for it): politely when it
// was healthy, at once when not, then removes its profile and frees its id.
func (m *Manager) dropWarm(e *warmEntry, reason string) {
	p := m.pool
	p.mu.Lock()
	p.st.Discarded[reason]++
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		m.endWarm(e, reason == PoolDropCrashed || reason == PoolDropHealth)
	}()
}

// endWarm ends a pooled browser that was not handed out, and frees its profile and id.
func (m *Manager) endWarm(e *warmEntry, kill bool) {
	ctx, cancel := context.WithTimeout(context.Background(), m.o.CloseTimeout)
	rep, err := e.pre.Close(ctx, kill)
	cancel()
	if err != nil {
		m.log.Warn("a warm browser could not be confirmed gone", "id", e.id, "err", err)
	}
	if e.cleanup != nil {
		e.cleanup()
	}
	if rep.ConfirmedGone {
		e.eph.remove(m.log)
	} else {
		m.keepLeftover(e.id, e.eph, nil, rep, warmRecheck(e.pre.Browser()))
	}
	m.releasePoolID(e.id)
}

// warmRecheck looks again at a warm browser whose close could not confirm it gone (see
// leftovers.go).
func warmRecheck(b *launcher.Browser) func(ctx context.Context) (launcher.CloseReport, error) {
	return func(ctx context.Context) (launcher.CloseReport, error) {
		return b.Close(ctx, launcher.CloseOptions{Kill: true, KeepUserDataDir: true})
	}
}

// stopPool ends the pool: no launch from now on, the one in flight is cancelled, and every
// pooled browser is ended (Shutdown).
func (m *Manager) stopPool() {
	p := m.pool
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	started := p.started
	if p.cancelStart != nil {
		p.cancelStart()
	}
	p.mu.Unlock()
	close(p.stop)
	if started {
		<-p.done
	}
	p.mu.Lock()
	all := p.ready
	p.ready = nil
	p.mu.Unlock()
	for _, e := range all {
		m.dropWarm(e, PoolDropStop)
	}
	p.wg.Wait()
	if m.o.RunDir != "" {
		// Only the file this pool wrote: another's (a service that started since) stays.
		path := filepath.Join(m.o.RunDir, PoolStatusFile)
		p.mu.Lock()
		last := p.lastFile
		p.mu.Unlock()
		if data, err := os.ReadFile(path); err == nil && last != nil && bytes.Equal(data, last) {
			_ = os.Remove(path)
		}
	}
}

// writePoolStatus keeps the status file in the run directory current (status and doctor read
// it). It writes when the status changed, and when the file is no longer the one it wrote last.
func (m *Manager) writePoolStatus() {
	p := m.pool
	if m.o.RunDir == "" {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	st := p.statusLocked()
	lastStatus, lastFile := p.lastStatus, p.lastFile
	p.mu.Unlock()
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	path := filepath.Join(m.o.RunDir, PoolStatusFile)
	if bytes.Equal(data, lastStatus) {
		if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, lastFile) {
			return
		}
	}
	st.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	out, err := json.Marshal(st)
	if err != nil {
		return
	}
	f, err := os.CreateTemp(m.o.RunDir, PoolStatusFile+".*.tmp")
	if err != nil {
		return
	}
	_, werr := f.Write(out)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	// Replace retries while a reader on Windows has the file open (a rename over it fails then).
	if werr != nil || osperm.Replace(f.Name(), path) != nil {
		_ = os.Remove(f.Name())
		return
	}
	p.mu.Lock()
	p.lastStatus, p.lastFile = data, out
	p.mu.Unlock()
}

// launchWarm hands the pooled browser w to s: the session's own preparation runs (Prep.Warm is
// w's payload), its launch must be exactly w's, and the supervisor adopts the browser. Any
// failure but a close or a cancellation is reported as errWarmUnusable, with w ended and
// everything the attempt set up undone, so that launch starts a new browser instead. When w's
// browser cannot be confirmed gone, its profile and run record stay for the orphan sweep and
// the create fails: a new browser would get the same id and profile folder.
func (m *Manager) launchWarm(ctx context.Context, s *Session, w *warmEntry) (err error) {
	adopting := false
	defer func() {
		if err == nil {
			return
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.o.CloseTimeout)
		var rep launcher.CloseReport
		if !adopting {
			rep, _ = w.pre.Close(cctx, true)
		} else {
			// Adopt has ended the browser; this returns how that close went.
			rep, _ = w.pre.Browser().Close(cctx, launcher.CloseOptions{Kill: true, KeepUserDataDir: true})
		}
		cancel()
		if w.cleanup != nil {
			w.cleanup()
		}
		s.runCleanup()
		s.mu.Lock()
		s.launchNotices = nil
		s.mu.Unlock()
		if !rep.ConfirmedGone {
			m.keepLeftover(w.id, w.eph, nil, rep, warmRecheck(w.pre.Browser()))
			m.log.Warn("a warm browser that could not be handed out could not be confirmed gone; its profile is kept",
				"session", s.id, "err", err)
			if !errors.Is(err, errClosedWhileStarting) && ctx.Err() == nil {
				m.pool.miss(PoolMissUnusable)
				err = action.Wrap(err, browser.CodeLaunchFailed,
					"the session's browser could not be started: "+errMessage(err),
					"Retry; the browser that could not be ended is cleaned up when the service next starts.")
			}
			return
		}
		w.eph.remove(m.log)
		if !errors.Is(err, errClosedWhileStarting) && ctx.Err() == nil {
			m.pool.miss(PoolMissUnusable)
			err = fmt.Errorf("%w: %w", errWarmUnusable, err)
		}
	}()
	cfg := s.cfg
	lo := m.baseLaunch(w.bin, w.engine, s.id, s.headless, cfg.Viewport)
	lo.UserDataDir, lo.RemoveUserDataDir, lo.RealKeychain = w.eph.userData(), true, false
	so := supervisor.Options{
		Session: s.id, Launch: lo, Restart: m.o.Restart, Bus: m.o.Bus, RunDir: m.o.RunDir, Logger: m.log,
	}
	if so.Restart == "" {
		so.Restart = supervisor.RestartNever
	}
	if m.o.Supervise != nil {
		m.o.Supervise(&so)
	}
	var started []func()
	if m.o.Prepare != nil {
		prep := &Prep{Session: s, Binary: w.bin, Supervisor: &so, Warm: w.payload}
		cleanup, err := m.o.Prepare(ctx, prep)
		s.mu.Lock()
		s.cleanup = cleanup
		s.launchNotices = append(s.launchNotices, prep.notices...)
		s.mu.Unlock()
		started = prep.started
		if err != nil {
			return err
		}
	}
	if !sameLaunch(so.Launch, w.lo) || so.Requires != nil {
		return ErrWarmMismatch
	}
	if !w.pre.Alive() {
		return errors.New("the warm browser ended")
	}
	s.mu.Lock()
	if s.closeStarted {
		s.mu.Unlock()
		return errClosedWhileStarting
	}
	s.inStart = true
	s.mu.Unlock()
	adopting = true
	sup, err := supervisor.Adopt(ctx, so, w.pre)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.sup, s.engine, s.downloadDir, s.ephemeral, s.warmed = sup, w.engine, "", w.eph, true
	if wc := w.cleanup; wc != nil {
		// What the pool's preparation set up now lives as long as the session's browser.
		prev := s.cleanup
		s.cleanup = func() {
			if prev != nil {
				prev()
			}
			wc()
		}
	}
	s.mu.Unlock()
	for _, f := range started {
		f()
	}
	m.warmed()
	return nil
}
