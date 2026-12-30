package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// probePage reads what a page can learn about its browser and posts it back. Everything a long
// idle process, an earlier visit or a leftover could show is among it: timing, history, storage
// of every kind, service workers, permissions, the window and the persona's values.
const probePage = `<!doctype html><title>probe</title><script>
(async () => {
  const r = {};
  const nav = performance.getEntriesByType('navigation')[0];
  r.timeOriginLag = Date.now() - performance.timeOrigin;
  r.perfNow = performance.now();
  r.timelineNow = document.timeline.currentTime;
  r.navStart = nav ? nav.startTime : -1;
  r.navType = nav ? nav.type : '';
  r.redirects = nav ? nav.redirectCount : -1;
  r.resources = performance.getEntriesByType('resource').length;
  r.history = history.length;
  r.referrer = document.referrer;
  r.windowName = window.name;
  r.opener = window.opener !== null;
  r.cookie = document.cookie;
  r.localStorage = localStorage.length;
  r.sessionStorage = sessionStorage.length;
  r.idb = (await indexedDB.databases()).length;
  r.caches = (await caches.keys()).length;
  r.sw = (await navigator.serviceWorker.getRegistrations()).length;
  r.storageUsage = (await navigator.storage.estimate()).usage;
  r.perms = {};
  for (const n of ['geolocation', 'notifications', 'camera', 'microphone', 'clipboard-read', 'midi']) {
    try { r.perms[n] = (await navigator.permissions.query({name: n})).state; } catch (e) { r.perms[n] = 'error'; }
  }
  r.webdriver = navigator.webdriver;
  r.plugins = navigator.plugins.length;
  r.visibility = document.visibilityState;
  r.ua = navigator.userAgent;
  r.lang = navigator.language;
  r.langs = navigator.languages.join(',');
  r.platform = navigator.platform;
  r.cores = navigator.hardwareConcurrency;
  r.memory = navigator.deviceMemory;
  r.tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
  r.screen = [screen.width, screen.height, screen.availWidth, screen.availHeight, screen.colorDepth].join('x');
  r.outer = outerWidth + 'x' + outerHeight;
  r.inner = innerWidth + 'x' + innerHeight;
  r.dpr = devicePixelRatio;
  r.brands = navigator.userAgentData ? navigator.userAgentData.brands.map(b => b.brand + '/' + b.version).join(',') : '';
  await fetch('/pool/report', {method: 'POST', body: JSON.stringify(r)});
})();
</script>`

// probeResult is what probePage posts.
type probeResult map[string]any

// poolRun is one session start: how long the create took, how long until its first page had
// loaded, what the page saw, and the browser's own count of pages.
type poolRun struct {
	create, first time.Duration
	seen          probeResult
	targets       int
	identity      *session.IdentityInfo
}

// poolHarness is a service on a real Chrome, routed to a fixture site that serves the probe.
type poolHarness struct {
	svc     *Service
	root    string
	reports chan probeResult
}

