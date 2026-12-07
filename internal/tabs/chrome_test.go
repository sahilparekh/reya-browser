package tabs_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// browserEnv is a headless Chrome on the fixture site with a tracker.
type browserEnv struct {
	t    *testing.T
	b    *launcher.Browser
	site *testsite.Site
	m    *targets.Manager
	reg  *worlds.Registry
	tr   *tabs.Tracker
	dir  string // session folder (downloads, uploads)
}

// startBrowser launches Chrome and a tracker. setup registers dynamic
// fixture routes before the browser starts; tune adjusts the options.
func startBrowser(t *testing.T, setup func(*testsite.Site), tune func(*tabs.Options), chromeArgs ...string) *browserEnv {
	t.Helper()
	return startBrowserMode(t, false, setup, tune, chromeArgs...)
}

// startBrowserMode is startBrowser with a visible browser window when headed is set.
func startBrowserMode(t *testing.T, headed bool, setup func(*testsite.Site), tune func(*tabs.Options), chromeArgs ...string) *browserEnv {
	t.Helper()
	chrometest.Require(t)
	browserslot.Acquire(t) // at most a few browsers at once across packages
	site := testsite.Start(t)
	if setup != nil {
		setup(site)
	}
	env := &browserEnv{t: t, site: site, dir: t.TempDir()}
	lo := chrometest.Options(t, site)
	if len(chromeArgs) > 0 {
		lo.ExtraArgs = append(lo.ExtraArgs, chromeArgs...)
		lo.AllowUnsafeArgs = true // test-only flags
	}
	if headed {
		lo.Headless = false
		lctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		b, err := launcher.Launch(lctx, lo)
		cancel()
		if err != nil {
			t.Fatalf("launch Chrome: %v", err)
		}
		t.Cleanup(func() { _, _ = b.Close(context.Background(), launcher.CloseOptions{}) })
		env.b = b
	} else {
		env.b = chrometest.Launch(t, lo)
	}
	conn := env.b.Conn()
	reg, err := worlds.New(conn, worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	env.reg = reg
	t.Cleanup(reg.Close)
	env.m = targets.New(conn, targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			reg.Track(tg.Session())
		}
	}})
	t.Cleanup(env.m.Close)
	o := tabs.Options{
		Session: "itest", Worlds: reg,
		DownloadDir: filepath.Join(env.dir, "downloads"),
		Uploads:     tabs.UploadPolicy{StagingDir: filepath.Join(env.dir, "uploads")},
	}
	if tune != nil {
		tune(&o)
	}
	env.tr = tabs.New(conn, env.m, o)
	t.Cleanup(env.tr.Close)
	ctx := env.ctx(30 * time.Second)
	if err := env.m.Start(ctx); err != nil {
		t.Fatalf("targets Start: %v", err)
	}
	if err := env.tr.Start(ctx); err != nil {
		t.Fatalf("tabs Start: %v", err)
	}
	return env
}

func (env *browserEnv) ctx(d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	env.t.Cleanup(cancel)
	return ctx
}

// goTo loads url in the active tab and waits until it loaded.
func (env *browserEnv) goTo(url string) string {
	env.t.Helper()
	ctx := env.ctx(30 * time.Second)
	tab := env.tr.ActiveTab()
	tg, err := env.tr.Target(tab)
	if err != nil {
		env.t.Fatal(err)
	}
	loaded := tg.Session().Listen("Page.loadEventFired")
	defer loaded.Close()
	if err := tg.Session().Call(ctx, "Page.navigate", map[string]any{"url": url}, nil); err != nil {
		env.t.Fatalf("navigate %s: %v", url, err)
	}
	select {
	case <-loaded.C():
	case <-ctx.Done():
		env.t.Fatalf("%s did not load", url)
	}
	return tab
}

// newTab opens url in a new active tab and waits until it loaded.
func (env *browserEnv) newTab(url string) string {
	env.t.Helper()
	info, err := env.tr.Open(env.ctx(30*time.Second), "", false)
	if err != nil {
		env.t.Fatal(err)
	}
	if env.tr.ActiveTab() != info.ID {
		env.t.Fatalf("active %s, want the new tab %s", env.tr.ActiveTab(), info.ID)
	}
	env.goTo(url)
	return info.ID
}

// run calls fn in our isolated world of tab's main frame as a user
// gesture, the way a trusted click starts.
func (env *browserEnv) run(tab, fn string, args ...any) {
	env.t.Helper()
	tg, err := env.tr.Target(tab)
	if err != nil {
		env.t.Fatal(err)
	}
	if _, err := env.reg.Call(env.ctx(20*time.Second), tg.Session(), "", fn, args, worlds.CallOptions{UserGesture: true}); err != nil {
		env.t.Fatalf("script on %s: %v", tab, err)
	}
}

