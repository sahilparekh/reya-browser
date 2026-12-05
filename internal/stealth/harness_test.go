package stealth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// chromeConfig is what a real-Chrome test changes about the launch.
type chromeConfig struct {
	env        []string
	engineArgs []string
	window     [2]int
	// prepare runs on the profile directory before launch (preferences).
	prepare func(t *testing.T, userDataDir string)
	// hooks are added to the target manager before it starts.
	hooks []targets.Hook
}

type chromeEnv struct {
	b    *launcher.Browser
	m    *targets.Manager
	reg  *worlds.Registry
	site *testsite.Site
}

func startChrome(t *testing.T, cfg chromeConfig) *chromeEnv {
	t.Helper()
	chrometest.Require(t)
	browserslot.Acquire(t) // before the browser starts, so it closes before the slot is given back
	site := testsite.Start(t)
	serveProbe(site)
	o := chrometest.Options(t, site)
	root := t.TempDir()
	o.UserDataDir = filepath.Join(root, "user-data")
	o.ManagedRoots = append(o.ManagedRoots, root)
	if err := os.MkdirAll(o.UserDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg.prepare != nil {
		cfg.prepare(t, o.UserDataDir)
	}
	o.Env = append(o.Env, cfg.env...)
	o.EngineArgs = append(o.EngineArgs, cfg.engineArgs...)
	if cfg.window[0] > 0 {
		o.Window.Width, o.Window.Height = cfg.window[0], cfg.window[1]
	}
	b := chrometest.Launch(t, o)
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
	for _, h := range cfg.hooks {
		m.AddHook(h)
	}
	t.Cleanup(m.Close)
	if err := m.Start(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	return &chromeEnv{b: b, m: m, reg: reg, site: site}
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
	s := tg.Session()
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
	return s
}

// probeView is what one context (page, worker, service worker) reported.
type probeView struct {
	Error          string            `json:"error"`
	UA             string            `json:"ua"`
	Platform       string            `json:"platform"`
	Language       string            `json:"language"`
	Languages      []string          `json:"languages"`
	TZ             string            `json:"tz"`
	Locale         string            `json:"locale"`
	NumberLocale   string            `json:"numberLocale"`
	CollatorLocale string            `json:"collatorLocale"`
	OffsetJan      int               `json:"offsetJan"`
	OffsetJul      int               `json:"offsetJul"`
	DateString     string            `json:"dateString"`
	Webdriver      bool              `json:"webdriver"`
	Brands         []brandVersion    `json:"brands"`
	Mobile         bool              `json:"mobile"`
	UAPlatform     string            `json:"uaPlatform"`
	High           *highEntropy      `json:"high"`
	Headers        map[string]string `json:"headers"`
	FetchError     string            `json:"fetchError"`
	Screen         *struct {
		Width, Height, AvailWidth, AvailHeight, AvailLeft, AvailTop, ColorDepth, PixelDepth int
	} `json:"screen"`
	Window *struct {
		InnerWidth, InnerHeight, OuterWidth, OuterHeight, ScreenX, ScreenY int
		DPR                                                                float64
	} `json:"window"`
}

type brandVersion struct {
	Brand   string `json:"brand"`
	Version string `json:"version"`
}

type highEntropy struct {
	Architecture    string         `json:"architecture"`
	Bitness         string         `json:"bitness"`
	Model           string         `json:"model"`
	PlatformVersion string         `json:"platformVersion"`
	Wow64           bool           `json:"wow64"`
	FormFactors     []string       `json:"formFactors"`
	UAFullVersion   string         `json:"uaFullVersion"`
	FullVersionList []brandVersion `json:"fullVersionList"`
}

// readProbe waits until the probe document in s has written every key in
// want ("page", "worker", "sw", "shared") and returns what each context
// reported, plus the headers of the document request under "nav". It reads
// from our isolated world.
func (env *chromeEnv) readProbe(t *testing.T, s *cdp.Session, want ...string) (map[string]probeView, map[string]string) {
	t.Helper()
	ctx := ctxT(t)
	var raw map[string]string
	for {
		err := env.reg.CallValue(ctx, s, "", `function () {
			var d = document.body ? document.body.dataset : {}, out = {};
			['nav', 'page', 'worker', 'sw', 'shared'].forEach(function (k) { if (d[k]) out[k] = d[k]; });
			return out;
		}`, nil, &raw)
		if err != nil {
			t.Fatalf("read probe: %v", err)
		}
		done := true
		for _, k := range want {
			done = done && raw[k] != ""
		}
		if done {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("probe did not finish; have %v", raw)
		case <-time.After(50 * time.Millisecond):
		}
	}
	views := map[string]probeView{}
	for _, k := range want {
		var v probeView
		mustJSON(t, raw[k], &v)
		if v.Error != "" {
			t.Fatalf("%s reported an error: %s", k, v.Error)
		}
		views[k] = v
	}
	var nav map[string]string
	mustJSON(t, raw["nav"], &nav)
	return views, nav
}

func mustJSON(t *testing.T, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
