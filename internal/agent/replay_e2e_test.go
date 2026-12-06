package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/record/replay"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// The sign-in page in its variants: base as recorded; attrs with every id renamed to a generated
// one, the test ids gone and the button moved before the fields; text with the button renamed
// (its id kept, its test id gone); dup with two buttons of the same name and no ids or test ids.
const rpLogin = `<!doctype html><meta charset="utf-8"><title>Sign in</title><main><h1>Welcome back</h1>
<form id="%[1]s" method="post" action="/rp/login">%[2]s
<p><label for="%[3]s">Email</label><input id="%[3]s" name="email" %[4]s></p>
<p><label for="%[5]s">Password</label><input id="%[5]s" name="password" type="password" %[6]s></p>
%[7]s</form></main>`

func rpLoginPage(variant string) string {
	button := `<button id="go" type="submit" data-testid="submit">Sign in</button>`
	switch variant {
	case "attrs":
		b := `<div class="top"><button id="b-77a1c2d3e4" type="submit">Sign in</button></div>`
		return fmt.Sprintf(rpLogin, "f-9e8d7c6b5a", b, "i-1029384756", "", "i-5647382910", "", "")
	case "text":
		return fmt.Sprintf(rpLogin, "login", "", "email", `data-testid="email"`, "pw", `data-testid="pw"`,
			`<button id="go" type="submit">Log in</button>`)
	case "dup":
		return fmt.Sprintf(rpLogin, "login", `<button type="submit">Sign in</button>`, "email", `data-testid="email"`, "pw", `data-testid="pw"`,
			`<button type="submit">Sign in</button>`)
	}
	return fmt.Sprintf(rpLogin, "login", "", "email", `data-testid="email"`, "pw", `data-testid="pw"`, button)
}

type rpSite struct {
	variant    atomic.Value
	pauseHome  atomic.Bool
	signedIn   atomic.Int32
	lastEmail  atomic.Value
	onHomeHook func()
}

