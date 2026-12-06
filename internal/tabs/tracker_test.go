package tabs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// fakeEnv is a tracker on a scripted fake browser.
type fakeEnv struct {
	t    *testing.T
	fake *cdptest.Browser
	conn *cdp.Conn
	m    *targets.Manager
	tr   *Tracker
	n    atomic.Int32
}

func ctxT(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// startFake starts a tracker whose browser opens tabs on Target.createTarget
// and answers every other call with {}. The first tab is t1.
func startFake(t *testing.T, tune func(*Options)) *fakeEnv {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{})
	env := &fakeEnv{t: t, fake: fake, conn: conn}
	fake.Handle("Target.createTarget", func(r cdptest.Request) (any, error) {
		id := target.ID(fmt.Sprintf("NEW%d", env.n.Add(1)))
		env.emitPage(id, nil)
		return map[string]any{"targetId": id}, nil
	})
	env.m = targets.New(conn, targets.Options{})
	t.Cleanup(env.m.Close)
	o := Options{SettleWindow: 30 * time.Millisecond, ReturnWait: 200 * time.Millisecond, PopupLoadWait: 300 * time.Millisecond,
		BlockedAfter: 200 * time.Millisecond, ChooserWait: 300 * time.Millisecond}
	if tune != nil {
		tune(&o)
	}
	env.tr = New(conn, env.m, o)
	t.Cleanup(env.tr.Close)
	ctx := ctxT(t, 10*time.Second)
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := env.tr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if a := env.tr.ActiveTab(); a != "t1" {
		t.Fatalf("first tab %q", a)
	}
	return env
}

// emitPage makes the fake report a new paused page target with info
// fields from extra.
func (env *fakeEnv) emitPage(id target.ID, extra map[string]any) {
	info := map[string]any{"targetId": id, "type": "page", "title": "", "url": "about:blank", "attached": true, "canAccessOpener": false}
	for k, v := range extra {
		info[k] = v
	}
	if err := env.fake.Emit("", "Target.targetCreated", map[string]any{"targetInfo": info}); err != nil {
		env.t.Fatal(err)
	}
	if err := env.fake.Emit("", "Target.attachedToTarget", map[string]any{
		"sessionId": "S-" + string(id), "targetInfo": info, "waitingForDebugger": true,
	}); err != nil {
		env.t.Fatal(err)
	}
}

// page opens a page target and waits until it is a tab; it returns the tab id.
func (env *fakeEnv) page(id string, extra map[string]any) string {
	env.t.Helper()
	env.emitPage(target.ID(id), extra)
	var tab string
	env.waitFor("tab for "+id, func() bool { tab = env.tr.TabOf(target.ID(id)); return tab != "" })
	return tab
}

func (env *fakeEnv) destroy(id string) {
	env.t.Helper()
	if err := env.fake.Emit("", "Target.targetDestroyed", map[string]any{"targetId": id}); err != nil {
		env.t.Fatal(err)
	}
	_ = env.fake.Emit("", "Target.detachedFromTarget", map[string]any{"sessionId": "S-" + id, "targetId": id})
}

func (env *fakeEnv) emitOn(id, method string, params any) {
	env.t.Helper()
	if err := env.fake.Emit(target.SessionID("S-"+id), method, params); err != nil {
		env.t.Fatal(err)
	}
}

func (env *fakeEnv) waitFor(what string, cond func() bool) {
	env.t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		ch := env.tr.Changed()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			env.t.Fatalf("timed out waiting for %s; tabs %+v; notices %+v", what, env.tr.List(), env.tr.NoticesSince(0))
		}
	}
}

func (env *fakeEnv) waitNotice(typ string, match func(Notice) bool) Notice {
	env.t.Helper()
	var found Notice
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

// request waits for a call of method on session id ("" = browser).
func (env *fakeEnv) request(method, id string) cdptest.Request {
	env.t.Helper()
	sid := ""
	if id != "" {
		sid = "S-" + id
	}
	r, err := env.fake.WaitRequest(ctxT(env.t, 5*time.Second), func(r cdptest.Request) bool { return r.Method == method && r.SessionID == sid })
	if err != nil {
		env.t.Fatalf("no %s on %q: %v", method, id, err)
	}
	return r
}

// navigate reports a committed main-frame navigation of page id to u.
func (env *fakeEnv) navigate(id, u string) {
	env.t.Helper()
	env.emitOn(id, "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": id, "loaderId": "L-" + u, "url": u,
		"domainAndRegistry": "", "securityOrigin": originOf(u), "mimeType": "text/html", "secureContextType": "Secure",
		"crossOriginIsolatedContextType": "NotIsolated", "gatedAPIFeatures": []any{}}, "type": "Navigation"})
	tab := env.tr.TabOf(target.ID(id))
	env.waitFor("the navigation to "+u, func() bool { i, _ := env.tr.Tab(tab); return i.URL == u })
}

func (env *fakeEnv) firstTarget() string { return string(env.tr.tabs["t1"].target) }

func code(err error) action.Code { return action.CodeOf(err) }

func TestTabIDsAreNeverReused(t *testing.T) {
	env := startFake(t, nil)
	for i := 2; i <= 5; i++ {
		id := fmt.Sprintf("P%d", i)
		if tab := env.page(id, nil); tab != fmt.Sprintf("t%d", i) {
			t.Fatalf("tab %s for %s", tab, id)
		}
		env.destroy(id)
		env.waitFor(id+" closed", func() bool { _, err := env.tr.Tab(fmt.Sprintf("t%d", i)); return err != nil })
	}
	if tab := env.page("P6", nil); tab != "t6" {
		t.Fatalf("next id %s", tab)
	}
	if _, err := env.tr.Tab("t3"); code(err) != targets.CodeTabClosed {
		t.Errorf("closed tab: %v", err)
	}
	if _, err := env.tr.Tab("t42"); code(err) != CodeTabNotFound {
		t.Errorf("unknown tab: %v", err)
	}
	// Non-page targets are never tabs.
	_ = env.fake.Emit("", "Target.attachedToTarget", map[string]any{"sessionId": "S-W",
		"targetInfo": map[string]any{"targetId": "W", "type": "service_worker", "url": "https://app.test/sw.js", "attached": true}, "waitingForDebugger": true})
	if tab := env.page("P7", nil); tab != "t7" {
		t.Errorf("a worker took a tab id: next is %s", tab)
	}
}

