// Package page is the interaction engine for one browser tab: snapshots with
// stable @eN refs, actions through trusted input events, waits, and the
// action → observation result agents get back from every call.
//
// A Page serializes its work: one action, snapshot or wait at a time, in
// arrival order. Every action resolves its target (a ref or a selector),
// waits until the element is actionable (attached, visible, stable, enabled,
// receiving the pointer), sends input through an input.Driver, lets the page
// settle, and returns what changed as a compact diff of the snapshot (or a
// full snapshot after a navigation).
//
// All page script runs in an isolated world (package worlds); nothing is
// added to the page's globals or DOM. The only main-world path is Eval with
// world "main", which needs a logged grant.
package page

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// NetworkTracker reports in-flight requests of a tab, so settling and
// network-idle waits can include the network. Requests older than the
// tracker's own cutoff, long-lived streams and worker requests should not
// be counted.
type NetworkTracker interface {
	Inflight(tab target.ID) int
}

// Segment is one piece of text to type. Secret segments are typed in one
// insertion (no per-key timing), never logged, and never echoed back.
type Segment struct {
	Text   string
	Secret bool
	// Name labels a secret in messages ("[secret:NAME]").
	Name string
	// Kind is what the secret is, when its source knows: SecretCode for a
	// one-time code, another word for any other kind, "" when not known.
	// Only a one-time code is typed into a row of single-character boxes.
	Kind string
}

// SecretCode is the Segment.Kind of a one-time code.
const SecretCode = "code"

// FieldContext describes the field a text is typed into, for a
// TextTransform.
type FieldContext struct {
	Ref       string
	Role      string
	Name      string
	InputType string
	// Origins is the frame chain of the field: its own frame's origin
	// first, then each ancestor frame's, ending with the top-level page.
	Origins []string
	// Tool is the action that types the text: "fill" or "type".
	Tool string
}

// TextTransform turns the text an agent asked to type into the segments to
// type, for example by expanding secret placeholders. An error refuses the
// whole action; nothing is typed.
type TextTransform func(ctx context.Context, f FieldContext, text string) ([]Segment, error)

