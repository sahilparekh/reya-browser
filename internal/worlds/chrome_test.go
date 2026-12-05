package worlds_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

const probeURL = "https://app.test/worlds/probe.html"

type chromeEnv struct {
	b   *launcher.Browser
	m   *targets.Manager
	reg *worlds.Registry
}

func startChrome(t *testing.T) *chromeEnv {
	t.Helper()
	chrometest.Require(t)
	site := testsite.Start(t)
	b := chrometest.Launch(t, chrometest.Options(t, site))
	reg, err := worlds.New(b.Conn(), worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	m := targets.New(b.Conn(), targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			reg.Track(tg.Session())
		}
	}})
	t.Cleanup(m.Close)
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	return &chromeEnv{b: b, m: m, reg: reg}
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// open opens a tab at url and waits until it has loaded.
func (env *chromeEnv) open(t *testing.T, url string) *cdp.Session {
	t.Helper()
	tg, err := env.m.Open(ctxT(t), "", targets.OpenOptions{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	env.nav(t, tg.Session(), url)
	return tg.Session()
}

// nav loads url in the tab and waits for its load event.
func (env *chromeEnv) nav(t *testing.T, s *cdp.Session, url string) {
	t.Helper()
	loaded := s.Listen(page.LoadEventFired.Method)
	defer loaded.Close()
	ctx := ctxT(t)
	res, err := cdproto.Call(ctx, s, page.Navigate, page.NavigateParams{URL: url})
	if err != nil || res.ErrorText != "" {
		t.Fatalf("navigate %s: %v %s", url, err, res.ErrorText)
	}
	select {
	case <-loaded.C():
	case <-ctx.Done():
		t.Fatalf("%s did not load", url)
	}
}

func (env *chromeEnv) value(t *testing.T, s *cdp.Session, fn string, out any) {
	t.Helper()
	if err := env.reg.CallValue(ctxT(t), s, "", fn, nil, out); err != nil {
		t.Fatalf("CallValue: %v", err)
	}
}

type probe struct {
	Added   string `json:"added"`
	Runtime string `json:"runtime"`
	Stacks  string `json:"stacks"`
}

// runProbe clicks the page's title and asks the page what it noticed, all
// from the isolated world.
func (env *chromeEnv) runProbe(t *testing.T, s *cdp.Session) probe {
	t.Helper()
	var p probe
	env.value(t, s, `function () {
		document.getElementById('title').click();
		document.dispatchEvent(new CustomEvent('probe'));
		var d = document.body.dataset;
		return { added: d.added, runtime: d.runtime, stacks: d.stacks };
	}`, &p)
	return p
}

// checkAudit fails if a call that pages can notice was sent.
func checkAudit(t *testing.T, a *cdp.AuditLog) {
	t.Helper()
	allowed := map[string]bool{
		"Runtime.evaluate": true, "Runtime.callFunctionOn": true, "Runtime.addBinding": true,
		"Runtime.runIfWaitingForDebugger": true, "Runtime.releaseObjectGroup": true,
	}
	for _, e := range a.Entries() {
		if e.Verdict == cdp.VerdictDenied { // never sent
			continue
		}
		domain, _, _ := strings.Cut(e.Method, ".")
		if (domain == "Runtime" && !allowed[e.Method]) || domain == "Debugger" || domain == "Console" || domain == "Profiler" {
			t.Errorf("sent %s", e.Method)
		}
	}
}

func TestChromeIsolatedWorldIgnoresAHostilePage(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, probeURL)
	var got struct {
		Map    []int    `json:"map"`
		JSON   string   `json:"json"`
		Parsed int      `json:"parsed"`
		Keys   []string `json:"keys"`
		Query  string   `json:"query"`
		Attr   string   `json:"attr"`
		Secret string   `json:"secret"`
		Pushed int      `json:"pushed"`
	}
	env.value(t, s, `function () {
		var a = [];
		return {
			map: [1, 2].map(function (x) { return x * 2 }),
			json: JSON.stringify({ a: 1 }),
			parsed: JSON.parse('{"b":2}').b,
			keys: Object.keys({ c: 1 }),
			query: document.querySelector('#title').textContent,
			attr: document.getElementById('field').getAttribute('id'),
			secret: typeof pageSecret,
			pushed: a.push(1),
		};
	}`, &got)
	if len(got.Map) != 2 || got.Map[1] != 4 || got.JSON != `{"a":1}` || got.Parsed != 2 || len(got.Keys) != 1 ||
		got.Keys[0] != "c" || got.Query != "probe" || got.Attr != "field" || got.Secret != "undefined" || got.Pushed != 1 {
		t.Errorf("the isolated world saw the page's changes: %+v", got)
	}
	res, err := env.reg.Call(ctxT(t), s, "", `function () { return Promise.resolve(3).then(function (x) { return x + 1 }) }`,
		nil, worlds.CallOptions{AwaitPromise: true, ReturnByValue: true})
	if err != nil || string(res.Value) != "4" {
		t.Errorf("promise in the world = %v, %v", res, err)
	}
}

func TestChromePageCannotSeeTheWorld(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, probeURL)
	if err := env.reg.AddBinding(ctxT(t), s, "reportBack"); err != nil {
		t.Fatal(err)
	}
	env.value(t, s, `function () { globalThis.leftBehind = 1; return 1 }`, nil)
	p := env.runProbe(t, s)
	if p.Added != "" {
		t.Errorf("the page sees new globals: %q", p.Added)
	}
	// Chrome no longer runs the error-stack getter of this classic probe
	// even with the debug domains on, so this only guards against
	// regressions; the audit check below is what proves nothing detectable
	// was sent.
	if p.Runtime != "not detected" {
		t.Errorf("the page detected a debugging client: %q", p.Runtime)
	}
	if p.Stacks == "" {
		t.Fatal("the page recorded no stack for the click")
	}
	for _, bad := range []string{env.reg.Name(), "reya", "Reya", "sourceURL", "pptr", "puppeteer", "__"} {
		if strings.Contains(p.Stacks, bad) {
			t.Errorf("the page's stack contains %q:\n%s", bad, p.Stacks)
		}
	}
	checkAudit(t, env.b.Conn().Audit())
}

