package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/network/console"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// Session is the runtime of one browser session: what outlives a browser restart (network
// capture, interception rules, console lines) and the current browser.
type Session struct {
	svc      *Service
	ss       *session.Session
	id       string
	name     string
	profile  string
	headless bool

	// Recorder captures the session's network traffic.
	Recorder *network.Recorder
	// Router owns request interception on every target of the session.
	Router *network.Router
	// Console captures the browser log (and console calls in debug mode).
	Console *console.Capture

	redactor    network.Redactor
	downloadDir string
	exportDir   string

	// taint is the sites the agent's own code ran on in this session (see taint.go).
	taint taintSet
	// carried is the sites that held a secret when an earlier browser of the session went away
	// (see carryHeld).
	carried taintSet
	// typed is the sites that held a secret in this session, or in an earlier session of its kept
	// profile (see typed.go); typedHere is set once this session typed a secret. typedStore keeps
	// typed beside a kept profile.
	typed      taintSet
	typedHere  atomic.Bool
	typedStore marks
	// typedSince is the moment this session's first secret was about to be typed (nil until
	// then), and typedCarried says its profile brought secret sites along: see heldSince.
	typedSince   atomic.Pointer[time.Time]
	typedCarried atomic.Bool
	// coverAt is when a tab of the session was first covered (cover.go); zero for never.
	coverMu sync.Mutex
	coverAt time.Time
	// struck is what of the session answers nothing more, strikeGen counts its strikes,
	// verdictMu runs its verdicts one at a time and typingUntil is the end of its typing window
	// (strike.go).
	struck      struckState
	strikeGen   atomic.Uint64
	verdictMu   sync.Mutex
	typingUntil atomic.Int64
	// typedNames is, by secret, the sites the service typed it on (the own sites of a secret
	// allowed everywhere). live is the place every target runs at the moment (by target id)
	// and tabLive the same for the page of each tab; places is the page each tab was last
	// read to show; ranScript is the tabs the agent ran script in (strike.go, observe.go);
	// steer is, by tab, what the tabs linked to it by an opener have shown and who sent its
	// sites a form nobody read (steer.go); judging counts, by tab, the verdicts asked for on
	// the side that are not in yet (strike.go).
	typedNames typedOn
	// typedAt is, by secret, the count from which the value typed in this session is known,
	// and opens the calls that are opening tabs now (stale.go).
	typedAt   sync.Map
	opens     callsNow
	steer     steerSet
	judging   judging
	live      sync.Map
	tabLive   sync.Map
	places    sync.Map
	ranScript sync.Map
	// routeHold is set from the start of a cleaning until the session next types a secret or
	// the agent runs script again: no new mock or modify route is accepted meanwhile (see
	// scripted.go).
	routeHold atomic.Bool
	// armMu orders the last check of the marks before a secret's first character (armed) with
	// the route guard's answer to a request and the evaluate guard: each sees what the other did.
	// It is held only to read or change memory, never across a call to the browser: armGen
	// counts those last checks, and a guard that worked without the lock makes its marks only if
	// armGen has not moved since it began (taint.go).
	armMu  sync.Mutex
	armGen uint64
	// tops are the top-level sites (scheme://site) seen in the session: a frame of a cleaned site
	// under one of them stores under a key partitioned by it (see cleanSites).
	topsMu sync.Mutex
	tops   map[string]bool
	// marks keeps the taint beside a kept profile; cleanMu serializes cleanings.
	marks   marks
	cleanMu sync.Mutex

	mu        sync.Mutex
	cur       *Browser
	closed    bool
	late      []action.Notice // notices from outside a call (see lateNotice)
	netCursor uint64
	// knownSeen is the clock's count the session last told its agent of (Notices).
	knownSeen uint64
	conCursor uint64

	// x is the persona, input driver and proxy the launch set up (see stealth.go).
	x extras

	// pace spaces out the session's requests per site and remembers each tab's last
	// main-frame document answer (see pace.go).
	pace *pacing

	// dom is the session's DOM recording (see domrec.go).
	dom domSession
}