// click clicks the element matching sel on tab as an agent action: the
// tracker is told before, and settles after. The click runs in a task of
// its own so a dialog it opens cannot hold the call.
func (env *browserEnv) click(tab, sel string) {
	env.t.Helper()
	mk := env.tr.BeginAction(tab)
	env.run(tab, `function(sel){ const el = document.querySelector(sel); if (!el) throw new Error('no ' + sel); setTimeout(() => el.click(), 0) }`, sel)
	env.tr.Settle(env.ctx(20*time.Second), mk)
}

// clickToClose clicks an element whose click closes its own tab (a login
// popup's "continue", say) and waits for the tracker to report the tab
// closed. The page goes away right after the call that starts the click,
// and the browser may drop the session before it forwards that call's
// answer (the answer and the close travel on different channels inside
// the browser). So a detached session is accepted from that call; the
// closing itself is then asserted.
func (env *browserEnv) clickToClose(tab, sel string) {
	env.t.Helper()
	mk := env.tr.BeginAction(tab)
	tg, err := env.tr.Target(tab)
	if err != nil {
		env.t.Fatal(err)
	}
	_, err = env.reg.Call(env.ctx(20*time.Second), tg.Session(), "",
		`function(sel){ const el = document.querySelector(sel); if (!el) throw new Error('no ' + sel); setTimeout(() => el.click(), 0) }`,
		[]any{sel}, worlds.CallOptions{UserGesture: true})
	if err != nil && codeOf(err) != cdp.CodeSessionDetached {
		env.t.Fatalf("script on %s: %v", tab, err)
	}
	env.waitNotice(tabs.EventTabClosed, func(n tabs.Notice) bool { return n.Tab == tab })
	env.tr.Settle(env.ctx(20*time.Second), mk)
}

// waitText waits until the element matching sel on tab contains want,
// watching the DOM (no polling).
func (env *browserEnv) waitText(tab, sel, want string) {
	env.t.Helper()
	tg, err := env.tr.Target(tab)
	if err != nil {
		env.t.Fatal(err)
	}
	var got string
	err = env.reg.CallValue(env.ctx(20*time.Second), tg.Session(), "", `function(sel, want) {
		return new Promise((resolve) => {
			const check = () => { const e = document.querySelector(sel); const t = e ? e.textContent : ''; if (t.includes(want)) { resolve(t); return true; } return false; };
			if (check()) return;
			const mo = new MutationObserver(() => { if (check()) mo.disconnect(); });
			mo.observe(document, {subtree: true, childList: true, characterData: true, attributes: true});
		});
	}`, []any{sel, want}, &got)
	if err != nil {
		env.t.Fatalf("waiting for %q in %s on %s: %v", want, sel, tab, err)
	}
}

// waitFor waits until cond holds for the tracker.
func (env *browserEnv) waitFor(what string, cond func() bool) {
	env.t.Helper()
	ctx := env.ctx(20 * time.Second)
	for {
		ch := env.tr.Changed()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-ctx.Done():
			env.t.Fatalf("timed out waiting for %s; tabs %+v; notices %+v", what, env.tr.List(), env.tr.NoticesSince(0))
		}
	}
}

// waitNotice waits for a notice of typ that satisfies match (nil: any),
// among all notices so far.
func (env *browserEnv) waitNotice(typ string, match func(tabs.Notice) bool) tabs.Notice {
	env.t.Helper()
	var found tabs.Notice
	env.waitFor("a "+typ+" notice", func() bool {
		for _, n := range env.tr.NoticesSince(0) {
			if n.Type == typ && (match == nil || match(n)) {
				found = n
				return true
			}
		}
		return false
	})
	return found
}

func codeOf(err error) action.Code { return action.CodeOf(err) }

func hasNotice(ns []tabs.Notice, typ string) bool {
	for _, n := range ns {
		if n.Type == typ {
			return true
		}
	}
	return false
}

