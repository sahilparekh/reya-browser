package page

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/cdp"
	"github.com/reya-ai/reya-browser/internal/launcher"
	"github.com/reya-ai/reya-browser/internal/launcher/chrometest"
	"github.com/reya-ai/reya-browser/internal/targets"
	"github.com/reya-ai/reya-browser/internal/testsite"
	"github.com/reya-ai/reya-browser/internal/worlds"
)

// env is one real browser with its test site. Browsers are pooled: a test
// takes one that no other test is using (launching it if there is none)
// and gives it back when it ends, so the package runs at most maxBrowsers
// at once and launches few. Each test works in its own tabs, which are
// closed when it ends.
type env struct {
	site *testsite.Site
	b    *launcher.Browser
	m    *targets.Manager
	w    *worlds.Registry
	root string

	hmu      sync.Mutex
	handlers map[string]http.HandlerFunc
}

// maxBrowsers caps the browsers running at once: a three-core machine
// running several packages' tests cannot drive more without starving them.
const maxBrowsers = 2

var pool = struct {
	sem  chan struct{}
	mu   sync.Mutex
	idle []*env
	all  []*env
}{sem: make(chan struct{}, maxBrowsers)}

func TestMain(m *testing.M) {
	code := m.Run()
	pool.mu.Lock()
	for _, e := range pool.all {
		e.close()
	}
	pool.mu.Unlock()
	os.Exit(code)
}

// slowFactor scales the tests' own fixed deadlines on CI machines, which
// can be several times slower than a workstation.
func slowFactor() time.Duration {
	if os.Getenv("CI") != "" {
		return 3
	}
	return 1
}

// scaled is d scaled for the machine.
func scaled(d time.Duration) time.Duration { return d * slowFactor() }

// scaledMS is a timeout_ms scaled for the machine.
func scaledMS(ms int) int { return ms * int(slowFactor()) }

func newEnv(t *testing.T) *env {
	t.Helper()
	chrometest.Require(t)
	pool.sem <- struct{}{}
	var e *env
	pool.mu.Lock()
	for len(pool.idle) > 0 && e == nil {
		e = pool.idle[len(pool.idle)-1]
		pool.idle = pool.idle[:len(pool.idle)-1]
		select {
		case <-e.b.Conn().Done():
			e = nil // the browser went away; launch another
		default:
		}
	}
	pool.mu.Unlock()
	if e == nil {
		var err error
		if e, err = launchEnv(t); err != nil {
			<-pool.sem
			t.Fatal(err)
		}
		pool.mu.Lock()
		pool.all = append(pool.all, e)
		pool.mu.Unlock()
	}
	t.Cleanup(func() {
		e.closeExtraTabs()
		pool.mu.Lock()
		pool.idle = append(pool.idle, e)
		pool.mu.Unlock()
		<-pool.sem
	})
	return e
}

func launchEnv(t *testing.T) (*env, error) {
	site, err := testsite.New()
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp("", "page-test-")
	if err != nil {
		site.Close()
		return nil, err
	}
	o := chrometest.Options(t, site)
	o.EphemeralRoot, o.ManagedRoots, o.Headless = filepath.Join(root, "tmp"), []string{root}, true
	ctx, cancel := context.WithTimeout(context.Background(), scaled(90*time.Second))
	defer cancel()
	b, err := launcher.Launch(ctx, o)
	if err != nil {
		site.Close()
		_ = os.RemoveAll(root)
		return nil, err
	}
	e := &env{site: site, b: b, root: root, handlers: map[string]http.HandlerFunc{}}
	e.m = targets.New(b.Conn(), targets.Options{})
	if e.w, err = worlds.New(b.Conn(), "", worlds.Options{}); err != nil {
		e.close()
		return nil, err
	}
	if err := e.m.Start(ctx); err != nil {
		e.close()
		return nil, err
	}
	return e, nil
}

func (e *env) close() {
	if e.w != nil {
		e.w.Close()
	}
	if e.m != nil {
		e.m.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = e.b.Close(ctx, launcher.CloseOptions{})
	e.site.Close()
	_ = os.RemoveAll(e.root)
}

// closeExtraTabs closes tabs a test left open (popups it caused), keeping
// one so that the browser stays up.
func (e *env) closeExtraTabs() {
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	var pages []string
	for _, i := range e.m.Targets() {
		if i.Type == "page" {
			pages = append(pages, string(i.TargetID))
		}
	}
	for _, id := range pages[min(1, len(pages)):] {
		_ = e.b.Conn().Browser().Call(ctx, "Target.closeTarget", map[string]any{"targetId": id}, nil)
	}
}

// handle serves fn for pattern on host. A pattern can be registered again
// (a browser serves many tests); the latest handler wins.
func (e *env) handle(host, pattern string, fn http.HandlerFunc) {
	key := host + " " + pattern
	e.hmu.Lock()
	defer e.hmu.Unlock()
	if _, ok := e.handlers[key]; !ok {
		e.site.HandleFunc(host, pattern, func(w http.ResponseWriter, r *http.Request) {
			e.hmu.Lock()
			f := e.handlers[key]
			e.hmu.Unlock()
			f(w, r)
		})
	}
	e.handlers[key] = fn
}

func tctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), scaled(30*time.Second))
	t.Cleanup(cancel)
	return ctx
}