func TestOpenFocusesNothing(t *testing.T) {
	env := startFake(t, nil)
	info, err := env.tr.Open(ctxT(t, 5*time.Second), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "t2" || env.tr.ActiveTab() != "t2" || info.Origin != OriginAgent {
		t.Fatalf("open %+v active %s", info, env.tr.ActiveTab())
	}
	for _, r := range env.fake.Requests() {
		if r.Method == "Target.createTarget" && !strings.Contains(string(r.Params), `"focus":false`) {
			t.Errorf("createTarget without focus:false: %s", r.Params)
		}
	}
	bg, err := env.tr.Open(ctxT(t, 5*time.Second), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if env.tr.ActiveTab() != "t2" || bg.Active {
		t.Errorf("a background tab became active: %s", env.tr.ActiveTab())
	}
	if hasType(env.tr.TakeNotices(), EventTabOpened) {
		t.Error("tabs the agent opened are reported back to it")
	}
}

func hasType(ns []Notice, typ string) bool {
	for _, n := range ns {
		if n.Type == typ {
			return true
		}
	}
	return false
}

func TestPopupIsFollowedAndClosingReturns(t *testing.T) {
	env := startFake(t, nil)
	opener := env.firstTarget()
	env.tr.TakeNotices()
	tab := env.page("POP", map[string]any{"openerId": opener})
	if tab != "t2" || env.tr.ActiveTab() != "t2" {
		t.Fatalf("popup %s, active %s", tab, env.tr.ActiveTab())
	}
	env.waitNotice(EventTabOpened, nil)
	if err := env.tr.CheckRef("@e3", "t1"); code(err) != CodeTabSwitched {
		t.Errorf("CheckRef: %v", err)
	}
	ns := env.tr.TakeNotices()
	if len(ns) != 1 || ns[0].Data["followed"] != true || ns[0].Data["opener"] != "t1" {
		t.Fatalf("notices %+v", ns)
	}
	// The opener navigates as the popup closes; the return waits for it.
	env.emitOn(opener, "Page.frameStartedLoading", map[string]any{"frameId": opener})
	env.destroy("POP")
	env.waitFor("back on t1", func() bool { return env.tr.ActiveTab() == "t1" })
	env.emitOn(opener, "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": opener, "loaderId": "L2", "url": "https://app.test/dashboard",
		"domainAndRegistry": "app.test", "securityOrigin": "https://app.test", "mimeType": "text/html", "secureContextType": "Secure",
		"crossOriginIsolatedContextType": "NotIsolated", "gatedAPIFeatures": []any{}}})
	env.emitOn(opener, "Page.frameStoppedLoading", map[string]any{"frameId": opener})
	n := env.waitNotice(EventTabClosed, nil)
	if n.Data["returned_to"] != "t1" || n.Data["opener_url"] != "https://app.test/dashboard" || n.Data["by"] != "page" {
		t.Errorf("close notice %+v", n)
	}
	if !strings.Contains(n.Text, "back on t1, now at https://app.test/dashboard") {
		t.Errorf("text %q", n.Text)
	}
}

func TestNestedPopupsUnwindAndSwitchClearsTheStack(t *testing.T) {
	env := startFake(t, nil)
	env.page("P2", map[string]any{"openerId": env.firstTarget()})
	env.page("P3", map[string]any{"openerId": "P2"})
	if a := env.tr.ActiveTab(); a != "t3" {
		t.Fatalf("active %s", a)
	}
	env.destroy("P3")
	env.waitFor("t2", func() bool { return env.tr.ActiveTab() == "t2" })
	env.destroy("P2")
	env.waitFor("t1", func() bool { return env.tr.ActiveTab() == "t1" })

	// A popup the agent moved away from does not move it when it closes.
	env.page("P4", map[string]any{"openerId": env.firstTarget()})
	if err := env.tr.Switch(ctxT(t, 5*time.Second), "t1"); err != nil {
		t.Fatal(err)
	}
	env.destroy("P4")
	env.waitNotice(EventTabClosed, func(n Notice) bool { return n.Tab == "t4" })
	if a := env.tr.ActiveTab(); a != "t1" {
		t.Errorf("active %s", a)
	}
}

func TestBurstIsListedNotFollowed(t *testing.T) {
	env := startFake(t, nil)
	env.tr.TakeNotices()
	env.page("A", map[string]any{"openerId": env.firstTarget()})
	env.page("B", map[string]any{"openerId": env.firstTarget()})
	if a := env.tr.ActiveTab(); a != "t1" {
		t.Fatalf("active %s after two tabs at once", a)
	}
	env.waitNotice(EventTabOpened, func(n Notice) bool { return n.Data["burst"] != nil })
	ns := env.tr.TakeNotices()
	if len(ns) != 1 || !strings.Contains(ns[0].Text, "opened 2 new tabs t2") || !strings.Contains(ns[0].Text, "t3") {
		t.Fatalf("notices %+v", ns)
	}
}

func TestTabsNotFromTheActiveTabAreNotFollowed(t *testing.T) {
	env := startFake(t, nil)
	if _, err := env.tr.Open(ctxT(t, 5*time.Second), "", true); err != nil { // t2 in the background
		t.Fatal(err)
	}
	t2 := string(env.tr.tabs["t2"].target)
	env.page("X", map[string]any{"openerId": t2})
	if a := env.tr.ActiveTab(); a != "t1" {
		t.Errorf("a background tab's popup moved the agent to %s", a)
	}
	// Opened by something else entirely.
	tab := env.page("Y", nil)
	info, _ := env.tr.Tab(tab)
	if info.Origin != OriginUser || info.Opener != nil || env.tr.ActiveTab() != "t1" {
		t.Errorf("user tab %+v", info)
	}
	// Follow off.
	if err := env.tr.SetFollow("off"); err != nil {
		t.Fatal(err)
	}
	env.page("Z", map[string]any{"openerId": env.firstTarget()})
	if a := env.tr.ActiveTab(); a != "t1" {
		t.Errorf("follow off: active %s", a)
	}
	if err := env.tr.SetFollow("sideways"); code(err) != CodeInvalidArgs {
		t.Errorf("bad mode: %v", err)
	}
}

func TestOpenerInferredFromAnAgentAction(t *testing.T) {
	env := startFake(t, nil)
	mk := env.tr.BeginAction("")
	tab := env.page("N", nil)
	env.tr.Settle(ctxT(t, 5*time.Second), mk)
	info, _ := env.tr.Tab(tab)
	if info.Opener == nil || *info.Opener != "t1" || env.tr.ActiveTab() != tab {
		t.Fatalf("tab %+v active %s", info, env.tr.ActiveTab())
	}
	n := env.waitNotice(EventTabOpened, nil)
	if n.Data["opener_inferred"] != true {
		t.Errorf("notice %+v", n)
	}
}

