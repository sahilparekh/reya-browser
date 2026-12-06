package page

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	cdppage "github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

func serveHTML(e *env, path, body string) {
	e.handle("app.test", path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<!doctype html><meta charset=utf-8>"+body)
	})
}

// A click that opens a JavaScript dialog returns at once, saying so,
// instead of waiting for the dialog to be answered.
func TestClickOpeningDialogReturns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/alerts.html", `<button id="b" onclick="alert('Saved!')">Save</button>`)
	p := e.open(t, site+"/act/alerts.html")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), scaled(5*time.Second))
		defer cancel()
		_, _ = cdproto.Call(ctx, p.s, cdppage.HandleJavaScriptDialog, cdppage.HandleJavaScriptDialogParams{Accept: true})
	})
	before := p.InputsSent()
	start := time.Now()
	r := mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}}))
	if d := time.Since(start); d > scaled(5*time.Second) {
		t.Fatalf("click took %v with a dialog open", d)
	}
	if !hasNotice(r, "dialog.opened") || !hasNotice(r, "input.stopped") {
		t.Fatalf("notices = %+v", r.Notices)
	}
	if p.InputsSent() <= before {
		t.Fatal("the input counter did not move")
	}
	if open, msg := p.dialogOpen(); !open || msg != "Saved!" {
		t.Fatalf("dialog = %v %q", open, msg)
	}
	// While it is open, input is refused and the page can still be observed.
	mustFail(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}}), action.CodeDialogOpen)
	o := mustOK(t, p.Observe(tctx(t), ObserveOptions{}))
	if !hasNotice(o, "dialog.opened") {
		t.Fatalf("observe notices = %+v", o.Notices)
	}
	if _, err := cdproto.Call(tctx(t), p.s, cdppage.HandleJavaScriptDialog, cdppage.HandleJavaScriptDialogParams{Accept: true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, func() bool { open, _ := p.dialogOpen(); return !open })
	mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}}))
}

// A click that closes its own tab returns at once, saying so.
func TestClickClosingTabReturns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/opener.html", `<button id="o" onclick="window.open('/act/closer.html')">Open</button>`)
	serveHTML(e, "/act/closer.html", `<button id="c" onclick="window.close()">Close</button>`)
	ctx := tctx(t)
	opener := e.open(t, site+"/act/opener.html")
	mustOK(t, opener.Click(ctx, ClickOptions{Locator: Locator{Target: "#o"}, Common: Common{Observe: "none"}}))
	// A window a script opened may close itself.
	info, err := e.m.WaitFor(ctx, func(i targets.Info) bool {
		return i.Type == "page" && i.Attached && strings.HasSuffix(i.URL, "/act/closer.html")
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(e.m.Target(info.TargetID), Options{Manager: e.m, Worlds: e.w, Tab: "t2"})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, p, "Close")
	start := time.Now()
	r := mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#c"}}))
	if d := time.Since(start); d > scaled(5*time.Second) {
		t.Fatalf("click took %v", d)
	}
	t.Logf("closing click: %v, settle %+v", time.Since(start), r.Settle)
	if !hasNotice(r, "tab.closed") || !r.Changed {
		t.Fatalf("result = changed %v, notices %+v", r.Changed, r.Notices)
	}
	mustFail(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#c"}}), action.CodeTargetClosed)
}

// textOnly commits typed text as inserted text, without key events.
type textOnly struct{ input.Driver }

func (d textOnly) TypeText(ctx context.Context, s *cdp.Session, text string) error {
	return d.Driver.InsertText(ctx, s, text)
}

// HoldsSecret follows the documents a secret was typed into: it ends when
// the field's frame navigates, and SecretChanged says so.
func TestHoldsSecretFollowsDocuments(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/secret-host.html", func(o *Options) {
		// Secrets are typed key by key, and this field's first key press
		// navigates its frame; the fill stands for one that takes text
		// without key events, so that the press below does the navigating.
		o.Driver = textOnly{Driver: &input.Plain{}}
		o.TextTransform = func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
			if f.Tool != "fill" {
				t.Errorf("tool = %q", f.Tool)
			}
			return []Segment{{Text: hopSecret, Secret: true, Name: "pw"}}, nil
		}
	})
	waitText(t, p, "Password")
	if p.HoldsSecret(tctx(t)) {
		t.Fatal("holds a secret before any was typed")
	}
	changed := p.SecretChanged()
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, `"Password"`)
	mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: ref}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
	if !p.HoldsSecret(tctx(t)) {
		t.Fatal("no secret held after a secret fill")
	}
	select {
	case <-changed:
	default:
		t.Fatal("SecretChanged did not fire when the secret was typed")
	}
	changed = p.SecretChanged()
	// A key press in the field makes its frame navigate to another site
	// (Enter: the only keys a field holding a typed secret takes are ones
	// that change nothing in it).
	mustOK(t, p.Press(tctx(t), PressOptions{Locator: Locator{Target: ref}, Keys: "Enter", Common: Common{Observe: "none"}}))
	select {
	case <-changed:
	case <-time.After(scaled(10 * time.Second)):
		t.Fatal("SecretChanged did not fire when the field's frame navigated")
	}
	if p.HoldsSecret(tctx(t)) {
		t.Fatal("still holds a secret after the field's document went away")
	}
}