func newSession(svc *Service, ss *session.Session, headless bool) *Session {
	cfg := svc.cfg
	rt := &Session{svc: svc, ss: ss, id: ss.ID(), name: ss.Name(), profile: ss.Profile(), headless: headless,
		pace: newPacing(paceLevel(cfg.Pace.Mode), svc.o.PaceConfig), knownSeen: svc.known.Now()}
	if c := ss.Config(); c.DownloadDir != "" {
		rt.downloadDir = c.DownloadDir
	} else if root := cfg.Downloads.Dir; root != "" {
		dir := filepath.Join(root, ss.ID())
		if err := os.Mkdir(dir, 0o700); err == nil || errors.Is(err, fs.ErrExist) {
			if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode()&fs.ModeSymlink == 0 {
				rt.downloadDir = dir
			}
		}
		if rt.downloadDir == "" {
			svc.log.Warn("the session's download folder could not be made; downloads are off", "session", ss.ID())
		}
	}
	// What the agent named the session and set it up with is repeated in every list of
	// sessions: it is kept, to be judged when a value becomes known (written.go).
	rt.WrittenNow()
	var masker network.Masker = svc.masker
	rt.redactor = network.NewRedactor(network.RedactRules{
		AddHeaders: cfg.Network.RedactHeaders, AddKeys: cfg.Network.RedactKeys,
	}, masker)
	rt.exportDir, _ = svc.sessionDir(ss.ID(), "exports")
	limits := network.Limits{
		MaxEntries:   cfg.Network.MaxEntries,
		MaxMetaBytes: metaBytesFor(cfg.Network.MaxEntries),
		BodyMax:      int64(cfg.Network.BodyMaxMB) << 20,
		BodyMemBytes: int64(cfg.Network.BodyMemoryMB) << 20,
	}
	rt.Recorder = network.New(network.Config{
		Session: rt.id, Bus: svc.bus, BodyPolicy: network.BodyPolicy(cfg.Network.BodyPolicy), Limits: limits,
		Redactor: rt.redactor, Masker: masker, ExportDir: rt.exportDir, Logger: svc.log,
		OnDocument: rt.pace.observe, OnRequest: rt.observeRequest, Private: rt.private, Typing: rt.typingNow,
		Guard: rt.logGuard, Holds: rt.logHolds, Hide: rt.hideLog, Known: svc.known,
	})
	rt.Router = network.NewRouter(network.RouterConfig{Recorder: rt.Recorder, Bus: svc.bus, Session: rt.id, Logger: svc.log,
		BeforeChange: rt.beforeChange, Known: svc.known})
	var cmask console.Masker = svc.masker
	rt.typed.setChanged(rt.typedChanged)
	rt.Console = console.New(console.Config{
		Session: rt.id, Bus: svc.bus, Masker: cmask, Redactor: rt.redactor,
		RequestRef: rt.Recorder.RequestRef, Logger: svc.log, Private: rt.captureHidden,
		Guard: rt.logGuard, Hide: rt.hideLog, Known: svc.known,
	})
	return rt
}

// metaBytesFor scales the recorder's metadata budget with the number of requests kept: the
// recorder's default, 32 MiB, is sized for 5000 requests, and a larger max_entries would
// otherwise evict by bytes long before it reached the count.
func metaBytesFor(entries int) int64 {
	const perEntry = (32 << 20) / 5000
	return max(int64(32<<20), int64(entries)*perEntry)
}

// ID returns the session id.
func (rt *Session) ID() string { return rt.id }

