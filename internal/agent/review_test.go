package agent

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

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

const (
	reviewPass = "Rev1ew-Host-Secret-Value-Qz7k"
	reviewPIN  = "73104429"
)

// reviewService is an engine without a browser yet, with host secrets for every session.
func reviewService(t *testing.T, launch func(*runtime.Options)) (*runtime.Service, *Agent, *syncLog) {
	t.Helper()
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	cfg.Browser.Headless = "true"
	cfg.Secrets.Source = runtime.SourceHost
	// These tests check the refusal of secrets on sites the agent scripted, as it was before the
	// automatic cleaning (scripted_sites off: marks for the session only). The cleaning has tests
	// of its own, which set auto or refuse.
	cfg.Secrets.ScriptedSites = runtime.ScriptedOff
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	logs := &syncLog{}
	headless := true
	o := runtime.Options{Config: cfg, Dirs: dirs, Version: "test", NoVault: true, Headless: &headless,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	if launch != nil {
		launch(&o)
	}
	svc, err := runtime.New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		svc.Close(ctx)
		logCloseFailures(t, logs)
	})
	// Host secrets belong to sessions: they are granted to the agents these tests call as, and
	// reach each session that agent holds.
	for _, owner := range []string{"review:a", "review:" + t.Name()} {
		if err := svc.HostSecrets().Grant(owner, []runtime.HostSecret{
			{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
			{Name: "PIN", Value: reviewPIN, Domains: []string{"app.test"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return svc, New(svc), logs
}

// logCloseFailures reports every browser close the service's log says could not be confirmed
// (BROWSER_CLOSE_INCOMPLETE), with the whole error and the close's timeline, so that what fails
// after it (a temporary directory that cannot be removed while a process holds it) says why. A
// close like that is not a failure of the test by itself.
func logCloseFailures(t testing.TB, logs *syncLog) {
	t.Helper()
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "could not be confirmed gone") || strings.Contains(l, string(launcher.CodeCloseIncomplete)) {
			t.Logf("browser close: %s", l)
		}
	}
}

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

// ---- without a browser ----

// maskResult re-encodes Data as JSON, masks it and decodes it again. A secret that appears as a
// JSON number turns into `[secret:PIN]` outside a string, the decode fails, and Data is kept
// unmasked (fail open). Render masks again, but the JSON envelope is then not valid JSON.
func TestReviewMaskResultFailsOpenOnNumbers(t *testing.T) {
	_, a, _ := reviewService(t, nil)
	r := &tools.Result{OK: true, Data: map[string]any{"value": float64(73104429)}}
	a.maskResult(r)
	if b, _ := json.Marshal(r.Data); strings.Contains(string(b), reviewPIN) {
		t.Errorf("maskResult left the secret in Data: %s", b)
	}
	if out := a.Render(r, tools.ModeJSON); !json.Valid([]byte(out)) {
		t.Errorf("the JSON envelope is not valid JSON after masking: %s", out)
	}
}

// Text renderers clip page-controlled strings before the mask runs; a secret that straddles the
// cut loses its tail, so the masker no longer recognises it and its first characters are shown.
func TestReviewTabsTextClipsSecretBeforeMasking(t *testing.T) {
	_, a, _ := reviewService(t, nil)
	title := strings.Repeat("x", 66) + reviewPass // the cut at 80 runes keeps 14 characters of it
	res := tabs.TabsResult{Active: "t1", Follow: "auto", Tabs: []tabs.TabInfo{{ID: "t1", Kind: "page", Title: title, URL: "https://app.test/"}}}
	r := &tools.Result{OK: true, Data: res, Text: renderTabs(res)}
	a.maskResult(r)
	out := a.Render(r, tools.ModeText)
	if strings.Contains(out, reviewPass[:14]) {
		t.Errorf("the first 14 characters of the secret are shown:\n%s", out)
	}
}

// Every string a result carries is masked, nested Data and map keys included.
func TestReviewResultMaskingCoversEveryField(t *testing.T) {
	_, a, _ := reviewService(t, nil)
	r := &tools.Result{
		OK: true, URL: "https://app.test/?p=" + reviewPass, Title: "t " + reviewPass, Text: "x" + reviewPass + "y",
		Notices:   []tools.Notice{{Type: "n", Text: reviewPass}},
		Snapshot:  &tools.Snapshot{Text: "textbox " + reviewPass},
		Artifacts: []tools.Artifact{{Path: "/tmp/" + reviewPass}},
		Data: map[string]any{reviewPass: []any{map[string]any{"deep": "a" + reviewPass + "b"}, "b64:" + "UmV2MWV3LUhvc3QtU2VjcmV0LVZhbHVlLVF6N2s="},
			"url": "https://app.test/?p=Rev1ew-Host-Secret-Value-Qz7k", "pct": "Rev1ew%2DHost%2DSecret%2DValue%2DQz7k"},
	}
	a.maskResult(r)
	for _, mode := range []tools.Mode{tools.ModeText, tools.ModeJSON} {
		out := a.Render(r, mode)
		if strings.Contains(out, reviewPass) || strings.Contains(out, "UmV2MWV3LUhvc3QtU2VjcmV0LVZhbHVlLVF6N2s") {
			t.Errorf("mode %v shows the secret:\n%s", mode, out)
		}
	}
	er := &tools.Result{}
	er, _ = a.finish(context.Background(), &tools.Call{Owner: "o"}, er, nil, fmt.Errorf("boom %s", reviewPass))
	if out := a.Render(er, tools.ModeText); strings.Contains(out, reviewPass) {
		t.Errorf("an error shows the secret: %s", out)
	}
}

// The secret tool never shows a value, and with secrets off it and every placeholder are refused.
func TestReviewSecretToolNeverShowsValues(t *testing.T) {
	_, a, _ := reviewService(t, nil)
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithCaller(context.Background(), session.Caller{Owner: "review:a"})
	for _, args := range []string{`{"action":"list"}`, `{"action":"describe","name":"APP_PASS"}`, `{"action":"request","name":"APP_PASS"}`,
		`{"action":"describe","name":"` + reviewPass + `"}`} {
		r := reg.Invoke(ctx, &tools.Call{Tool: "secret", Args: json.RawMessage(args), Owner: "review:a"})
		for _, mode := range []tools.Mode{tools.ModeText, tools.ModeJSON} {
			if out := a.Render(r, mode); strings.Contains(out, reviewPass) {
				t.Errorf("secret %s shows the value:\n%s", args, out)
			}
		}
	}
}

// ---- with a browser ----

type rig struct {
	t   *testing.T
	a   *Agent
	svc *runtime.Service
	reg *tools.Registry
	ctx context.Context
	out strings.Builder
	// outMu guards out: some tests call the rig from several goroutines.
	outMu sync.Mutex
	logs  *syncLog
	// svcSite is the test site, for pages a single test needs.
	svcSite *testsite.Site
}

const reviewForm = `<!doctype html><meta charset="utf-8"><title>%s</title>
<form onsubmit="event.preventDefault()"><input id="user" aria-label="User"><input id="pw" type="password" aria-label="Password">
<input id="c" aria-label="Other"></form>`

// browserTest skips in -short mode or without Chrome, and otherwise takes a browser slot for
// the test. A top-level test runs in parallel with the others: each test has its own browser,
// test site and service, and the slots (shared with every other test binary) bound how many
// browsers run at once, so this only fills the slots the package left idle. Subtests stay
// sequential within their parent.
func browserTest(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	if _, again := parallelTests.LoadOrStore(t, true); !again && !strings.Contains(t.Name(), "/") {
		t.Parallel()
	}
	browserslot.Acquire(t)
}

// parallelTests holds the tests browserTest has seen, so a test that starts a second rig does not
// call t.Parallel twice.
var parallelTests sync.Map

func startRig(t *testing.T) *rig {
	t.Helper()
	return startRigWith(t, nil)
}

// startRigWith is startRig with a change to the engine's options.
func startRigWith(t *testing.T, mod func(*runtime.Options)) *rig {
	t.Helper()
	browserTest(t)
	site := testsite.Start(t)
	for _, host := range []string{"app.test", "evil.test"} {
		host := host
		site.HandleFunc(host, "GET /agent-review/form", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, reviewForm, "Form on "+host)
		})
	}
	site.HandleFunc("app.test", "GET /agent-review/echo", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, reviewForm+`<button id="echo" type="button">Echo</button><script>
document.getElementById('echo').onclick = () => { const v = document.querySelector('#pw').value; document.title = 'Hi ' + v;
history.replaceState(null, '', '?p=' + encodeURIComponent(v)); console.log('typed', v); fetch('/agent-review/form?q=' + btoa(v));
document.body.insertAdjacentHTML('beforeend', '<p>' + v + '</p>'); };</script>`, "Echo form")
	})
	site.HandleFunc("app.test", "GET /agent-review/timer-confirm", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Timer</title><button id="b">Go</button><script>setTimeout(()=>confirm('continue?'), 1200)</script>`)
	})
	lo := chrometest.Options(t, site)
	svc, a, logs := reviewService(t, func(o *runtime.Options) {
		o.Launch = lo
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		}
		if mod != nil {
			mod(o)
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	rg := &rig{t: t, a: a, svc: svc, reg: reg, logs: logs, svcSite: site,
		ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		for _, s := range []string{rg.out.String(), logs.String()} {
			if strings.Contains(s, reviewPass) {
				t.Error("the secret reached the output or the log")
			}
		}
	})
	return rg
}

// call invokes a tool through the registry (with validation) and renders it as a transport does.
func (r *rig) call(tool, args string) (string, *tools.Result) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.ctx, 90*time.Second)
	defer cancel()
	res := r.reg.Invoke(ctx, &tools.Call{Tool: tool, Args: json.RawMessage(args), Owner: "review:" + r.t.Name()})
	text := r.a.Render(res, tools.ModeText)
	r.outMu.Lock()
	r.out.WriteString(text + "\n" + r.a.Render(res, tools.ModeJSON) + "\n")
	r.outMu.Unlock()
	if os.Getenv("REVIEW_TRACE") != "" {
		r.t.Logf("%s %s →\n%s", tool, args, text)
	}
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

func reverse(s string) string {
	b := []rune(s)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return string(b)
}

// There is no evaluate guard: right after a secret is typed, eval can read it back in any form
// the masker does not know (reversed here), and the value reaches the agent.
func TestReviewEvalReadsTypedSecretTransformed(t *testing.T) {
	r := startRig(t)
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	text, _ := r.call("eval", `{"expression":"document.querySelector('#pw').value.split('').reverse().join('')"}`)
	if strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset() // the leak is the finding; keep the clean-up check quiet
		t.Errorf("eval returned the typed secret, reversed, while the field still holds it:\n%s", text)
	}
}

// A multi-field fill whose secret is refused fails with BATCH_ABORTED (the page engine wraps the
// step error), so the batch's secretRefusal check misses it and continue_on_error runs the next
// steps although "a refused secret always stops".
func TestReviewBatchContinuesAfterRefusedMultiFieldFill(t *testing.T) {
	r := startRig(t)
	r.must("open", `{"url":"https://evil.test/agent-review/form"}`)
	_, res := r.call("batch", `{"continue_on_error":true,"steps":[
		{"tool":"fill","args":{"fields":{"#pw":"<secret>APP_PASS</secret>","#user":"ana"}}},
		{"tool":"fill","args":{"target":"#c","value":"typed-after-refusal"}}]}`)
	if !res.IsError() {
		t.Fatal("the batch did not report the refusal")
	}
	steps := countSteps(res)
	if steps != 1 {
		t.Errorf("%d steps ran; a refused secret must stop the batch at step 0 (error %s)", steps, res.Error.Code)
	}
}

// runWatched turns any failed action into OK when a JavaScript dialog opens on the tab while it
// runs, even when the dialog has nothing to do with the action: here a click on an element that
// does not exist is reported as a successful, page-changing click.
func TestReviewRunWatchedReportsFailedClickAsOK(t *testing.T) {
	r := startRig(t)
	r.must("open", `{"url":"https://app.test/agent-review/timer-confirm"}`)
	text, res := r.call("click", `{"target":"#does-not-exist"}`)
	if !res.IsError() {
		t.Errorf("a click on a missing element was reported as done:\n%s", text)
	}
}

// ---- properties that hold, with a browser ----

// A secret typed into a page never comes back through snapshot, read, eval, tabs, network,
// console, events, or a reflection in title and URL; a refused secret stops a batch even with
// continue_on_error; placeholders outside type/fill text are never expanded.
func TestReviewSecretNeverReturns(t *testing.T) {
	r := startRig(t)
	r.must("open", `{"url":"https://app.test/agent-review/echo"}`)
	r.must("fill", `{"fields":{"#user":"ana","#pw":"<secret>APP_PASS</secret>"}}`)
	// The page echoes the value into its title, the URL, the console and a request. (Its own
	// script does it, on a click: eval is refused while the field holds the secret.)
	r.must("click", `{"target":"#echo"}`)
	for _, c := range [][2]string{
		{"snapshot", `{}`}, {"read", `{}`}, {"read", `{"format":"html"}`}, {"tabs", `{"action":"list"}`},
		{"eval", `{"expression":"document.querySelector('#pw').value"}`}, {"eval", `{"expression":"btoa(document.querySelector('#pw').value)"}`},
		{"eval", `{"expression":"encodeURIComponent(document.title)"}`}, {"network", `{"action":"list"}`},
		{"console", `{}`}, {"events", `{}`}, {"session", `{"action":"get"}`}, {"wait", `{"for":"time","value":"200"}`},
	} {
		text, _ := r.call(c[0], c[1])
		if strings.Contains(text, reviewPass) {
			t.Errorf("%s %s shows the secret", c[0], c[1])
		}
	}
	// A placeholder in a URL or an expression is never expanded: it is refused.
	text, _ := r.call("eval", `{"expression":"'<secret>APP_PASS</secret>'.length"}`)
	if !strings.Contains(text, "SECRET_PLACEHOLDER_NOT_ALLOWED") {
		t.Errorf("a placeholder in an expression was not refused:\n%s", text)
	}
	// A single-field refusal stops the batch even with continue_on_error.
	r.must("open", `{"url":"https://evil.test/agent-review/form"}`)
	_, res := r.call("batch", `{"continue_on_error":true,"steps":[
		{"tool":"fill","args":{"target":"#pw","value":"<secret>APP_PASS</secret>"}},
		{"tool":"fill","args":{"target":"#c","value":"after"}}]}`)
	if steps := countSteps(res); !res.IsError() || steps != 1 {
		t.Errorf("a refused secret did not stop the batch: %d steps, error %v", steps, res.Error)
	}
	// A nested batch is refused.
	if _, res := r.call("batch", `{"steps":[{"tool":"batch","args":{"steps":[]}}]}`); !res.IsError() {
		t.Error("a nested batch ran")
	}
	if _, res := r.call("batch", `{"steps":[`+strings.Repeat(`{"tool":"wait","args":{"for":"time","value":"1"}},`, 50)+`{"tool":"wait","args":{"for":"time","value":"1"}}]}`); !res.IsError() {
		t.Error("a 51-step batch ran")
	}
}

// countSteps returns how many batch steps ran.
func countSteps(r *tools.Result) int {
	b, _ := json.Marshal(r.Data)
	var d struct {
		Steps []json.RawMessage `json:"steps"`
	}
	_ = json.Unmarshal(b, &d)
	return len(d.Steps)
}

// read cuts a large page at 64 KiB before masking (with MaskString, not MaskTail), so a secret the
// page shows across the cut is saved, and returned, with its first characters in clear.
func TestReviewReadCutKeepsSecretPrefix(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /agent-review/big", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// The read value is the JSON string `"# T\n\n<A…>\n\n<secret>`: 12 bytes before the
		// padding, so 65510 bytes of padding leave 14 bytes of the secret before the 64 KiB cut.
		fmt.Fprintf(w, `<!doctype html><title>T</title><p>%s</p><p>%s</p>`, strings.Repeat("A", 65510), reviewPass)
	})
	r.must("open", `{"url":"https://app.test/agent-review/big"}`)
	_, res := r.call("read", `{"save":true}`)
	if res.IsError() || len(res.Artifacts) != 1 {
		t.Fatalf("read save: %v", res.Error)
	}
	b, err := os.ReadFile(res.Artifacts[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), reviewPass[:14]) {
		t.Errorf("the saved read holds the first 14 characters of the secret: …%s", b[len(b)-40:])
	}
}