func TestChromeFirstTabAndNewTab(t *testing.T) {
	env := startBrowser(t, nil, nil)
	l := env.tr.List()
	if len(l.Tabs) != 1 || l.Tabs[0].ID != "t1" || l.Active != "t1" || l.Tabs[0].Opener != nil || !l.Tabs[0].Active {
		t.Fatalf("first list = %+v", l)
	}
	t2 := env.newTab("https://app.test/tabs/page.html")
	t3 := env.newTab("https://app.test/tabs/dashboard.html")
	if t2 != "t2" || t3 != "t3" {
		t.Fatalf("ids %s %s", t2, t3)
	}
	ctx := env.ctx(20 * time.Second)
	if err := env.tr.Switch(ctx, "t2"); err != nil {
		t.Fatal(err)
	}
	if err := env.tr.Switch(ctx, "t3"); err != nil {
		t.Fatal(err)
	}
	if err := env.tr.CloseTab(ctx, "t3", false); err != nil {
		t.Fatal(err)
	}
	if a := env.tr.ActiveTab(); a != "t2" {
		t.Errorf("after closing t3 the active tab is %s, want t2", a)
	}
	n := env.waitNotice(tabs.EventTabClosed, func(n tabs.Notice) bool { return n.Tab == "t3" })
	if n.Data["by"] != "agent" || n.Data["returned_to"] != "t2" {
		t.Errorf("close notice %+v", n)
	}
	if _, err := env.tr.Tab("t3"); codeOf(err) != targets.CodeTabClosed {
		t.Errorf("closed tab: %v", err)
	}
	if err := env.tr.Switch(ctx, "t9"); codeOf(err) != tabs.CodeTabNotFound {
		t.Errorf("unknown tab: %v", err)
	}
	// Closing every tab leaves a fresh blank one.
	for _, id := range []string{"t1", "t2"} {
		if err := env.tr.CloseTab(ctx, id, false); err != nil {
			t.Fatal(err)
		}
	}
	env.waitFor("a new blank tab", func() bool { l := env.tr.List(); return len(l.Tabs) == 1 && l.Active == "t4" })
}

func TestChromePopupOAuthRoundTrip(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/login.html")
	env.tr.TakeNotices()
	env.click(t1, "#signin")
	// The popup is followed in the same settle.
	ns := env.tr.TakeNotices()
	if a := env.tr.ActiveTab(); a != "t2" {
		t.Fatalf("active %s after the click, want t2; notices %+v", a, ns)
	}
	if len(ns) == 0 || ns[0].Type != tabs.EventTabOpened || ns[0].Data["followed"] != true || ns[0].Data["opener"] != "t1" {
		t.Fatalf("notices after the click: %+v", ns)
	}
	if !strings.Contains(ns[0].Text, "you are now on t2") || !strings.Contains(ns[0].Text, "idp.test") {
		t.Errorf("notice text %q", ns[0].Text)
	}
	info, _ := env.tr.Tab("t2")
	if info.Kind != tabs.KindPopup || info.Origin != tabs.OriginPage {
		t.Errorf("popup info %+v", info)
	}
	// A ref from t1 is refused now.
	if err := env.tr.CheckRef("@e4", "t1"); codeOf(err) != tabs.CodeTabSwitched {
		t.Errorf("CheckRef = %v", err)
	}
	env.waitText("t2", "#what", "ana@idp.test")
	env.click("t2", "#allow")
	// The popup posts to its opener and closes itself.
	env.waitFor("the return to t1", func() bool { return env.tr.ActiveTab() == "t1" })
	n := env.waitNotice(tabs.EventTabClosed, func(n tabs.Notice) bool { return n.Tab == "t2" })
	if n.Data["returned_to"] != "t1" || n.Data["by"] != "page" || !strings.Contains(n.Text, "back on t1") {
		t.Errorf("close notice %+v", n)
	}
	env.waitText("t1", "#status", "Signed in as ana@idp.test")
	if err := env.tr.CheckRef("@e4", "t1"); err != nil {
		t.Errorf("CheckRef after the return: %v", err)
	}
}

func TestChromeOpenerNavigationIsAwaited(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/login.html?mode=opener-nav")
	env.click(t1, "#signin")
	env.waitText("t2", "#what", "ana@idp.test")
	env.click("t2", "#allow")
	n := env.waitNotice(tabs.EventTabClosed, func(n tabs.Notice) bool { return n.Tab == "t2" })
	if u, _ := n.Data["opener_url"].(string); !strings.Contains(u, "/tabs/dashboard.html") {
		t.Errorf("opener_url %q, want the dashboard the popup sent it to", u)
	}
	if env.tr.ActiveTab() != "t1" {
		t.Errorf("active %s", env.tr.ActiveTab())
	}
}

func TestChromeSelfClosingPopupIsOneNotice(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/login.html?auto=1")
	env.tr.TakeNotices()
	env.click(t1, "#signin")
	env.waitFor("the popup to come and go", func() bool {
		for _, n := range env.tr.NoticesSince(0) {
			if n.Type == tabs.EventTabClosed && n.Tab == "t2" {
				return true
			}
		}
		return false
	})
	if a := env.tr.ActiveTab(); a != "t1" {
		t.Errorf("active %s", a)
	}
	ns := env.tr.TakeNotices()
	var tabNotices []tabs.Notice
	for _, n := range ns {
		if n.Tab == "t2" {
			tabNotices = append(tabNotices, n)
		}
	}
	if len(tabNotices) != 1 || tabNotices[0].Data["opened_and_closed"] != true {
		t.Errorf("want one compacted notice about t2, got %+v", tabNotices)
	}
	env.waitText(t1, "#status", "Signed in as ana@idp.test")
}