// WrittenNow tells the service what the session is listed with that an agent gave: its name,
// its profile, its settings, and the sites kept for it (the ones the agent's code ran on,
// the ones a secret reached). It is cheap, and is called again before a result of the
// session leaves.
func (rt *Session) WrittenNow() {
	c := rt.ss.Config()
	texts := []string{rt.name, c.Name, c.DownloadDir, c.Proxy, c.Locale, c.Timezone}
	for k := range c.Permissions {
		texts = append(texts, k)
	}
	sites, _ := rt.taint.list()
	texts = append(texts, sites...)
	sites, _ = rt.typed.list()
	texts = append(texts, sites...)
	rt.struck.mu.Lock()
	for s := range rt.struck.sites {
		texts = append(texts, s)
	}
	rt.struck.mu.Unlock()
	rt.svc.Wrote(texts...)
	if rt.profile != "" {
		rt.svc.WroteProfile(rt.profile, rt.profile)
	}
}

// private reports whether the session is under a private pause now: what is captured then is
// the person's, and is marked so agents never see it.
func (rt *Session) private() bool {
	return rt.svc.mgr.PrivatelyPaused(rt.id) // takes no lock: capture hooks call it
}

// captureHidden is private for the console capture: what it captures while a secret is being
// typed is kept from agents too (the typing window, strike.go).
func (rt *Session) captureHidden() bool { return rt.private() || rt.typingNow() }

// Name returns the session name.
func (rt *Session) Name() string { return rt.name }

// Profile returns the persistent profile's name, or "".
func (rt *Session) Profile() string { return rt.profile }

// Headless reports whether the browser has no window.
func (rt *Session) Headless() bool { return rt.headless }

// ExportDir is where the session's exports (HAR files, saved reads) go.
func (rt *Session) ExportDir() string { return rt.exportDir }

// DownloadDir is the session's download directory ("" when downloads are off).
func (rt *Session) DownloadDir() string { return rt.downloadDir }

// Mask hides vault values in text.
func (rt *Session) Mask(s string) string { return rt.svc.Mask(s) }

// setup runs after each launch of the session's browser, before its targets attach: it creates
// the tab tracker and installs the observation hook for this browser.
func (rt *Session) setup(ctx context.Context, inst *supervisor.Instance) error {
	cfg := rt.svc.cfg
	staging, err := rt.svc.sessionDir(rt.id, "uploads")
	if err != nil {
		return action.Wrap(err, session.CodeConfigInvalid, "cannot create the session's upload folder", "Check the data directory's permissions.")
	}
	// Pages may receive files from the session's own upload and download folders (the download
	// folder only until the session holds a secret, uploadGuard), and from the roots a person
	// configured.
	roots := []string{staging}
	if rt.downloadDir != "" {
		roots = append(roots, rt.downloadDir)
	}
	for _, r := range cfg.Uploads.AllowedRoots {
		roots = append(roots, expandHome(r))
	}
	d := cfg.Policy.Dialog
	to := tabs.Options{
		Private: rt.private,
		Known:   rt.svc.known,
		Opening: rt.Opening,
		Session: rt.id,
		Bus:     tabBus{Bus: rt.svc.bus, closed: rt.pace.forget},
		Worlds:  inst.Worlds,
		Dialogs: tabs.DialogPolicy{
			Alert: dialogAnswer(d.Alert), Confirm: dialogAnswer(d.Confirm), Prompt: dialogAnswer(d.Prompt),
			BeforeUnload: dialogAnswer(d.BeforeUnload), AskTimeout: d.AskTimeout.Std(),
		},
		Uploads: tabs.UploadPolicy{Roots: roots, StagingDir: staging, DataDir: rt.svc.o.Dirs.Data,
			DownloadsRoot: cfg.Downloads.Dir, Refused: rt.svc.ownFolders(), Guard: rt.uploadGuard},
		DownloadDir: rt.downloadDir,
		// Each session's tabs open in its own window. The browser cannot be told which window
		// later tabs belong in: an agent tab opened while the session still has tabs opens in
		// the browser's last active window, which is the session's own unless a person moved
		// the focus to another window of the same browser.
		OwnWindow:   true,
		Headless:    rt.headless,
		ResolveText: rt.resolvePrompt,
		Mask:        rt.svc.Mask,
		MaskTab:     rt.shownFast,
		MaskAt:      rt.shownFastAt,
		Logger:      rt.svc.log,
	}
	var bp atomic.Pointer[Browser]
	to.OnFrame = func(tab, u string) {
		if b := bp.Load(); b != nil {
			b.onFrame(tab, u)
		}
	}
	tr := tabs.New(inst.Browser.Conn(), inst.Targets, to)
	b := &Browser{rt: rt, inst: inst, Tabs: tr, pages: map[string]*pageEntry{}}
	bp.Store(b)
	inst.Targets.AddHook(observeHook(rt, inst.Targets, tr))
	rt.setupDOM(inst, b)
	// The persona reaches every page, frame and worker before it runs a script.
	rt.x.mu.Lock()
	id := rt.x.identity
	rt.x.mu.Unlock()
	if id != nil {
		if id.ClientHintsPending() {
			rt.completeBrowser(ctx, inst, id)
		}
		inst.Targets.AddHook(id.Hook())
	}

	rt.mu.Lock()
	old := rt.cur
	rt.cur = b
	closed := rt.closed
	rt.mu.Unlock()
	if old != nil {
		rt.carryHeld(old)
		old.close()
	}
	if closed {
		b.close()
	}
	return nil
}