// Fuzz: whatever surrounds a secret in a result's strings, neither rendering shows it.
func FuzzReviewRenderMasks(f *testing.F) {
	f.Add("", "", 0)
	f.Add(strings.Repeat("é", 990), "\n\t", 1)
	f.Add("<b>", "&amp;", 2)
	f.Add("%", "%2", 3)
	svc, a := fuzzService(f)
	_ = svc
	f.Fuzz(func(t *testing.T, pre, post string, where int) {
		s := pre + reviewPass + post
		r := &tools.Result{OK: true}
		switch ((where % 6) + 6) % 6 {
		case 0:
			r.Title = s
		case 1:
			r.Notices = []tools.Notice{{Type: "x", Text: s}}
		case 2:
			r.Data = map[string]any{"v": s, s: []any{s}}
		case 3:
			r.Text = s
		case 4:
			r.URL = s
		case 5:
			r.Snapshot = &tools.Snapshot{Text: s}
		}
		a.maskResult(r)
		for _, mode := range []tools.Mode{tools.ModeText, tools.ModeJSON} {
			if out := a.Render(r, mode); strings.Contains(out, reviewPass) {
				t.Fatalf("mode %v shows the secret", mode)
			}
		}
	})
}

func fuzzService(f *testing.F) (*runtime.Service, *Agent) {
	root := f.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		f.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	cfg.Secrets.Source = runtime.SourceHost
	svc, err := runtime.New(context.Background(), runtime.Options{Config: cfg, Dirs: dirs, NoVault: true})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { svc.Close(context.Background()) })
	if err := svc.HostSecrets().Grant("fuzz", []runtime.HostSecret{{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}}}); err != nil {
		f.Fatal(err)
	}
	return svc, New(svc)
}