// Options configures a Page.
type Options struct {
	// Manager finds cross-site frames and tabs opened by an action.
	Manager *targets.Manager
	// Worlds runs our scripts in isolated worlds. Required.
	Worlds *worlds.Registry
	// Driver sends input. Nil means a plain driver for Platform.
	Driver input.Driver
	// Platform picks keyboard conventions. Empty means the host's.
	Platform input.Platform
	// Network, if set, makes settling and network-idle waits include the network.
	Network NetworkTracker
	// TextTransform, if set, rewrites text before it is typed.
	TextTransform TextTransform
	// SecretArmed, if set, is called when the field's document has been
	// recorded as holding a secret (HoldsSecret is true from then on) and
	// before the first character of it is sent: an error stops the action
	// and nothing is typed. It lets the caller check, once nothing else may
	// change the document unseen, what it checked before the transform.
	SecretArmed func(ctx context.Context, f FieldContext) error
	// SecretField, if set, is told of a field a secret is about to go into (its handle in our
	// isolated world of the field's frame, reached through s; empty when there is none), before
	// the first character of it is sent, so that a DOM recording can leave the field out whole.
	// An error stops the action and nothing is typed.
	SecretField func(ctx context.Context, s *cdp.Session, obj runtime.RemoteObjectID) error
	// ScriptGuard, if set, says whether caller-supplied script is refused on this tab because
	// a page it can reach holds a secret (the evaluate guard): it returns that refusal, or nil.
	// While it refuses, a selector that could test what an element holds (an attribute value,
	// or any XPath) is refused too, since its answer, found or not found, could spell out the
	// secret one guess at a time (see selguard.go).
	ScriptGuard func(ctx context.Context) error
	// SecretRules, if set, reports whether the tab is under the secret rules (fieldlock.go) for a
	// reason the page engine cannot see by itself: a secret typed in this session, or in an
	// earlier session of its kept profile, may have reached the tab (it held one, is linked to a
	// tab that did, or shows a site one reached, in its page or in a frame). The page engine
	// knows only the documents and history entries a secret was typed in. An error means it
	// could not be told, which counts as yes.
	SecretRules func(ctx context.Context) (bool, error)
	// LookGuard, if set, says whether nothing of what the tab shows may be told any more: it
	// returns that refusal, or nil. It is asked when an action or a reading of the page begins
	// and again before its result is made, so a page that came to be refused while the call ran
	// is not described either.
	LookGuard func(ctx context.Context) error
	// ClipboardGuard, if set, is asked before input that would move text through the clipboard
	// or by dragging it: op is "copy", "cut" or "paste" for a key chord that does that (see
	// input.ClipboardOp; a middle click on Linux pastes too), and "drag" for a drag that would
	// start on selected text or a form field. An error refuses the input, and nothing is sent.
	ClipboardGuard func(ctx context.Context, op string) error
	// Mask, if set, is applied to every text returned to the agent.
	Mask func(string) string
	// MaskFrom, if set, is Mask for text whose documents are known: from are the addresses of
	// the documents the text was read from, as they were read together with it (a document of
	// a captured page, the frame of another site an element is in). An empty address stands
	// for the page the tab shows; an address that names no site, for a place that is not
	// known. An address that begins with "above:" is that of a document the text was not read
	// from, which holds the frame it was read in: it can send that frame anywhere. What a page
	// shows is the page's own to write, so whether a value found in it may be shown depends on
	// whose page it is, and on who could have sent it there.
	MaskFrom func(from []string, s string) string
	// OwnFrom, if set, reports whether the documents at from (as MaskFrom is told them; none
	// stands for the page the tab shows) are places where the named secret, typed in this
	// page, may be shown as its label. There the page engine also replaces the value where
	// MaskFrom does not count it (inside a longer word, or a value too short for the masker).
	// Anywhere else it leaves the text to MaskFrom alone: a page of another site is that
	// site's to write, and a label in it would tell which of the texts it lists is the value.
	// It must not block. Unset, every place is one.
	OwnFrom func(from []string, name string) bool
	// Navigating, if set, is called when a call is about to load something into the tab (an
	// address, a reload, a move in its history), with the call's context, and returns what
	// to call when the call's work on the tab is over. It lets the caller count the document
	// the call loads from when the call began.
	Navigating func(ctx context.Context) (done func())
	// DisableMainWorld turns main-world evaluation off (MAIN_WORLD_DISABLED).
	DisableMainWorld bool
	// Tab labels the tab in snapshot headers (for example "t1").
	Tab string
	// AllowFileURLs lets Navigate load file: URLs.
	AllowFileURLs bool
	// Activation says what input to a tab in the background does; see
	// [Activation]. The zero value keeps the earlier behaviour: raise the
	// tab, or never when NoActivate is set. A headed browser shared with a
	// person should use ActivateInWindow; a headless one ActivateRaise.
	Activation Activation
	// NoActivate keeps a background tab in the background: input to a
	// hidden tab fails with TAB_HIDDEN. It applies when Activation is
	// unset, as ActivateNever.
	NoActivate bool
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Page drives one tab.
type Page struct {
	t   *targets.Target
	s   *cdp.Session
	o   Options
	log *slog.Logger
	drv input.Driver
	reg *snapshot.Registry
	sem chan struct{}
	tok *int // identifies this page's lock in a context

	mu        sync.Mutex
	seq       int
	last      *snapshot.Snapshot // the last observation an agent saw
	redirects map[string]*redirectRec
	repeats   map[repeatKey]int
	group     string
	activated bool // the tab was brought to the front for input
	// secrets are fields a secret was typed into; snapshots print their
	// value masked, like a password.
	secrets map[snapshot.NodeKey]bool
	// secretVals are the secret texts typed in this page (value -> name),
	// kept in memory for the page's lifetime and scrubbed from every text
	// returned; secretOrder lists them longest first.
	secretVals  map[string]string
	secretOrder []string
	// secretCodes are the values among them that are one-time codes.
	secretCodes map[string]bool
	dialog      bool // a JavaScript dialog is open
	dialogMsg   string
	dialogSig   chan struct{} // closed when a dialog opens
	sd          secretDocs
	inputs      atomic.Uint64 // input calls sent to the driver
}

type lockKey struct{}

// New returns the engine for a page target.
func New(t *targets.Target, o Options) (*Page, error) {
	if t == nil || t.Session() == nil {
		return nil, errors.New("page: no target")
	}
	if o.Worlds == nil {
		return nil, errors.New("page: Options.Worlds is required")
	}
	if o.Platform == "" {
		o.Platform = input.HostPlatform
	}
	drv := o.Driver
	if drv == nil {
		drv = &input.Plain{Platform: o.Platform}
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	o.Worlds.Track(t.Session())
	p := &Page{t: t, s: t.Session(), o: o, log: log, reg: snapshot.NewRegistry(),
		sem: make(chan struct{}, 1), tok: new(int), redirects: map[string]*redirectRec{},
		repeats: map[repeatKey]int{}, secrets: map[snapshot.NodeKey]bool{}, secretVals: map[string]string{}, secretCodes: map[string]bool{}, group: worlds.RandomName(),
		dialogSig: make(chan struct{}), sd: newSecretDocs()}
	p.drv = frontDriver{Driver: drv, p: p}
	p.mu.Lock()
	p.hookSecretLocked(p.s)
	p.mu.Unlock()
	// A JavaScript dialog blocks every script call on the page until it
	// closes; track it so calls fail fast instead of hanging.
	p.s.OnEvent(page.JavascriptDialogOpening.Method, func(ev cdp.Event) {
		var e page.EventJavascriptDialogOpening
		_ = unmarshal(ev.Params, &e)
		p.mu.Lock()
		if !p.dialog {
			close(p.dialogSig)
		}
		p.dialog, p.dialogMsg = true, e.Message
		p.mu.Unlock()
	})
	p.s.OnEvent(page.JavascriptDialogClosed.Method, func(cdp.Event) {
		p.mu.Lock()
		if p.dialog {
			p.dialogSig = make(chan struct{})
		}
		p.dialog, p.dialogMsg = false, ""
		p.mu.Unlock()
	})
	return p, nil
}

// dialogOpen reports whether a JavaScript dialog blocks the page, and its
// message.
func (p *Page) dialogOpen() (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dialog, p.dialogMsg
}

// Session returns the page target's CDP session.
func (p *Page) Session() *cdp.Session { return p.s }

// Refs returns the tab's ref registry.
func (p *Page) Refs() *snapshot.Registry { return p.reg }

// lock serializes jobs on the page. A context that already holds the lock
// (a batch step) passes through.
func (p *Page) lock(ctx context.Context) (context.Context, func(), error) {
	if ctx.Value(lockKey{}) == p.tok {
		return ctx, func() {}, nil
	}
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx, nil, ctx.Err()
	case <-p.s.Done():
		return ctx, nil, action.TargetClosed(p.o.Tab)
	}
	return context.WithValue(ctx, lockKey{}, p.tok), func() {
		p.releaseObjects()
		<-p.sem
	}, nil
}

// releaseObjects frees the object handles an action resolved.
func (p *Page) releaseObjects() {
	if open, _ := p.dialogOpen(); open {
		// The renderer is blocked until the dialog closes; the group is
		// released after the next action instead.
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, s := range p.sessions() {
		_ = s.Call(ctx, "Runtime.releaseObjectGroup", map[string]any{"objectGroup": p.group}, nil)
	}
}

// sessions returns the page session and its attached cross-site frames.
func (p *Page) sessions() []*cdp.Session {
	out := []*cdp.Session{p.s}
	out = append(out, p.descendants(p.s)...)
	return out
}

func (p *Page) descendants(s *cdp.Session) []*cdp.Session {
	var out []*cdp.Session
	for _, c := range p.childFrames(s) {
		out = append(out, c)
		out = append(out, p.descendants(c)...)
	}
	return out
}

// childFrames returns the attached cross-site frame sessions whose parent is s.
func (p *Page) childFrames(s *cdp.Session) []*cdp.Session {
	if p.o.Manager == nil {
		return nil
	}
	var out []*cdp.Session
	for _, i := range p.o.Manager.Targets() {
		if i.Type != "iframe" || !i.Attached || i.ParentSession != s.ID() {
			continue
		}
		if t := p.o.Manager.Target(i.TargetID); t != nil {
			select {
			case <-t.Session().Done():
			default:
				out = append(out, t.Session())
			}
		}
	}
	return out
}

// check returns TARGET_CLOSED (or the manager's crash error) when the tab
// cannot take an action.
func (p *Page) check(ctx context.Context) error {
	select {
	case <-p.s.Done():
		return action.TargetClosed(p.o.Tab)
	default:
	}
	if p.o.Manager != nil {
		if err := p.o.Manager.Check(p.t.ID()); err != nil {
			if action.CodeOf(err) == targets.CodeTabClosed {
				return action.TargetClosed(p.o.Tab)
			}
			return err
		}
	}
	return p.lookGuard(ctx)
}

// lookGuard is Options.LookGuard: the refusal to tell anything of what the tab shows, or nil.
func (p *Page) lookGuard(ctx context.Context) error {
	if p.o.LookGuard == nil {
		return nil
	}
	return p.o.LookGuard(ctx)
}

// Common are the parameters every action takes.
type Common struct {
	// TimeoutMS bounds the actionability wait (default 5000).
	TimeoutMS int
	// Observe is diff (default), full, none.
	Observe string
	// MaxTokens bounds the attached snapshot (default 3000).
	MaxTokens int
	// Settle is auto (default), none, or navigation (also wait for a
	// navigation that starts late).
	Settle string
}

func (c Common) timeout(def time.Duration) time.Duration {
	if c.TimeoutMS > 0 {
		return time.Duration(c.TimeoutMS) * time.Millisecond
	}
	return def
}

// navState is what the page looked like before an action.
type navState struct {
	loader string
	url    string
	title  string
}

func (p *Page) navState(ctx context.Context) navState {
	var ns navState
	// With a dialog open only the browser-side history answers; the frame
	// tree comes from the blocked renderer.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if open, _ := p.dialogOpen(); open {
		if h, err := cdproto.Call(ctx, p.s, page.GetNavigationHistory, cdproto.Empty{}); err == nil &&
			h.CurrentIndex >= 0 && int(h.CurrentIndex) < len(h.Entries) {
			ns.url, ns.title = h.Entries[h.CurrentIndex].URL, h.Entries[h.CurrentIndex].Title
		}
		return ns
	}
	if ft, err := cdproto.Call(ctx, p.s, page.GetFrameTree, cdproto.Empty{}); err == nil && ft.FrameTree != nil && ft.FrameTree.Frame != nil {
		ns.loader = string(ft.FrameTree.Frame.LoaderID)
		ns.url = ft.FrameTree.Frame.URL + ft.FrameTree.Frame.URLFragment
	}
	if h, err := cdproto.Call(ctx, p.s, page.GetNavigationHistory, cdproto.Empty{}); err == nil &&
		h.CurrentIndex >= 0 && int(h.CurrentIndex) < len(h.Entries) {
		e := h.Entries[h.CurrentIndex]
		ns.title = e.Title
		if e.URL != "" {
			ns.url = e.URL
		}
	}
	return ns
}

type batchKey struct{}

// batchState marks a context running inside a batch.
type batchState struct {
	final bool
}

func inBatch(ctx context.Context) (*batchState, bool) {
	b, ok := ctx.Value(batchKey{}).(*batchState)
	return b, ok
}

// job runs one action: lock, check the tab, note the page, run fn, settle,
// observe. fn reports its error by returning it; the result always comes
// back, with ok false on error.
func (p *Page) job(ctx context.Context, tool string, c Common, fn func(ctx context.Context, r *action.Result) error) *action.Result {
	start := time.Now()
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return p.finish(action.Fail(tool, err), start)
	}
	defer unlock()
	r := &action.Result{Tool: tool}
	if err := p.check(ctx); err != nil {
		r.Error = action.AsError(err)
		return p.finish(r, start)
	}
	if open, msg := p.dialogOpen(); open && tool != "wait" && tool != "observe" {
		r.Error = action.DialogOpen(p.Mask(msg))
		return p.finish(r, start)
	}
	before := p.navState(ctx)
	w := p.watch()
	defer w.close()
	err = fn(ctx, r)
	stopped := ""
	switch {
	case errors.Is(err, errInputClosedTab) || (err == nil && p.closed(nil)):
		return p.closedByAction(r, w, before.url, start)
	case errors.Is(err, errInputDialog):
		// The input opened a dialog, which holds the page until it is
		// answered: the action ends here, successfully.
		stopped, err = "dialog", nil
	}
	if err != nil {
		r.Error = p.mapErr(err)
	}
	settleMode := c.Settle
	if r.Error != nil && settleMode == "" {
		settleMode = "quick"
	}
	r.Settle = p.settle(ctx, w, settleMode)
	if r.Error == nil && p.closed(nil) {
		return p.closedByAction(r, w, before.url, start)
	}
	if nl, ok := ctx.Value(navLimitKey{}).(*navLimit); ok && nl.expired && r.Error == nil {
		r.Error = action.NavigationTimeout(nl.url, nl.timeout.Seconds())
	}
	w.notices(r, p, before.url)
	if stopped == "dialog" {
		if !hasNotice(r, "dialog.opened") {
			_, msg := p.dialogOpen()
			r.AddNotice("dialog.opened", "a JavaScript dialog is open: "+p.clip(msg, 120), nil)
		}
		r.AddNotice("input.stopped", "the dialog opened during the input; the action stopped there. Answer the dialog before the next action.", nil)
	}
	p.mu.Lock()
	if p.activated {
		p.activated = false
		r.AddNotice("tab_activated", "the tab was in the background and was brought to the front for input", nil)
	}
	p.mu.Unlock()
	if err := p.lookGuard(ctx); err != nil {
		// The action took the tab to a page that may not be looked at: the result says only so.
		return p.finish(action.Fail(tool, err), start)
	}
	p.observe(ctx, r, c, before, w)
	return p.finish(r, start)
}

