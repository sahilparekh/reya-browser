package stealth

import (
	"context"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// Real-Chrome tests: they launch the installed Chrome headless with a
// persona applied the way a session does (launch settings, preferences and
// the target hook) and read what the fixture's own scripts observed, in the
// page, a dedicated worker, a shared worker, a service worker and a
// cross-site frame. They skip when no Chrome is installed.

var versionRE = regexp.MustCompile(`(\d+\.\d+\.\d+\.\d+)`)

// testBrowser returns the version and brand of the Chrome under test.
func testBrowser(t *testing.T) BrowserInfo {
	t.Helper()
	path := chrometest.Require(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		t.Fatalf("%s --version: %v", path, err)
	}
	v := versionRE.FindString(string(out))
	if v == "" {
		t.Fatalf("no version in %q", out)
	}
	brand := BrandChrome
	switch s := string(out); {
	case strings.Contains(s, "Chromium"):
		brand = ""
	case strings.Contains(s, "Edge"):
		brand = BrandEdge
	}
	return BrowserInfo{Version: v, Brand: brand}
}

// testPersona is a persona far from this host's own settings (unless the
// host happens to be in Tokyo with a German locale), so every value a page
// reads proves the persona was applied.
func testPersona(t *testing.T, bi BrowserInfo) *Persona {
	t.Helper()
	p, err := Derive(DetectHost(), DeriveOptions{
		Seed: 20261204, ChromeMajor: bi.Major(),
		Geo: &Geo{Timezone: "Asia/Tokyo", Locale: "de-DE", City: "Tokyo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// startWithIdentity launches headless Chrome carrying the persona: launch
// settings, preferences, and the identity hook on the target manager.
// dropArgs removes launch switches by prefix (to exercise fallbacks).
func startWithIdentity(t *testing.T, p *Persona, dropArgs ...string) (*chromeEnv, *Identity) {
	t.Helper()
	bi := testBrowser(t)
	id, err := NewIdentity(p, Runtime{Host: DetectHost(), Browser: bi, Headless: true})
	if err != nil {
		t.Fatal(err)
	}
	l := id.Launch()
	args := slices.DeleteFunc(slices.Clone(l.Args), func(a string) bool {
		for _, d := range dropArgs {
			if strings.HasPrefix(a, d) {
				return true
			}
		}
		return false
	})
	env := startChrome(t, chromeConfig{
		env: l.Env, engineArgs: args, window: [2]int{l.Window.Width, l.Window.Height},
		prepare: func(t *testing.T, udd string) {
			if err := WritePrefs(udd, l.Prefs); err != nil {
				t.Fatal(err)
			}
		},
		hooks: []targets.Hook{id.Hook()},
	})
	// A failed identity hook is reported as an init-failed event; the
	// target still runs, so make the failure visible.
	env.m.AddEmit(func(e targets.Event) {
		if e.Type == targets.EventInitFailed {
			info, _ := env.m.Get(e.TargetID)
			t.Errorf("target init failed: %v (%s %s)", e.Data, info.Type, info.URL)
		}
	})
	return env, id
}

// checkIdentity asserts what one context reported against the identity.
func checkIdentity(t *testing.T, where string, v probeView, id *Identity, bi BrowserInfo) {
	t.Helper()
	ua, _ := id.UserAgent()
	md := ua.Metadata
	if !HeadlessFree(v.UA) || v.UA != ua.String {
		t.Errorf("%s: navigator.userAgent = %q, want %q", where, v.UA, ua.String)
	}
	if v.Headers["User-Agent"] != v.UA {
		t.Errorf("%s: User-Agent header %q differs from navigator.userAgent %q", where, v.Headers["User-Agent"], v.UA)
	}
	if !slices.Equal(v.Brands, toBV(md.Brands)) {
		t.Errorf("%s: brands = %v, want %v", where, v.Brands, md.Brands)
	}
	for _, b := range v.Brands {
		if !HeadlessFree(b.Brand) {
			t.Errorf("%s: brand %q", where, b.Brand)
		}
	}
	gb, _ := GreaseBrand(bi.Major())
	if !slices.ContainsFunc(v.Brands, func(b brandVersion) bool { return b.Brand == gb }) {
		t.Errorf("%s: GREASE brand %q missing from %v", where, gb, v.Brands)
	}
	if v.UAPlatform != md.Platform || v.Mobile {
		t.Errorf("%s: userAgentData platform %q mobile %v, want %q false", where, v.UAPlatform, v.Mobile, md.Platform)
	}
	if v.Webdriver {
		t.Errorf("%s: navigator.webdriver is true", where)
	}
	h := v.High
	if h == nil {
		t.Fatalf("%s: no high-entropy values", where)
	}
	if h.UAFullVersion != bi.Version || !slices.Equal(h.FullVersionList, toBV(md.FullVersionList)) ||
		h.PlatformVersion != md.PlatformVersion || h.Architecture != md.Architecture || h.Bitness != md.Bitness ||
		h.Model != "" || h.Wow64 || !slices.Equal(h.FormFactors, []string{"Desktop"}) {
		t.Errorf("%s: high-entropy values %+v, want %+v", where, *h, md)
	}
	// The string and the hints describe the same browser: the major in
	// the string is the Chromium brand's version, and the OS matches.
	m := regexp.MustCompile(`Chrome/(\d+)\.0\.0\.0`).FindStringSubmatch(v.UA)
	chromium := ""
	for _, b := range v.Brands {
		if b.Brand == "Chromium" {
			chromium = b.Version
		}
	}
	if m == nil || m[1] != chromium || m[1] != strconv.Itoa(bi.Major()) {
		t.Errorf("%s: user agent %q and Chromium brand %q disagree", where, v.UA, chromium)
	}
	osWord := map[string]string{"macOS": "Macintosh", "Linux": "Linux", "Windows": "Windows"}[v.UAPlatform]
	if osWord == "" || !strings.Contains(v.UA, osWord) {
		t.Errorf("%s: user agent %q does not name platform %q", where, v.UA, v.UAPlatform)
	}
}

func toBV(l []BrandVersion) []brandVersion {
	out := make([]brandVersion, len(l))
	for i, b := range l {
		out[i] = brandVersion(b)
	}
	return out
}

// checkLocale asserts time zone and language.
func checkLocale(t *testing.T, where string, v probeView, p *Persona, strictIntl bool) {
	t.Helper()
	if v.TZ != p.Timezone || v.OffsetJan != -540 || v.OffsetJul != -540 {
		t.Errorf("%s: time zone %q offsets %d/%d, want %s -540", where, v.TZ, v.OffsetJan, v.OffsetJul, p.Timezone)
	}
	if want := strings.Split(p.AcceptLanguage, ","); v.Language != p.Locale || !slices.Equal(v.Languages, want) {
		t.Errorf("%s: languages %q %v, want %q %v", where, v.Language, v.Languages, p.Locale, want)
	}
	if al := v.Headers["Accept-Language"]; !strings.HasPrefix(al, p.Locale+",") {
		t.Errorf("%s: Accept-Language %q does not start with %s", where, al, p.Locale)
	}
	want := ChromeUILocale(p.Locale)
	if v.Locale != want || v.NumberLocale != want || v.CollatorLocale != want {
		msg := where + ": Intl locales " + v.Locale + " " + v.NumberLocale + " " + v.CollatorLocale + ", want " + want
		if strictIntl {
			t.Error(msg)
		} else {
			t.Log("known gap: " + msg)
		}
	}
}

// A headless browser with a persona looks like the headful browser on the
// same host in the persona's place, everywhere a site can look: the page, a
// dedicated, a shared and a service worker, and a cross-site frame in its own
// process all report the same user agent and client hints with no headless
// marker, agreeing with the request headers; the time zone and language are
// the persona's; the screen and window are the persona's and consistent.
func TestChromeHeadlessIdentity(t *testing.T) {
	bi := testBrowser(t)
	p := testPersona(t, bi)
	env, id := startWithIdentity(t, p)
	s := env.open(t, "https://"+probeHost+"/stealth/probe.html?sw=1&shared=1&frame=1")
	views, nav := env.readProbe(t, s, "page", "worker", "shared", "sw")

	ua, _ := id.UserAgent()
	if nav["User-Agent"] != ua.String || nav["Sec-Ch-Ua"] != SecCHUA(ua.Metadata.Brands) ||
		nav["Sec-Ch-Ua-Platform"] != strconv.Quote(ua.Metadata.Platform) || nav["Sec-Ch-Ua-Mobile"] != "?0" {
		t.Errorf("document request headers %v, want UA %q and Sec-CH-UA %s", nav, ua.String, SecCHUA(ua.Metadata.Brands))
	}
	// Intl's default locale comes from the launch switch on Linux and from
	// the per-renderer override on macOS, which reaches the workers that share
	// the page's process; a worker in another process would keep the
	// browser's locale.
	macOverride := runtime.GOOS == "darwin"
	for _, k := range []string{"page", "worker", "shared", "sw"} {
		checkIdentity(t, k, views[k], id, bi)
		checkLocale(t, k, views[k], p, !macOverride || k == "page" || k == "worker")
	}

	pg := views["page"]
	sc, win := pg.Screen, pg.Window
	ps, pw := id.HeadlessScreen(), id.Persona().Window
	if sc == nil || win == nil {
		t.Fatal("page reported no screen")
	}
	if sc.Width != ps.Width || sc.Height != ps.Height || sc.AvailWidth != ps.AvailWidth || sc.AvailHeight != ps.AvailHeight ||
		sc.AvailLeft != ps.AvailLeft || sc.AvailTop != ps.AvailTop || sc.ColorDepth != ps.ColorDepth || win.DPR != ps.DPR {
		t.Errorf("screen %+v dpr %v, want %+v", *sc, win.DPR, ps)
	}
	// The size is the persona's (what a session reports); the place is Chrome's default one,
	// which differs by platform, so only its shape is asserted: the same offset right and
	// down, within the margin the window was fitted for. Where it is not the expected one,
	// say so (headlessWindowOffset needs updating).
	if win.OuterWidth != pw.Width || win.OuterHeight != pw.Height {
		t.Errorf("window %+v, want size %dx%d", *win, pw.Width, pw.Height)
	}
	if dx, dy := win.ScreenX-sc.AvailLeft, win.ScreenY-sc.AvailTop; dx != dy || dx < 0 || dx > windowFitMargin {
		t.Errorf("window at %d,%d: not Chrome's default place in the available area at %d,%d", win.ScreenX, win.ScreenY, sc.AvailLeft, sc.AvailTop)
	} else if win.ScreenX != pw.X || win.ScreenY != pw.Y {
		t.Logf("Chrome's default window place here is %d,%d into the available area; expected %d,%d", dx, dy, pw.X-sc.AvailLeft, pw.Y-sc.AvailTop)
	}
	if win.InnerWidth > win.OuterWidth || win.InnerHeight > win.OuterHeight ||
		win.ScreenX < sc.AvailLeft || win.ScreenY < sc.AvailTop ||
		win.ScreenX+win.OuterWidth > sc.AvailLeft+sc.AvailWidth || win.ScreenY+win.OuterHeight > sc.AvailTop+sc.AvailHeight {
		t.Errorf("window %+v does not fit screen %+v", *win, *sc)
	}

	// The cross-site frame is its own target; it gets its own override.
	ft, err := env.m.WaitFor(ctxT(t), func(i targets.Info) bool {
		return i.Type == "iframe" && strings.Contains(i.URL, frameHost) && i.Attached
	})
	if err != nil {
		t.Fatalf("cross-site frame: %v", err)
	}
	fs := env.m.Target(ft.TargetID).Session()
	fviews, _ := env.readProbe(t, fs, "page")
	checkIdentity(t, "frame", fviews["page"], id, bi)
	checkLocale(t, "frame", fviews["page"], p, true)

	// A second tab sees the same identity and screen; the screen check ran
	// once for the whole browser.
	s2 := env.open(t, "https://"+probeHost+"/stealth/probe.html")
	views2, _ := env.readProbe(t, s2, "page", "worker")
	checkIdentity(t, "second page", views2["page"], id, bi)
	checkIdentity(t, "second worker", views2["worker"], id, bi)
	if sc2 := views2["page"].Screen; sc2 == nil || *sc2 != *sc {
		t.Errorf("second page screen %+v, want %+v", sc2, *sc)
	}

	checkAudit(t, env.b.Conn().Audit(), false)
}

// When a Chrome build ignores --screen-info, the first page's hook finds
// the default 800x600 screen and sets the persona's with Emulation.updateScreen
// before the page runs.
func TestChromeHeadlessScreenFallback(t *testing.T) {
	bi := testBrowser(t)
	p := testPersona(t, bi)
	env, _ := startWithIdentity(t, p, "--screen-info=")
	s := env.open(t, "https://"+probeHost+"/stealth/probe.html")
	views, _ := env.readProbe(t, s, "page")
	sc, win := views["page"].Screen, views["page"].Window
	ps := p.Screen
	if sc.Width != ps.Width || sc.Height != ps.Height || sc.AvailHeight != ps.AvailHeight ||
		sc.AvailTop != ps.AvailTop || sc.ColorDepth != ps.ColorDepth || win.DPR != ps.DPR {
		t.Errorf("screen %+v dpr %v, want %+v", *sc, win.DPR, ps)
	}
	checkAudit(t, env.b.Conn().Audit(), true)
}

// Real Chrome: a screen with a fractional ratio (a 1920x1080 display at
// 125%) is shown with its CSS size and a whole ratio, which is all headless
// Chrome supports, and the check agrees with the switch (no correction).
func TestChromeHeadlessFractionalScreen(t *testing.T) {
	bi := testBrowser(t)
	sc := Screen{Width: 1536, Height: 864, AvailWidth: 1536, AvailHeight: 816, DPR: 1.25, ColorDepth: 24}
	p, err := Derive(DetectHost(), DeriveOptions{Seed: 5, ChromeMajor: bi.Major(), Screen: &sc,
		Geo: &Geo{Timezone: "Europe/Berlin", Locale: "de-DE"}})
	if err != nil {
		t.Fatal(err)
	}
	env, _ := startWithIdentity(t, p)
	s := env.open(t, "https://"+probeHost+"/stealth/probe.html")
	views, _ := env.readProbe(t, s, "page")
	got, win := views["page"].Screen, views["page"].Window
	if got.Width != sc.Width || got.Height != sc.Height || got.AvailHeight != p.Screen.AvailHeight ||
		got.ColorDepth != sc.ColorDepth || win.DPR != 1 {
		t.Errorf("screen %+v dpr %v, want %+v at ratio 1", *got, win.DPR, p.Screen)
	}
	checkAudit(t, env.b.Conn().Audit(), false)
}

// checkAudit asserts what was sent: every identity override carries the
// fingerprint grant, nothing that pages can detect was sent, and the device
// metrics override (which makes the window and viewport disagree) never was.
func checkAudit(t *testing.T, a *cdp.AuditLog, wantUpdateScreen bool) {
	t.Helper()
	sawUA, sawWorkerUA, sawUpdate := false, false, false
	for _, e := range a.Entries() {
		if e.Verdict == cdp.VerdictDenied {
			t.Errorf("denied call %s: %s", e.Method, e.Reason)
			continue
		}
		domain, _, _ := strings.Cut(e.Method, ".")
		switch {
		case domain == "Runtime" && e.Method != "Runtime.callFunctionOn" && e.Method != "Runtime.runIfWaitingForDebugger" &&
			e.Method != "Runtime.releaseObjectGroup" && e.Method != "Runtime.evaluate":
			t.Errorf("sent %s", e.Method)
		case domain == "Debugger" || domain == "Console" || strings.HasSuffix(e.Method, "DeviceMetricsOverride"):
			t.Errorf("sent %s", e.Method)
		}
		switch e.Method {
		case "Emulation.setUserAgentOverride", "Network.setUserAgentOverride", "Emulation.updateScreen",
			"Emulation.setLocaleOverride", "Emulation.setTimezoneOverride":
			if e.Grant != cdp.GrantFingerprint || e.GrantReason != grantReason {
				t.Errorf("%s sent without the fingerprint grant (%v %q)", e.Method, e.Grant, e.GrantReason)
			}
		}
		switch e.Method {
		case "Emulation.setUserAgentOverride":
			sawUA = true
		case "Network.setUserAgentOverride":
			sawWorkerUA = sawWorkerUA || e.TargetType != "page"
		case "Emulation.updateScreen":
			sawUpdate = true
		case "Emulation.setTimezoneOverride":
			// Where the browser ignores TZ, the override is the only way.
			if !tzEnvIgnored(runtime.GOOS) {
				t.Errorf("time zone override sent; TZ in the environment should do")
			}
		}
	}
	if !sawUA || !sawWorkerUA {
		t.Errorf("user agent overrides: page %v worker %v", sawUA, sawWorkerUA)
	}
	if sawUpdate != wantUpdateScreen {
		t.Errorf("Emulation.updateScreen sent = %v, want %v", sawUpdate, wantUpdateScreen)
	}
}

// On macOS the per-process language list is passed as two command-line
// words, and Chrome also opens the second one as a start-up URL. A headless
// browser cannot suppress that, which is why headless macOS sets the locale
// per target instead. This test watches for Chrome changing that behaviour.
func TestChromeMacLanguageArgOpensATabWhenHeadless(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	env := startChrome(t, chromeConfig{engineArgs: []string{"-AppleLanguages", "(de-DE)"}})
	_, err := env.m.WaitFor(ctxT(t), func(i targets.Info) bool {
		return i.Type == "page" && strings.Contains(i.URL, "(de-de)")
	})
	if err != nil {
		t.Fatalf("no stray start-up tab appeared (%v); headless macOS could use -AppleLanguages now", err)
	}
}
