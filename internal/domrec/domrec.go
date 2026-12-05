// Package domrec records what a tab shows as rrweb events, from Reya Browser's isolated world.
//
// For each recorded tab it adds a start-up script to every new document of the tab
// (Page.addScriptToEvaluateOnNewDocument with our world's name, so the script runs in our
// isolated world, never in the page's own) and a binding that exists only in that world
// (Runtime.addBinding with executionContextName). The script runs the vendored rrweb recorder
// (package rrweb) in the top document and calls the binding with batches of events, which arrive
// as Runtime.bindingCalled on the tab's session. The Runtime domain is never enabled. Nothing is
// added to the page: rrweb's listeners and observers are our world's, every input value is masked
// at the source, fields that may hold a secret are left out whole, canvas, images and fonts are
// not inlined, and the three places where rrweb would write to the page's DOM are removed (see
// package rrweb).
//
// Same-origin frames are recorded inside their top document; cross-origin frames are not
// recorded (they show as empty frames). Shadow roots the page attaches after a snapshot, and
// style rules it inserts with CSSOM calls, are caught at the next full snapshot (every two
// minutes, and when the service asks), because rrweb's patches of those calls only see our world.
//
// An epoch number travels with every batch. Hold (a private pause starting) bumps it at once,
// Suspend stops the recorders; Resume bumps it again and installs the script with the new epoch,
// which restarts every recorder from a fresh snapshot. A batch whose epoch is not the current one was captured before or during
// the pause and is to be dropped by the caller.
package domrec

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/rrweb"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

//go:embed bootstrap.js
var bootstrap string

// Settings tune the in-page recorder. Sizes count characters of the batches' JSON.
type Settings struct {
	// FlushMS is how long events wait before they are sent; MaxEvents sends at once.
	FlushMS   int
	MaxEvents int
	// CheckoutMS takes a full snapshot this often.
	CheckoutMS int
	// MouseMS is the least time between two recorded pointer moves.
	MouseMS int
	// RateBytes and BurstBytes bound what one tab sends: a token bucket refilled at RateBytes per
	// second holding at most BurstBytes. A batch over it is dropped in the page and counted.
	RateBytes  int
	BurstBytes int
	// MaxBatch is the largest batch sent (a full snapshot of a huge page is dropped, counted).
	MaxBatch int
	// MaxPending bounds what waits in the page while the binding is not installed yet.
	MaxPending int
	// ResnapMS is the least time between two snapshots the page takes after a drop (doubled after
	// each snapshot dropped over the rate, up to 64 times), and RetryMS how often it tries to send
	// what waits. A snapshot over MaxBatch is not taken again in that document.
	ResnapMS int
	RetryMS  int
}

// DefaultSettings returns the settings for a rate of rate bytes per second.
func DefaultSettings(rate int) Settings {
	if rate <= 0 {
		rate = 256 << 10
	}
	burst := max(16*rate, 4<<20)
	return Settings{FlushMS: 500, MaxEvents: 500, CheckoutMS: 120_000, MouseMS: 50,
		RateBytes: rate, BurstBytes: burst, MaxBatch: min(burst, 16<<20), MaxPending: 8 << 20,
		ResnapMS: 10_000, RetryMS: 1000}
}

// Batch is one call of the binding, as it arrived. Decode checks and parses it.
type Batch struct {
	Session *cdp.Session
	// Params are the Runtime.bindingCalled parameters, undecoded.
	Params []byte
	At     time.Time
}

// Payload is a decoded batch.
type Payload struct {
	Epoch int64 `json:"e"`
	Seq   int64 `json:"q"`
	// Doc identifies the document that sent it (random, per start-up of the script).
	Doc string `json:"d"`
	// Lost counts the events the page dropped since its previous batch.
	Lost int `json:"l"`
	// TooLarge says the page stopped recording its document: a full snapshot of it alone is larger
	// than Settings.MaxBatch. It comes once, with no events; the next document records afresh.
	TooLarge bool `json:"z,omitempty"`
	// Events is the JSON array of rrweb events.
	Events json.RawMessage `json:"v"`
}