func newPoolService(t *testing.T, site *testsite.Site, reports chan probeResult, size int) *poolHarness {
	t.Helper()
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Browser.Headless = "true"
	cfg.Pool.Size, cfg.Pool.MinFreeMemoryMB = size, 0
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	lo := chrometest.Options(t, site)
	headless := true
	svc, err := New(context.Background(), Options{
		Config: cfg, Dirs: dirs, Version: "test", NoVault: true, Launch: lo, Headless: &headless, SweepOrphans: true, WarmPool: true,
		Resolve: func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &poolHarness{svc: svc, root: root, reports: reports}
}

func (h *poolHarness) close(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	h.svc.Close(ctx)
	assertNothingLeft(t, h.root, h.svc.Dirs())
}

// assertNothingLeft checks that no browser runs on a directory under root, that the throwaway
// profiles and run records are gone, and that the pool's status file is removed.
func assertNothingLeft(t *testing.T, root string, dirs config.Dirs) {
	t.Helper()
	procs, err := proc.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if !p.Zombie && strings.Contains(p.Cmdline, "--user-data-dir="+root) {
			t.Errorf("a browser process is left: pid %d %s", p.PID, p.Cmdline)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(dirs.Cache, "ephemeral")); len(left) != 0 {
		t.Errorf("throwaway profiles left: %v", left)
	}
	if recs, _ := proc.ReadRunRecords(filepath.Join(dirs.Run, proc.RunRecordSubdir)); len(recs) != 0 {
		t.Errorf("run records left: %+v", recs)
	}
	if _, err := os.Stat(filepath.Join(dirs.Run, session.PoolStatusFile)); err == nil {
		t.Error("the pool's status file is left")
	}
}

// start creates a session, loads the probe in it and closes it.
func (h *poolHarness) start(t *testing.T, name string) poolRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := session.Caller{Owner: "pool-test"}
	var run poolRun
	t0 := time.Now()
	ss, _, err := h.svc.Manager().Create(ctx, c, session.Config{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	run.create = time.Since(t0)
	_, err = h.svc.Use(ctx, c, name, session.Drive, func(ctx context.Context, b *Browser) error {
		p, _, err := b.Page("")
		if err != nil {
			return err
		}
		if res := p.Navigate(ctx, page.NavigateOptions{URL: "https://app.test/pool/probe"}); res.Error != nil {
			return res.Error
		}
		run.targets = len(b.Targets().Pages())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case run.seen = <-h.reports:
	case <-ctx.Done():
		t.Fatal("the probe did not report")
	}
	run.first = time.Since(t0)
	run.identity = ss.Info().Identity
	t1 := time.Now()
	if _, _, err := h.svc.CloseSession(ctx, c, name, false); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: closed in %v", name, time.Since(t1))
	return run
}

func (h *poolHarness) waitReady(t *testing.T) session.PoolStatus {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		st, _ := h.svc.Manager().PoolStatus()
		if st.Ready == 1 && st.Starting == 0 {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pool never got a browser: %+v", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func median(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

// A session handed a pooled browser starts much sooner than one that launches its own, and its
// pages cannot tell the difference: everything they can read about timing, history, storage,
// permissions and the window is what a newly started browser shows, and the persona is applied
// exactly as for a new session, although the pooled browser sat idle first.
func TestPoolRealBrowserFasterAndIndistinguishable(t *testing.T) {
	chrometest.Require(t)
	browserslot.Acquire(t)
	// Normally under a minute; a hang fails here, with every goroutine's stack, and frees the
	// browser slots for the other packages.
	watchdog(t, 8*time.Minute)
	const runs = 3
	const idle = 6 * time.Second
	site := testsite.Start(t)
	reports := make(chan probeResult, 4)
	site.HandleFunc("app.test", "GET /pool/probe", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, probePage)
	})
	site.HandleFunc("app.test", "POST /pool/report", func(w http.ResponseWriter, r *http.Request) {
		var res probeResult
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &res); err != nil {
			t.Errorf("probe report %q: %v", body, err)
		}
		reports <- res
		w.WriteHeader(http.StatusNoContent)
	})

	// Cold: the pool off, a browser launched per session (after one start to warm the disk cache).
	began := time.Now()
	cold := newPoolService(t, site, reports, 0)
	cold.start(t, "warmup")
	var coldRuns []poolRun
	for i := range runs {
		coldRuns = append(coldRuns, cold.start(t, fmt.Sprintf("cold-%d", i)))
	}
	t.Logf("cold runs done after %v", time.Since(began))
	cold.close(t)
	t.Logf("cold service closed after %v", time.Since(began))

	// Warm: each session gets the pooled browser, which has been idle a while.
	warm := newPoolService(t, site, reports, 1)
	var warmRuns []poolRun
	for i := range runs {
		st := warm.waitReady(t)
		time.Sleep(idle)
		r := warm.start(t, fmt.Sprintf("warm-%d", i))
		st2, _ := warm.svc.Manager().PoolStatus()
		if st2.Hits != st.Hits+1 {
			t.Fatalf("run %d did not get the pooled browser: %+v", i, st2)
		}
		warmRuns = append(warmRuns, r)
	}
	st, _ := warm.svc.Manager().PoolStatus()
	t.Logf("warm runs done after %v", time.Since(began))
	warm.close(t)
	t.Logf("warm service closed after %v", time.Since(began))
	t.Logf("pool: %+v", st)

	var cc, cf, wc, wf []time.Duration
	for i := range runs {
		cc, cf = append(cc, coldRuns[i].create), append(cf, coldRuns[i].first)
		wc, wf = append(wc, warmRuns[i].create), append(wf, warmRuns[i].first)
	}
	t.Logf("cold: create %v (median %v), create to first page loaded %v (median %v)", cc, median(cc), cf, median(cf))
	t.Logf("warm: create %v (median %v), create to first page loaded %v (median %v)", wc, median(wc), wf, median(wf))
	if median(wc) >= median(cc) || median(wf) >= median(cf) {
		t.Errorf("the pooled start is not faster: create %v vs %v, first page %v vs %v", median(wc), median(cc), median(wf), median(cf))
	}

	// What a page can tell, apart from the persona's own values (each session has its own
	// persona), must be the same for a pooled browser and a new one.
	personal := map[string]bool{"ua": true, "lang": true, "langs": true, "platform": true, "cores": true, "memory": true,
		"tz": true, "screen": true, "outer": true, "inner": true, "dpr": true, "brands": true,
		"timeOriginLag": true, "perfNow": true, "timelineNow": true}
	ref := coldRuns[0].seen
	for i, r := range append(slices.Clone(coldRuns), warmRuns...) {
		kind := "cold"
		if i >= runs {
			kind = "warm"
		}
		for k, v := range ref {
			if personal[k] {
				continue
			}
			if fmt.Sprint(r.seen[k]) != fmt.Sprint(v) {
				t.Errorf("%s run %d: %s = %v, a new browser shows %v", kind, i%runs, k, r.seen[k], v)
			}
		}
		if r.targets != coldRuns[0].targets {
			t.Errorf("%s run %d: %d pages in the browser, a new browser has %d", kind, i%runs, r.targets, coldRuns[0].targets)
		}
		// Timing: the page's clock starts at its own navigation, never at the browser's start.
		// A clock started with the browser would read at least idle on a warm run, so the
		// bound sits a second below that, and holds for warm runs only: how long a page takes
		// to load (over five seconds for a cold browser on a slow runner) is not what is checked.
		maxLag := float64((idle - time.Second).Milliseconds())
		for _, k := range []string{"timeOriginLag", "perfNow", "timelineNow"} {
			if f, ok := r.seen[k].(float64); !ok || f < 0 || kind == "warm" && f > maxLag {
				t.Errorf("%s run %d: %s = %v ms (the browser was idle %v before)", kind, i%runs, k, r.seen[k], idle)
			}
		}
		// The persona: what the session reports is what the page sees.
		id := r.identity
		if id == nil {
			t.Fatalf("%s run %d: no persona", kind, i%runs)
		}
		// Without a locale or time zone of its own a throwaway persona keeps the host's, as every
		// session here does.
		wantTZ, wantLang := cmp.Or(id.Timezone, fmt.Sprint(ref["tz"])), cmp.Or(id.Locale, fmt.Sprint(ref["lang"]))
		if r.seen["tz"] != wantTZ || r.seen["lang"] != wantLang || (id.UserAgent != "" && r.seen["ua"] != id.UserAgent) ||
			r.seen["outer"] != id.Window {
			t.Errorf("%s run %d: the page sees tz %v lang %v ua %v window %v; the persona is %+v", kind, i%runs,
				r.seen["tz"], r.seen["lang"], r.seen["ua"], r.seen["outer"], *id)
		}
		if strings.Contains(fmt.Sprint(r.seen["ua"]), "Headless") || r.seen["webdriver"] != false {
			t.Errorf("%s run %d: automation shows: ua %v webdriver %v", kind, i%runs, r.seen["ua"], r.seen["webdriver"])
		}
	}
	for _, k := range []string{"timeOriginLag", "perfNow"} {
		var c, w []float64
		for i := range runs {
			c, w = append(c, coldRuns[i].seen[k].(float64)), append(w, warmRuns[i].seen[k].(float64))
		}
		t.Logf("%s ms: cold %v, warm (idle %v first) %v", k, roundAll(c), idle, roundAll(w))
	}
	t.Logf("page view of a warm session: %v", warmRuns[0].seen)
}

func roundAll(fs []float64) []float64 {
	out := make([]float64, len(fs))
	for i, f := range fs {
		out[i] = math.Round(f)
	}
	return out
}