func TestChromeBindingRoundTripSurvivesNavigation(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, probeURL)
	calls := s.Listen(runtime.BindingCalled.Method)
	defer calls.Close()
	if err := env.reg.AddBinding(ctxT(t), s, "reportBack"); err != nil {
		t.Fatal(err)
	}
	for i, payload := range []string{"first", "after navigation"} {
		if i == 1 {
			env.nav(t, s, probeURL)
		}
		if err := env.reg.CallValue(ctxT(t), s, "", `function (p) { reportBack(p); return 1 }`, []any{payload}, nil); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		select {
		case ev := <-calls.C():
			var b struct {
				Name               string                     `json:"name"`
				Payload            string                     `json:"payload"`
				ExecutionContextID runtime.ExecutionContextID `json:"executionContextId"`
			}
			if err := json.Unmarshal(ev, &b); err != nil {
				t.Fatal(err)
			}
			if b.Name != "reportBack" || b.Payload != payload || !env.reg.IsOurContext(s, b.ExecutionContextID) {
				t.Errorf("bindingCalled = %+v", b)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no bindingCalled for %q", payload)
		}
	}
	var mainSees string
	if err := env.reg.CallMainWorld(cdp.WithGrant(ctxT(t), cdp.GrantMainWorld, "test"), s, "",
		`function () { return typeof reportBack }`, nil, &mainSees); err != nil {
		t.Fatal(err)
	}
	if mainSees != "undefined" {
		t.Errorf("the page's world sees the binding: %s", mainSees)
	}
}

func TestChromeOneWorldPerFrameAcrossNavigations(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, probeURL)
	var prev runtime.ExecutionContextID
	for i := range 20 {
		url := probeURL
		if i%2 == 1 {
			url = "https://app.test/"
		}
		env.nav(t, s, url)
		w, err := env.reg.Isolated(ctxT(t), s, "")
		if err != nil {
			t.Fatalf("navigation %d: %v", i, err)
		}
		if w.ContextID == prev {
			t.Errorf("navigation %d reused context %d", i, prev)
		}
		prev = w.ContextID
		var href string
		env.value(t, s, `function () { return location.href }`, &href)
		if href != url {
			t.Errorf("navigation %d: the world runs in %s, want %s", i, href, url)
		}
		if n := env.reg.Len(s); n != 1 {
			t.Errorf("navigation %d: %d worlds tracked for one frame", i, n)
		}
	}
}