// Options configure a Recorder.
type Options struct {
	// Worlds is the browser's isolated-world registry. Required.
	Worlds *worlds.Registry
	// Settings tune the page side; zero values take DefaultSettings(0).
	Settings Settings
	// Deliver receives every batch. It runs on the tab's event goroutine and must not block.
	Deliver func(Batch)
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Recorder records the tabs of one browser.
type Recorder struct {
	o     Options
	log   *slog.Logger
	rec   string
	bind  string
	ctl   string
	block string

	mu     sync.Mutex
	epoch  int64
	paused bool
	closed bool
	tabs   map[target.SessionID]*tab
}

type tab struct {
	s      *cdp.Session
	remove []func()
	done   chan struct{} // closed when the tab stops being recorded (Detach, or its session ends)
	once   sync.Once

	mu     sync.Mutex // orders the changes of script
	script page.ScriptIdentifier
	gone   bool // no script may be added any more
}

// end removes the tab's handlers and lets its watcher go, once.
func (t *tab) end() {
	t.once.Do(func() {
		for _, rm := range t.remove {
			rm()
		}
		close(t.done)
	})
}

// New returns a recorder. Nothing is recorded until Attach.
func New(o Options) (*Recorder, error) {
	if o.Worlds == nil {
		return nil, errors.New("domrec: Options.Worlds is required")
	}
	if o.Settings == (Settings{}) {
		o.Settings = DefaultSettings(0)
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	src, err := rrweb.RecordScript()
	if err != nil {
		return nil, err
	}
	r := &Recorder{o: o, log: o.Logger, rec: src, bind: worlds.RandomName(), ctl: worlds.RandomName(),
		block: "x-" + worlds.RandomName(), epoch: 1, tabs: map[target.SessionID]*tab{}}
	return r, nil
}

// Epoch returns the current epoch.
func (r *Recorder) Epoch() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.epoch
}

// Bump starts a new epoch: from now on every batch of the old one is stale. It makes no call, so
// it may run under other locks; Suspend and Resume do the browser's part.
func (r *Recorder) Bump() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.epoch++
	return r.epoch
}

// source is the start-up script for an epoch.
func (r *Recorder) source(epoch int64) string {
	st := r.o.Settings
	cfg := map[string]any{
		"ctl": r.ctl, "bind": r.bind, "block": r.block, "epoch": epoch,
		"flushMS": st.FlushMS, "maxEvents": st.MaxEvents, "checkoutMS": st.CheckoutMS, "mouseMS": st.MouseMS,
		"rate": st.RateBytes, "burst": st.BurstBytes, "maxBatch": st.MaxBatch, "maxPending": st.MaxPending,
		"resnapMS": st.ResnapMS, "retryMS": st.RetryMS,
		// Every input and text area is masked; select boxes keep their (page-given) choice.
		"mask": map[string]bool{"input": true, "textarea": true, "password": true},
	}
	b, _ := json.Marshal(cfg)
	s := strings.Replace(bootstrap, "/*CONFIG*/", string(b), 1)
	return strings.Replace(s, "/*RRWEB*/", r.rec, 1)
}

// Attach starts recording a page target's session: it adds the binding and the start-up script,
// which also runs at once in the documents already there. Attaching twice does nothing.
func (r *Recorder) Attach(ctx context.Context, s *cdp.Session) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("domrec: closed")
	}
	if r.tabs[s.ID()] != nil {
		r.mu.Unlock()
		return nil
	}
	t := &tab{s: s, done: make(chan struct{})}
	r.tabs[s.ID()] = t
	r.mu.Unlock()

	t.remove = append(t.remove,
		s.OnEvent(runtime.BindingCalled.Method, func(ev cdp.Event) {
			if r.o.Deliver != nil {
				r.o.Deliver(Batch{Session: s, Params: ev.Params, At: time.Now()})
			}
		}),
		// A new document's world gets the binding when our registry next uses that frame; use it
		// now, so the batches of the new document can leave without waiting.
		s.OnEvent(page.FrameNavigated.Method, func(ev cdp.Event) {
			var p page.EventFrameNavigated
			if jsonv2.Unmarshal(ev.Params, &p, jsonv2.AllowInvalidUTF8(true)) != nil || p.Frame == nil || p.Frame.ParentID != "" {
				return
			}
			go r.ensureWorld(s)
		}),
	)
	go func() {
		select {
		case <-s.Done():
			r.drop(t)
		case <-t.done:
		}
	}()
	if err := r.o.Worlds.AddBinding(ctx, s, r.bind); err != nil {
		r.drop(t)
		return fmt.Errorf("domrec: adding the binding: %w", err)
	}
	if err := r.install(ctx, t); err != nil {
		r.drop(t)
		return err
	}
	return nil
}