func TestChromeNestedPopupsUnwind(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/login.html?mode=nested")
	env.click(t1, "#signin")
	env.waitText("t2", "#what", "ana@idp.test")
	env.click("t2", "#allow")
	if a := env.tr.ActiveTab(); a != "t3" {
		t.Fatalf("active %s, want the second popup t3", a)
	}
	env.click("t3", "#confirm")
	env.waitFor("the return to t2", func() bool { return env.tr.ActiveTab() == "t2" })
	env.waitText("t2", "#what", "Second step done")
	env.click("t2", "#allow")
	env.waitFor("the return to t1", func() bool { return env.tr.ActiveTab() == "t1" })
	env.waitText(t1, "#status", "Signed in as ana@idp.test")
}

func TestChromeTwoPopupsAreListedNotFollowed(t *testing.T) {
	// Chrome's popup blocker lets one click open one popup; a site that
	// opens two needs the blocker off (the session's allow-popups option).
	env := startBrowser(t, nil, nil, "--disable-popup-blocking")
	t1 := env.goTo("https://app.test/tabs/login.html?mode=two")
	env.tr.TakeNotices()
	env.click(t1, "#signin")
	env.waitFor("two popups", func() bool { return len(env.tr.List().Tabs) == 3 })
	env.waitFor("the burst notice", func() bool {
		for _, n := range env.tr.NoticesSince(0) {
			if _, ok := n.Data["burst"]; ok {
				return true
			}
		}
		return false
	})
	if a := env.tr.ActiveTab(); a != t1 {
		t.Errorf("active %s, want %s", a, t1)
	}
	ns := env.tr.TakeNotices()
	opened := 0
	for _, n := range ns {
		if n.Type == tabs.EventTabOpened {
			opened++
			if !strings.Contains(n.Text, "t2") || !strings.Contains(n.Text, "t3") {
				t.Errorf("burst text %q", n.Text)
			}
		}
	}
	if opened != 1 {
		t.Errorf("want one notice listing both tabs, got %+v", ns)
	}
}

func TestChromeFollowOffAndBackgroundTabs(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/login.html")
	if _, err := env.tr.HandleTabs(env.ctx(5*time.Second), tabs.TabsRequest{Action: "follow", Follow: "off"}); err != nil {
		t.Fatal(err)
	}
	env.click(t1, "#signin")
	env.waitFor("the popup", func() bool { return len(env.tr.List().Tabs) == 2 })
	if a := env.tr.ActiveTab(); a != t1 {
		t.Errorf("follow off: active %s", a)
	}
	n := env.waitNotice(tabs.EventTabOpened, func(n tabs.Notice) bool { return n.Tab == "t2" })
	if n.Data["followed"] != false || !strings.Contains(n.Text, "not followed") {
		t.Errorf("notice %+v", n)
	}
	if err := env.tr.SetFollow("on"); err != nil {
		t.Fatal(err)
	}
	// A page in a tab the agent is not on opens a popup: not followed.
	env.run("t2", `function(){ document.body.insertAdjacentHTML('beforeend', '<a id=x target=_blank href=/tabs/page.html?bg=1>x</a>'); document.getElementById('x').click() }`)
	env.waitFor("the background popup", func() bool { return len(env.tr.List().Tabs) == 3 })
	if a := env.tr.ActiveTab(); a != t1 {
		t.Errorf("a background tab's popup moved the agent to %s", a)
	}
}

func TestChromeBlankLinkAndFramePopupAreFollowed(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/login.html")
	env.click(t1, "#blank")
	if a := env.tr.ActiveTab(); a != "t2" {
		t.Fatalf("a target=_blank rel=noopener link: active %s; notices %+v", a, env.tr.NoticesSince(0))
	}
	n := env.waitNotice(tabs.EventTabOpened, func(n tabs.Notice) bool { return n.Tab == "t2" })
	// The browser names the opener even of a noopener tab: no guessing.
	if n.Data["opener"] != t1 || n.Data["opener_inferred"] != nil {
		t.Errorf("noopener tab notice %+v", n)
	}
	if err := env.tr.CloseTab(env.ctx(10*time.Second), "t2", false); err != nil {
		t.Fatal(err)
	}
	if a := env.tr.ActiveTab(); a != t1 {
		t.Fatalf("after close: %s", a)
	}
	// A popup opened by a cross-site frame inside t1 belongs to t1.
	var frame *targets.Target
	env.waitFor("the ad frame", func() bool {
		for _, i := range env.m.Targets() {
			if i.Type == "iframe" && strings.Contains(i.URL, "evil.test") {
				frame = env.m.Target(i.TargetID)
				return frame != nil
			}
		}
		return false
	})
	<-frame.Ready()
	mk := env.tr.BeginAction(t1)
	if _, err := env.reg.Call(env.ctx(20*time.Second), frame.Session(), "", `function(){ document.getElementById('ad').click() }`, nil,
		worlds.CallOptions{UserGesture: true}); err != nil {
		t.Fatal(err)
	}
	env.tr.Settle(env.ctx(20*time.Second), mk)
	env.waitFor("the ad's popup", func() bool { return len(env.tr.List().Tabs) == 2 })
	info, err := env.tr.Tab("t3")
	if err != nil || info.Opener == nil || *info.Opener != t1 {
		t.Fatalf("ad popup %+v %v", info, err)
	}
	if a := env.tr.ActiveTab(); a != "t3" {
		t.Errorf("the ad popup was not followed: active %s", a)
	}
}