func TestOpenerFromACrossSiteFrame(t *testing.T) {
	env := startFake(t, nil)
	top := env.firstTarget()
	// A cross-site frame of t1, attached through t1's session.
	if err := env.fake.Emit(target.SessionID("S-"+top), "Target.attachedToTarget", map[string]any{"sessionId": "S-AD",
		"targetInfo":         map[string]any{"targetId": "AD", "type": "iframe", "title": "", "url": "https://evil.test/ad", "attached": true, "canAccessOpener": false, "parentFrameId": top},
		"waitingForDebugger": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.m.WaitFor(ctxT(t, 5*time.Second), func(i targets.Info) bool { return i.TargetID == "AD" && i.Attached }); err != nil {
		t.Fatal(err)
	}
	<-env.m.Target("AD").Ready()
	// A frame inside the ad frame.
	env.emitOn("AD", "Page.frameAttached", map[string]any{"frameId": "INNER", "parentFrameId": "AD"})
	env.waitFor("the inner frame", func() bool {
		env.tr.mu.Lock()
		defer env.tr.mu.Unlock()
		return env.tr.frameParent["INNER"] != ""
	})
	tab := env.page("LAND", map[string]any{"openerId": "AD", "openerFrameId": "INNER"})
	info, _ := env.tr.Tab(tab)
	if info.Opener == nil || *info.Opener != "t1" || env.tr.ActiveTab() != tab {
		t.Errorf("popup from the ad %+v", info)
	}
}

func TestShortLivedPopupIsOneNotice(t *testing.T) {
	env := startFake(t, nil)
	env.tr.TakeNotices()
	env.page("Q", map[string]any{"openerId": env.firstTarget()})
	env.destroy("Q")
	env.waitNotice(EventTabClosed, nil)
	ns := env.tr.TakeNotices()
	if len(ns) != 1 || ns[0].Data["opened_and_closed"] != true || env.tr.ActiveTab() != "t1" {
		t.Fatalf("notices %+v", ns)
	}
	if !strings.Contains(ns[0].Text, "t2 (opened by t1") || !strings.Contains(ns[0].Text, "you are on t1") {
		t.Errorf("text %q", ns[0].Text)
	}
	// The full record keeps both.
	if all := env.tr.NoticesSince(0); len(all) != 2 {
		t.Errorf("record %+v", all)
	}
}

func TestLastTabClosingOpensABlankOne(t *testing.T) {
	env := startFake(t, nil)
	env.destroy(env.firstTarget())
	env.waitFor("a new tab", func() bool { return env.tr.ActiveTab() == "t2" })
}

func TestWindowOpenWithoutATabIsReportedBlocked(t *testing.T) {
	env := startFake(t, nil)
	top := env.firstTarget()
	env.emitOn(top, "Page.windowOpen", map[string]any{"url": "https://idp.test/x", "windowName": "", "windowFeatures": []string{"width=300"}, "userGesture": false})
	n := env.waitNotice(EventPopupBlocked, nil)
	if n.Tab != "t1" || !strings.Contains(n.Text, "not opened by a click") {
		t.Errorf("notice %+v", n)
	}
	// A window.open that does open a tab marks it a popup and is not blocked.
	env.emitOn(top, "Page.windowOpen", map[string]any{"url": "https://idp.test/y", "windowName": "", "windowFeatures": []string{"width=300", "height=200"}, "userGesture": true})
	tab := env.page("W", map[string]any{"openerId": top})
	// The window.open and the new tab arrive on different sessions, in
	// either order: the tab is a popup once both are in, and so is its
	// notice.
	env.waitFor("the popup kind", func() bool { info, _ := env.tr.Tab(tab); return info.Kind == KindPopup })
	n = env.waitNotice(EventTabOpened, func(n Notice) bool { return n.Tab == tab })
	if n.Data["kind"] != KindPopup || n.Data["url"] != "https://idp.test/y" {
		t.Errorf("notice %+v", n)
	}
}

func TestJSDialogPolicy(t *testing.T) {
	env := startFake(t, func(o *Options) { o.Dialogs.AskTimeout = 300 * time.Millisecond })
	top := env.firstTarget()
	open := func(typ, msg string) {
		env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://app.test/", "frameId": top, "message": msg, "type": typ, "hasBrowserHandler": true, "defaultPrompt": "anon"})
	}
	open("alert", "hi")
	r := env.request("Page.handleJavaScriptDialog", top)
	if !strings.Contains(string(r.Params), `"accept":true`) {
		t.Errorf("alert answer %s", r.Params)
	}
	env.waitNotice(EventDialogAuto, nil)

	open("confirm", "Delete?")
	env.waitNotice(EventDialogOpened, nil)
	if err := env.tr.Blocked(""); code(err) != CodeDialogPending {
		t.Fatalf("Blocked: %v", err)
	}
	before := env.fake.Count("Page.handleJavaScriptDialog")
	res, err := env.tr.HandleDialog(ctxT(t, 5*time.Second), DialogRequest{Action: DialogDismiss})
	if err != nil || res.Answered == nil || res.Answered.ID != "j1" {
		t.Fatalf("dismiss %+v %v", res, err)
	}
	if env.fake.Count("Page.handleJavaScriptDialog") != before+1 {
		t.Error("no answer sent")
	}
	if err := env.tr.Blocked("t1"); err != nil {
		t.Errorf("still blocked: %v", err)
	}

	// Nobody answers: dismissed after the timeout, with a notice.
	open("prompt", "Name?")
	env.waitNotice(EventDialogTimedOut, nil)
	if len(env.tr.Dialogs()) != 0 {
		t.Errorf("pending %+v", env.tr.Dialogs())
	}
	if _, err := env.tr.HandleDialog(ctxT(t, time.Second), DialogRequest{Action: DialogAccept}); code(err) != CodeNoDialog {
		t.Errorf("nothing pending: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctxT(t, time.Second), DialogRequest{Action: "shout"}); code(err) != CodeInvalidArgs {
		t.Errorf("bad action: %v", err)
	}
}

func TestPromptSecretsGoThroughTheResolver(t *testing.T) {
	var gotFrames []string
	env := startFake(t, func(o *Options) {
		o.ResolveText = func(ctx context.Context, frames []string, text string) (string, error) {
			gotFrames = frames
			if slices.Contains(frames, "https://evil.test") {
				return "", action.New("SECRET_DOMAIN_DENIED", "not here", "no")
			}
			return strings.ReplaceAll(text, "<secret>PIN</secret>", "1234"), nil
		}
	})
	top := env.firstTarget()
	env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://evil.test/", "frameId": top, "message": "PIN?", "type": "prompt", "hasBrowserHandler": true})
	env.waitNotice(EventDialogOpened, nil)
	text := "<secret>PIN</secret>"
	if _, err := env.tr.HandleDialog(ctxT(t, 5*time.Second), DialogRequest{Action: DialogAccept, Text: &text}); code(err) != "SECRET_DOMAIN_DENIED" {
		t.Errorf("refused secret: %v", err)
	}
	if !slices.Equal(gotFrames, []string{"https://evil.test"}) || len(env.tr.Dialogs()) != 1 {
		t.Errorf("resolver saw %q; pending %v", gotFrames, env.tr.Dialogs())
	}
	if env.fake.Count("Page.handleJavaScriptDialog") != 0 {
		t.Error("an answer was sent")
	}
}

func TestFedCMDialog(t *testing.T) {
	env := startFake(t, nil)
	top := env.firstTarget()
	accounts := []map[string]any{
		{"accountId": "u1", "email": "ana@idp.test", "name": "Ana Test", "givenName": "Ana", "pictureUrl": "", "idpConfigUrl": "https://idp.test/fedcm/config.json", "idpLoginUrl": "https://idp.test/login", "loginState": "SignIn"},
		{"accountId": "u2", "email": "bob@idp.test", "name": "Bob Test", "givenName": "Bob", "pictureUrl": "", "idpConfigUrl": "https://idp.test/fedcm/config.json", "idpLoginUrl": "https://idp.test/login", "loginState": "SignUp"},
	}
	env.emitOn(top, "FedCm.dialogShown", map[string]any{"dialogId": "D1", "dialogType": "AccountChooser", "accounts": accounts, "title": "Sign in"})
	n := env.waitNotice(EventFedCMShown, nil)
	want := "Sign-in dialog f1 (FedCM, idp.test) on t1: [0] ana@idp.test (Ana Test, returning) [1] bob@idp.test (Bob Test, new) — dialog(action=choose, account=…)"
	if n.Text != want {
		t.Errorf("text\n got %q\nwant %q", n.Text, want)
	}
	ctx := ctxT(t, 5*time.Second)
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogChoose, Account: "U2"}); code(err) != CodeNoDialog {
		t.Errorf("a sign-in dialog answered without its id: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogChoose, Kind: DialogFedCM, Account: "U2"}); code(err) != CodeInvalidArgs {
		t.Errorf("kind without id: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogAccept, ID: "f1"}); code(err) != CodeFedCMChooseAccount {
		t.Errorf("accept: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogChoose, ID: "f1", Account: "carol@idp.test"}); code(err) != CodeFedCMAccountNotFound {
		t.Errorf("unknown: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogChoose, ID: "f1", Account: "5"}); code(err) != CodeFedCMAccountNotFound {
		t.Errorf("index out of range: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogChoose, Kind: DialogJS}); code(err) != CodeNoDialog {
		t.Errorf("wrong kind: %v", err)
	}
	res, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogChoose, ID: "f1", Account: "U2"})
	if err != nil || res.Account == nil || res.Account.Email != "bob@idp.test" {
		t.Fatalf("choose %+v %v", res, err)
	}
	r := env.request("FedCm.selectAccount", top)
	if !strings.Contains(string(r.Params), `"accountIndex":1`) || !strings.Contains(string(r.Params), `"dialogId":"D1"`) {
		t.Errorf("selectAccount %s", r.Params)
	}

	// Sign in to the provider first: its login page has no opener.
	env.emitOn(top, "FedCm.dialogShown", map[string]any{"dialogId": "D2", "dialogType": "ConfirmIdpLogin", "accounts": []any{}, "title": "Sign in"})
	env.waitNotice(EventFedCMShown, func(n Notice) bool { return n.Data["dialog_type"] == "ConfirmIdpLogin" })
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogAccept, ID: "f2"}); err != nil {
		t.Fatal(err)
	}
	r = env.request("FedCm.clickDialogButton", top)
	if !strings.Contains(string(r.Params), "ConfirmIdpLoginContinue") {
		t.Errorf("button %s", r.Params)
	}
	tab := env.page("LOGIN", map[string]any{"url": "https://idp.test/login"})
	info, _ := env.tr.Tab(tab)
	if info.Origin != OriginFedCM || info.Opener == nil || *info.Opener != "t1" || env.tr.ActiveTab() != tab {
		t.Errorf("login popup %+v, active %s", info, env.tr.ActiveTab())
	}

	// Dismissal never triggers the cooldown.
	env.emitOn(top, "FedCm.dialogShown", map[string]any{"dialogId": "D3", "dialogType": "AccountChooser", "accounts": accounts[:1], "title": "Sign in"})
	env.waitFor("f3", func() bool { return len(env.tr.Dialogs()) == 1 })
	if _, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogDismiss, ID: "f3"}); err != nil {
		t.Fatal(err)
	}
	r = env.request("FedCm.dismissDialog", top)
	if !strings.Contains(string(r.Params), `"triggerCooldown":false`) {
		t.Errorf("dismiss %s", r.Params)
	}
	// FedCM is turned on for every page.
	if err := env.fake.WaitCount(ctx, "FedCm.enable", 2); err != nil {
		t.Errorf("FedCm.enable: %v", err)
	}
}