func (r *Recorder) drop(t *tab) {
	r.mu.Lock()
	if r.tabs[t.s.ID()] == t {
		delete(r.tabs, t.s.ID())
	}
	r.mu.Unlock()
	t.mu.Lock()
	t.gone = true
	t.mu.Unlock()
	t.end()
}

func (r *Recorder) ensureWorld(s *cdp.Session) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		select {
		case <-s.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	if _, err := r.o.Worlds.Isolated(ctx, s, ""); err != nil {
		r.log.Debug("domrec: the new document's world could not be made", "err", err)
	}
}

// install (re)places the tab's start-up script with the one for the current epoch. It does
// nothing while the recorder is suspended or closed or the tab no longer recorded: those are
// checked under the tab's lock, which Suspend and Detach take to remove the script, so a restart
// racing them cannot leave a script behind.
func (r *Recorder) install(ctx context.Context, t *tab) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r.mu.Lock()
	stop, epoch := r.paused || r.closed || t.gone || r.tabs[t.s.ID()] != t, r.epoch
	r.mu.Unlock()
	if stop {
		return nil
	}
	if t.script != "" {
		_ = t.s.Call(ctx, page.RemoveScriptToEvaluateOnNewDocument.Method,
			page.RemoveScriptToEvaluateOnNewDocumentParams{Identifier: t.script}, nil)
		t.script = ""
	}
	yes := true
	res, err := cdproto.Call(ctx, t.s, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{
		Source: r.source(epoch), WorldName: r.o.Worlds.Name(), RunImmediately: &yes,
	})
	if err != nil {
		return fmt.Errorf("domrec: adding the start-up script: %w", err)
	}
	t.script = res.Identifier
	return nil
}

// callTop runs fn(ctl) in our world of the tab's top document.
func (r *Recorder) callTop(ctx context.Context, s *cdp.Session, fn string) error {
	_, err := r.o.Worlds.Call(ctx, s, "", fn, []any{r.ctl}, worlds.CallOptions{ReturnByValue: true})
	return err
}

const (
	jsStop = `function (c) { var x = globalThis[c]; if (x) x.stop(); return 0 }`
	jsSnap = `function (c) { var x = globalThis[c]; if (x) x.snap(); return 0 }`
	// jsMark marks an element in the top document's control, else its own document's, else (no
	// control yet in this world) in a set the control takes over when the start-up script runs.
	jsMark = `function (c) {
		if (!this || this.nodeType !== 1) return 0;
		var x = null;
		try { var w = this.ownerDocument && this.ownerDocument.defaultView; x = w && w.top && w.top[c]; } catch (e) {}
		if (!x) x = globalThis[c];
		if (x) { x.mark(this); return x.isMarked(this) ? 1 : 0; }
		var m = globalThis[c + 'm'];
		if (!m) { m = new WeakSet(); Object.defineProperty(globalThis, c + 'm', { value: m, configurable: true }); }
		m.add(this);
		return 2;
	}`
)

// Detach stops recording a tab: the start-up script is removed and the recorder stopped.
func (r *Recorder) Detach(ctx context.Context, s *cdp.Session) {
	r.mu.Lock()
	t := r.tabs[s.ID()]
	delete(r.tabs, s.ID())
	r.mu.Unlock()
	if t == nil {
		return
	}
	t.mu.Lock()
	t.gone = true
	t.mu.Unlock()
	t.end()
	t.unscript(ctx)
	_ = r.callTop(ctx, s, jsStop)
}

// unscript removes the tab's start-up script.
func (t *tab) unscript(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.script != "" {
		_ = t.s.Call(ctx, page.RemoveScriptToEvaluateOnNewDocument.Method,
			page.RemoveScriptToEvaluateOnNewDocumentParams{Identifier: t.script}, nil)
		t.script = ""
	}
}