// dialogAnswer maps a configured answer onto the tab layer's policy.
func dialogAnswer(s string) string {
	switch s {
	case "accept":
		return tabs.PolicyAccept
	case "dismiss":
		return tabs.PolicyDismiss
	case "ask":
		return tabs.PolicyAsk
	}
	return ""
}

// browser returns the runtime of inst, finishing its start-up on first use.
func (rt *Session) browser(ctx context.Context, inst *supervisor.Instance) (*Browser, error) {
	rt.mu.Lock()
	b := rt.cur
	rt.mu.Unlock()
	if b == nil || b.inst != inst {
		return nil, action.New(session.CodeCrashed, fmt.Sprintf("session %q has no running browser", rt.name),
			`Close it with session(action="close") and open it again.`)
	}
	if err := b.start(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

// close stops capture and tab tracking. Stored network and console data stays readable.
func (rt *Session) close() {
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return
	}
	rt.closed = true
	b := rt.cur
	rt.mu.Unlock()
	if b != nil {
		b.close()
	}
	rt.closeDOM()
	rt.Router.Close()
	rt.Console.Close()
	rt.Recorder.Close()
	rt.svc.codes.drop(rt.id)
	rt.dropPasswords()
	rt.dropHeld()
}

// Notices returns the one-line network and console notices since the previous call: requests
// that failed and errors that were logged.
func (rt *Session) Notices() []action.Notice {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out []action.Notice
	line, next := rt.Recorder.Notice(rt.netCursor, network.NoticesErrors)
	rt.netCursor = next
	if line != "" {
		out = append(out, action.Notice{Type: "network.failed", Text: rt.svc.Mask(line)})
	}
	cline, cnext := rt.Console.Notice(rt.conCursor)
	rt.conCursor = cnext
	if cline != "" {
		out = append(out, action.Notice{Type: "console.errors", Text: rt.svc.Mask(cline)})
	}
	out = append(out, rt.late...)
	rt.late = nil
	// One line, once, after the service learned a value: it says what is no longer shown and
	// is the same whatever was captured (package epoch).
	if now := rt.svc.known.Now(); now != rt.knownSeen && now&1 == 0 {
		if rt.knownSeen != 0 {
			out = append(out, action.Notice{Type: EventSecretsChanged, Text: secretsChangedText})
		}
		rt.knownSeen = now
	}
	if n := rt.marksNotice(); n != nil {
		out = append(out, *n)
	}
	if n := rt.typedNotice(); n != nil {
		out = append(out, *n)
	}
	if n := rt.proxyNoticeLocked(); n != nil {
		out = append(out, *n)
	}
	return out
}

// Browser is one launch of a session's browser: its tabs and the page engine of each tab.
type Browser struct {
	rt   *Session
	inst *supervisor.Instance
	// Tabs tracks the browser's tabs, popups, dialogs and downloads.
	Tabs *tabs.Tracker

	startOnce sync.Once
	startErr  error

	guard evalGuard
	cover coverState

	mu     sync.Mutex
	pages  map[string]*pageEntry
	refTab string
	closed bool
}

type pageEntry struct {
	p   *page.Page
	tgt *targets.Target
}

// Session returns the session runtime.
func (b *Browser) Session() *Session { return b.rt }

// Targets returns the browser's target registry.
func (b *Browser) Targets() *targets.Manager { return b.inst.Targets }

func (b *Browser) start(ctx context.Context) error {
	b.startOnce.Do(func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		b.startErr = b.Tabs.Start(sctx)
		if b.startErr == nil {
			if tg, err := b.Tabs.Target(b.Tabs.ActiveTab()); err == nil && tg.Session() != nil {
				b.rt.recordScreen(sctx, tg.Session())
			}
		}
	})
	return b.startErr
}

