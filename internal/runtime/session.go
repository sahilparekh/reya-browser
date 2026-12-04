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

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/input"
	"github.com/reya-ai/reya-browser/internal/network"
	"github.com/reya-ai/reya-browser/internal/network/console"
	"github.com/reya-ai/reya-browser/internal/page"
	"github.com/reya-ai/reya-browser/internal/session"
	"github.com/reya-ai/reya-browser/internal/supervisor"
	"github.com/reya-ai/reya-browser/internal/tabs"
	"github.com/reya-ai/reya-browser/internal/targets"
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

	mu        sync.Mutex
	cur       *Browser
	closed    bool
	netCursor uint64
	conCursor uint64
}

func newSession(svc *Service, ss *session.Session, headless bool) *Session {
	cfg := svc.cfg
	rt := &Session{svc: svc, ss: ss, id: ss.ID(), name: ss.Name(), profile: ss.Profile(), headless: headless}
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
	var masker network.Masker = svc.masker
	rt.redactor = network.NewRedactor(network.RedactRules{
		AddHeaders: cfg.Network.RedactHeaders, AddKeys: cfg.Network.RedactKeys,
	}, masker)
	rt.exportDir, _ = svc.sessionDir(ss.ID(), "exports")
	limits := network.Limits{
		MaxEntries:   cfg.Network.MaxEntries,
		BodyMax:      int64(cfg.Network.BodyMaxMB) << 20,
		BodyMemBytes: int64(cfg.Network.BodyMemoryMB) << 20,
	}
	rt.Recorder = network.New(network.Config{
		Session: rt.id, Bus: svc.bus, BodyPolicy: network.BodyPolicy(cfg.Network.BodyPolicy), Limits: limits,
		Redactor: rt.redactor, Masker: masker, ExportDir: rt.exportDir, Logger: svc.log,
	})
	rt.Router = network.NewRouter(network.RouterConfig{Recorder: rt.Recorder, Bus: svc.bus, Session: rt.id, Logger: svc.log})
	var cmask console.Masker = svc.masker
	rt.Console = console.New(console.Config{
		Session: rt.id, Bus: svc.bus, Masker: cmask, Redactor: rt.redactor,
		RequestRef: rt.Recorder.RequestRef, Logger: svc.log,
	})
	return rt
}

// ID returns the session id.
func (rt *Session) ID() string { return rt.id }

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
func (rt *Session) setup(_ context.Context, inst *supervisor.Instance) error {
	cfg := rt.svc.cfg
	staging, err := rt.svc.sessionDir(rt.id, "uploads")
	if err != nil {
		return action.Wrap(err, session.CodeConfigInvalid, "cannot create the session's upload folder", "Check the data directory's permissions.")
	}
	// Pages may receive files from the session's own upload and download folders, and from the
	// roots a person configured.
	roots := []string{staging}
	if rt.downloadDir != "" {
		roots = append(roots, rt.downloadDir)
	}
	for _, r := range cfg.Uploads.AllowedRoots {
		roots = append(roots, expandHome(r))
	}
	d := cfg.Policy.Dialog
	to := tabs.Options{
		Session: rt.id,
		Bus:     rt.svc.bus,
		Worlds:  inst.Worlds,
		Dialogs: tabs.DialogPolicy{
			Alert: dialogAnswer(d.Alert), Confirm: dialogAnswer(d.Confirm), Prompt: dialogAnswer(d.Prompt),
			BeforeUnload: dialogAnswer(d.BeforeUnload), AskTimeout: d.AskTimeout.Std(),
		},
		Uploads:     tabs.UploadPolicy{Roots: roots, StagingDir: staging, DataDir: rt.svc.o.Dirs.Data},
		DownloadDir: rt.downloadDir,
		ResolveText: rt.resolvePrompt,
		Mask:        rt.svc.Mask,
		Logger:      rt.svc.log,
	}
	tr := tabs.New(inst.Browser.Conn(), inst.Targets, to)
	b := &Browser{rt: rt, inst: inst, Tabs: tr, pages: map[string]*pageEntry{}}
	b.inflight = &inflight{rec: rt.Recorder, tr: tr}
	inst.Targets.AddHook(observeHook(rt, inst.Targets, tr))

	rt.mu.Lock()
	old := rt.cur
	rt.cur = b
	closed := rt.closed
	rt.mu.Unlock()
	if old != nil {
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
	rt.Router.Close()
	rt.Console.Close()
	rt.Recorder.Close()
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
	return out
}

// Browser is one launch of a session's browser: its tabs and the page engine of each tab.
type Browser struct {
	rt       *Session
	inst     *supervisor.Instance
	inflight *inflight
	// Tabs tracks the browser's tabs, popups, dialogs and downloads.
	Tabs *tabs.Tracker

	startOnce sync.Once
	startErr  error

	guard evalGuard

	mu     sync.Mutex
	pages  map[string]*pageEntry
	refTab string
	closed bool
}

type pageEntry struct {
	p   *page.Page
	tgt *targets.Target
	// inputs counts the input the page engine sent to the tab (see watchDriver).
	inputs *atomic.Uint64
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
	})
	return b.startErr
}