// Sessions returns the sessions of the tabs recorded now.
func (r *Recorder) Sessions() []*cdp.Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*cdp.Session, 0, len(r.tabs))
	for _, t := range r.tabs {
		out = append(out, t.s)
	}
	return out
}

// Hold starts a new epoch and keeps the start-up script from being installed again until Resume,
// without any call to the browser, so it may run under other locks (a session's private pause
// starting): from then on every batch already captured is stale. Suspend does the browser's part.
func (r *Recorder) Hold() {
	r.mu.Lock()
	r.epoch++
	r.paused = true
	r.mu.Unlock()
}

// Suspend stops every recorder and removes the start-up scripts, so no document records until
// Resume. Call Bump first (or rely on the caller's own check) so that batches already on their
// way are stale.
func (r *Recorder) Suspend(ctx context.Context) {
	r.mu.Lock()
	r.paused = true
	tabs := r.tabList()
	r.mu.Unlock()
	for _, t := range tabs {
		t.unscript(ctx)
		_ = r.callTop(ctx, t.s, jsStop)
	}
}

// Resume starts a new epoch and installs the start-up script again with it; every document there
// restarts its recorder from a fresh snapshot, and whatever was captured before is stale.
func (r *Recorder) Resume(ctx context.Context) {
	r.mu.Lock()
	r.epoch++
	r.paused = false
	tabs := r.tabList()
	r.mu.Unlock()
	for _, t := range tabs {
		if err := r.install(ctx, t); err != nil {
			r.log.Debug("domrec: resuming a tab", "err", err)
		}
	}
}

func (r *Recorder) tabList() []*tab {
	out := make([]*tab, 0, len(r.tabs))
	for _, t := range r.tabs {
		out = append(out, t)
	}
	return out
}

// Restart restarts the recorder of one tab with the current epoch (for a document that kept
// sending an old epoch).
func (r *Recorder) Restart(ctx context.Context, s *cdp.Session) error {
	r.mu.Lock()
	t := r.tabs[s.ID()]
	r.mu.Unlock()
	if t == nil {
		return nil
	}
	return r.install(ctx, t)
}

// Snapshot asks a tab's recorder for a full snapshot now.
func (r *Recorder) Snapshot(ctx context.Context, s *cdp.Session) error {
	return r.callTop(ctx, s, jsSnap)
}

// Mark has the recorder leave an element, and everything in it, out whole from now on (a field a
// secret goes into). obj is the element's handle in our isolated world. An error means the
// element may not be left out: the caller is not to put a secret into it while it is recorded.
func (r *Recorder) Mark(ctx context.Context, s *cdp.Session, obj runtime.RemoteObjectID) error {
	if obj == "" {
		return errors.New("domrec: no handle of the field to leave out")
	}
	arg, _ := jsonv2.Marshal(r.ctl)
	yes := true
	res, err := cdproto.Call(ctx, s, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		FunctionDeclaration: jsMark, ObjectID: obj, Arguments: []*runtime.CallArgument{{Value: arg}}, ReturnByValue: &yes,
	})
	if err != nil {
		return fmt.Errorf("domrec: marking the field: %w", err)
	}
	if res.ExceptionDetails != nil || res.Result == nil || (string(res.Result.Value) != "1" && string(res.Result.Value) != "2") {
		return errors.New("domrec: the field could not be marked")
	}
	return nil
}

// Close stops recording every tab.
func (r *Recorder) Close(ctx context.Context) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	tabs := r.tabList()
	r.mu.Unlock()
	for _, t := range tabs {
		r.Detach(ctx, t.s)
	}
}

// Decode checks that a batch came from our binding and parses it.
func (r *Recorder) Decode(b Batch) (Payload, bool) {
	var call struct {
		Name    string `json:"name"`
		Payload string `json:"payload"`
	}
	if json.Unmarshal(b.Params, &call) != nil || call.Name != r.bind {
		return Payload{}, false
	}
	var p Payload
	if json.Unmarshal([]byte(call.Payload), &p) != nil || len(p.Events) == 0 || p.Events[0] != '[' {
		return Payload{}, false
	}
	return p, true
}