// closedByAction ends an action that closed its own tab: nothing is left
// to settle or read.
func (p *Page) closedByAction(r *action.Result, w *watcher, started string, start time.Time) *action.Result {
	r.Error = nil
	r.Changed = true
	r.AddNotice("tab.closed", "the action closed the tab", nil)
	w.notices(r, p, started)
	return p.finish(r, start)
}

func hasNotice(r *action.Result, typ string) bool {
	for _, n := range r.Notices {
		if n.Type == typ {
			return true
		}
	}
	return false
}

// finish sets ok, masks text and records the elapsed time.
func (p *Page) finish(r *action.Result, start time.Time) *action.Result {
	r.OK = r.Error == nil
	r.Elapsed = time.Since(start)
	p.cleanResult(r)
	return r
}

// mapErr turns low-level errors into agent errors.
func (p *Page) mapErr(err error) *action.Error {
	if errors.Is(err, cdp.ErrSessionDetached) {
		select {
		case <-p.s.Done():
			return action.TargetClosed(p.o.Tab)
		default:
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return action.New(action.CodeWaitTimeout, "the action did not finish in time",
			"Take a snapshot to see the page, then retry with a larger timeout_ms.")
	}
	if errors.Is(err, context.Canceled) {
		return action.Cancelled()
	}
	return action.AsError(err)
}

// capture reads and builds the current page tree.
func (p *Page) capture(ctx context.Context) (*snapshot.Tree, error) {
	raw, err := snapshot.Capture(ctx, p.s, snapshot.CaptureOptions{Children: p.childFrames})
	if err != nil {
		return nil, err
	}
	t := snapshot.Build(raw)
	p.reg.Observe(t.Docs)
	locked, err := p.lockOn(ctx)
	p.scrubTree(t, locked || err != nil)
	// Asked after the page was read: a page that came to be refused meanwhile is not told.
	if err := p.lookGuard(ctx); err != nil {
		return nil, err
	}
	return t, nil
}

// Frame waits: how long a snapshot waits for frames in view that are still
// attaching or loading before it prints them as not ready.
const (
	snapshotFrameWait = 3 * time.Second
	observeFrameWait  = time.Second
	framePoll         = 100 * time.Millisecond
)

// captureReady captures the page; while a frame in view is still
// attaching or loading it captures again, for up to wait. Frames still not
// ready then are printed as such.
func (p *Page) captureReady(ctx context.Context, wait time.Duration) (*snapshot.Tree, error) {
	deadline := time.Now().Add(wait)
	for {
		t, err := p.capture(ctx)
		if err != nil || !framesPending(t) || !time.Now().Add(framePoll).Before(deadline) {
			return t, err
		}
		if !sleep(ctx, framePoll) {
			return t, nil
		}
	}
}

// framesPending reports whether a visible frame in the viewport has no
// content yet for a reason that should pass.
func framesPending(t *snapshot.Tree) bool {
	pending := false
	t.Walk(func(n *snapshot.Node) {
		if n.Frame != nil && n.Frame.Err != "" && n.Visible && n.VP == snapshot.InView && snapshot.FramePending(n.Frame.Err) {
			pending = true
		}
	})
	return pending
}

// render captures the page (waiting up to frameWait for frames that are
// not ready) and renders it as the next snapshot.
func (p *Page) render(ctx context.Context, mode snapshot.Mode, urls bool, scope *snapshot.Node, frameWait time.Duration) (*snapshot.Snapshot, *snapshot.Tree, error) {
	t, err := p.captureReady(ctx, frameWait)
	if err != nil {
		return nil, nil, err
	}
	p.mu.Lock()
	p.seq++
	seq := p.seq
	p.mu.Unlock()
	s := snapshot.Render(t, p.reg, snapshot.RenderOptions{Mode: mode, URLs: urls, Scope: scope, Seq: seq, Tab: p.o.Tab})
	return s, t, nil
}

// observe attaches the observation to a result: a diff against the last
// snapshot the agent saw, or a full snapshot after a navigation.
func (p *Page) observe(ctx context.Context, r *action.Result, c Common, before navState, w *watcher) {
	mode := strings.ToLower(c.Observe)
	if mode == "" {
		mode = "diff"
	}
	if _, ok := inBatch(ctx); ok {
		mode = "none" // the batch observes once, at the end
	}
	if open, _ := p.dialogOpen(); open || (w != nil && w.snapshot().dialog) {
		mode = "none" // the page is blocked by a dialog; reading it would hang
	}
	if r.Error != nil && mode == "diff" {
		switch r.Error.Code {
		case action.CodeStaleRef, action.CodeElementNotFound, action.CodeAmbiguousTarget:
			mode = "full"
		}
	}
	after := p.navState(ctx)
	r.URL, r.Title = after.url, after.title
	navigated := before.loader != "" && after.loader != before.loader
	r.Changed = r.Changed || after.url != before.url || after.title != before.title || navigated
	if mode == "none" || mode == "screenshot" {
		return
	}
	max := c.MaxTokens
	if max <= 0 {
		max = snapshot.DefaultMaxTokens
	}
	cur, _, err := p.render(ctx, snapshot.Interactive, false, nil, observeFrameWait)
	if err != nil {
		r.AddNotice("snapshot_failed", "could not read the page after the action: "+action.AsError(err).Message, nil)
		return
	}
	p.mu.Lock()
	prev := p.last
	p.last = cur
	p.mu.Unlock()
	full := mode == "full" || mode == "snapshot" || navigated || prev == nil || prev.MainLoader != cur.MainLoader
	if !full {
		d := snapshot.Diff(prev, cur, max)
		ft := cur.Text(snapshot.TextOptions{MaxTokens: max})
		if d.Tokens <= ft.Tokens || ft.Truncated {
			r.Snapshot = &action.Observation{Mode: "diff", Snap: cur.Seq, Base: prev.Seq, Refs: len(cur.Refs),
				Tokens: d.Tokens, Truncated: d.Truncated, Text: d.Text}
			if !d.Empty() {
				r.Changed = true
			}
			return
		}
		if !d.Empty() {
			r.Changed = true
		}
	}
	t := cur.Text(snapshot.TextOptions{MaxTokens: max})
	r.Snapshot = &action.Observation{Mode: "full", Snap: cur.Seq, Refs: len(cur.Refs), Tokens: t.Tokens,
		Truncated: t.Truncated, Text: t.Text}
	if t.Truncated {
		r.AddNotice("snapshot_truncated", fmt.Sprintf("snapshot cut to %d tokens; %d refs left out", t.Tokens, t.Omitted.Total()), nil)
	}
}

// callOn runs fn with this = the object and decodes a by-value result.
func (p *Page) callOn(ctx context.Context, s *cdp.Session, obj runtime.RemoteObjectID, fn string, args []any, out any) error {
	res, err := p.callOnRaw(ctx, s, obj, fn, args, true)
	if err != nil {
		return err
	}
	if out == nil || res == nil || len(res.Value) == 0 {
		return nil
	}
	return unmarshal(res.Value, out)
}

func (p *Page) callOnRaw(ctx context.Context, s *cdp.Session, obj runtime.RemoteObjectID, fn string, args []any, byValue bool) (*runtime.RemoteObject, error) {
	cargs := make([]*runtime.CallArgument, len(args))
	for i, a := range args {
		if id, ok := a.(runtime.RemoteObjectID); ok {
			cargs[i] = &runtime.CallArgument{ObjectID: id}
			continue
		}
		raw, err := marshal(a)
		if err != nil {
			return nil, err
		}
		cargs[i] = &runtime.CallArgument{Value: raw}
	}
	t := true
	params := runtime.CallFunctionOnParams{FunctionDeclaration: fn, ObjectID: obj, Arguments: cargs,
		AwaitPromise: &t, ObjectGroup: p.group}
	if byValue {
		params.ReturnByValue = &t
	}
	res, err := cdproto.Call(ctx, s, runtime.CallFunctionOn, params)
	if err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if e := res.ExceptionDetails.Exception; e != nil && e.Description != "" {
			msg = e.Description
		}
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = msg[:i]
		}
		return nil, action.New(action.CodeEvalError, msg, "This is a bug in Reya Browser's page helpers if it persists; take a snapshot and retry.")
	}
	return res.Result, nil
}
