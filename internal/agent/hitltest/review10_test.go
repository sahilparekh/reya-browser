package hitltest

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

const privateMarker = "Private-Page-Marker-4471"

// start10 is start with pages of this file's own: a sign-in page that redirects at once to an
// identity provider, a page that moves on by itself to an address with a private marker, and
// the pages of start.
func start10(t *testing.T, cfg func(*config.Config)) *rig {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	site.HandleFunc("app.test", "GET /hitl/form", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Form</title><input id="pw" type="password" aria-label="Password"><button id="b" onclick="document.title='clicked'">Go</button>`)
	})
	site.HandleFunc("app.test", "GET /hitl/wall", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-DataDome", "protected")
		html(w, http.StatusForbidden, `<!doctype html><title>app.test</title><p>Please enable JS and disable any ad blocker</p>
<iframe src="https://geo.captcha-delivery.com/captcha/?initialCid=x" width="400" height="300"></iframe>`)
	})
	// Single sign-on: the app's sign-in address sends the browser to the provider at once.
	site.HandleFunc("app.test", "GET /r10/login", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://idp.test/r10/authorize?client=app", http.StatusFound)
	})
	site.HandleFunc("idp.test", "GET /r10/authorize", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Sign in to the provider</title><input type="password" aria-label="Password">`)
	})
	// The person's private browsing while the session is paused privately (the page moves on by
	// itself, standing in for the person).
	site.HandleFunc("app.test", "GET /r10/private", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Start</title><script>setTimeout(()=>{location.href='/r10/account?statement=`+privateMarker+`'}, 1200)</script>`)
	})
	site.HandleFunc("app.test", "GET /r10/private-slow", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Start</title><script>setTimeout(()=>{location.href='/r10/account?statement=`+privateMarker+`'}, 3000)</script>`)
	})
	site.HandleFunc("app.test", "GET /r10/typing", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>len:0</title><input id="tx" aria-label="Text" oninput="document.title='len:'+this.value.length"><input id="pw" type="password" aria-label="Password" oninput="window.n=(window.n||0)+1;document.title='pw:'+window.n+':'+this.value.length">`)
	})
	site.HandleFunc("app.test", "GET /r10/account", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Account `+privateMarker+`</title><p>`+privateMarker+`</p>`)
	})

	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	c := config.Default(dirs)
	c.Pace.Mode, c.Geo.Mode = "off", "off"
	c.Browser.Headless = "true"
	c.Secrets.Source = runtime.SourceHost
	if cfg != nil {
		cfg(&c)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	logs := &syncLog{}
	headless := true
	lo := chrometest.Options(t, site)
	svc, err := runtime.New(context.Background(), runtime.Options{Config: c, Dirs: dirs, Version: "test", NoVault: true,
		Headless: &headless, Launch: lo, Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		svc.Close(ctx)
		logCloseFailures(t, logs)
	})
	a := agent.New(svc)
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	owner := "hitl:" + t.Name()
	return &rig{t: t, a: a, svc: svc, reg: reg, dirs: dirs, owner: owner, logs: logs,
		ctx: agent.WithCaller(context.Background(), session.Caller{Owner: owner})}
}