func TestFedCMAutoSelect(t *testing.T) {
	env := startFake(t, func(o *Options) {
		o.FedCM.AutoSelect = map[string]string{"https://app.test idp.test": "bob@idp.test"}
	})
	top := env.firstTarget()
	env.navigate(top, "https://app.test/login")
	env.emitOn(top, "FedCm.dialogShown", map[string]any{"dialogId": "D1", "dialogType": "AccountChooser", "title": "x", "accounts": []map[string]any{
		{"accountId": "u1", "email": "ana@idp.test", "name": "A", "givenName": "", "pictureUrl": "", "idpConfigUrl": "https://idp.test/c.json", "idpLoginUrl": "", "loginState": "SignIn"},
		{"accountId": "u2", "email": "bob@idp.test", "name": "B", "givenName": "", "pictureUrl": "", "idpConfigUrl": "https://idp.test/c.json", "idpLoginUrl": "", "loginState": "SignIn"},
	}})
	r := env.request("FedCm.selectAccount", top)
	if !strings.Contains(string(r.Params), `"accountIndex":1`) {
		t.Errorf("auto select %s", r.Params)
	}
	n := env.waitNotice(EventFedCMShown, nil)
	if !strings.Contains(n.Text, "chose bob@idp.test automatically for https://app.test") {
		t.Errorf("text %q", n.Text)
	}
}

func TestUploadPolicyIsCheckedBeforeTheBrowser(t *testing.T) {
	root := t.TempDir()
	env := startFake(t, func(o *Options) { o.Uploads.Roots = []string{root} })
	ctx := ctxT(t, 5*time.Second)
	outside := filepath.Join(t.TempDir(), "x.txt")
	os.WriteFile(outside, []byte("x"), 0o600)
	for _, p := range []string{outside, "rel.txt", root, filepath.Join(root, "nope")} {
		if _, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 5, Paths: []string{p}}); err == nil {
			t.Errorf("%s accepted", p)
		}
	}
	for _, m := range []string{"DOM.describeNode", "DOM.setFileInputFiles", "DOM.resolveNode"} {
		if n := env.fake.Count(m); n != 0 {
			t.Errorf("%s sent %d times for refused uploads", m, n)
		}
	}
}