// closing tells the tab layer the session is being shut down: tabs that close from now on are
// not replaced, and nothing is logged about them.
func (b *Browser) closing() { b.Tabs.Closing() }

func (b *Browser) close() {
	b.Tabs.Closing()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	b.pages = map[string]*pageEntry{}
	b.mu.Unlock()
	b.Tabs.Close()
}

// RefTab returns the tab whose snapshot the agent saw last; refs it uses belong to that tab.
func (b *Browser) RefTab() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.refTab
}

// SetRefTab records that the agent was shown a snapshot of tab.
func (b *Browser) SetRefTab(tab string) {
	b.mu.Lock()
	b.refTab = tab
	b.mu.Unlock()
}

// Page returns the page engine of a tab ("" means the active tab) and the tab's id.
func (b *Browser) Page(tab string) (*page.Page, string, error) {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil, tab, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	prev := b.pages[tab]
	for id, e := range b.pages {
		select {
		case <-e.tgt.Session().Done():
			delete(b.pages, id)
		default:
		}
	}
	if e := b.pages[tab]; e != nil && e.tgt == tg {
		return e.p, tab, nil
	}
	p, err := page.New(tg, page.Options{
		Manager:        b.inst.Targets,
		Worlds:         b.inst.Worlds,
		Driver:         b.rt.driver(tab, tg.Session()),
		Platform:       input.HostPlatform,
		Network:        b.rt.Recorder,
		TextTransform:  b.rt.transform(tab),
		SecretArmed:    b.rt.armed(tab),
		SecretField:    b.rt.markSecretField,
		ScriptGuard:    func(ctx context.Context) error { return b.EvaluateGuard(ctx, tab) },
		SecretRules:    func(ctx context.Context) (bool, error) { return b.secretRules(ctx, tab) },
		LookGuard:      func(ctx context.Context) error { return b.lookGuard(ctx, tab) },
		ClipboardGuard: b.rt.ClipboardGuard(tab),
		Mask:           func(s string) string { return b.Shown(tab, s) },
		MaskFrom:       func(from []string, s string) string { return b.ShownFrom(tab, from, s) },
		OwnFrom:        func(from []string, name string) bool { return b.rt.ownTyped(tab, readPlaces(from), name) },
		Navigating:     func(ctx context.Context) func() { return b.rt.Navigating(ctx, tab) },
		Tab:            tab,
		Activation:     activation(b.rt.headless || b.rt.onVirtualDisplay(), b.rt.svc.cfg.Browser.RaiseWindow),
		Logger:         b.rt.svc.log,
	})
	if err != nil {
		return nil, tab, err
	}
	if prev != nil {
		// The tab has a new target: the history entries a secret was typed in are still the
		// tab's, and a reload or history traversal there would refill the field.
		p.AdoptSecretEntries(prev.p)
	}
	b.pages[tab] = &pageEntry{p: p, tgt: tg}
	_, _ = b.watch(tab) // follow its documents from now on (see guard.go)
	return p, tab, nil
}