func TestChromePopupWithoutGestureIsBlocked(t *testing.T) {
	env := startBrowser(t, nil, func(o *tabs.Options) { o.BlockedAfter = 500 * time.Millisecond })
	t1 := env.goTo("https://app.test/tabs/page.html")
	tg, _ := env.tr.Target(t1)
	if _, err := env.reg.Call(env.ctx(10*time.Second), tg.Session(), "", `function(){ window.open('/tabs/page.html?late=1', 'late', 'width=300,height=300') }`, nil, worlds.CallOptions{}); err != nil {
		t.Fatal(err)
	}
	// Chrome may or may not report a blocked window.open; record which.
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		ch := env.tr.Changed()
		if hasNotice(env.tr.NoticesSince(0), tabs.EventPopupBlocked) {
			t.Log("Chrome reported the blocked popup; popup.blocked was emitted")
			break
		}
		select {
		case <-ch:
			continue
		case <-timer.C:
			t.Log("Chrome did not report the blocked popup (no Page.windowOpen)")
		}
		break
	}
	if l := env.tr.List(); len(l.Tabs) != 1 {
		t.Errorf("a blocked popup made a tab: %+v", l)
	}
}

func TestChromeDialogs(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/dialogs.html")
	ctx := env.ctx(30 * time.Second)

	// alert: accepted by policy.
	env.click(t1, "#alert")
	env.waitText(t1, "#out", "alerted")
	n := env.waitNotice(tabs.EventDialogAuto, nil)
	if n.Data["type"] != "alert" || n.Data["message"] != "Hello there" {
		t.Errorf("auto notice %+v", n)
	}

	// confirm: waits for the agent, and blocks only that tab.
	env.click(t1, "#confirm")
	env.waitNotice(tabs.EventDialogOpened, nil)
	if err := env.tr.Blocked(t1); codeOf(err) != tabs.CodeDialogPending {
		t.Fatalf("Blocked = %v", err)
	}
	ds := env.tr.Dialogs()
	if len(ds) != 1 || ds[0].ID != "j1" || ds[0].Type != "confirm" || ds[0].Message != "Delete invoice #42?" || ds[0].Tab != t1 {
		t.Fatalf("dialogs %+v", ds)
	}
	if l := env.tr.List(); l.Tabs[0].Dialog != "j1" {
		t.Errorf("tab list does not show the dialog: %+v", l)
	}
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogChoose, Account: "0"}); codeOf(err) != tabs.CodeDialogKindMismatch {
		t.Errorf("choose on a confirm: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogAccept}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#out", "confirmed")
	if err := env.tr.Blocked(t1); err != nil {
		t.Errorf("still blocked: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogAccept}); codeOf(err) != tabs.CodeNoDialog {
		t.Errorf("second accept: %v", err)
	}

	// prompt with text; a secret placeholder is refused without a resolver.
	env.click(t1, "#prompt")
	env.waitNotice(tabs.EventDialogOpened, func(n tabs.Notice) bool { return n.Data["type"] == "prompt" })
	secret := "<secret>X</secret>"
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogAccept, Text: &secret}); codeOf(err) != tabs.CodeSecretRefused {
		t.Errorf("secret text: %v", err)
	}
	name := "Ana"
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogAccept, Text: &name}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#out", "name:Ana")

	// dismiss
	env.click(t1, "#confirm")
	env.waitNotice(tabs.EventDialogOpened, func(n tabs.Notice) bool { return n.Data["id"] == "j3" })
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogDismiss, ID: "j3"}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#out", "cancelled")
	env.assertCleanAudit()
}

func TestChromeDialogAskTimeoutAndBeforeUnload(t *testing.T) {
	env := startBrowser(t, nil, func(o *tabs.Options) { o.Dialogs.AskTimeout = time.Second })
	t1 := env.goTo("https://app.test/tabs/dialogs.html?unload=1")
	env.click(t1, "#confirm")
	env.waitNotice(tabs.EventDialogTimedOut, nil)
	env.waitText(t1, "#out", "cancelled")

	// The page has a beforeunload handler and was interacted with; leaving
	// is accepted by policy.
	env.goTo("https://app.test/tabs/page.html")
	n := env.waitNotice(tabs.EventDialogAuto, func(n tabs.Notice) bool { return n.Data["type"] == "beforeunload" })
	if n.Data["action"] != "accept" {
		t.Errorf("beforeunload notice %+v", n)
	}
	// Closing with run_beforeunload runs the handler; it is accepted too.
	env.click(t1, "#opener") // gives the page an interaction
	t2 := env.tr.ActiveTab()
	env.goTo("https://app.test/tabs/dialogs.html?unload=1")
	env.click(t2, "#alert")
	if err := env.tr.CloseTab(env.ctx(20*time.Second), t2, true); err != nil {
		t.Fatalf("close with beforeunload: %v", err)
	}
}

