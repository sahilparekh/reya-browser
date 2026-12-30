package page

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// env is one real browser with its test site, for one test. Browsers are
// capped across test binaries (see browserslot), so `go test ./...` never
// runs more than a few at once.
type env struct {
	site *testsite.Site
	b    *launcher.Browser
	m    *targets.Manager
	w    *worlds.Registry

	hmu      sync.Mutex
	handlers map[string]http.HandlerFunc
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
	browserslot.Acquire(t) // before the browser starts, so it closes before the slot is given back
	site := testsite.Start(t)
	return envOn(t, site, chrometest.Launch(t, chrometest.Options(t, site)))
}

// envOn is the env of a browser that runs already.
func envOn(t *testing.T, site *testsite.Site, b *launcher.Browser) *env {
	t.Helper()
	e := &env{site: site, b: b, handlers: map[string]http.HandlerFunc{}}
	e.m = targets.New(b.Conn(), targets.Options{})
	t.Cleanup(e.m.Close)
	var err error
	if e.w, err = worlds.New(b.Conn(), "", worlds.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.w.Close)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(60*time.Second))
	defer cancel()
	if err := e.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return e
}

// handle serves fn for pattern on host. A pattern can be registered again;
// the latest handler wins.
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