// A top-level navigation takes the secret away; going back brings it back,
// whether the page comes from the back-forward cache (the same document) or
// is loaded again (a new document the browser refills from the history
// entry).
func TestHoldsSecretAcrossHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/pw.html", `<label>Password <input id="pw" type="password"></label>`)
	serveHTML(e, "/act/next.html", `<p>Next page</p>`)
	p := e.open(t, site+"/act/pw.html", func(o *Options) {
		o.TextTransform = func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
			return []Segment{{Text: hopSecret, Secret: true, Name: "pw"}}, nil
		}
	})
	mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#pw"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
	if !p.HoldsSecret(tctx(t)) {
		t.Fatal("no secret held after a secret fill")
	}
	mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: `document.documentElement.dataset.mark='1'`, Common: Common{Observe: "none"}}))
	mustOK(t, p.Navigate(tctx(t), NavigateOptions{URL: site + "/act/next.html", Common: Common{Observe: "none"}}))
	if p.HoldsSecret(tctx(t)) {
		t.Fatal("still holds a secret after the page navigated away")
	}
	mustOK(t, p.Back(tctx(t), Common{Observe: "none"}))
	var restored bool
	evalIso(t, p, `function(){return document.documentElement.dataset.mark==='1'}`, &restored)
	if !p.HoldsSecret(tctx(t)) {
		t.Fatalf("back on the entry the secret was typed in (restored from the back-forward cache: %v), holds no secret", restored)
	}
	t.Logf("restored from the back-forward cache: %v", restored)
	// A fresh navigation to the same address is a new entry: nothing was typed there.
	mustOK(t, p.Navigate(tctx(t), NavigateOptions{URL: site + "/act/next.html", Common: Common{Observe: "none"}}))
	mustOK(t, p.Navigate(tctx(t), NavigateOptions{URL: site + "/act/pw.html", Common: Common{Observe: "none"}}))
	if p.HoldsSecret(tctx(t)) {
		t.Fatal("a fresh visit of the page the secret was typed in counts as holding it")
	}
}

// A document that holds a secret and moves to another history entry by
// itself (pushState) saves the field's value into that entry when it is
// left; reaching that entry again refills the field, so it holds the secret
// too.
func TestHoldsSecretAcrossSameDocumentEntries(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.handle("app.test", "/act/push.html", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><label>Key <input id="k" type="text"></label>`)
	})
	// A page kept with no-store leaves the back-forward cache when a cookie changes: going back
	// loads a new document.
	e.handle("app.test", "/act/cookie.html", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "seen", Value: "1", Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><p>Next page</p>`)
	})
	p := e.open(t, site+"/act/push.html", func(o *Options) {
		o.TextTransform = func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
			return []Segment{{Text: hopSecret, Secret: true, Name: "pw"}}, nil
		}
	})
	mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#k"}, Text: "<secret>pw</secret>", Common: Common{Observe: "none"}}))
	mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: `history.pushState(null, '', '?step=2')`, Common: Common{Observe: "none"}}))
	mustOK(t, p.Navigate(tctx(t), NavigateOptions{URL: site + "/act/cookie.html", Common: Common{Observe: "none"}}))
	if p.HoldsSecret(tctx(t)) {
		t.Fatal("still holds a secret after the page navigated away")
	}
	mustOK(t, p.Back(tctx(t), Common{Observe: "none"}))
	if !p.HoldsSecret(tctx(t)) {
		t.Fatal("back on the entry the holding document pushed, holds no secret")
	}
	mustOK(t, p.Back(tctx(t), Common{Observe: "none"}))
	if !p.HoldsSecret(tctx(t)) {
		t.Fatal("back on the entry the secret was typed in, holds no secret")
	}
}