func startReplayRig(t *testing.T) (*rig, *rpSite) {
	t.Helper()
	v := recVault(t)
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
		o.Config.Record.ReplayTimeoutMS = 3000
	})
	s := &rpSite{}
	s.variant.Store("base")
	s.lastEmail.Store("")
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
	r.svcSite.HandleFunc("app.test", "GET /rp/login", func(w http.ResponseWriter, _ *http.Request) {
		html(w, rpLoginPage(s.variant.Load().(string)))
	})
	r.svcSite.HandleFunc("app.test", "POST /rp/login", func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseForm()
		if req.PostForm.Get("password") != recVaultValue || req.PostForm.Get("email") == "" {
			html(w, `<!doctype html><title>Sign in failed</title><p>Wrong email or password</p>`)
			return
		}
		s.signedIn.Add(1)
		s.lastEmail.Store(req.PostForm.Get("email"))
		http.Redirect(w, req, "/rp/home", http.StatusSeeOther)
	})
	r.svcSite.HandleFunc("app.test", "GET /rp/home", func(w http.ResponseWriter, _ *http.Request) {
		if s.pauseHome.Load() && s.onHomeHook != nil {
			s.onHomeHook()
		}
		html(w, `<!doctype html><title>Dashboard</title><main><h1>Dashboard</h1><nav><a href="/rp/invoices">Invoices</a> <a href="/rp/settings">Settings</a></nav></main>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /rp/invoices", func(w http.ResponseWriter, _ *http.Request) {
		html(w, fmt.Sprintf(`<!doctype html><title>Invoices</title><main><h1>Invoices of %s</h1></main>`, s.lastEmail.Load()))
	})
	return r, s
}

// runResult decodes a record run result's replay data.
func runInfo(t *testing.T, res *tools.Result) map[string]any {
	t.Helper()
	b, _ := json.Marshal(res.Data)
	var d struct {
		Replay map[string]any `json:"replay"`
	}
	_ = json.Unmarshal(b, &d)
	if d.Replay == nil {
		t.Fatalf("no replay data in %+v", res)
	}
	return d.Replay
}

// A recorded sign-in (address, a typed email, a vault secret, a click to the next page and a
// link) is saved as a script, run without a model in a fresh session, run again on pages that
// changed, and stopped with the step and the reason where the change is too big, at a pause and
// at a secret it may not use. No file, result, event or log line holds the secret.
func TestReplayRealBrowser(t *testing.T) {
	r, site := startReplayRig(t)
	r.must("open", `{"url":"https://app.test/rp/login"}`)
	r.must("fill", `{"target":"#email","value":"ops@app.test"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>VPASS</secret>"}`)
	r.must("click", `{"target":"text=Sign in"}`)
	r.must("snapshot", `{}`)
	r.must("click", `{"target":"text=Invoices"}`)
	if site.signedIn.Load() != 1 {
		t.Fatalf("the recorded sign-in did not reach the site")
	}

	// Save: the email becomes a parameter, the secret stays a named placeholder.
	_, res := r.call("record", `{"action":"save","name":"app.test/login","params":{"email":"ops@app.test"}}`)
	if res.IsError() || len(res.Artifacts) != 1 {
		t.Fatalf("save: %+v", res)
	}
	path := res.Artifacts[0].Path
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recLeak(t, "the script file", body)
	s, err := replay.Parse(body, 0)
	if err != nil {
		t.Fatalf("the saved script does not parse: %v\n%s", err, body)
	}
	if len(s.Steps) != 5 || s.Steps[0].Tool != "open" || s.Steps[3].Tool != "click" || len(s.Params) != 1 || s.Params[0].Name != "email" {
		t.Fatalf("script:\n%s", body)
	}
	if got := s.SecretNames(); len(got) != 1 || got[0] != "VPASS" || !strings.Contains(string(body), "<secret>VPASS</secret>") ||
		!strings.Contains(string(body), "{{email}}") {
		t.Errorf("secrets %v in\n%s", got, body)
	}
	if e := s.Steps[3].Expect; e == nil || e.URL != "https://app.test/rp/home" {
		t.Errorf("the sign-in click expects %+v", e)
	}
	if m := permtest.Perm(t, path); m != 0o600 {
		t.Errorf("script file mode %v", m)
	}
	// Saving again under the same name never overwrites.
	if _, res := r.call("record", `{"action":"save","name":"app.test/login"}`); !res.IsError() || res.Error.Code != replay.CodeExists {
		t.Errorf("a second save: %+v", res)
	}
	// A parameter value that is a secret is refused, and not echoed: the call is refused whole
	// before the replay code sees it, as every call whose arguments hold a stored value is.
	if text, res := r.call("record", `{"action":"save","name":"app.test/x","params":{"pw":"`+recVaultValue+`"}}`); !res.IsError() ||
		res.Error.Code != vault.CodeInputRefused || strings.Contains(text, recVaultValue[:8]) {
		t.Errorf("a secret value as a parameter: %s", text)
	}
	// The secret as a parameter: a secret parameter, which takes a reference at run time.
	if _, res := r.call("record", `{"action":"save","name":"app.test/login-pw","params":{"email":"ops@app.test","pw":"<secret>VPASS</secret>"}}`); res.IsError() {
		t.Fatalf("save with a secret parameter: %+v", res.Error)
	}

	// "./name" asks for the session's own copy: it is found there (and then wants its
	// parameter), and a name the session does not have is not looked up in the library.
	if _, res := r.call("record", `{"action":"run","name":"./app.test/login"}`); !res.IsError() || res.Error.Code != replay.CodeParamMissing {
		t.Errorf("run of the session's copy without params: %+v", res.Error)
	}
	if _, res := r.call("record", `{"action":"run","name":"./app.test/none"}`); !res.IsError() || res.Error.Code != replay.CodeNotFound {
		t.Errorf("run of a session copy that does not exist: %+v", res.Error)
	}

	// The operator installs the scripts; a fresh session runs them.
	installScript(t, r, path, "app.test/login")
	installScript(t, r, filepath.Join(filepath.Dir(path), "login-pw.json"), "app.test/login-pw")
	r.must("session", `{"action":"close"}`)

	site.lastEmail.Store("")
	_, res = r.call("record", `{"action":"run","name":"app.test/login","params":{"email":"dev@app.test"}}`)
	if res.IsError() {
		t.Fatalf("run in a fresh session: %+v\n%v", res.Error, res.Data)
	}
	info := runInfo(t, res)
	if info["steps_ok"] != float64(5) && fmt.Sprint(info["steps_ok"]) != "5" {
		t.Errorf("steps ok: %v", info)
	}
	if !strings.HasSuffix(res.URL, "/rp/invoices") || site.lastEmail.Load() != "dev@app.test" {
		t.Errorf("end state: url %s, signed in as %v", res.URL, site.lastEmail.Load())
	}
	if h, _ := info["healed"].([]any); len(h) != 0 {
		t.Errorf("an unchanged page healed: %v", h)
	}
	if text := r.must("read", `{}`); !strings.Contains(text, "Invoices of dev@app.test") {
		t.Errorf("the page after the run:\n%s", text)
	}
	runSession := res.Session

	// Each step went into the action log as its own entry, marked as the run's.
	st := r.svc.Recordings()
	pg, err := st.Read(runSession, record.Query{})
	if err != nil {
		t.Fatal(err)
	}
	marked := 0
	for _, e := range pg.Entries {
		if e.Source == record.SourceReplay && strings.HasPrefix(e.Replay, info["run"].(string)+":s") {
			marked++
		}
	}
	if marked != 5 {
		t.Errorf("%d entries of the run in the log: %+v", marked, pg.Entries)
	}

	// Changed page: ids renamed, test ids gone, the button moved. The fallback order finds each
	// element again.
	site.variant.Store("attrs")
	_, res = r.call("record", `{"action":"run","name":"app.test/login","params":{"email":"qa@app.test"}}`)
	if res.IsError() {
		t.Fatalf("run on the changed page: %+v\n%v", res.Error, res.Data)
	}
	info = runInfo(t, res)
	healed, _ := info["healed"].([]any)
	if len(healed) < 3 || site.lastEmail.Load() != "qa@app.test" {
		t.Errorf("healed %v, signed in as %v", healed, site.lastEmail.Load())
	}
	t.Logf("healed on the changed page: %v", healed)

	// Button renamed and its test id gone: only its CSS path still matches, which is not enough.
	site.variant.Store("text")
	text, res := r.call("record", `{"action":"run","name":"app.test/login","params":{"email":"qa@app.test"}}`)
	if !res.IsError() || res.Error.Code != replay.CodeLocatorNotFound {
		t.Fatalf("run on the renamed button: %s", text)
	}
	info = runInfo(t, res)
	if info["step"] != "s4" || fmt.Sprint(info["steps_ok"]) != "3" || info["acted"] != false {
		t.Errorf("stopped at %v (ok %v, acted %v)", info["step"], info["steps_ok"], info["acted"])
	}
	find, _ := info["find"].(map[string]any)
	if c, _ := find["candidates"].([]any); len(c) == 0 || !strings.Contains(fmt.Sprint(c), "Log in") {
		t.Errorf("candidates: %v", find)
	}
	if rest, _ := info["remaining"].([]any); len(rest) != 2 {
		t.Errorf("remaining: %v", info["remaining"])
	}

	// Two buttons of that name: ambiguous, nothing clicked.
	site.variant.Store("dup")
	before := site.signedIn.Load()
	_, res = r.call("record", `{"action":"run","name":"app.test/login","params":{"email":"qa@app.test"}}`)
	if !res.IsError() || res.Error.Code != replay.CodeLocatorAmbiguous || site.signedIn.Load() != before {
		t.Errorf("run with two buttons: %+v", res.Error)
	}
	site.variant.Store("base")

	// Parameters: missing, unknown, a literal for a secret parameter, a secret value.
	for args, code := range map[string]string{
		`{"action":"run","name":"app.test/login"}`:                                                            string(replay.CodeParamMissing),
		`{"action":"run","name":"app.test/login","params":{"email":"a@b.c","x":"1"}}`:                         string(replay.CodeParamInvalid),
		`{"action":"run","name":"app.test/login-pw","params":{"email":"a@b.c","pw":"hunter2"}}`:               string(replay.CodeParamInvalid),
		`{"action":"run","name":"app.test/login","params":{"email":"` + recVaultValue + `"}}`:                 string(vault.CodeInputRefused),
		`{"action":"run","name":"app.test/nope"}`:                                                             string(replay.CodeNotFound),
		`{"action":"run","name":"../../etc/passwd"}`:                                                          string(replay.CodeInvalid),
		`{"action":"run","name":"app.test/login-pw","params":{"email":"a@b.c","pw":"<secret>NOPE</secret>"}}`: string(replay.CodeSecretDenied),
	} {
		text, res := r.call("record", args)
		if !res.IsError() || string(res.Error.Code) != code {
			t.Errorf("%s: want %s, got\n%s", args, code, text)
		}
		if strings.Contains(text, recVaultValue[:8]) {
			t.Errorf("%s: the answer shows the secret", args)
		}
	}
	// The missing secret stopped the run at the step that types it, before anything was typed.
	_, res = r.call("record", `{"action":"run","name":"app.test/login-pw","params":{"email":"a@b.c","pw":"<secret>NOPE</secret>"}}`)
	if info := runInfo(t, res); info["step"] != "s3" {
		t.Errorf("a missing secret stopped the run at %v", info["step"])
	}
	// The real secret by reference works.
	if _, res := r.call("record", `{"action":"run","name":"app.test/login-pw","params":{"email":"pw@app.test","pw":"<secret>VPASS</secret>"}}`); res.IsError() ||
		site.lastEmail.Load() != "pw@app.test" {
		t.Errorf("run with the secret by reference: %+v", res.Error)
	}

	// A pause stops the run: before it starts, and in the middle (a person takes the session
	// while the dashboard loads).
	op := session.Caller{Owner: "dashboard", Human: true}
	pctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := r.svc.Manager().Pause(pctx, op, runSession, session.PauseRequest{By: session.PauseByOperator,
		Kind: session.PauseManual, Reason: "checking"}); err != nil {
		t.Fatal(err)
	}
	_, res = r.call("record", `{"action":"run","name":"app.test/login","params":{"email":"p@app.test"}}`)
	if !res.IsError() || res.Error.Code != replay.CodePaused || runInfo(t, res)["step"] != "s1" {
		t.Errorf("run while paused: %+v", res.Error)
	}
	if _, err := r.svc.Manager().Resume(pctx, op, runSession); err != nil {
		t.Fatal(err)
	}
	site.onHomeHook = func() {
		site.pauseHome.Store(false)
		go func() {
			_, _, _ = r.svc.Manager().Pause(pctx, op, runSession, session.PauseRequest{By: session.PauseByOperator,
				Kind: session.PauseManual, Reason: "checking the dashboard"})
		}()
		time.Sleep(300 * time.Millisecond)
	}
	site.pauseHome.Store(true)
	_, res = r.call("record", `{"action":"run","name":"app.test/login","params":{"email":"m@app.test"}}`)
	if !res.IsError() || res.Error.Code != replay.CodePaused {
		t.Errorf("run paused midway: %+v", res.Error)
	} else if info := runInfo(t, res); info["step"] != "s4" && info["step"] != "s5" {
		t.Errorf("paused midway at %v", info["step"])
	}
	_, _ = r.svc.Manager().Resume(pctx, op, runSession)

	// Nothing holds the secret: the scripts, the log, the events, every answer.
	_ = filepath.WalkDir(r.svc.Replays().Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			recLeak(t, p, b)
		}
		return nil
	})
	_ = filepath.WalkDir(st.Root(), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			recLeak(t, p, b)
		}
		return nil
	})
	types := map[string]int{}
	for since := uint64(0); ; {
		pg := r.svc.Bus().Read(events.Filter{Session: events.AllSessions, Types: []string{"replay.*"}, Private: true}, since, events.MaxReadLimit)
		for _, e := range pg.Events {
			types[e.Type]++
			recLeak(t, "event "+e.Type, e.Data)
		}
		if !pg.More {
			break
		}
		since = pg.Next
	}
	for _, want := range []string{replay.EventStarted, replay.EventStep, replay.EventDone, replay.EventFailed, replay.EventHealed} {
		if types[want] == 0 {
			t.Errorf("no %s event (%v)", want, types)
		}
	}
	r.outMu.Lock()
	out := r.out.String()
	r.outMu.Unlock()
	recLeak(t, "agent output", []byte(out))
}

// installScript copies a script an agent saved into the operator's library.
func installScript(t *testing.T, r *rig, path, name string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Replays().Write(name, b, false); err != nil {
		t.Fatal(err)
	}
}
