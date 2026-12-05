package targets_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// seen is a request observed by a target's own network hook.
type seen struct {
	typ string
	id  target.ID
	url string
}

type chromeEnv struct {
	b      *launcher.Browser
	m      *targets.Manager
	reg    *worlds.Registry
	seen   chan seen
	events chan targets.Event
	hits   chan string // /ping queries as the server received them
}

// startChrome launches headless Chrome on the fixture site with a network
// hook that records /ping requests on the session of the target that made
// them. extra hooks are added after it.
func startChrome(t *testing.T, initTimeout time.Duration, extra ...targets.Hook) *chromeEnv {
	t.Helper()
	chrometest.Require(t)
	site := testsite.Start(t)
	env := &chromeEnv{seen: make(chan seen, 64), events: make(chan targets.Event, 1024), hits: make(chan string, 64)}
	ping := func(w http.ResponseWriter, r *http.Request) {
		select {
		case env.hits <- r.URL.RawQuery:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}
	site.HandleFunc("app.test", "/ping", ping)
	site.HandleFunc("idp.test", "/ping", ping)
	env.b = chrometest.Launch(t, chrometest.Options(t, site))

	reg, err := worlds.New(env.b.Conn(), worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	env.reg = reg
	t.Cleanup(reg.Close)
	env.m = targets.New(env.b.Conn(), targets.Options{
		InitTimeout: initTimeout,
		OnAttach: func(tg *targets.Target) {
			if tg.Type() == "page" || tg.Type() == "iframe" {
				reg.Track(tg.Session())
			}
		},
		Emit: func(e targets.Event) {
			select {
			case env.events <- e:
			default:
			}
		},
	})
	t.Cleanup(env.m.Close)
	env.m.AddHook(targets.Hook{
		Name: "network", Priority: targets.PriorityNetwork, Types: []string{"page", "iframe", "worker"},
		Run: func(ctx context.Context, tg *targets.Target) error {
			s := tg.Session()
			s.OnEvent(network.RequestWillBeSent.Method, func(ev cdp.Event) {
				var p struct {
					Request struct {
						URL string `json:"url"`
					} `json:"request"`
				}
				if json.Unmarshal(ev.Params, &p) == nil && strings.Contains(p.Request.URL, "/ping?") {
					env.seen <- seen{typ: tg.Type(), id: tg.ID(), url: p.Request.URL}
				}
			})
			_, err := cdproto.Call(ctx, s, network.Enable, network.EnableParams{})
			return err
		},
	})
	for _, h := range extra {
		env.m.AddHook(h)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := env.m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return env
}

// open opens a tab at url (blank first, then loaded once it is prepared).
func (env *chromeEnv) open(t *testing.T, url string) *targets.Target {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tg, err := env.m.Open(ctx, url, targets.OpenOptions{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return tg
}

func (env *chromeEnv) close(t *testing.T, id target.ID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = cdproto.Call(ctx, env.b.Conn().Browser(), target.CloseTarget, target.CloseTargetParams{TargetID: id})
}

// expectSeen waits for a /ping request with query on a target's own
// session and returns it.
func (env *chromeEnv) expectSeen(t *testing.T, query string) seen {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case s := <-env.seen:
			if strings.HasSuffix(s.url, "?"+query) {
				return s
			}
		case <-timeout:
			t.Fatalf("no hook saw the request ?%s", query)
		}
	}
}

// attachRounds is how many times the frame, worker and popup cases repeat.
const attachRounds = 30

func TestChromeHooksSeeTheFirstRequestOfEveryTarget(t *testing.T) {
	env := startChrome(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	// Repeated to catch attach races; 0.2 to 0.6 s a round with -race, depending on load.
	for round := range attachRounds {
		// A cross-site frame runs in its own process and is attached as its
		// own target; its first request is seen on its own session.
		parent := env.open(t, "https://app.test/targets/oopif.html")
		s := env.expectSeen(t, "f=child")
		info, _ := env.m.Get(s.id)
		if s.typ != "iframe" || info.ParentFrameID == "" {
			t.Errorf("round %d: frame request seen on %s %+v", round, s.typ, info)
		}
		env.close(t, parent.ID())

		w := env.open(t, "https://app.test/targets/worker.html")
		if s := env.expectSeen(t, "w=1"); s.typ != "worker" {
			t.Errorf("round %d: worker request seen on a %s target", round, s.typ)
		}
		env.close(t, w.ID())

		opener := env.open(t, "https://app.test/targets/opener.html")
		if err := waitLoaded(ctx, env, opener); err != nil {
			t.Fatal(err)
		}
		if _, err := env.reg.Call(ctx, opener.Session(), "", `function(){ document.getElementById('open').click() }`,
			nil, worlds.CallOptions{UserGesture: true}); err != nil {
			t.Fatalf("click: %v", err)
		}
		s = env.expectSeen(t, "p=1")
		info, _ = env.m.Get(s.id)
		if s.typ != "page" || info.OpenerID != opener.ID() {
			t.Errorf("round %d: popup request seen on %s %+v", round, s.typ, info)
		}
		env.close(t, s.id)
		env.close(t, opener.ID())
	}
}

// waitLoaded waits until the target's document finished loading, reading
// the state from the isolated world (no page-visible calls).
func waitLoaded(ctx context.Context, env *chromeEnv, tg *targets.Target) error {
	loaded := tg.Session().Listen(page.LoadEventFired.Method)
	defer loaded.Close()
	var state string
	if err := env.reg.CallValue(ctx, tg.Session(), "", `function(){ return document.readyState }`, nil, &state); err != nil {
		return err
	}
	if state == "complete" {
		return nil
	}
	select {
	case <-loaded.C():
		return nil
	case <-ctx.Done():
		return errors.New("the page did not load")
	}
}

func TestChromeFailingHooksStillResumeTheTarget(t *testing.T) {
	boom := targets.Hook{Name: "boom", Priority: targets.PriorityTabs, Types: []string{"page"},
		Run: func(context.Context, *targets.Target) error { return errors.New("boom") }}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := targets.Hook{Name: "slow", Priority: targets.PriorityTabs + 1, Types: []string{"page"},
		Run: func(context.Context, *targets.Target) error { <-release; return nil }}
	env := startChrome(t, time.Second, boom, slow)
	tg := env.open(t, "https://app.test/targets/popup.html")
	// The page's first request is seen on its own session, and the server
	// got it: the tab was resumed although two hooks failed.
	if s := env.expectSeen(t, "p=1"); s.id != tg.ID() {
		t.Errorf("request seen on %s, want %s", s.id, tg.ID())
	}
	select {
	case q := <-env.hits:
		if q != "p=1" {
			t.Errorf("server got ?%s", q)
		}
	case <-time.After(20 * time.Second):
		t.Error("the server never got the page's request")
	}
	failed := map[string]bool{}
	timeout := time.After(10 * time.Second)
	for !failed["boom"] || !failed["slow"] {
		select {
		case e := <-env.events:
			if e.Type == targets.EventInitFailed && e.TargetID == tg.ID() {
				failed[e.Data["hook"].(string)] = true
			}
		case <-timeout:
			t.Fatalf("init_failed events: %v", failed)
		}
	}
}

func TestChromeRendererCrashIsReported(t *testing.T) {
	env := startChrome(t, 0)
	tg := env.open(t, "https://app.test/")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Page.crash needs the debug grant; the call itself never returns.
	go func() {
		cctx, ccancel := context.WithTimeout(cdp.WithGrant(context.Background(), cdp.GrantDebug, "crash test"), 10*time.Second)
		defer ccancel()
		_, _ = cdproto.Call(cctx, tg.Session(), page.Crash, cdproto.Empty{})
	}()
	for {
		select {
		case e := <-env.events:
			if e.Type != targets.EventCrashed || e.TargetID != tg.ID() {
				continue
			}
			var ae *action.Error
			if err := env.m.Check(tg.ID()); !errors.As(err, &ae) || ae.Code != targets.CodeTabCrashed || ae.Hint == "" {
				t.Errorf("Check = %v", err)
			}
			// Loading a page again brings the tab back.
			if _, err := cdproto.Call(ctx, tg.Session(), page.Navigate, page.NavigateParams{URL: "https://app.test/"}); err != nil {
				t.Fatalf("navigate after the crash: %v", err)
			}
			if _, err := env.m.WaitFor(ctx, func(i targets.Info) bool { return i.TargetID == tg.ID() && !i.Crashed }); err != nil {
				t.Errorf("the tab stayed crashed: %v", err)
			}
			return
		case <-ctx.Done():
			t.Fatal("no target.crashed event")
		}
	}
}

// Tabs opened without access to their opener (target=_blank links imply
// noopener) have no renderer while they wait, and the browser answers
// renderer calls only after they run. Their init pipeline must neither stall
// until the deadline nor let the first request or the first navigation slip
// past the hooks.
func TestChromeTabsOpenedWithoutOpenerArePreparedPromptly(t *testing.T) {
	type navSeen struct {
		id  target.ID
		url string
	}
	navs := make(chan navSeen, 64)
	pageEvents := targets.Hook{Name: "page-events", Priority: targets.PriorityTabs, Types: []string{"page"},
		Run: func(ctx context.Context, tg *targets.Target) error {
			tg.Session().OnEvent(page.FrameNavigated.Method, func(ev cdp.Event) {
				var p page.EventFrameNavigated
				if json.Unmarshal(ev.Params, &p) == nil && p.Frame != nil && p.Frame.ParentID == "" {
					select {
					case navs <- navSeen{tg.ID(), p.Frame.URL}:
					default:
					}
				}
			})
			// A call the browser holds until the tab runs, made last.
			_, err := cdproto.Call(ctx, tg.Session(), page.GetFrameTree, cdproto.Empty{})
			return err
		}}
	env := startChrome(t, 0, pageEvents)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	opener := env.open(t, "https://app.test/targets/noopener.html")
	if err := waitLoaded(ctx, env, opener); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id         string
		query      string
		withOpener bool
	}{
		{"noopener", "p=1", false},
		{"noreferrer", "p=1", false},
		{"blank", "p=1", false},
		{"open-noopener", "p=1", false},
		{"crosssite", "f=child", false},
		{"opener", "p=1", true},
		{"open-plain", "p=1", true},
	} {
		start := time.Now()
		if _, err := env.reg.Call(ctx, opener.Session(), "", `function(id){ document.getElementById(id).click() }`,
			[]any{c.id}, worlds.CallOptions{UserGesture: true}); err != nil {
			t.Fatalf("click %s: %v", c.id, err)
		}
		s := env.expectSeen(t, c.query)
		took := time.Since(start)
		tg := env.m.Target(s.id)
		info, _ := env.m.Get(s.id)
		if s.typ != "page" || tg == nil || info.OpenerID != opener.ID() || info.OpenerFrameID == "" ||
			info.CanAccessOpener != c.withOpener || tg.RepliesHeldUntilResumed() == c.withOpener {
			t.Errorf("%s: target %s info %+v held=%v", c.id, s.typ, info, tg != nil && tg.RepliesHeldUntilResumed())
		}
		select {
		case <-tg.Ready():
		case <-ctx.Done():
			t.Fatalf("%s: the tab never became ready", c.id)
		}
		// The hooks saw the tab's first navigation too.
		for found := false; !found; {
			select {
			case n := <-navs:
				found = n.id == s.id && n.url != "" && n.url != "about:blank"
			case <-ctx.Done():
				t.Fatalf("%s: no frameNavigated seen by the hooks", c.id)
			}
		}
		var failed []string
	drain:
		for {
			select {
			case e := <-env.events:
				if e.Type == targets.EventInitFailed && e.TargetID == s.id {
					failed = append(failed, e.Data["hook"].(string)+": "+e.Data["error"].(string))
				}
			default:
				break drain
			}
		}
		if took > 3*time.Second || len(failed) > 0 {
			t.Errorf("%s: prepared in %s, init failures %v", c.id, took, failed)
		}
		env.close(t, s.id)
	}
}