// A targeted Eval sees the element as el.
func TestEvalBindsEl(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/el.html", `<input id="x" value="hello">`)
	p := e.open(t, site+"/act/el.html")
	for _, expr := range []string{"el.value", "return el.value", "var el2 = el; return el2.value", "let el = this; return el.value", "(n) => n.value"} {
		r := mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: expr, Locator: Locator{Target: "#x"}, Common: Common{Observe: "none"}}))
		if r.Data["value"] != "hello" {
			t.Errorf("%s = %v", expr, r.Data["value"])
		}
	}
}

// Observe reports what changed without acting, and sends no input.
func TestObserve(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/obs.html", `<button>One</button>`)
	p := e.open(t, site+"/act/obs.html")
	r := mustOK(t, p.Observe(tctx(t), ObserveOptions{}))
	if r.Snapshot == nil || !strings.Contains(r.Snapshot.Text, `button "One"`) {
		t.Fatalf("first observation: %+v", r.Snapshot)
	}
	mustOK(t, p.Eval(tctx(t), EvalOptions{Expression: `document.body.insertAdjacentHTML('beforeend','<button>Two</button>')`, Common: Common{Observe: "none"}}))
	before := p.InputsSent()
	r = mustOK(t, p.Observe(tctx(t), ObserveOptions{}))
	if r.Snapshot == nil || r.Snapshot.Mode != "diff" || !strings.Contains(r.Snapshot.Text, `button "Two"`) {
		t.Fatalf("diff: %+v", r.Snapshot)
	}
	if p.InputsSent() != before {
		t.Fatal("observe sent input")
	}
	r = mustOK(t, p.Observe(tctx(t), ObserveOptions{Common: Common{Observe: "full"}}))
	if r.Snapshot == nil || r.Snapshot.Mode == "diff" {
		t.Fatalf("full: %+v", r.Snapshot)
	}
}

// Activation modes: never refuses a hidden tab; in-window switches tabs
// only while the window has the focus, and refuses otherwise.
func TestActivationModes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serveHTML(e, "/act/act.html", `<button id="b">Go</button>`)
	front := e.open(t, site+"/act/act.html", func(o *Options) { o.Tab = "t1" })
	mustOK(t, front.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}}))

	never := e.open(t, site+"/act/act.html", func(o *Options) { o.Tab = "t2"; o.Activation = ActivateNever })
	mustFail(t, never.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}}), action.CodeTabHidden)
	old := e.open(t, site+"/act/act.html", func(o *Options) { o.Tab = "t3"; o.NoActivate = true })
	mustFail(t, old.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}}), action.CodeTabHidden)

	in := e.open(t, site+"/act/act.html", func(o *Options) { o.Tab = "t4"; o.Activation = ActivateInWindow })
	// With its window minimized no tab of it is shown: switching tabs would
	// bring the window back, so the in-window mode refuses.
	win, err := cdproto.Call(tctx(t), e.b.Conn().Browser(), browser.GetWindowForTarget, browser.GetWindowForTargetParams{TargetID: front.s.TargetID()})
	if err != nil {
		t.Fatal(err)
	}
	setState := func(st browser.WindowState) {
		if _, err := cdproto.Call(tctx(t), e.b.Conn().Browser(), browser.SetWindowBounds,
			browser.SetWindowBoundsParams{WindowID: win.WindowID, Bounds: &browser.Bounds{WindowState: st}}); err != nil {
			t.Fatal(err)
		}
	}
	setState(browser.WindowStateMinimized)
	var shown bool
	evalIso(t, front, `function(){return document.visibilityState==='visible'}`, &shown)
	if shown {
		t.Log("a minimized window still shows its tab here; the refusal is not exercised")
	} else {
		er := mustFail(t, in.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}}), action.CodeTabHidden)
		if !strings.Contains(er.Message, "not in front") {
			t.Fatalf("message = %q", er.Message)
		}
	}
	setState(browser.WindowStateNormal)
	// The window takes the focus back on its own schedule; give the front
	// tab the focus now, as a window in front has.
	if _, err := cdproto.Call(tctx(t), front.s, emulation.SetFocusEmulationEnabled, emulation.SetFocusEmulationEnabledParams{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r := mustOK(t, in.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#b"}, Common: Common{Observe: "none"}}))
	if !hasNotice(r, "tab_activated") {
		t.Fatalf("notices = %+v", r.Notices)
	}
	var hidden bool
	evalIso(t, in, `function(){return document.visibilityState==='hidden'}`, &hidden)
	if hidden {
		t.Fatal("the tab is still hidden after it was activated")
	}
}