func (b *Browser) close() {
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
	inputs := &atomic.Uint64{}
	p, err := page.New(tg, page.Options{
		Driver:        watchDriver{Driver: &input.Plain{}, n: inputs},
		Manager:       b.inst.Targets,
		Worlds:        b.inst.Worlds,
		Network:       b.inflight,
		TextTransform: b.rt.transform(tab),
		Mask:          b.rt.svc.Mask,
		Tab:           tab,
		NoActivate:    !b.rt.headless,
		Logger:        b.rt.svc.log,
	})
	if err != nil {
		return nil, tab, err
	}
	b.pages[tab] = &pageEntry{p: p, tgt: tg, inputs: inputs}
	return p, tab, nil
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
	res := b.runWatched(ctx, tab, func(ctx context.Context) *action.Result { return run(ctx, p) })
	if !o.NoSettle {
		b.Tabs.Settle(ctx, mk)
	}
	out := Outcome{Result: res, Tab: tab, Active: b.Tabs.ActiveTab(), Notices: b.Tabs.TakeNotices()}
	if res != nil && res.Snapshot != nil {
		b.SetRefTab(tab)
	}
	return out, nil
}

// inputCount returns the input counter of a tab's page engine.
func (b *Browser) inputCount(tab string) *atomic.Uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e := b.pages[tab]; e != nil {
		return e.inputs
	}
	return nil
}

// Interrupted is the Data key of a result whose action was ended early by the page: "dialog"
// (a JavaScript dialog opened on the tab) or "closed" (the tab closed).
const Interrupted = "interrupted"

// runWatched runs an action and ends it early when the page can no longer finish it: a
// JavaScript dialog opened on the tab (the page waits for its answer, and input sent before it
// opened only completes once it is answered), or the tab closed (a popup that closed itself when
// clicked). Only when the action had already sent its input before that happened did it do what
// it was asked: the result is then OK and says what happened. Otherwise the action failed, and
// the error says why.
func (b *Browser) runWatched(ctx context.Context, tab string, run func(ctx context.Context) *action.Result) *action.Result {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return run(ctx)
	}
	known := map[string]bool{}
	for _, d := range b.Tabs.Dialogs() {
		known[d.ID] = true
	}
	counter := b.inputCount(tab)
	var start uint64
	if counter != nil {
		start = counter.Load()
	}
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	type stop struct {
		why, what string
		acted     bool
	}
	var stopped atomic.Pointer[stop]
	done := make(chan struct{})
	record := func(why, what string) {
		acted := counter != nil && counter.Load() > start
		stopped.Store(&stop{why: why, what: what, acted: acted})
		cancel()
	}
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			changed := b.Tabs.Changed()
			for _, d := range b.Tabs.Dialogs() {
				if d.Tab == tab && d.Kind == "js" && !known[d.ID] {
					kind := d.Type
					if kind == "" {
						kind = "JavaScript"
					}
					record("dialog", "a "+kind+" dialog opened")
					return
				}
			}
			select {
			case <-done:
				return
			case <-tg.Session().Done():
				record("closed", "the tab closed")
				return
			case <-changed:
			case <-tick.C:
			}
		}
	}()
	res := run(actx)
	close(done)
	st := stopped.Load()
	// Only the cancellation runWatched caused is converted; any other outcome stands.
	if st == nil || ctx.Err() != nil || res == nil || res.Error == nil || res.Error.Code != action.CodeCancelled {
		return res
	}
	if !st.acted {
		if st.why == "closed" {
			return &action.Result{Tool: res.Tool, Error: action.TargetClosed(tab)}
		}
		return &action.Result{Tool: res.Tool, URL: res.URL, Title: res.Title,
			Error: action.New(action.CodeDialogOpen, st.what+" on the tab before the action could act; nothing was done",
				"Answer the dialog with dialog(action=\"accept\") or dismiss it, then retry.")}
	}
	out := &action.Result{OK: true, Tool: res.Tool, URL: res.URL, Title: res.Title, Changed: true, Data: res.Data}
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	out.Data[Interrupted] = st.why
	out.Notices = append(out.Notices, action.Notice{Type: "action.interrupted", Text: "the action was done; then " + st.what})
	for _, n := range res.Notices {
		if n.Type != "snapshot_failed" {
			out.Notices = append(out.Notices, n)
		}
	}
	return out
}