// activation picks how input reaches a background tab. A headless browser has no window to
// raise, nor does anyone share a virtual display with it (pass headless for both). A headed one
// on a real display is shared with a person: a tab is made active only inside a window that
// already has the focus (else TAB_HIDDEN says how to bring it forward), unless
// browser.raise_window allows raising the window.
func activation(headless, raise bool) page.Activation {
	if headless || raise {
		return page.ActivateRaise
	}
	return page.ActivateInWindow
}

// ActOptions describe one input action for [Browser.Act].
type ActOptions struct {
	// Tab is the tab the agent named; "" means its active tab.
	Tab string
	// Targets are the element arguments of the action (refs or selectors), checked against the
	// tab the refs came from.
	Targets []string
	// NoSettle skips waiting for popups the action opened.
	NoSettle bool
	// PureInput says the action is one input gesture and nothing else (a single click): no
	// agent script runs and no field is set by script. Only such an action, stopped before its
	// input went out, is reported as having done nothing.
	PureInput bool
}

// Outcome is what an action did, across the page and the tab layer.
type Outcome struct {
	// Result is the page engine's result.
	Result *action.Result
	// Tab is the tab the action ran on; Active is the agent's active tab afterwards (a followed
	// popup, or back on its opener).
	Tab, Active string
	// Notices are the tab layer's notices (popups, dialogs, downloads) since the last call.
	Notices []tabs.Notice
}

// Act runs one input action on a tab with the tab layer around it: a ref from a tab the agent
// is no longer on is refused, a tab held by a JavaScript dialog fails fast, and afterwards the
// action's popups are followed and their notices collected.
func (b *Browser) Act(ctx context.Context, o ActOptions, run func(ctx context.Context, p *page.Page) *action.Result) (Outcome, error) {
	tab := o.Tab
	if tab == "" {
		tab = b.Tabs.ActiveTab()
		if refTab := b.RefTab(); refTab != "" {
			for _, t := range o.Targets {
				if strings.HasPrefix(strings.TrimSpace(t), "@") {
					if err := b.Tabs.CheckRef(strings.TrimSpace(t), refTab); err != nil {
						return Outcome{Tab: tab, Active: tab, Notices: b.Tabs.TakeNotices()}, err
					}
				}
			}
		}
	}
	if err := b.Tabs.Blocked(tab); err != nil {
		return Outcome{Tab: tab, Active: b.Tabs.ActiveTab(), Notices: b.Tabs.TakeNotices()}, err
	}
	p, tab, err := b.Page(tab)
	if err != nil {
		return Outcome{Tab: tab, Active: b.Tabs.ActiveTab(), Notices: b.Tabs.TakeNotices()}, err
	}
	mk := b.Tabs.BeginAction(tab)
	res := interrupted(b.stopOnDialog(ctx, tab, p, o.PureInput, run))
	if !o.NoSettle {
		b.Tabs.Settle(ctx, mk)
	}
	out := Outcome{Result: res, Tab: tab, Active: b.Tabs.ActiveTab(), Notices: b.Tabs.TakeNotices()}
	if res != nil && res.Snapshot != nil {
		b.SetRefTab(tab)
	}
	return out, nil
}

// Interrupted is the Data key of a result whose action did its work and was then stopped by the
// page: "dialog" (the input opened a JavaScript dialog, which holds the page until it is
// answered) or "closed" (the action closed its own tab, as a popup that closes itself when
// clicked does).
const Interrupted = "interrupted"