// open opens a tab on url, waits until it is loaded, and returns its Page.
func (e *env) open(t *testing.T, url string, o ...func(*Options)) *Page {
	t.Helper()
	ctx := tctx(t)
	tg, err := e.m.Open(ctx, "", targets.OpenOptions{Background: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), scaled(5*time.Second))
		defer cancel()
		_ = e.b.Conn().Browser().Call(cctx, "Target.closeTarget", map[string]any{"targetId": tg.ID()}, nil)
	})
	opts := Options{Manager: e.m, Worlds: e.w, Tab: "t1"}
	for _, f := range o {
		f(&opts)
	}
	p, err := New(tg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if url != "" {
		r := p.Navigate(ctx, NavigateOptions{URL: url, Common: Common{Observe: "none"}})
		mustOK(t, r)
	}
	return p
}

// waitText waits until the page, its frames included, shows text: frames
// attach and load on their own schedule.
func waitText(t *testing.T, p *Page, text string) {
	t.Helper()
	mustOK(t, p.Wait(tctx(t), WaitOptions{Text: text, Common: Common{TimeoutMS: scaledMS(10000)}}))
}

func mustOK(t *testing.T, r *action.Result) *action.Result {
	t.Helper()
	if !r.OK {
		t.Fatalf("%s failed: %s: %s (hint: %s)", r.Tool, r.Error.Code, r.Error.Message, r.Error.Hint)
	}
	return r
}

func mustFail(t *testing.T, r *action.Result, code action.Code) *action.Error {
	t.Helper()
	if r.OK {
		t.Fatalf("%s succeeded; want %s", r.Tool, code)
	}
	if r.Error.Code != code {
		t.Fatalf("%s failed with %s (%s); want %s", r.Tool, r.Error.Code, r.Error.Message, code)
	}
	if r.Error.Hint == "" {
		t.Errorf("%s: %s has no hint", r.Tool, code)
	}
	return r.Error
}

func hasNotice(r *action.Result, typ string) bool {
	for _, n := range r.Notices {
		if n.Type == typ {
			return true
		}
	}
	return false
}

type logEntry map[string]any

// pageLog reads the JSON event log a fixture keeps in <output id="log">,
// in the session's main frame (frame "" ) or a same-site child frame.
func pageLog(t *testing.T, p *Page, s *cdp.Session, frame cdproto.FrameID) []logEntry {
	t.Helper()
	var txt string
	if err := p.o.Worlds.CallValue(tctx(t), s, frame, `function(){var o=document.getElementById('log');return o?o.textContent:'[]'}`, nil, &txt); err != nil {
		t.Fatal(err)
	}
	var out []logEntry
	if err := json.Unmarshal([]byte(txt), &out); err != nil {
		t.Fatalf("log %q: %v", txt, err)
	}
	return out
}

func findLog(l []logEntry, typ, target string) logEntry {
	for _, e := range l {
		if e["type"] == typ && (target == "" || e["target"] == target) {
			return e
		}
	}
	return nil
}

// refFor returns the ref on the snapshot line that contains want.
func refFor(t *testing.T, text, want string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, want) {
			if i := strings.Index(line, "@e"); i >= 0 {
				j := i + 2
				for j < len(line) && line[j] >= '0' && line[j] <= '9' {
					j++
				}
				return line[i:j]
			}
		}
	}
	t.Fatalf("no ref for %q in:\n%s", want, text)
	return ""
}

func snap(t *testing.T, p *Page, o SnapshotOptions) string {
	t.Helper()
	r := mustOK(t, p.Snapshot(tctx(t), o))
	return r.Snapshot.Text
}

// eventually polls cond until it holds or d passes.
func eventually(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	d = scaled(d)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(d)
	for !cond() {
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatalf("condition not met within %v", d)
		}
	}
}

func intp(i int) *int { return &i }

func boolp(b bool) *bool { return &b }

// eval reads a value in our isolated world of the page's main frame.
func evalIso(t *testing.T, p *Page, fn string, out any) {
	t.Helper()
	if err := p.o.Worlds.CallValue(tctx(t), p.s, "", fn, nil, out); err != nil {
		t.Fatal(err)
	}
}

func mustSpec(t *testing.T, s string) spec {
	t.Helper()
	sp, err := parseTarget(s, -1)
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

func cdprotoFrame(id string) cdproto.FrameID { return cdproto.FrameID(id) }