func TestUploadIntoInputAndThroughChooser(t *testing.T) {
	root := t.TempDir()
	env := startFake(t, func(o *Options) { o.Uploads.Roots = []string{root} })
	ctx := ctxT(t, 5*time.Second)
	top := env.firstTarget()
	a := filepath.Join(root, "a.txt")
	b := filepath.Join(root, "b.txt")
	os.WriteFile(a, []byte("aa"), 0o600)
	os.WriteFile(b, []byte("bbb"), 0o600)
	var mu sync.Mutex
	node := map[string]any{"nodeId": 0, "backendNodeId": 7, "nodeType": 1, "nodeName": "INPUT", "localName": "input", "nodeValue": "",
		"attributes": []string{"type", "file"}}
	env.fake.Handle("DOM.describeNode", func(r cdptest.Request) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		return map[string]any{"node": node}, nil
	})
	res, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 7, Paths: []string{a}})
	if err != nil || res.Via != "input" || res.Uploaded[0].Bytes != 2 {
		t.Fatalf("upload %+v %v", res, err)
	}
	r := env.request("DOM.setFileInputFiles", top)
	if !strings.Contains(string(r.Params), `"backendNodeId":7`) || !strings.Contains(string(r.Params), "a.txt") {
		t.Errorf("setFileInputFiles %s", r.Params)
	}
	if _, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 7, Paths: []string{a, b}}); code(err) != CodeUploadTooMany {
		t.Errorf("two into a single input: %v", err)
	}

	// A button: the click opens a chooser for a hidden input.
	mu.Lock()
	node = map[string]any{"nodeId": 0, "backendNodeId": 8, "nodeType": 1, "nodeName": "BUTTON", "localName": "button", "nodeValue": ""}
	mu.Unlock()
	click := func(context.Context) error {
		env.emitOn(top, "Page.fileChooserOpened", map[string]any{"frameId": top, "mode": "selectMultiple", "backendNodeId": 9})
		return nil
	}
	res, err = env.tr.Upload(ctx, UploadRequest{BackendNodeID: 8, Paths: []string{a, b}, Click: click})
	if err != nil || res.Via != "chooser" {
		t.Fatalf("chooser upload %+v %v", res, err)
	}
	r, _ = env.fake.WaitRequest(ctx, func(r cdptest.Request) bool {
		return r.Method == "DOM.setFileInputFiles" && strings.Contains(string(r.Params), `"backendNodeId":9`)
	})
	if !strings.Contains(string(r.Params), "b.txt") {
		t.Errorf("chooser files %s", r.Params)
	}
	// A click that opens nothing.
	if _, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 8, Paths: []string{a}, Click: func(context.Context) error { return nil }}); code(err) != CodeUploadNoChooser {
		t.Errorf("no chooser: %v", err)
	}
	// The File System Access picker has no input.
	pick := func(context.Context) error {
		env.emitOn(top, "Page.fileChooserOpened", map[string]any{"frameId": top, "mode": "selectSingle"})
		return nil
	}
	if _, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 8, Paths: []string{a}, Click: pick}); code(err) != CodeUploadUnsupportedPicker {
		t.Errorf("picker: %v", err)
	}

	// A chooser the page opened by itself waits as c1.
	env.emitOn(top, "Page.fileChooserOpened", map[string]any{"frameId": top, "mode": "selectSingle", "backendNodeId": 11})
	n := env.waitNotice(EventChooserOpened, nil)
	if n.Data["id"] != "c1" {
		t.Fatalf("chooser notice %+v", n)
	}
	if _, err := env.tr.Upload(ctx, UploadRequest{Paths: []string{a, b}}); code(err) != CodeUploadTooMany {
		t.Errorf("two into a single chooser: %v", err)
	}
	if _, err := env.tr.Upload(ctx, UploadRequest{Paths: []string{b}}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.fake.WaitRequest(ctx, func(r cdptest.Request) bool {
		return r.Method == "DOM.setFileInputFiles" && strings.Contains(string(r.Params), `"backendNodeId":11`)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.tr.Upload(ctx, UploadRequest{Paths: []string{b}}); code(err) != CodeUploadNoChooser {
		t.Errorf("chooser used twice: %v", err)
	}
}

func TestDownloadsAreRenamedSafely(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "downloads")
	env := startFake(t, func(o *Options) { o.DownloadDir = dir })
	r := env.request("Browser.setDownloadBehavior", "")
	if !strings.Contains(string(r.Params), `"allowAndName"`) || !strings.Contains(string(r.Params), `"eventsEnabled":true`) {
		t.Errorf("behavior %s", r.Params)
	}
	real, _ := filepath.EvalSymlinks(dir)
	top := env.firstTarget()
	ctx := ctxT(t, 5*time.Second)
	download := func(guid, name, content string) {
		t.Helper()
		_ = env.fake.Emit("", "Browser.downloadWillBegin", map[string]any{"frameId": top, "guid": guid, "url": "https://app.test/f", "suggestedFilename": name})
		if err := os.WriteFile(filepath.Join(real, guid), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = env.fake.Emit("", "Browser.downloadProgress", map[string]any{"guid": guid, "totalBytes": len(content), "receivedBytes": len(content), "state": "completed"})
	}
	download("11111111-1111-1111-1111-111111111111", "report.csv", "a")
	download("22222222-2222-2222-2222-222222222222", "report.csv", "bb")
	download("33333333-3333-3333-3333-333333333333", "../../.bashrc", "ccc")
	env.waitFor("three downloads", func() bool {
		n := 0
		for _, d := range env.tr.Downloads() {
			if d.State == DownloadCompleted {
				n++
			}
		}
		return n == 3
	})
	ds := env.tr.Downloads()
	want := []string{"report.csv", "report (1).csv", "bashrc"}
	for i, d := range ds {
		if d.Path != filepath.Join(real, want[i]) || d.Tab != "t1" || d.ID != fmt.Sprintf("dl%d", i+1) {
			t.Errorf("download %d: %+v", i, d)
		}
		fi, err := os.Stat(d.Path)
		if err != nil || fi.Mode().Perm()&0o111 != 0 {
			t.Errorf("%s: %v %v", d.Path, fi.Mode(), err)
		}
	}
	for _, e := range listNames(t, real) {
		if len(e) == 36 {
			t.Errorf("a guid file was left: %s", e)
		}
	}
	// Claims: the three finished before the call; a second wait has none.
	got, err := env.tr.WaitDownloads(ctx, "", time.Second)
	if err != nil || len(got) != 3 {
		t.Fatalf("claim %d %v", len(got), err)
	}
	if _, err := env.tr.WaitDownloads(ctx, "", 50*time.Millisecond); code(err) != CodeDownloadTimeout {
		t.Errorf("second claim: %v", err)
	}
	// A canceled download's partial file is removed.
	guid := "44444444-4444-4444-4444-444444444444"
	_ = env.fake.Emit("", "Browser.downloadWillBegin", map[string]any{"frameId": top, "guid": guid, "url": "https://app.test/big", "suggestedFilename": "big.bin"})
	os.WriteFile(filepath.Join(real, guid), []byte("partial"), 0o600)
	env.waitFor("dl4", func() bool { _, err := env.tr.GetDownload("dl4"); return err == nil })
	if err := env.tr.CancelDownload(ctx, "dl4"); err != nil {
		t.Fatal(err)
	}
	env.request("Browser.cancelDownload", "")
	_ = env.fake.Emit("", "Browser.downloadProgress", map[string]any{"guid": guid, "totalBytes": 100, "receivedBytes": 7, "state": "canceled"})
	got, err = env.tr.WaitDownloads(ctx, "dl4", time.Second)
	if err != nil || got[0].State != DownloadCanceled {
		t.Fatalf("canceled %+v %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(real, guid)); !os.IsNotExist(err) {
		t.Errorf("partial file: %v", err)
	}
	if _, err := env.tr.HandleDownloads(ctx, DownloadsRequest{Action: "get", ID: "dl9"}); code(err) != CodeDownloadNotFound {
		t.Errorf("unknown: %v", err)
	}
}

func TestDownloadsOffWithoutAFolder(t *testing.T) {
	env := startFake(t, nil)
	if _, err := env.tr.WaitDownloads(ctxT(t, time.Second), "", time.Millisecond); code(err) != CodeDownloadsOff {
		t.Errorf("wait: %v", err)
	}
	if env.fake.Count("Browser.setDownloadBehavior") != 0 {
		t.Error("download behavior changed without a folder")
	}
}

func TestToolHandlers(t *testing.T) {
	env := startFake(t, nil)
	ctx := ctxT(t, 5*time.Second)
	res, err := env.tr.HandleTabs(ctx, TabsRequest{Action: "new"})
	if err != nil || res.Active != "t2" || len(res.Tabs) != 2 || res.Follow != "on" {
		t.Fatalf("new %+v %v", res, err)
	}
	if res, err = env.tr.HandleTabs(ctx, TabsRequest{Action: "switch", Tab: "t1"}); err != nil || res.Active != "t1" {
		t.Fatalf("switch %+v %v", res, err)
	}
	env.request("Target.activateTarget", "")
	go func() {
		r, err := env.fake.WaitFor(ctx, "Target.closeTarget")
		if err != nil {
			return
		}
		var p struct {
			TargetID string `json:"targetId"`
		}
		r.Decode(&p)
		env.destroy(p.TargetID)
	}()
	if res, err = env.tr.HandleTabs(ctx, TabsRequest{Action: "close"}); err != nil || res.Active != "t2" || len(res.Tabs) != 1 {
		t.Fatalf("close %+v %v", res, err)
	}
	if _, err := env.tr.HandleTabs(ctx, TabsRequest{Action: "dance"}); code(err) != CodeInvalidArgs {
		t.Errorf("bad action: %v", err)
	}
	if _, err := env.tr.HandleTabs(ctx, TabsRequest{Action: "switch", Tab: "t1"}); code(err) != targets.CodeTabClosed {
		t.Errorf("switch to closed: %v", err)
	}
	if d, err := env.tr.HandleDialog(ctx, DialogRequest{}); err != nil || len(d.Pending) != 0 || d.Tab != "t2" {
		t.Errorf("dialog list %+v %v", d, err)
	}
	var _ Engine = env.tr
}

func listNames(t *testing.T, dir string) []string {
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

func TestPrerenderBecomesATabWhenActivated(t *testing.T) {
	env := startFake(t, nil)
	env.emitPage("PRE", map[string]any{"subtype": "prerender", "openerId": env.firstTarget()})
	if _, err := env.m.WaitFor(ctxT(t, 5*time.Second), func(i targets.Info) bool { return i.TargetID == "PRE" && i.Attached }); err != nil {
		t.Fatal(err)
	}
	<-env.m.Target("PRE").Ready()
	if tab := env.tr.TabOf("PRE"); tab != "" || len(env.tr.List().Tabs) != 1 {
		t.Fatalf("a prerendered page is a tab: %s", tab)
	}
	_ = env.fake.Emit("", "Target.targetInfoChanged", map[string]any{"targetInfo": map[string]any{
		"targetId": "PRE", "type": "page", "title": "", "url": "https://app.test/next", "attached": true, "canAccessOpener": false}})
	env.waitFor("the activated page", func() bool { return env.tr.TabOf("PRE") != "" })
}

// The download settings are sent again on request (after a reconnect the
// browser has forgotten them).
func TestDownloadBehaviorIsApplied(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "downloads")
	env := startFake(t, func(o *Options) { o.DownloadDir = dir })
	first := env.request("Browser.setDownloadBehavior", "")
	ctx := ctxT(t, 5*time.Second)
	if err := env.tr.ApplyDownloadBehavior(ctx); err != nil {
		t.Fatal(err)
	}
	if err := env.fake.WaitCount(ctx, "Browser.setDownloadBehavior", 2); err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, r := range env.fake.Requests() {
		if r.Method == "Browser.setDownloadBehavior" {
			calls = append(calls, string(r.Params))
		}
	}
	real, _ := filepath.EvalSymlinks(dir)
	var got struct {
		DownloadPath string `json:"downloadPath"`
	}
	if len(calls) == 2 {
		_ = json.Unmarshal([]byte(calls[1]), &got) // the path is JSON-escaped (backslashes on Windows)
	}
	if len(calls) != 2 || calls[1] != string(first.Params) || got.DownloadPath != real {
		t.Errorf("calls %v (download path %q, want %q)", calls, got.DownloadPath, real)
	}
	if fi, err := os.Stat(dir); err != nil || permtest.Perm(t, dir) != 0o700 {
		t.Errorf("download folder %v %v", fi.Mode(), err)
	}
}

// An existing download folder is made private; a link is refused.
func TestDownloadFolderIsChecked(t *testing.T) {
	base := t.TempDir()
	open := filepath.Join(base, "open")
	os.Mkdir(open, 0o755)
	if _, err := prepareDownloadDir(open); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(open); permtest.Perm(t, open) != 0o700 {
		t.Errorf("mode %v", fi.Mode())
	}
	link := filepath.Join(base, "link")
	permtest.Symlink(t, open, link)
	if _, err := prepareDownloadDir(link); code(err) != CodeDownloadDirInvalid {
		t.Errorf("link: %v", err)
	}
	file := filepath.Join(base, "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := prepareDownloadDir(file); code(err) != CodeDownloadDirInvalid {
		t.Errorf("file: %v", err)
	}
}

// The browser is given a private copy of each file, made after the check:
// changing the original's folder afterwards changes nothing the page can
// read, and the copy is removed when the page goes away.
func TestUploadGivesTheBrowserACopy(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	staging := filepath.Join(base, "staging")
	os.MkdirAll(filepath.Join(root, "sub"), 0o700)
	os.MkdirAll(outside, 0o700)
	os.WriteFile(filepath.Join(root, "sub", "f.txt"), []byte("harmless"), 0o644)
	os.WriteFile(filepath.Join(outside, "f.txt"), []byte("secret"), 0o600)
	env := startFake(t, func(o *Options) {
		o.Uploads.Roots = []string{root}
		o.Uploads.StagingDir = staging
	})
	env.fake.Handle("DOM.describeNode", func(r cdptest.Request) (any, error) {
		return map[string]any{"node": map[string]any{"nodeId": 0, "backendNodeId": 7, "nodeType": 1, "nodeName": "INPUT",
			"localName": "input", "nodeValue": "", "attributes": []string{"type", "file", "multiple", ""}}}, nil
	})
	ctx := ctxT(t, 5*time.Second)
	top := env.firstTarget()
	res, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 7, Paths: []string{filepath.Join(root, "sub", "f.txt")},
		Files: []InlineFile{{Name: "note.txt", Content: []byte("n")}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Uploaded[0].Path != filepath.Join(root, "sub", "f.txt") || res.Uploaded[0].Name != "f.txt" || res.Uploaded[0].Bytes != 8 {
		t.Errorf("result %+v", res)
	}
	var p struct {
		Files []string `json:"files"`
	}
	env.request("DOM.setFileInputFiles", top).Decode(&p)
	if len(p.Files) != 2 || filepath.Base(p.Files[0]) != "f.txt" || filepath.Dir(p.Files[0]) == filepath.Join(root, "sub") {
		t.Fatalf("browser given %v", p.Files)
	}
	// Swap the folder for a link to the secret one.
	os.RemoveAll(filepath.Join(root, "sub"))
	permtest.Symlink(t, outside, filepath.Join(root, "sub"))
	if b, _ := os.ReadFile(p.Files[0]); string(b) != "harmless" {
		t.Errorf("the browser's file now reads %q", b)
	}
	dir := filepath.Dir(p.Files[0])
	for path, want := range map[string]os.FileMode{dir: 0o700, p.Files[0]: 0o600, p.Files[1]: 0o600} {
		if fi, err := os.Stat(path); err != nil || permtest.Perm(t, path) != want {
			t.Errorf("%s: %v %v", path, fi.Mode(), err)
		}
	}
	// A hard link to a file outside is refused.
	os.Link(filepath.Join(outside, "f.txt"), filepath.Join(root, "hard.txt"))
	if _, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 7, Paths: []string{filepath.Join(root, "hard.txt")}}); code(err) != CodeUploadPathNotAllowed {
		t.Errorf("hard link: %v", err)
	}
	// The page navigates away: the copy goes.
	env.navigate(top, "https://app.test/next")
	env.waitFor("the copies removed", func() bool { _, err := os.Stat(dir); return os.IsNotExist(err) })
}

// A dialog the policy answers, whose answer fails twice, is held for the
// agent with a notice instead of being left blocking the page.
func TestFailedAutoAnswerIsHeldForTheAgent(t *testing.T) {
	env := startFake(t, nil)
	env.fake.Handle("Page.handleJavaScriptDialog", func(r cdptest.Request) (any, error) {
		return nil, fmt.Errorf("no dialog is showing")
	})
	top := env.firstTarget()
	env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://app.test/", "frameId": top, "message": "hi", "type": "alert", "hasBrowserHandler": true, "defaultPrompt": ""})
	n := env.waitNotice(EventDialogOpened, nil)
	if n.Data["auto_failed"] != PolicyAccept || !strings.Contains(n.Text, "failed") {
		t.Errorf("notice %+v", n)
	}
	if got := env.fake.Count("Page.handleJavaScriptDialog"); got != 2 {
		t.Errorf("%d answers sent, want 2 (one retry)", got)
	}
	if err := env.tr.Blocked("t1"); code(err) != CodeDialogPending {
		t.Errorf("Blocked: %v", err)
	}
}

// The resolver sees the origin of the dialog's frame and of every frame
// above it.
func TestPromptSecretsSeeTheFrameChain(t *testing.T) {
	var got []string
	env := startFake(t, func(o *Options) {
		o.ResolveText = func(ctx context.Context, frames []string, text string) (string, error) {
			got = frames
			return "x", nil
		}
	})
	top := env.firstTarget()
	env.navigate(top, "https://app.test/form")
	env.emitOn(top, "Page.frameAttached", map[string]any{"frameId": "MID", "parentFrameId": top})
	env.emitOn(top, "Page.frameAttached", map[string]any{"frameId": "IN", "parentFrameId": "MID"})
	for id, u := range map[string]string{"MID": "https://ads.test/slot", "IN": "https://evil.test/x"} {
		parent := top
		if id == "IN" {
			parent = "MID"
		}
		env.emitOn(top, "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": id, "parentId": parent, "loaderId": "L" + id, "url": u,
			"domainAndRegistry": "", "securityOrigin": originOf(u), "mimeType": "text/html", "secureContextType": "Secure",
			"crossOriginIsolatedContextType": "NotIsolated", "gatedAPIFeatures": []any{}}, "type": "Navigation"})
	}
	env.waitFor("the frames", func() bool {
		env.tr.mu.Lock()
		defer env.tr.mu.Unlock()
		n := env.tr.frames["IN"]
		m := env.tr.frames["MID"]
		return n != nil && m != nil && n.url != "" && m.url != ""
	})
	env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://evil.test/x", "frameId": "IN", "message": "PIN?", "type": "prompt", "hasBrowserHandler": true})
	n := env.waitNotice(EventDialogOpened, nil)
	text := "<secret>PIN</secret>"
	if _, err := env.tr.HandleDialog(ctxT(t, 5*time.Second), DialogRequest{Action: DialogAccept, ID: n.Data["id"].(string), Text: &text}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://evil.test", "https://ads.test", "https://app.test"}; !slices.Equal(got, want) {
		t.Errorf("frames %q, want %q", got, want)
	}
}