// activeURL is the address of the session's active tab, read as the operator.
func (r *rig) activeURL(id string) string {
	r.t.Helper()
	var u string
	if _, err := r.svc.Use(context.Background(), operator, id, session.Read, func(_ context.Context, b *runtime.Browser) error {
		for _, tb := range b.Tabs.List().Tabs {
			if tb.Active {
				u = tb.URL
			}
		}
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
	return u
}

// While someone else's pause holds, every call that drives or changes the page, the tabs, the
// network rules, dialogs or the session is refused, and the page is untouched; the agent cannot
// end the pause through any human action either.
func TestReviewPauseRefusesEveryDrivingCall(t *testing.T) {
	r := start10(t, nil)
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	id := r.sessionID()
	if _, _, err := r.svc.Manager().Pause(context.Background(), operator, id,
		session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseManual, Reason: "hands off"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ tool, args string }{
		{"open", `{"url":"https://app.test/hitl/wall"}`},
		{"open", `{"go":"reload"}`},
		{"open", `{"url":"https://app.test/hitl/wall","new_tab":true}`},
		{"click", `{"target":"#b"}`},
		{"fill", `{"target":"#pw","value":"x"}`},
		{"act", `{"action":"press","keys":"Enter"}`},
		{"act", `{"action":"type","text":"abc"}`},
		{"act", `{"action":"mouse","mouse":"down","x":5,"y":5}`},
		{"act", `{"action":"scroll"}`},
		{"act", `{"action":"focus","target":"#pw"}`},
		{"act", `{"action":"hover","target":"#b"}`},
		{"eval", `{"expression":"document.title='evaled'"}`},
		{"batch", `{"steps":[{"tool":"snapshot"},{"tool":"click","args":{"target":"#b"}}]}`},
		{"tabs", `{"action":"new","url":"https://app.test/hitl/form"}`},
		{"tabs", `{"action":"close"}`},
		{"tabs", `{"action":"switch","tab":"t1"}`},
		{"tabs", `{"action":"follow","follow":"off"}`},
		{"dialog", `{"action":"accept"}`},
		{"dialog", `{"action":"dismiss"}`},
		{"network", `{"action":"route","route":{"match":"**/*","action":"block"}}`},
		{"network", `{"action":"unroute","route_id":"x1"}`},
		{"network", `{"action":"clear"}`},
		{"session", `{"action":"configure","block":["images"]}`},
		{"session", `{"action":"close"}`},
		{"human", `{"action":"resume"}`},
		{"human", `{"action":"cancel"}`},
		{"human", `{"action":"login","url":"https://app.test/hitl/form","timeout_ms":1000}`},
	} {
		text, res := r.call(c.tool, c.args)
		if !res.IsError() || res.Error == nil || res.Error.Code != session.CodePaused {
			t.Errorf("%s %s while paused:\n%s", c.tool, c.args, text)
		}
	}
	if _, paused := r.svc.Manager().PauseOf(id); !paused {
		t.Fatal("the pause ended")
	}
	if u := r.activeURL(id); !strings.HasSuffix(u, "/hitl/form") {
		t.Errorf("the page moved while paused: %s", u)
	}
	if snap := r.must("snapshot", `{}`); strings.Contains(snap, "clicked") || strings.Contains(snap, "evaled") {
		t.Errorf("the page was changed while paused:\n%s", snap)
	}
}

// With walls.on_detect = pause, a batch whose open step lands on a CAPTCHA wall pauses the
// session; the steps after it must not drive the page under the person.
func TestReviewBatchKeepsDrivingAfterWallPause(t *testing.T) {
	r := start10(t, func(c *config.Config) { c.Walls.OnDetect = "pause" })
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	id := r.sessionID()
	text, _ := r.call("batch", `{"steps":[{"tool":"open","args":{"url":"https://app.test/hitl/wall"}},`+
		`{"tool":"open","args":{"url":"https://app.test/hitl/form"}},{"tool":"click","args":{"target":"#b"}}]}`)
	p, paused := r.svc.Manager().PauseOf(id)
	if !paused || p.Kind != session.PauseWall {
		t.Fatalf("the wall did not pause the session (%+v %v):\n%s", p, paused, text)
	}
	if u := r.activeURL(id); !strings.HasSuffix(u, "/hitl/wall") {
		t.Errorf("the batch drove the page after the wall paused the session: now on %s\n%s", u, text)
	}
}

// login without a condition waits for the person to leave the sign-in page. A sign-in address
// that redirects at once to an identity provider has been "left" before anyone signed in: the
// agent must not be told it is signed in.
func TestReviewLoginRedirectCountsAsSignedIn(t *testing.T) {
	r := start10(t, nil)
	text, res := r.call("human", `{"action":"login","url":"https://app.test/r10/login","timeout_ms":3000}`)
	if !res.IsError() {
		t.Errorf("nobody signed in, yet login answered:\n%s", text)
	}
}

// The person is told when the sites an agent names for a secret do not match the page. An
// extra site named next to the page's own, or a request made from a session that shows no page,
// must not pass as matching: the value would become usable on a site the page never was.
func TestReviewSecretRequestSiteCheckIsLoose(t *testing.T) {
	r := start10(t, nil)
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	agentCaller := session.Caller{Owner: r.owner}
	q, _, err := r.svc.RequestSecret(agentCaller, r.sessionID(), "R10_EXTRA", "sign in", []string{"app.test", "evil.test"})
	if err != nil {
		t.Fatal(err)
	}
	if q.SitesMatchPage {
		t.Errorf("sites %v on a page of %s pass as matching: no warning, and --stdin answers without --yes", q.Sites, q.PageSite)
	}
	r.must("open", `{"url":"about:blank"}`)
	q, _, err = r.svc.RequestSecret(agentCaller, r.sessionID(), "R10_BLANK", "sign in", []string{"evil.test"})
	if err != nil {
		t.Fatal(err)
	}
	if q.SitesMatchPage {
		t.Errorf("a session with no page passes any sites as matching (%v, page %q)", q.Sites, q.PageSite)
	}
}

// Under a private pause every agent read of the page is refused (the waiter's own reads aside).
func TestReviewPrivatePauseRefusesEveryRead(t *testing.T) {
	r := start10(t, nil)
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	id := r.sessionID()
	if _, _, err := r.svc.Manager().Pause(context.Background(), operator, id,
		session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseManual, Private: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ tool, args string }{
		{"snapshot", `{}`}, {"read", `{}`}, {"screenshot", `{}`},
		{"tabs", `{"action":"list"}`}, {"dialog", `{"action":"list"}`}, {"downloads", `{}`},
		{"network", `{"action":"list"}`}, {"network", `{"action":"har"}`}, {"network", `{"action":"stats"}`},
		{"network", `{"action":"routes"}`}, {"console", `{}`}, {"events", `{}`},
		{"wait", `{"for":"time","value":"10"}`},
	} {
		text, res := r.call(c.tool, c.args)
		if !res.IsError() || res.Error == nil || res.Error.Code != session.CodePaused {
			t.Errorf("%s %s under a private pause:\n%s", c.tool, c.args, text)
		}
	}
}

// Under a private pause, what the person opens must not reach the agent through the session's
// description either (session get and list carry the page's address).
func TestReviewPrivatePauseSessionInfoShowsThePage(t *testing.T) {
	r := start10(t, nil)
	// The page the person works in is the session's first tab (as in a kept profile whose
	// window shows one tab).
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	for _, tb := range []string{"t1"} {
		r.call("tabs", `{"action":"close","tab":"`+tb+`"}`)
	}
	r.must("open", `{"url":"https://app.test/r10/private","wait_until":"domcontentloaded"}`)
	id := r.sessionID()
	if _, _, err := r.svc.Manager().Pause(context.Background(), operator, id,
		session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseManual, Private: true}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(r.activeURL(id), privateMarker) {
		if time.Now().After(deadline) {
			t.Fatal("the page did not move on")
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, c := range []struct{ tool, args string }{
		{"session", `{"action":"get"}`}, {"session", `{"action":"list"}`}, {"human", `{"action":"status"}`},
	} {
		text, res := r.call(c.tool, c.args)
		b, _ := json.Marshal(res)
		if strings.Contains(text, privateMarker) || strings.Contains(string(b), privateMarker) {
			t.Errorf("%s %s shows the person's private page:\n%s", c.tool, c.args, text)
		}
	}
}

// A read the agent started before a private pause (a wait for the page to change) must not
// return what the person's page shows once the pause is private.
func TestReviewReadInFlightSeesPrivatePage(t *testing.T) {
	r := start10(t, nil)
	r.must("open", `{"url":"https://app.test/r10/private-slow"}`)
	id := r.sessionID()
	done := make(chan string, 1)
	go func() {
		text, res := r.call("wait", `{"for":"url","value":"account","timeout_ms":20000}`)
		b, _ := json.Marshal(res)
		done <- text + "\n" + string(b)
	}()
	time.Sleep(300 * time.Millisecond) // the wait is running
	if _, _, err := r.svc.Manager().Pause(context.Background(), operator, id,
		session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseManual, Private: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case out := <-done:
		if strings.Contains(out, privateMarker) {
			t.Errorf("a read begun before the private pause returned the person's page:\n%s", out)
		}
	case <-time.After(40 * time.Second):
		t.Fatal("the wait did not return")
	}
}

// activeTitle is the title of the session's page, from a snapshot's header (the tab list's
// titles are not refreshed on every change).
func (r *rig) activeTitle(id string) string {
	r.t.Helper()
	text, _ := r.call("snapshot", `{"session":"`+id+`","max_tokens":200}`)
	for _, l := range strings.Split(text, "\n") {
		i := strings.Index(l, "len:")
		if i < 0 {
			i = strings.Index(l, "pw:")
		}
		if i >= 0 && strings.HasPrefix(l, "# ") {
			f := strings.Fields(l[i:])
			return f[0]
		}
	}
	return ""
}

// A pause that starts while text is being typed key by key stops the typing: once Pause has
// returned, not one more character reaches the field, and the call fails with SESSION_PAUSED.
// A secret is never left half-typed: it goes in as one input event, so the field holds all of
// it or none.
func TestReviewPauseStopsTypingAndSecretsGoInWhole(t *testing.T) {
	r := start10(t, nil)
	r.must("session", `{"action":"create","name":"slow","humanize":"careful"}`)
	r.must("open", `{"session":"slow","url":"https://app.test/r10/typing"}`)
	id := r.svc.Manager().Lookup("slow").ID()
	text := strings.Repeat("slow typing ", 20)
	done := make(chan string, 1)
	go func() {
		out, _ := r.call("act", `{"session":"slow","action":"type","target":"#tx","text":"`+text+`"}`)
		done <- out
	}()
	// Reads of the page wait while the typing runs, so the pause comes after a fixed time in
	// which careful typing has started but not finished.
	time.Sleep(4 * time.Second)
	pausedAt := time.Now()
	if _, _, err := r.svc.Manager().Pause(context.Background(), operator, id,
		session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseManual}); err != nil {
		t.Fatal(err)
	}
	at := r.activeTitle(id)
	t.Logf("Pause took %s; the field then held %s", time.Since(pausedAt).Round(time.Millisecond), at)
	time.Sleep(2 * time.Second)
	if later := r.activeTitle(id); at != later {
		t.Errorf("characters were typed after the pause took effect: %s, then %s", at, later)
	}
	if at == "len:"+strconv.Itoa(len(text)) {
		t.Errorf("the typing was not stopped: the whole text went in (%s)", at)
	}
	select {
	case out := <-done:
		if !strings.Contains(out, "SESSION_PAUSED") {
			t.Errorf("the interrupted call answered:\n%s", out)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the call did not return")
	}
	if _, err := r.svc.Manager().Resume(context.Background(), operator, id); err != nil {
		t.Fatal(err)
	}

	// A secret: the field's length jumps from 0 to the whole value in one input event.
	value := strings.Repeat("Qz7-", 30)
	if err := r.svc.HostSecrets().Set(id, []runtime.HostSecret{{Name: "LONG_PASS", Value: value, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	r.must("open", `{"session":"slow","url":"https://app.test/r10/typing"}`)
	out := r.must("fill", `{"session":"slow","target":"#pw","value":"<secret>LONG_PASS</secret>"}`)
	if strings.Contains(out, "Qz7-Qz7") {
		t.Errorf("the fill's answer shows the value:\n%s", out)
	}
	if got := r.activeTitle(id); got != "pw:1:"+strconv.Itoa(len(value)) {
		t.Errorf("the secret did not go in as one input event: %s", got)
	}
}