func TestChromeWorldSurvivesSameDocumentNavigation(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, probeURL)
	w, err := env.reg.Isolated(ctxT(t), s, "")
	if err != nil {
		t.Fatal(err)
	}
	creates := func() int {
		n := 0
		for _, e := range env.b.Conn().Audit().Entries() {
			if e.Method == "Page.createIsolatedWorld" && e.SessionID == string(s.ID()) && e.Verdict != cdp.VerdictDenied {
				n++
			}
		}
		return n
	}
	before := creates()
	within := s.ListenBuffered(page.NavigatedWithinDocument.Method, 64)
	defer within.Close()
	// settled waits until the session has handled every event up to the
	// same-document navigation to url (any url if empty), so that a world
	// dropped by one of them is seen here rather than some time later.
	settled := func(i int, url string) {
		t.Helper()
		for {
			select {
			case ev, ok := <-within.C():
				if !ok {
					t.Fatalf("navigation %d: the event stream ended: %v", i, within.Err())
				}
				var p page.EventNavigatedWithinDocument
				if err := json.Unmarshal(ev, &p); err != nil {
					t.Fatal(err)
				}
				if url == "" || p.URL == url {
					return
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("navigation %d: no same-document navigation to %q reported", i, url)
			}
		}
	}
	check := func(i int) {
		t.Helper()
		if !env.reg.IsOurContext(s, w.ContextID) || env.reg.Len(s) != 1 {
			t.Fatalf("navigation %d dropped the world: ours=%v, %d worlds", i, env.reg.IsOurContext(s, w.ContextID), env.reg.Len(s))
		}
		w2, err := env.reg.Isolated(ctxT(t), s, "")
		if err != nil {
			t.Fatalf("navigation %d: %v", i, err)
		}
		if w2 != w {
			t.Errorf("same-document navigation %d changed the world: %+v -> %+v", i, w, w2)
		}
	}
	var hrefs []string
	for i := range 10 {
		var href string
		env.value(t, s, fmt.Sprintf(`function () {
			if (%d %% 2) { location.hash = 'h%d' } else { history.pushState(null, '', '?s=%d') }
			return location.href
		}`, i, i, i), &href)
		settled(i, href)
		check(i)
		var now string
		env.value(t, s, `function () { return location.href }`, &now)
		if now != href || env.reg.Len(s) != 1 {
			t.Errorf("navigation %d: href %q, want %q; %d worlds", i, now, href, env.reg.Len(s))
		}
		hrefs = append(hrefs, href)
	}
	// Going back within the document is a browser-side navigation, which
	// Chrome reports as starting.
	for i := 10; i < 13; i++ {
		env.value(t, s, `function () { history.back(); return 1 }`, nil)
		settled(i, "")
		check(i)
		var now string
		env.value(t, s, `function () { return location.href }`, &now)
		if want := hrefs[len(hrefs)-1-(i-9)]; now != want {
			t.Errorf("back %d: href %q, want %q", i, now, want)
		}
	}
	if n := creates() - before; n != 0 {
		t.Errorf("%d isolated worlds created after same-document navigations, want 0", n)
	}
}

func TestChromeWorldsFollowFrameNavigations(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, "https://app.test/worlds/frames.html")
	tree, err := cdproto.Call(ctxT(t), s, page.GetFrameTree, cdproto.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if tree.FrameTree == nil || len(tree.FrameTree.ChildFrames) != 1 {
		t.Fatalf("frame tree = %+v", tree.FrameTree)
	}
	child := tree.FrameTree.ChildFrames[0].Frame.ID
	navigated := s.Listen(page.FrameNavigated.Method)
	defer navigated.Close()
	var prev runtime.ExecutionContextID
	for i := range 10 {
		want := fmt.Sprintf("https://app.test/?frame=%d", i)
		if i > 0 {
			env.value(t, s, fmt.Sprintf(`function () { document.getElementById('inner').src = %q; return 1 }`, want), nil)
			for done := false; !done; {
				select {
				case ev := <-navigated.C():
					var p page.EventFrameNavigated
					if err := json.Unmarshal(ev, &p); err == nil && p.Frame != nil && p.Frame.ID == child && p.Frame.URL == want {
						done = true
					}
				case <-time.After(20 * time.Second):
					t.Fatalf("the frame did not navigate to %s", want)
				}
			}
		} else {
			want = "https://app.test/worlds/probe.html"
		}
		w, err := env.reg.Isolated(ctxT(t), s, child)
		if err != nil {
			t.Fatalf("frame navigation %d: %v", i, err)
		}
		if w.ContextID == prev {
			t.Errorf("frame navigation %d reused context %d", i, prev)
		}
		prev = w.ContextID
		var href string
		if err := env.reg.CallValue(ctxT(t), s, child, `function () { return location.href }`, nil, &href); err != nil {
			t.Fatal(err)
		}
		if href != want {
			t.Errorf("frame navigation %d: the world runs in %s, want %s", i, href, want)
		}
		var top string
		env.value(t, s, `function () { return location.href }`, &top)
		if top != "https://app.test/worlds/frames.html" {
			t.Errorf("the main frame's world runs in %s", top)
		}
		if n := env.reg.Len(s); n != 2 {
			t.Errorf("frame navigation %d: %d worlds tracked for two frames", i, n)
		}
	}
}

func TestChromeMainWorldReadNeedsAGrant(t *testing.T) {
	env := startChrome(t)
	s := env.open(t, probeURL)
	var secret string
	err := env.reg.CallMainWorld(ctxT(t), s, "", `function () { return window.pageSecret }`, nil, &secret)
	var ae *action.Error
	if !errors.As(err, &ae) || (ae.Code != cdp.CodePolicyDenied && ae.Code != cdp.CodeMainWorldRefused) {
		t.Fatalf("without a grant: %v", err)
	}
	ctx := cdp.WithGrant(ctxT(t), cdp.GrantMainWorld, "read a page value")
	if err := env.reg.CallMainWorld(ctx, s, "", `function () { return window.pageSecret }`, nil, &secret); err != nil {
		t.Fatal(err)
	}
	if secret != "main-world-only" {
		t.Errorf("main world value = %q", secret)
	}
	if p := env.runProbe(t, s); p.Runtime != "not detected" || p.Added != "" {
		t.Errorf("after a main-world read the page noticed: %+v", p)
	}
	checkAudit(t, env.b.Conn().Audit())
}