func TestChromeDialogInBackgroundTab(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/dialogs.html")
	t2 := env.newTab("https://app.test/tabs/dialogs.html")
	env.run(t1, `function(){ setTimeout(() => document.getElementById('confirm').click(), 0) }`)
	n := env.waitNotice(tabs.EventDialogOpened, nil)
	if n.Tab != t1 {
		t.Errorf("dialog notice tagged %s, want %s", n.Tab, t1)
	}
	if err := env.tr.Blocked(t2); err != nil {
		t.Errorf("t2 blocked by t1's dialog: %v", err)
	}
	env.click(t2, "#alert")
	env.waitText(t2, "#out", "alerted")
}

func TestChromeUploads(t *testing.T) {
	env := startBrowser(t, nil, nil)
	root := filepath.Join(env.dir, "uploads")
	ctx := env.ctx(30 * time.Second)
	t1 := env.goTo("https://app.test/tabs/upload.html")
	a := writeFile(t, root, "a.txt", "hello")
	b := writeFile(t, root, "b.txt", "world!")

	// Straight into a file input.
	res, err := env.tr.Upload(ctx, tabs.UploadRequest{Selector: "#single", Paths: []string{a}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Via != "input" || len(res.Uploaded) != 1 {
		t.Errorf("result %+v", res)
	}
	env.waitText(t1, "#out", "single:a.txt/5")

	// Two files into a single input.
	if _, err := env.tr.Upload(ctx, tabs.UploadRequest{Selector: "#single", Paths: []string{a, b}}); codeOf(err) != tabs.CodeUploadTooMany {
		t.Errorf("two files into a single input: %v", err)
	}

	// Through a styled button that opens the chooser of a hidden input.
	res, err = env.tr.Upload(ctx, tabs.UploadRequest{Selector: "#styled", Paths: []string{a, b}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Via != "chooser" {
		t.Errorf("via %s", res.Via)
	}
	env.waitText(t1, "#out", "hidden:a.txt/5,b.txt/6")

	// Inline content is staged first.
	if _, err := env.tr.Upload(ctx, tabs.UploadRequest{Selector: "#multi", Files: []tabs.InlineFile{{Name: "../c.txt", Content: []byte("abc")}}}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#out", "multi:c.txt/3")

	// A path outside the roots is refused before anything reaches the page.
	before := env.b.Conn().Audit().Sent("DOM.setFileInputFiles")
	outside := writeFile(t, t.TempDir(), "secret.txt", "x")
	for _, p := range []string{outside, "relative.txt", root, filepath.Join(root, "missing.txt")} {
		if _, err := env.tr.Upload(ctx, tabs.UploadRequest{Selector: "#single", Paths: []string{p}}); err == nil {
			t.Errorf("%s was uploaded", p)
		}
	}
	if after := env.b.Conn().Audit().Sent("DOM.setFileInputFiles"); after != before {
		t.Errorf("refused uploads reached the browser: %d → %d", before, after)
	}

	// A chooser the page opened on its own is held, then answered.
	env.click(t1, "#styled")
	n := env.waitNotice(tabs.EventChooserOpened, nil)
	id, _ := n.Data["id"].(string)
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogAccept, ID: id, Paths: []string{b}}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#out", "hidden:b.txt/6")

	// The File System Access picker cannot be filled.
	if _, err := env.tr.Upload(ctx, tabs.UploadRequest{Selector: "#picker", Paths: []string{a}}); codeOf(err) != tabs.CodeUploadUnsupportedPicker {
		t.Errorf("the File System Access picker: %v", err)
	}
	env.assertCleanAudit()
}

func TestChromeUploadInPopup(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/page.html")
	env.run(t1, `function(){ window.open('/tabs/upload.html', 'up', 'width=400,height=400') }`)
	env.waitFor("the popup", func() bool { return len(env.tr.List().Tabs) == 2 })
	if a := env.tr.ActiveTab(); a != "t2" {
		t.Fatalf("active %s", a)
	}
	env.waitText("t2", "#styled", "Select files")
	f := writeFile(t, filepath.Join(env.dir, "uploads"), "p.txt", "pop")
	if _, err := env.tr.Upload(env.ctx(20*time.Second), tabs.UploadRequest{Selector: "#styled", Paths: []string{f}}); err != nil {
		t.Fatal(err)
	}
	env.waitText("t2", "#out", "hidden:p.txt/3")
}

func TestChromeDownloads(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	env := startBrowser(t, func(s *testsite.Site) {
		csv := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/csv")
			w.Header().Set("Content-Disposition", `attachment; filename="report.csv"`)
			fmt.Fprint(w, "a,b\n1,2\n")
		}
		s.HandleFunc("app.test", "/tabs/files/report.csv", csv)
		s.HandleFunc("app.test", "/tabs/files/sneaky", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="../../.bashrc"`)
			fmt.Fprint(w, "echo hi\n")
		})
		s.HandleFunc("app.test", "/tabs/files/big.bin", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="big.bin"`)
			w.Header().Set("Content-Length", "10000000")
			w.Write(make([]byte, 64<<10))
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
	}, nil)
	ctx := env.ctx(40 * time.Second)
	dir := filepath.Join(env.dir, "downloads")
	t1 := env.goTo("https://app.test/tabs/download.html")

	env.click(t1, "#report")
	ds, err := env.tr.WaitDownloads(ctx, "", 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Path != filepath.Join(evalDir(t, dir), "report.csv") || ds[0].State != tabs.DownloadCompleted || ds[0].Tab != t1 {
		t.Fatalf("first download %+v", ds)
	}
	assertFile(t, ds[0].Path, "a,b\n1,2\n")

	env.click(t1, "#report")
	ds, err = env.tr.WaitDownloads(ctx, "", 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || filepath.Base(ds[0].Path) != "report (1).csv" {
		t.Fatalf("second download %+v", ds)
	}
	n := env.waitNotice(tabs.EventDownloadDone, func(n tabs.Notice) bool { return n.Data["id"] == ds[0].ID })
	if !strings.Contains(n.Text, "report (1).csv") {
		t.Errorf("notice %q", n.Text)
	}

	// A traversal name lands as a plain visible file in the folder.
	env.click(t1, "#sneaky")
	ds, err = env.tr.WaitDownloads(ctx, "", 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || filepath.Dir(ds[0].Path) != evalDir(t, dir) || strings.HasPrefix(filepath.Base(ds[0].Path), ".") {
		t.Fatalf("sneaky download %+v", ds)
	}

	// A finished download is handed out by the next wait at once.
	env.click(t1, "#report")
	env.waitNotice(tabs.EventDownloadDone, func(n tabs.Notice) bool { return n.Data["name"] == "report (2).csv" })
	ds, err = env.tr.WaitDownloads(ctx, "", time.Second)
	if err != nil || len(ds) != 1 {
		t.Fatalf("claim of a finished download: %+v %v", ds, err)
	}
	if _, err := env.tr.WaitDownloads(ctx, "", 200*time.Millisecond); codeOf(err) != tabs.CodeDownloadTimeout {
		t.Errorf("nothing new: %v", err)
	}

	// A slow download is canceled and its partial file removed.
	env.click(t1, "#big")
	var big tabs.Download
	env.waitFor("the big download", func() bool {
		for _, d := range env.tr.Downloads() {
			if d.Name == "big.bin" {
				big = d
				return true
			}
		}
		return false
	})
	if err := env.tr.CancelDownload(ctx, big.ID); err != nil {
		t.Fatal(err)
	}
	ds, err = env.tr.WaitDownloads(ctx, big.ID, 20*time.Second)
	if err != nil || ds[0].State != tabs.DownloadCanceled {
		t.Fatalf("canceled: %+v %v", ds, err)
	}
	entries := listDir(t, dir)
	for _, e := range entries {
		if strings.Contains(e, "big") || strings.HasSuffix(e, ".crdownload") || len(e) == 36 {
			t.Errorf("left behind: %s (all: %v)", e, entries)
		}
	}
	if _, err := env.tr.GetDownload("dl99"); codeOf(err) != tabs.CodeDownloadNotFound {
		t.Errorf("unknown download: %v", err)
	}
}

func TestChromeDownloadFromShortLivedTab(t *testing.T) {
	env := startBrowser(t, func(s *testsite.Site) {
		s.HandleFunc("app.test", "/tabs/files/report.csv", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Disposition", `attachment; filename="report.csv"`)
			fmt.Fprint(w, "x\n")
		})
	}, nil)
	t1 := env.goTo("https://app.test/tabs/download.html")
	env.tr.TakeNotices()
	env.click(t1, "#intab")
	if _, err := env.tr.WaitDownloads(env.ctx(20*time.Second), "", 20*time.Second); err != nil {
		t.Fatal(err)
	}
	// The browser's own first tab is sometimes listed beside the agent's; it is the user's and
	// does not count. What must be gone is the tab the page opened.
	env.waitFor("the agent back on t1", func() bool {
		if env.tr.ActiveTab() != t1 {
			return false
		}
		for _, tab := range env.tr.List().Tabs {
			if tab.ID != t1 && fmt.Sprint(tab.Origin) != "user" {
				return false
			}
		}
		return true
	})
	env.waitNotice(tabs.EventTabClosed, func(n tabs.Notice) bool { return n.Tab != t1 })
	ds := env.tr.Downloads()
	if len(ds) != 1 || ds[0].Tab == "" || ds[0].Tab == t1 || ds[0].State != tabs.DownloadCompleted {
		t.Fatalf("downloads %+v", ds)
	}
	// The tab that opened and closed again is one notice for the agent.
	var about []tabs.Notice
	for _, n := range env.tr.TakeNotices() {
		if n.Tab == ds[0].Tab && (n.Type == tabs.EventTabOpened || n.Type == tabs.EventTabClosed) {
			about = append(about, n)
		}
	}
	if len(about) != 1 || about[0].Type != tabs.EventTabClosed || about[0].Data["opened_and_closed"] != true ||
		!strings.Contains(about[0].Text, "started download "+ds[0].ID) {
		t.Errorf("notices about %s: %+v", ds[0].Tab, about)
	}
}

// Two sessions on two browsers: each one's downloads land in its own
// folder, and each tracker lists only its own.
func TestChromeDownloadsStayInTheirSession(t *testing.T) {
	setup := func(s *testsite.Site) {
		s.HandleFunc("app.test", "/tabs/files/report.csv", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Disposition", `attachment; filename="report.csv"`)
			fmt.Fprint(w, r.URL.Query().Get("who"))
		})
	}
	if browserslot.Slots() < 2 {
		t.Skip("needs two browsers at once; fewer test browser slots are configured")
	}
	a := startBrowser(t, setup, nil)
	b := startBrowser(t, setup, nil)
	for _, e := range []struct {
		env *browserEnv
		who string
	}{{a, "first"}, {b, "second"}} {
		t1 := e.env.goTo("https://app.test/tabs/page.html")
		e.env.run(t1, `function(who){ const a = document.createElement('a'); a.href = '/tabs/files/report.csv?who=' + who; document.body.append(a); a.click() }`, e.who)
	}
	for _, e := range []struct {
		env *browserEnv
		who string
	}{{a, "first"}, {b, "second"}} {
		ds, err := e.env.tr.WaitDownloads(e.env.ctx(20*time.Second), "", 20*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		dir := evalDir(t, filepath.Join(e.env.dir, "downloads"))
		if len(ds) != 1 || filepath.Dir(ds[0].Path) != dir {
			t.Fatalf("%s session: downloads %+v (folder %s)", e.who, ds, dir)
		}
		assertFile(t, ds[0].Path, e.who)
		if names := listDir(t, dir); len(names) != 1 {
			t.Errorf("%s session folder holds %v", e.who, names)
		}
		if n := len(e.env.tr.Downloads()); n != 1 {
			t.Errorf("%s session lists %d downloads", e.who, n)
		}
	}
}

func TestChromeNoBannedCalls(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/login.html?auto=1")
	env.click(t1, "#signin")
	env.waitText(t1, "#status", "Signed in as")
	env.assertCleanAudit()
}

// assertCleanAudit checks that every CDP call so far passed the stealth
// policy plainly: nothing refused, and nothing that needed a grant (such as
// the page's main world).
func (env *browserEnv) assertCleanAudit() {
	env.t.Helper()
	for _, c := range env.b.Conn().Audit().Counts() {
		if c.Verdict == cdp.VerdictDenied || c.Verdict == cdp.VerdictWarned || c.Verdict == cdp.VerdictGranted {
			env.t.Errorf("%s was %s %d times", c.Method, c.Verdict, c.Count)
		}
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != want {
		t.Errorf("%s holds %q, want %q", path, b, want)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o111 != 0 {
		t.Errorf("%s is executable: %v", path, fi.Mode())
	}
}

func evalDir(t *testing.T, dir string) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// Tab titles follow the page: a long title from the document, and a
// title the page sets later.
func TestChromeTabTitles(t *testing.T) {
	env := startBrowser(t, nil, nil)
	t1 := env.goTo("https://app.test/tabs/title.html")
	want := "Quarterly report for the north-east region"
	env.waitFor("the long title", func() bool { i, _ := env.tr.Tab(t1); return strings.HasPrefix(i.Title, want) })
	env.run(t1, `function(){ document.getElementById('rename').click() }`)
	// No page event says the title changed: the tab list asks the browser.
	res, err := env.tr.HandleTabs(env.ctx(10*time.Second), tabs.TabsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Tabs[0].Title != "Renamed by the page" {
		t.Errorf("after the page renamed itself: %+v", res.Tabs)
	}
	t2 := env.newTab("https://app.test/tabs/title.html")
	env.waitFor("the second tab's title", func() bool { i, _ := env.tr.Tab(t2); return strings.HasPrefix(i.Title, want) })
}