// interrupted marks a successful result the page engine reports as stopped by a dialog its
// input opened (input.stopped) or by the tab closing (tab.closed). The engine's notices stay.
func interrupted(res *action.Result) *action.Result {
	if res == nil || res.Error != nil {
		return res
	}
	why := ""
	for _, n := range res.Notices {
		switch n.Type {
		case "input.stopped":
			why = "dialog"
		case "tab.closed":
			if why == "" {
				why = "closed"
			}
		}
	}
	if why != "" {
		if res.Data == nil {
			res.Data = map[string]any{}
		}
		res.Data[Interrupted] = why
	}
	return res
}

// stopOnDialog runs an action and ends it when a JavaScript dialog opens on its tab while the
// action has not sent input yet: a page script (a timer, say) opened it while the action was
// still waiting, and the page cannot answer that wait until the dialog is answered. A dialog
// the action's own input opened is the page engine's to report (input.stopped).
//
// What the stopped action did is reported as honestly as can be known. A pure input gesture
// whose input never went out did nothing. Anything else may have done part of its work before
// it was stopped: an agent script may have run, a field of a multi-field fill may be set. That
// is reported as such, never as success, and is not to be retried blindly.
func (b *Browser) stopOnDialog(ctx context.Context, tab string, p *page.Page, pure bool, run func(ctx context.Context, p *page.Page) *action.Result) *action.Result {
	known := map[string]bool{}
	for _, d := range b.Tabs.Dialogs() {
		known[d.ID] = true
	}
	start := p.InputsSent()
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	var opened atomic.Pointer[string]
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			changed := b.Tabs.Changed()
			for _, d := range b.Tabs.Dialogs() {
				if d.Tab != tab || d.Kind != "js" || known[d.ID] {
					continue
				}
				if p.InputsSent() != start {
					return // the action's input is out: the page engine reports what happened
				}
				what := d.Type
				if what == "" {
					what = "JavaScript"
				}
				opened.Store(&what)
				cancel()
				return
			}
			select {
			case <-done:
				return
			case <-changed:
			case <-tick.C:
			}
		}
	}()
	res := run(actx, p)
	close(done)
	what := opened.Load()
	if what == nil || ctx.Err() != nil || res == nil || res.Error == nil || res.Error.Code != action.CodeCancelled {
		return res
	}
	// Read the counter again now that the action has ended: input may have gone out between
	// the check above and the cancellation.
	sent := p.InputsSent() != start
	hint := "Answer the dialog with dialog(action=\"accept\") or dismiss it."
	switch {
	case pure && !sent:
		return &action.Result{Tool: res.Tool, URL: res.URL, Title: res.Title,
			Error: action.New(action.CodeDialogOpen, "a "+*what+" dialog opened on the tab before the action could act; nothing was done",
				hint+" Then retry.")}
	case pure:
		// The one gesture went out as the dialog opened: it was done, and the dialog holds the
		// page now.
		out := &action.Result{OK: true, Tool: res.Tool, URL: res.URL, Title: res.Title, Changed: true}
		out.AddNotice("dialog.opened", "a "+*what+" dialog is open", nil)
		out.AddNotice("input.stopped", "the dialog opened during the input; the action stopped there. Answer the dialog before the next action.", nil)
		return out
	}
	msg := "a " + *what + " dialog opened on the tab while the action ran, and the action was stopped; part of it may already have run"
	if sent {
		msg += " (some of its input went out)"
	} else {
		msg += " (a script may have done its work)"
	}
	return &action.Result{Tool: res.Tool, URL: res.URL, Title: res.Title,
		Error: action.New(action.CodeDialogOpen, msg,
			hint+" Then look at the page with snapshot before deciding whether to run it again; do not simply retry.")}
}

// EventSecretsChanged is the notice a session's next result carries after the service learned
// a value it hides.
const EventSecretsChanged = "secrets.changed"

// secretsChangedText says what is no longer shown. It is the same for every session and every
// change.
const secretsChangedText = "A secret was added, changed or provided. What this session captured before that is no longer available to agents: its requests and their bodies and messages, console lines, events, notices, downloads, the action log, what was put into route rules, and scripts saved from the log. What is captured from now on is shown as usual."