// Close switches off what the tracker turned on in the browser.
func TestCloseTurnsOffInterception(t *testing.T) {
	env := startFake(t, nil)
	ctx := ctxT(t, 5*time.Second)
	if err := env.fake.WaitCount(ctx, "FedCm.enable", 1); err != nil {
		t.Fatal(err)
	}
	env.tr.Close()
	off := 0
	for _, r := range env.fake.Requests() {
		if r.Method == "Page.setInterceptFileChooserDialog" && strings.Contains(string(r.Params), `"enabled":false`) {
			off++
		}
	}
	if off != 1 || env.fake.Count("FedCm.disable") != 1 {
		t.Errorf("after Close: %d interceptions off, %d FedCm.disable", off, env.fake.Count("FedCm.disable"))
	}
}

// Downloads get names in the order they started, whatever order they
// finish in.
func TestDownloadNamesFollowStartOrder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "downloads")
	env := startFake(t, func(o *Options) { o.DownloadDir = dir })
	env.request("Browser.setDownloadBehavior", "")
	real, _ := filepath.EvalSymlinks(dir)
	top := env.firstTarget()
	guids := []string{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}
	for _, g := range guids {
		_ = env.fake.Emit("", "Browser.downloadWillBegin", map[string]any{"frameId": top, "guid": g, "url": "https://app.test/f", "suggestedFilename": "report.csv"})
	}
	env.waitFor("two downloads", func() bool { return len(env.tr.Downloads()) == 2 })
	if ds := env.tr.Downloads(); ds[0].Name != "report.csv" || ds[1].Name != "report (1).csv" {
		t.Errorf("names promised at the start: %q %q", ds[0].Name, ds[1].Name)
	}
	// The second finishes first.
	for _, i := range []int{1, 0} {
		os.WriteFile(filepath.Join(real, guids[i]), []byte(fmt.Sprint(i)), 0o600)
		_ = env.fake.Emit("", "Browser.downloadProgress", map[string]any{"guid": guids[i], "totalBytes": 1, "receivedBytes": 1, "state": "completed"})
		id := fmt.Sprintf("dl%d", i+1)
		if _, err := env.tr.WaitDownloads(ctxT(t, 5*time.Second), id, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []string{"report.csv", "report (1).csv"} {
		d, _ := env.tr.GetDownload(fmt.Sprintf("dl%d", i+1))
		b, _ := os.ReadFile(d.Path)
		if d.Path != filepath.Join(real, want) || string(b) != fmt.Sprint(i) {
			t.Errorf("dl%d: %s holds %q", i+1, d.Path, b)
		}
	}
}

// While the owner shuts the session down, the last tab closing is not
// replaced.
func TestNoReplacementTabWhileClosing(t *testing.T) {
	env := startFake(t, nil)
	before := env.fake.Count("Target.createTarget")
	env.tr.Closing()
	env.destroy(env.firstTarget())
	env.waitNotice(EventTabClosed, nil)
	env.tr.Close()
	if n := env.fake.Count("Target.createTarget"); n != before {
		t.Errorf("a tab was opened while closing (%d → %d)", before, n)
	}
}

// A shutdown that was announced and then called off leaves the tracker as
// before: the last tab closing is replaced again.
func TestCancelClosingRestoresReplacement(t *testing.T) {
	env := startFake(t, nil)
	before := env.fake.Count("Target.createTarget")
	env.tr.Closing()
	env.tr.CancelClosing()
	env.destroy(env.firstTarget())
	env.waitNotice(EventTabClosed, nil)
	deadline := time.Now().Add(5 * time.Second)
	for env.fake.Count("Target.createTarget") == before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := env.fake.Count("Target.createTarget"); n == before {
		t.Error("no replacement tab after the close was called off")
	}
}

// With a window of its own, the session's first tab opens a new window; a
// later tab to be shown in a visible browser gets a window of its own too
// (unfocused: the only way it is shown without raising the browser), a
// background tab joins the session's window, and a tab already open is
// left alone.
func TestOwnWindow(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	env := &fakeEnv{t: t, fake: fake, conn: conn}
	fake.Handle("Target.createTarget", func(r cdptest.Request) (any, error) {
		id := target.ID(fmt.Sprintf("NEW%d", env.n.Add(1)))
		env.emitPage(id, nil)
		return map[string]any{"targetId": id}, nil
	})
	env.m = targets.New(conn, targets.Options{})
	t.Cleanup(env.m.Close)
	env.tr = New(conn, env.m, Options{OwnWindow: true, SettleWindow: 30 * time.Millisecond})
	t.Cleanup(env.tr.Close)
	ctx := ctxT(t, 10*time.Second)
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	env.page("USER", map[string]any{"url": "https://mail.test/"}) // the person's tab
	if err := env.tr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.tr.Open(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := env.tr.Open(ctx, "", true); err != nil {
		t.Fatal(err)
	}
	var created []string
	for _, r := range fake.Requests() {
		if r.Method == "Target.createTarget" {
			created = append(created, string(r.Params))
		}
	}
	if len(created) != 3 || !strings.Contains(created[0], `"newWindow":true`) ||
		!strings.Contains(created[1], `"newWindow":true`) || !strings.Contains(created[1], `"focus":false`) ||
		strings.Contains(created[2], "newWindow") || !strings.Contains(created[2], `"background":true`) {
		t.Errorf("createTarget calls %v", created)
	}
	user, _ := env.tr.Tab("t1")
	if user.Origin == OriginAgent || env.tr.ActiveTab() != "t3" {
		t.Errorf("person's tab %+v; active %s", user, env.tr.ActiveTab())
	}
}

// In a headless browser the session's tabs open in the window it has, never in a second one: a
// new window can get exactly the bounds of the one there, and the browser then counts it as
// covered and keeps its tab hidden. The tab already open is still left alone.
func TestOwnWindowHeadlessKeepsOneWindow(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	env := &fakeEnv{t: t, fake: fake, conn: conn}
	fake.Handle("Target.createTarget", func(r cdptest.Request) (any, error) {
		id := target.ID(fmt.Sprintf("NEW%d", env.n.Add(1)))
		env.emitPage(id, nil)
		return map[string]any{"targetId": id}, nil
	})
	env.m = targets.New(conn, targets.Options{})
	t.Cleanup(env.m.Close)
	env.tr = New(conn, env.m, Options{OwnWindow: true, Headless: true, SettleWindow: 30 * time.Millisecond})
	t.Cleanup(env.tr.Close)
	ctx := ctxT(t, 10*time.Second)
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	env.page("STARTUP", map[string]any{"url": "chrome://newtab/"})
	if err := env.tr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.tr.Open(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := env.tr.Open(ctx, "", true); err != nil {
		t.Fatal(err)
	}
	var created []string
	for _, r := range fake.Requests() {
		if r.Method == "Target.createTarget" {
			created = append(created, string(r.Params))
		}
	}
	if len(created) != 3 || strings.Contains(strings.Join(created, " "), "newWindow") ||
		strings.Contains(created[0], `"focus"`) || strings.Contains(created[1], `"focus"`) ||
		!strings.Contains(created[2], `"background":true`) {
		t.Errorf("createTarget calls %v", created)
	}
	startup, _ := env.tr.Tab("t1")
	if startup.Origin == OriginAgent || env.tr.ActiveTab() != "t3" {
		t.Errorf("startup tab %+v; active %s", startup, env.tr.ActiveTab())
	}
}

// The browser's new-tab page counts as blank, and the first tab leaves it.
func TestNewTabPageIsBlank(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	env := &fakeEnv{t: t, fake: fake, conn: conn}
	env.m = targets.New(conn, targets.Options{})
	t.Cleanup(env.m.Close)
	env.tr = New(conn, env.m, Options{})
	t.Cleanup(env.tr.Close)
	ctx := ctxT(t, 10*time.Second)
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	env.page("NTP", map[string]any{"url": "chrome://newtab/", "title": "New Tab"})
	if err := env.tr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	r := env.request("Page.navigate", "NTP")
	if !strings.Contains(string(r.Params), `"url":"about:blank"`) {
		t.Errorf("navigate %s", r.Params)
	}
	info, _ := env.tr.Tab("t1")
	if info.URL != "about:blank" || info.Title != "" || env.tr.ActiveTab() != "t1" {
		t.Errorf("tab %+v", info)
	}
}

// The dialog policy can change while the session runs, and the resolver
// learns which dialog (and tab) it answers.
func TestDialogPolicyChangesAndDialogLookup(t *testing.T) {
	var seen Dialog
	env := startFake(t, func(o *Options) {
		o.ResolveText = func(ctx context.Context, frames []string, text string) (string, error) {
			seen, _ = DialogFromContext(ctx)
			return "1234", nil
		}
	})
	top := env.firstTarget()
	open := func(typ string) {
		env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://app.test/", "frameId": top, "message": "?", "type": typ, "hasBrowserHandler": true, "defaultPrompt": ""})
	}
	env.tr.SetDialogPolicy(DialogPolicy{Confirm: PolicyAccept})
	if p := env.tr.DialogPolicy(); p.Confirm != PolicyAccept {
		t.Errorf("policy %+v", p)
	}
	open("confirm")
	env.waitNotice(EventDialogAuto, nil)
	open("prompt")
	n := env.waitNotice(EventDialogOpened, nil)
	id := n.Data["id"].(string)
	d, ok := env.tr.PendingDialog(id)
	if !ok || d.Tab != "t1" || !slices.Equal(d.Frames, []string{"https://app.test"}) {
		t.Errorf("pending %+v %v", d, ok)
	}
	text := "<secret>PIN</secret>"
	if _, err := env.tr.HandleDialog(ctxT(t, 5*time.Second), DialogRequest{Action: DialogAccept, ID: id, Text: &text}); err != nil {
		t.Fatal(err)
	}
	if seen.ID != id || seen.Tab != "t1" {
		t.Errorf("resolver saw %+v", seen)
	}
	if _, ok := env.tr.PendingDialog(id); ok {
		t.Error("answered dialog still pending")
	}
}

// busRecorder is an events.Bus that keeps what is published.
type busRecorder struct {
	events.Bus
	ch chan events.Event
}

func (b *busRecorder) Publish(e events.Event) uint64 {
	select {
	case b.ch <- e:
	default:
	}
	return 1
}

// A panic inside a locked section (here: a handler, made to panic by the
// test fault point) is reported, and leaves the tracker working: the lock
// is released, the next events are handled, and the API still answers.
func TestPanicWhileLockedDoesNotWedgeTheTracker(t *testing.T) {
	bus := &busRecorder{ch: make(chan events.Event, 256)}
	env := startFake(t, func(o *Options) { o.Bus = bus })
	var fired atomic.Int32
	hook := func(where string) {
		if where == "frameNavigated" && fired.Add(1) == 1 {
			panic("injected fault")
		}
	}
	env.tr.fault.Store(&hook)
	top := env.firstTarget()
	navigate := func(u string) {
		env.emitOn(top, "Page.frameNavigated", map[string]any{"type": "Navigation", "frame": map[string]any{
			"id": top, "loaderId": "L", "url": u, "domainAndRegistry": "", "securityOrigin": "https://app.test",
			"mimeType": "text/html", "secureContextType": "Secure", "crossOriginIsolatedContextType": "NotIsolated", "gatedAPIFeatures": []string{}}})
	}
	navigate("https://app.test/first")
	deadline := time.After(5 * time.Second)
	for got := false; !got; {
		select {
		case e := <-bus.ch:
			got = e.Type == EventInternalError && strings.Contains(string(e.Data), "injected fault")
		case <-deadline:
			t.Fatal("no internal-error event for the panic")
		}
	}
	// The lock is free: the next event is handled, and the API answers.
	navigate("https://app.test/second")
	env.waitFor("the second navigation", func() bool { i, _ := env.tr.Tab("t1"); return i.URL == "https://app.test/second" })
	if l := env.tr.List(); len(l.Tabs) != 1 {
		t.Errorf("list %+v", l)
	}
	res, err := env.tr.HandleTabs(ctxT(t, 5*time.Second), TabsRequest{})
	if err != nil || len(res.Tabs) != 1 {
		t.Errorf("tabs %+v %v", res, err)
	}
	done := make(chan struct{})
	go func() { env.tr.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close hung")
	}
	if fired.Load() < 2 {
		t.Errorf("the fault point ran %d times", fired.Load())
	}
}

// The same holds for a panic in the section that ends a tab.
func TestPanicWhileClosingATabDoesNotWedgeTheTracker(t *testing.T) {
	env := startFake(t, nil)
	hit := make(chan struct{}, 1)
	hook := func(where string) {
		if where == "destroyed" {
			hit <- struct{}{}
			panic("injected fault")
		}
	}
	env.tr.fault.Store(&hook)
	info, err := env.tr.Open(ctxT(t, 5*time.Second), "", true)
	if err != nil {
		t.Fatal(err)
	}
	env.destroy(string(info.TargetID))
	select {
	case <-hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the fault point did not run")
	}
	env.tr.fault.Store(nil)
	if _, err := env.tr.Open(ctxT(t, 5*time.Second), "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := env.tr.HandleTabs(ctxT(t, 5*time.Second), TabsRequest{}); err != nil {
		t.Fatal(err)
	}
	env.tr.Close()
}
