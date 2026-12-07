package hitltest

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

const (
	cookieValue   = "Cookie-Secret-Value-9182"
	oneTimeCode   = "OneTimeCode-55107"
	providedValue = "Provided-Secret-Value-3376"
)

var operator = session.Caller{Owner: "api:operator", Human: true}

type syncLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncLog) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncLog) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type rig struct {
	t     *testing.T
	a     *agent.Agent
	svc   *runtime.Service
	reg   *tools.Registry
	dirs  config.Dirs
	ctx   context.Context
	owner string
	mu    sync.Mutex
	out   strings.Builder
	logs  *syncLog
}

func html(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

// start runs an engine on a real browser with pages for these tests; cfg changes its settings.
func start(t *testing.T, cfg func(*config.Config)) *rig {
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
	// The person "signs in" on these pages: the page moves on by itself after a moment.
	site.HandleFunc("app.test", "GET /hitl/login", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Sign in</title><p>Sign in</p><script>setTimeout(()=>{location.href='/hitl/home?code=`+oneTimeCode+`'}, 1500)</script>`)
	})
	site.HandleFunc("app.test", "GET /hitl/home", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Home</title><p>Welcome</p>`)
	})
	site.HandleFunc("app.test", "GET /hitl/cookie-login", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Sign in</title><script>setTimeout(()=>{document.cookie='sid=`+cookieValue+`; path=/; secure; max-age=3600'}, 1500)</script>`)
	})
	site.HandleFunc("app.test", "GET /hitl/stuck", func(w http.ResponseWriter, _ *http.Request) {
		html(w, 200, `<!doctype html><title>Sign in</title><p>Nobody comes</p>`)
	})
	// A CAPTCHA interstitial as a bot-protection vendor serves it.
	site.HandleFunc("app.test", "GET /hitl/wall", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-DataDome", "protected")
		html(w, http.StatusForbidden, `<!doctype html><title>app.test</title><p>Please enable JS and disable any ad blocker</p>
<iframe src="https://geo.captcha-delivery.com/captcha/?initialCid=x" width="400" height="300"></iframe>`)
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

// call runs a tool as the agent and renders the answer as a transport does.
func (r *rig) call(tool, args string) (string, *tools.Result) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.ctx, 90*time.Second)
	defer cancel()
	res := r.reg.Invoke(ctx, &tools.Call{Tool: tool, Args: json.RawMessage(args), Owner: r.owner})
	text := r.a.Render(res, tools.ModeText)
	r.mu.Lock()
	r.out.WriteString(text + "\n" + r.a.Render(res, tools.ModeJSON) + "\n")
	r.mu.Unlock()
	return text, res
}

func (r *rig) must(tool, args string) string {
	r.t.Helper()
	text, res := r.call(tool, args)
	if res.IsError() {
		r.t.Fatalf("%s %s failed:\n%s", tool, args, text)
	}
	return text
}

func (r *rig) wantCode(tool, args, code string) string {
	r.t.Helper()
	text, res := r.call(tool, args)
	if !res.IsError() || res.Error == nil || string(res.Error.Code) != code {
		r.t.Fatalf("%s %s: want %s, got:\n%s", tool, args, code, text)
	}
	return text
}

// events is everything on the bus, as JSON: what agents are no longer shown (events from before
// the service learned a value) included.
func (r *rig) events() string {
	evs, _, _ := r.svc.Bus().ReadSince(events.Filter{Session: events.AllSessions, Stale: true}, 0, 10000)
	b, _ := json.Marshal(evs)
	return string(b)
}

// everything is all the text the agent, the bus, the logs and the secret-use log hold.
func (r *rig) everything() string {
	r.mu.Lock()
	out := r.out.String()
	r.mu.Unlock()
	var files strings.Builder
	matches, _ := filepath.Glob(filepath.Join(r.dirs.Logs, "*"))
	for _, m := range matches {
		b, _ := os.ReadFile(m)
		files.Write(b)
	}
	return out + r.events() + r.logs.String() + files.String()
}

func (r *rig) sessionID() string {
	r.t.Helper()
	list := r.svc.Manager().List(operator).Sessions
	if len(list) != 1 {
		r.t.Fatalf("%d sessions", len(list))
	}
	return list[0].ID
}

// A paused session refuses driving calls (saying who paused, why and what to do) and leaves the
// page as it was; reads still work. Only the operator ends an operator pause.
func TestPausedSessionRefusesDrivingAllowsReads(t *testing.T) {
	r := start(t, nil)
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	id := r.sessionID()
	ctx := context.Background()
	if _, _, err := r.svc.Manager().Pause(ctx, operator, id, session.PauseRequest{By: session.PauseByOperator,
		Kind: session.PauseManual, Reason: "checking the basket"}); err != nil {
		t.Fatal(err)
	}
	text := r.wantCode("click", `{"target":"#b"}`, "SESSION_PAUSED")
	for _, want := range []string{"the operator", "checking the basket", "session.resumed"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, text)
		}
	}
	r.wantCode("open", `{"url":"https://app.test/hitl/home"}`, "SESSION_PAUSED")
	r.wantCode("fill", `{"target":"#pw","value":"x"}`, "SESSION_PAUSED")
	r.wantCode("human", `{"action":"resume"}`, "SESSION_PAUSED")
	// Reads work, and show the page untouched.
	if snap := r.must("snapshot", `{}`); !strings.Contains(snap, "Form") || strings.Contains(snap, "clicked") {
		t.Errorf("snapshot:\n%s", snap)
	}
	r.must("read", `{}`)
	r.must("screenshot", `{}`)
	r.must("tabs", `{"action":"list"}`)
	if st := r.must("human", `{"action":"status"}`); !strings.Contains(st, "checking the basket") {
		t.Errorf("status:\n%s", st)
	}
	if _, err := r.svc.Manager().Resume(ctx, operator, id); err != nil {
		t.Fatal(err)
	}
	r.must("click", `{"target":"#b"}`)
	ev := r.events()
	for _, want := range []string{`"session.paused"`, `"session.resumed"`, `"resumed_by":"operator"`} {
		if !strings.Contains(ev, want) {
			t.Errorf("events lack %s", want)
		}
	}
	// The agent's own pause: it may end it itself.
	r.must("human", `{"action":"pause","reason":"solve the puzzle"}`)
	r.wantCode("click", `{"target":"#b"}`, "SESSION_PAUSED")
	r.must("human", `{"action":"resume"}`)
	r.must("click", `{"target":"#b"}`)
}

// With walls.on_detect = pause, a CAPTCHA page pauses the session for a person; the agent cannot
// lift that pause, the operator can.
func TestWallPausesTheSession(t *testing.T) {
	r := start(t, func(c *config.Config) { c.Walls.OnDetect = "pause" })
	text, res := r.call("open", `{"url":"https://app.test/hitl/wall"}`)
	if res.IsError() || !strings.Contains(text, "paused") {
		t.Fatalf("open of the wall:\n%s", text)
	}
	id := r.sessionID()
	p, ok := r.svc.Manager().PauseOf(id)
	if !ok || p.By != session.PauseByAuto || p.Kind != session.PauseWall {
		t.Fatalf("pause = %+v %v", p, ok)
	}
	if text := r.wantCode("click", `{"target":"p"}`, "SESSION_PAUSED"); !strings.Contains(text, "the service") {
		t.Errorf("refusal:\n%s", text)
	}
	r.wantCode("human", `{"action":"resume"}`, "SESSION_PAUSED")
	if _, err := r.svc.Manager().Resume(context.Background(), operator, id); err != nil {
		t.Fatal(err)
	}
	r.must("open", `{"url":"https://app.test/hitl/home"}`)
	// A session without a window cannot be taken over; nothing changes.
	if _, err := r.svc.Takeover(context.Background(), operator, id, ""); err == nil || !strings.Contains(err.Error(), "SESSION_HEADLESS") {
		t.Errorf("takeover of a headless session: %v", err)
	}
	if _, paused := r.svc.Manager().PauseOf(id); paused {
		t.Error("a refused takeover paused the session")
	}
}

// The wall that pauses a session is in the event log before the pause, so a pause that hides
// the page from agents does not hide the wall that caused it: once the session is handed back,
// the agent reads it.
func TestWallEventPrecedesItsPrivatePause(t *testing.T) {
	r := start(t, func(c *config.Config) { c.Walls.OnDetect = "pause"; c.HITL.AgentReadsWhilePaused = false })
	if text, res := r.call("open", `{"url":"https://app.test/hitl/wall"}`); res.IsError() || !strings.Contains(text, "paused") {
		t.Fatalf("open of the wall:\n%s", text)
	}
	id := r.sessionID()
	all := r.svc.Bus().Read(events.Filter{Session: id, Private: true, Types: []string{runtime.EventWall, session.EventPaused}}, 0, 0).Events
	if len(all) != 2 || all[0].Type != runtime.EventWall || all[1].Type != session.EventPaused || all[0].Private {
		t.Fatalf("events = %+v", all)
	}
	if _, err := r.svc.Manager().Resume(context.Background(), operator, id); err != nil {
		t.Fatal(err)
	}
	if ev := r.must("events", `{"since":0,"types":["stealth.wall"]}`); !strings.Contains(ev, "stealth.wall") {
		t.Errorf("the agent does not see the wall that paused its session:\n%s", ev)
	}
}

// human login opens the page, pauses, and returns once the condition holds: never with a cookie
// value or the page's one-time code. A login that times out leaves the pause in place.
func TestLoginConditions(t *testing.T) {
	r := start(t, nil)
	text := r.must("human", `{"action":"login","url":"https://app.test/hitl/login","until":"url_contains:/hitl/home","timeout_ms":30000}`)
	if !strings.Contains(text, "url_contains") {
		t.Errorf("url login:\n%s", text)
	}
	id := r.sessionID()
	if _, paused := r.svc.Manager().PauseOf(id); paused {
		t.Error("the login left its pause")
	}
	text = r.must("human", `{"action":"login","url":"https://app.test/hitl/cookie-login","until":"cookie:sid","timeout_ms":30000}`)
	if !strings.Contains(text, "cookie") {
		t.Errorf("cookie login:\n%s", text)
	}
	r.wantCode("human", `{"action":"login","url":"https://app.test/hitl/stuck","until":"title_contains:Dashboard","timeout_ms":1500}`, "LOGIN_TIMEOUT")
	if p, paused := r.svc.Manager().PauseOf(id); !paused || p.Kind != session.PauseLogin {
		t.Errorf("after a timeout the pause is %+v %v", p, paused)
	}
	r.must("human", `{"action":"cancel"}`)
	r.must("snapshot", `{}`)
	// No cookie value anywhere; the login's answers carry the final address without its query
	// (the page's own network events keep full addresses, as for any page).
	if strings.Contains(r.everything(), cookieValue) {
		t.Error("the cookie value reached the output, events or logs")
	}
	r.mu.Lock()
	out := r.out.String()
	r.mu.Unlock()
	if strings.Contains(out, oneTimeCode) {
		t.Error("the one-time code in the final address reached the agent")
	}
}

// A sign-in's pause is the service's and private by default: the agent neither reads the page
// nor ends the pause while the person signs in. Once LOGIN_TIMEOUT was returned the agent may
// give the sign-in up, and the tab is left on about:blank before it gets the session back.
func TestLoginIsPrivateAndGivingUpClearsThePage(t *testing.T) {
	r := start(t, nil)
	r.wantCode("human", `{"action":"login","url":"https://app.test/hitl/stuck","timeout_ms":1500}`, "LOGIN_TIMEOUT")
	id := r.sessionID()
	p, paused := r.svc.Manager().PauseOf(id)
	if !paused || p.By != session.PauseByAuto || p.Kind != session.PauseLogin || !p.Private {
		t.Fatalf("the sign-in's pause is %+v %v", p, paused)
	}
	r.wantCode("snapshot", `{}`, "SESSION_PAUSED")
	r.wantCode("open", `{"url":"https://app.test/hitl/form"}`, "SESSION_PAUSED")
	r.must("human", `{"action":"resume"}`)
	if _, paused := r.svc.Manager().PauseOf(id); paused {
		t.Fatal("giving the sign-in up left the pause")
	}
	text := r.must("tabs", `{"action":"list"}`)
	if strings.Contains(text, "/hitl/stuck") || !strings.Contains(text, "about:blank") {
		t.Errorf("the tab after giving up:\n%s", text)
	}
}

// secret request blocks until the operator provides the value, and returns only that it was
// provided. The value then fills a field, and is nowhere in the output, events or logs; the
// secret-use log records the request, the answer and the use.
func TestSecretRequestRoundTrip(t *testing.T) {
	r := start(t, nil)
	r.must("open", `{"url":"https://app.test/hitl/form"}`)
	done := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if reqs := r.svc.SecretRequests(); len(reqs) > 0 {
				q := reqs[0]
				_, _, err := r.svc.ProvideSecret(q.ID, []byte(providedValue), nil)
				if err == nil && (q.Name != "NEW_PASS" || q.Purpose != "Sign in to app.test" || !q.SitesMatchPage) {
					err = fmt.Errorf("request = %+v", q)
				}
				done <- err
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		done <- fmt.Errorf("no request came")
	}()
	text := r.must("secret", `{"action":"request","name":"NEW_PASS","purpose":"Sign in to app.test","domains":["app.test"]}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "provided") || !strings.Contains(text, "NEW_PASS") {
		t.Errorf("request answer:\n%s", text)
	}
	r.must("fill", `{"target":"#pw","value":"<secret>NEW_PASS</secret>"}`)
	if ev := r.events(); !strings.Contains(ev, `"secret.requested"`) || !strings.Contains(ev, `"secret.provided"`) {
		t.Errorf("events: %s", ev)
	}
	// An agent reads the answer, and not the request: the request, with the purpose the agent
	// wrote, is from before the value was known.
	if ev := r.must("events", `{"since":0}`); strings.Contains(ev, "secret.requested") || strings.Contains(ev, "Sign in to app.test") ||
		!strings.Contains(ev, "secret.provided") || !strings.Contains(ev, "earlier events not shown") {
		t.Errorf("the events an agent reads after the answer:\n%s", ev)
	}
	es, _, err := secretlog.Read(r.dirs.Logs, 0)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range es {
		if e.Name == "NEW_PASS" {
			actions = append(actions, e.Action)
		}
	}
	if got := strings.Join(actions, ","); got != "requested,provided,used" {
		t.Errorf("secret-use log: %q (%+v)", got, es)
	}
	if strings.Contains(r.everything(), providedValue) {
		t.Error("the value reached the output, events or logs")
	}
}
