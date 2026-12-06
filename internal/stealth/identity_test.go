package stealth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

var chrome158 = BrowserInfo{Version: "158.0.8127.108", Brand: BrandChrome}

func identity(t *testing.T, p *Persona, rt Runtime) *Identity {
	t.Helper()
	if rt.Browser.Version == "" {
		rt.Browser = chrome158
	}
	id, err := NewIdentity(p, rt)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func methods(calls []Call) []string {
	var out []string
	for _, c := range calls {
		out = append(out, c.Method)
	}
	return out
}

func hasArg(args []string, prefix string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, prefix) })
}

// A headful browser on macOS gets everything at launch and nothing per
// target: the user agent and screen are the real ones.
func TestLaunchHeadfulMac(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 1, Geo: berlinGe})
	id := identity(t, p, Runtime{Host: macHost})
	l := id.Launch()
	if !slices.Equal(l.Env, []string{"TZ=Europe/Berlin"}) {
		t.Errorf("env %v", l.Env)
	}
	if !slices.Equal(l.Args, []string{"-AppleLanguages", "(de-DE)"}) {
		t.Errorf("args %v", l.Args)
	}
	if l.Window.Width != p.Window.Width || l.Window.Height != p.Window.Height || l.Position == nil ||
		l.Position.X != p.Window.X || l.Position.Y != p.Window.Y {
		t.Errorf("window %+v %+v", l.Window, l.Position)
	}
	if l.Prefs["intl.accept_languages"] != "de-DE,de,en-US,en" || len(l.Prefs) != 1 {
		t.Errorf("prefs %v", l.Prefs)
	}
	if _, ok := id.UserAgent(); ok {
		t.Error("headful must keep the browser's own user agent")
	}
	for _, typ := range HookTypes {
		if c := id.Calls(typ); len(c) != 0 {
			t.Errorf("%s: headful sends %v", typ, methods(c))
		}
	}
}

// Headless macOS: user agent and screen at launch, the window's size but no
// position (it stays at Chrome's default place, which it was fitted to);
// the locale per target, since the macOS language argument would open a tab.
func TestLaunchHeadlessMac(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 1, Geo: berlinGe})
	id := identity(t, p, Runtime{Host: macHost, Headless: true})
	l := id.Launch()
	ua, _ := id.UserAgent()
	want := []string{
		"--user-agent=" + ua.String,
		"--screen-info=" + screenInfoSwitch(p.Screen),
	}
	if !slices.Equal(l.Args, want) || l.Position != nil {
		t.Errorf("args %v position %v\nwant %v", l.Args, l.Position, want)
	}
	if w := id.Persona().Window; l.Window.Width != w.Width || l.Window.Height != w.Height ||
		w.X != p.Screen.AvailLeft+windowOffsetMac || w.Y != p.Screen.AvailTop+windowOffsetMac {
		t.Errorf("window %+v, persona's headless window %+v", l.Window, w)
	}
	if hasArg(l.Args, "-AppleLanguages") || hasArg(l.Args, "--lang") {
		t.Errorf("locale argument in headless macOS: %v", l.Args)
	}
	if got := methods(id.Calls("page")); !slices.Equal(got, []string{"Emulation.setUserAgentOverride", "Emulation.setLocaleOverride"}) {
		t.Errorf("page calls %v", got)
	}
	if c := id.Calls("page"); c[1].Params.(emulation.SetLocaleOverrideParams).Locale != "de" {
		t.Errorf("locale override %+v; Chrome's own resolution of de-DE is de", c[1].Params)
	}
	for _, typ := range []string{"worker", "shared_worker", "service_worker"} {
		if got := methods(id.Calls(typ)); !slices.Equal(got, []string{"Network.setUserAgentOverride"}) {
			t.Errorf("%s calls %v", typ, got)
		}
	}
	if c := id.Calls("browser"); len(c) != 0 {
		t.Errorf("browser target: %v", methods(c))
	}
}

// Linux takes the locale from --lang and the environment, in both modes.
func TestLaunchLinux(t *testing.T) {
	p := derive(t, linuxPC, DeriveOptions{Seed: 1, Geo: berlinGe})
	for _, headless := range []bool{false, true} {
		id := identity(t, p, Runtime{Host: linuxPC, Headless: headless})
		l := id.Launch()
		wantEnv := []string{"TZ=Europe/Berlin", "LANG=de_DE.UTF-8", "LANGUAGE=de_DE:de", "LC_ALL=", "LC_MESSAGES="}
		if !slices.Equal(l.Env, wantEnv) || !hasArg(l.Args, "--lang=de-DE") || hasArg(l.Args, "-AppleLanguages") {
			t.Errorf("headless=%v: env %v args %v", headless, l.Env, l.Args)
		}
		if hasArg(l.Args, "--user-agent=") != headless || hasArg(l.Args, "--screen-info=") != headless {
			t.Errorf("headless=%v: args %v", headless, l.Args)
		}
		if got := methods(id.Calls("page")); headless && !slices.Equal(got, []string{"Emulation.setUserAgentOverride"}) {
			t.Errorf("page calls %v", got)
		}
	}
}

// A persona without a location changes neither zone nor language.
func TestLaunchWithoutLocation(t *testing.T) {
	p := derive(t, linuxPC, DeriveOptions{Seed: 1})
	l := identity(t, p, Runtime{Host: linuxPC, Headless: true}).Launch()
	if len(l.Env) != 0 || hasArg(l.Args, "--lang") || len(l.Prefs) != 0 {
		t.Errorf("%+v", l)
	}
}

// A browser we did not launch takes zone and locale per page instead.
func TestAttached(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 1, Geo: berlinGe})
	id := identity(t, p, Runtime{Host: macHost, Attached: true})
	l := id.Launch()
	if len(l.Env) != 0 || len(l.Args) != 0 {
		t.Errorf("attached launch %+v", l)
	}
	got := methods(id.Calls("page"))
	if !slices.Equal(got, []string{"Emulation.setLocaleOverride", "Emulation.setTimezoneOverride"}) {
		t.Errorf("calls %v", got)
	}
	if c := id.Calls("worker"); len(c) != 0 {
		t.Errorf("worker calls %v", methods(c))
	}
}

// Chrome on Windows takes no time zone from TZ, so the persona's zone goes
// per page and frame in both modes and TZ is not set.
func TestLaunchWindowsTimezone(t *testing.T) {
	win := Host{OS: OSWindows, Arch: "amd64", OSVersion: "15.0.0"}
	p := derive(t, win, DeriveOptions{Seed: 1, Geo: berlinGe})
	for _, headless := range []bool{false, true} {
		id := identity(t, p, Runtime{Host: win, Headless: headless})
		if l := id.Launch(); slices.ContainsFunc(l.Env, func(e string) bool { return strings.HasPrefix(e, "TZ=") }) {
			t.Errorf("headless=%v: env %v", headless, l.Env)
		}
		calls := id.Calls("page")
		i := slices.Index(methods(calls), emulation.CommandSetTimezoneOverride)
		if i < 0 {
			t.Fatalf("headless=%v: page calls %v", headless, methods(calls))
		}
		if tz := calls[i].Params.(emulation.SetTimezoneOverrideParams).TimezoneID; tz != "Europe/Berlin" {
			t.Errorf("headless=%v: zone %q", headless, tz)
		}
		if !slices.Contains(methods(id.Calls("iframe")), emulation.CommandSetTimezoneOverride) {
			t.Errorf("headless=%v: iframe calls %v", headless, methods(id.Calls("iframe")))
		}
	}
	// No zone, no override.
	bare := derive(t, win, DeriveOptions{Seed: 1})
	if slices.Contains(methods(identity(t, bare, Runtime{Host: win}).Calls("page")), emulation.CommandSetTimezoneOverride) {
		t.Error("override without a zone")
	}
}

// A second page in a renderer process that already has the zone is told so;
// that leaves the wanted state in place.
func TestHarmlessOverride(t *testing.T) {
	already := errors.New("Timezone override is already in effect")
	for _, m := range []string{emulation.CommandSetTimezoneOverride, emulation.CommandSetLocaleOverride} {
		if !harmless(m, already) {
			t.Errorf("%s: not harmless", m)
		}
	}
	if harmless(emulation.CommandSetTimezoneOverride, errors.New("Invalid timezone ID")) ||
		harmless(emulation.CommandSetUserAgentOverride, already) {
		t.Error("harmless too broad")
	}
}

func TestNewIdentityRefuses(t *testing.T) {
	p := derive(t, macHost, DeriveOptions{Seed: 1})
	if _, err := NewIdentity(p, Runtime{Host: linuxPC, Browser: chrome158}); action.CodeOf(err) != CodePersonaHostMismatch {
		t.Errorf("other OS: %v", err)
	}
	// A version that is not enough for client hints is not refused: the reduced User-Agent
	// string of its major version, the browser's own client hints until CompleteBrowser.
	id, err := NewIdentity(p, Runtime{Host: macHost, Headless: true, Browser: BrowserInfo{Version: "158"}})
	if err != nil || !id.ClientHintsPending() {
		t.Fatalf("short version: %v (pending %v)", err, err == nil && id.ClientHintsPending())
	}
	if c := methods(id.Calls("page")); slices.Contains(c, "Emulation.setUserAgentOverride") {
		t.Errorf("client hints overridden while pending: %v", c)
	}
	if l := id.Launch(); !slices.ContainsFunc(l.Args, func(a string) bool { return strings.Contains(a, "Chrome/158.0.0.0") }) {
		t.Errorf("no reduced user agent switch: %v", l.Args)
	}
	if err := id.CompleteBrowser(BrowserInfo{Version: "157.0.1.2", Brand: BrandChrome}); action.CodeOf(err) != CodeBrowserInfoInvalid || !id.ClientHintsPending() {
		t.Errorf("another major completed the browser: %v", err)
	}
	if err := id.CompleteBrowser(chrome158); err != nil || id.ClientHintsPending() {
		t.Fatalf("complete: %v", err)
	}
	if c := methods(id.Calls("page")); !slices.Contains(c, "Emulation.setUserAgentOverride") {
		t.Errorf("no client hints once complete: %v", c)
	}
	// Edge without its Chromium build, and no version at all: started, not refused.
	for _, b := range []BrowserInfo{{Version: "131.0.2903.70", Brand: BrandEdge}, {}} {
		id, err := NewIdentity(p, Runtime{Host: macHost, Headless: true, Browser: b})
		if err != nil || !id.ClientHintsPending() {
			t.Errorf("%+v: %v", b, err)
			continue
		}
		hasUA := slices.ContainsFunc(id.Launch().Args, func(a string) bool { return strings.HasPrefix(a, "--user-agent=") })
		if hasUA != (b.Version != "") {
			t.Errorf("%+v: user agent switch %v", b, hasUA)
		}
	}
	// Headful never needs the version.
	if _, err := NewIdentity(p, Runtime{Host: macHost}); err != nil {
		t.Errorf("headful without a version: %v", err)
	}
	bad := *p
	bad.Window.Width = 1
	if _, err := NewIdentity(&bad, Runtime{Host: macHost}); action.CodeOf(err) != CodePersonaInvalid {
		t.Errorf("invalid persona: %v", err)
	}
}

func TestScreenInfoSwitch(t *testing.T) {
	mac := Screen{Width: 1512, Height: 982, AvailWidth: 1512, AvailHeight: 944, AvailTop: 38, DPR: 2, ColorDepth: 30}
	if got := screenInfoSwitch(mac); got != "{3024x1964 devicePixelRatio=2 colorDepth=30 workAreaTop=76}" {
		t.Errorf("%s", got)
	}
	win := Screen{Width: 1920, Height: 1080, AvailWidth: 1920, AvailHeight: 1032, DPR: 1, ColorDepth: 24}
	if got := screenInfoSwitch(win); got != "{1920x1080 devicePixelRatio=1 colorDepth=24 workAreaBottom=48}" {
		t.Errorf("%s", got)
	}
	odd := Screen{Width: 1536, Height: 864, AvailWidth: 1500, AvailHeight: 840, AvailLeft: 36, AvailTop: 4, DPR: 1.25, ColorDepth: 24}
	if got := screenInfoSwitch(odd); got != "{1920x1080 devicePixelRatio=1.25 colorDepth=24 workAreaLeft=45 workAreaTop=5 workAreaBottom=25}" {
		t.Errorf("%s", got)
	}
}

func ctx5(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// Apply against a fake browser: the calls carry the fingerprint grant, a
// worker's call does not wait for a reply that only comes after the worker
// runs, and the screen is checked once per browser and corrected only when it
// differs.
func TestApply(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	// A wide-gamut display observed in a headful run: headless shows it as it is.
	retina := Screen{Width: 1512, Height: 982, AvailWidth: 1512, AvailHeight: 944, AvailTop: 38, DPR: 2, ColorDepth: 30}
	p := derive(t, macHost, DeriveOptions{Seed: 1, Geo: berlinGe, Screen: &retina})
	id := identity(t, p, Runtime{Host: macHost, Headless: true})
	fake.Handle(emulation.CommandGetScreenInfos, func(cdptest.Request) (any, error) {
		return map[string]any{"screenInfos": []map[string]any{{
			"id": "1", "width": 800, "height": 600, "availWidth": 800, "availHeight": 600,
			"devicePixelRatio": 1, "colorDepth": 24, "isPrimary": true,
		}}}, nil
	})
	// A paused service worker answers only once it runs: never, here.
	fake.Handle("Network.setUserAgentOverride", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })

	page, err := fake.Attach(ctx5(t), conn, "", "P1", "page")
	if err != nil {
		t.Fatal(err)
	}
	if err := id.Apply(ctx5(t), page, "page"); err != nil {
		t.Fatal(err)
	}
	var up emulation.UpdateScreenParams
	for _, r := range fake.Requests() {
		if r.Method == emulation.CommandUpdateScreen {
			if err := r.Decode(&up); err != nil {
				t.Fatal(err)
			}
		}
	}
	sc := p.Screen
	if up.ScreenID != "1" || up.Width != int64(sc.Width*2) || up.Height != int64(sc.Height*2) || up.DevicePixelRatio != 2 ||
		up.ColorDepth != 30 || up.WorkAreaInsets == nil || up.WorkAreaInsets.Top != int64(sc.AvailTop*2) {
		t.Errorf("updateScreen %+v", up)
	}

	page2, _ := fake.Attach(ctx5(t), conn, "", "P2", "page")
	if err := id.Apply(ctx5(t), page2, "page"); err != nil {
		t.Fatal(err)
	}
	if n := fake.Count(emulation.CommandGetScreenInfos); n != 1 {
		t.Errorf("screen checked %d times", n)
	}

	sw, _ := fake.Attach(ctx5(t), conn, "", "W1", "service_worker")
	start := time.Now()
	if err := id.Apply(ctx5(t), sw, "service_worker"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("worker hook waited %v for a held reply", d)
	}
	if fake.Count("Network.setUserAgentOverride") != 1 {
		t.Error("worker override not sent")
	}

	for _, e := range conn.Audit().Entries() {
		switch e.Method {
		case "Emulation.setUserAgentOverride", "Network.setUserAgentOverride", "Emulation.setLocaleOverride", "Emulation.updateScreen":
			if e.Verdict != cdp.VerdictGranted || e.Grant != cdp.GrantFingerprint || e.GrantReason != grantReason {
				t.Errorf("%s: %v %v %q", e.Method, e.Verdict, e.Grant, e.GrantReason)
			}
		}
	}
	if got := fake.Count("Emulation.setUserAgentOverride"); got != 2 {
		t.Errorf("page overrides %d", got)
	}
}

// A screen that already matches (the launch switch worked) is left alone.
func TestApplyScreenAlreadyRight(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	p := derive(t, linuxPC, DeriveOptions{Seed: 1})
	sc := p.Screen
	fake.Handle(emulation.CommandGetScreenInfos, func(cdptest.Request) (any, error) {
		return map[string]any{"screenInfos": []map[string]any{{
			"id": "1", "left": 0, "top": 0, "width": sc.Width, "height": sc.Height, "availLeft": sc.AvailLeft, "availTop": sc.AvailTop,
			"availWidth": sc.AvailWidth, "availHeight": sc.AvailHeight, "devicePixelRatio": sc.DPR, "colorDepth": sc.ColorDepth,
		}}}, nil
	})
	id := identity(t, p, Runtime{Host: linuxPC, Headless: true})
	page, _ := fake.Attach(ctx5(t), conn, "", "P1", "page")
	if err := id.Apply(ctx5(t), page, "page"); err != nil {
		t.Fatal(err)
	}
	if fake.Count(emulation.CommandUpdateScreen) != 0 {
		t.Error("updateScreen sent for a matching screen")
	}
	got, err := ObservedScreen(ctx5(t), page)
	if err != nil || got.Width != sc.Width || got.AvailHeight != sc.AvailHeight || !got.Observed {
		t.Errorf("ObservedScreen %+v %v", got, err)
	}
}

// Errors are reported (the target pipeline turns them into an event), except
// the locale override already being in effect in a shared renderer.
func TestApplyErrors(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	p := derive(t, macHost, DeriveOptions{Seed: 1, Geo: berlinGe})
	id := identity(t, p, Runtime{Host: macHost, Headless: true})
	fake.RespondError(emulation.CommandSetLocaleOverride, -32000, "Another locale override is already in effect")
	fake.Handle(emulation.CommandGetScreenInfos, func(cdptest.Request) (any, error) {
		return map[string]any{"screenInfos": []map[string]any{}}, nil
	})
	page, _ := fake.Attach(ctx5(t), conn, "", "P1", "page")
	err := id.Apply(ctx5(t), page, "page")
	if err == nil || !strings.Contains(err.Error(), "no screen") || strings.Contains(err.Error(), "locale") {
		t.Errorf("%v", err)
	}
	fake.RespondError("Emulation.setUserAgentOverride", -32000, "boom")
	page2, _ := fake.Attach(ctx5(t), conn, "", "P2", "page")
	if err := id.Apply(ctx5(t), page2, "page"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("%v", err)
	}
}

func TestHook(t *testing.T) {
	p := derive(t, linuxPC, DeriveOptions{Seed: 1})
	h := identity(t, p, Runtime{Host: linuxPC, Headless: true}).Hook()
	if h.Name != HookName || h.Priority != targets.PriorityStealth || h.Run == nil || !slices.Equal(h.Types, HookTypes) {
		t.Errorf("%+v", h)
	}
}

// A worker's reply that comes after its hook returned is still awaited: a
// failure there is counted, a worker that went away is not.
func TestWorkerStats(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	p := derive(t, linuxPC, DeriveOptions{Seed: 1})
	id := identity(t, p, Runtime{Host: linuxPC, Headless: true})
	fake.Handle("Network.setUserAgentOverride", func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })

	sw, _ := fake.Attach(ctx5(t), conn, "", "W1", "service_worker")
	if err := id.Apply(ctx5(t), sw, "service_worker"); err != nil {
		t.Fatal(err)
	}
	if st := id.WorkerStats(); st.Calls != 1 || st.Failed != 0 {
		t.Fatalf("before the reply: %+v", st)
	}
	r, err := fake.WaitFor(ctx5(t), "Network.setUserAgentOverride")
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.ReplyError(r.ID, r.SessionID, -32000, "late boom"); err != nil {
		t.Fatal(err)
	}
	waitStats(t, id, func(st WorkerStats) bool { return st.Failed == 1 && strings.Contains(st.LastError, "late boom") })

	w2, _ := fake.Attach(ctx5(t), conn, "", "W2", "shared_worker")
	if err := id.Apply(ctx5(t), w2, "shared_worker"); err != nil {
		t.Fatal(err)
	}
	if err := fake.WaitCount(ctx5(t), "Network.setUserAgentOverride", 2); err != nil {
		t.Fatal(err)
	}
	if err := fake.Detach("", "W2"); err != nil {
		t.Fatal(err)
	}
	waitStats(t, id, func(st WorkerStats) bool { return st.Calls == 2 })
	time.Sleep(50 * time.Millisecond)
	if st := id.WorkerStats(); st.Failed != 1 {
		t.Errorf("a detached worker counted as a failure: %+v", st)
	}
}

func waitStats(t *testing.T, id *Identity, ok func(WorkerStats) bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok(id.WorkerStats()) {
			return
		}
	}
	t.Fatalf("worker stats %+v", id.WorkerStats())
}

// A browser that cannot report its screen is told once, on the first page;
// later pages do not ask again.
func TestScreenCheckGivesUpOnce(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	p := derive(t, linuxPC, DeriveOptions{Seed: 1})
	id := identity(t, p, Runtime{Host: linuxPC, Headless: true})
	fake.Handle(emulation.CommandGetScreenInfos, func(cdptest.Request) (any, error) {
		return nil, &cdptest.Error{Code: -32601, Message: "'Emulation.getScreenInfos' wasn't found"}
	})
	page, _ := fake.Attach(ctx5(t), conn, "", "P1", "page")
	if err := id.Apply(ctx5(t), page, "page"); err == nil || !strings.Contains(err.Error(), "getScreenInfos") {
		t.Errorf("first page: %v", err)
	}
	for _, sid := range []string{"P2", "P3"} {
		pg, _ := fake.Attach(ctx5(t), conn, "", target.SessionID(sid), "page")
		if err := id.Apply(ctx5(t), pg, "page"); err != nil {
			t.Errorf("%s: %v", sid, err)
		}
	}
	if n := fake.Count(emulation.CommandGetScreenInfos); n != 1 {
		t.Errorf("screen asked %d times", n)
	}
}

// A page that goes away during the check leaves it to the next page.
func TestScreenCheckRetriesAfterCancel(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	p := derive(t, linuxPC, DeriveOptions{Seed: 1})
	id := identity(t, p, Runtime{Host: linuxPC, Headless: true})
	fake.Handle(emulation.CommandGetScreenInfos, func(cdptest.Request) (any, error) { return nil, cdptest.ErrNoReply })
	page, _ := fake.Attach(ctx5(t), conn, "", "P1", "page")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := id.Apply(ctx, page, "page"); err == nil {
		t.Fatal("no error from a check that ran out of time")
	}
	if id.screenDone.Load() {
		t.Error("a cancelled check counted as done")
	}
}

// Headless Chrome only takes whole ratios, so a screen observed at 125% or
// 150% keeps its CSS size with the nearest whole ratio, the same in the
// launch switch and the check.
func TestFractionalScreen(t *testing.T) {
	sc := Screen{Width: 1536, Height: 864, AvailWidth: 1536, AvailHeight: 816, DPR: 1.25, ColorDepth: 24, Observed: true}
	p := derive(t, linuxPC, DeriveOptions{Seed: 1, Screen: &sc})
	if p.Screen.DPR != 1.25 {
		t.Fatalf("screen %+v", p.Screen)
	}
	id := identity(t, p, Runtime{Host: linuxPC, Headless: true})
	hs := id.HeadlessScreen()
	if hs.DPR != 1 || hs.Width != 1536 || hs.AvailHeight != 816 {
		t.Errorf("headless screen %+v", hs)
	}
	if l := id.Launch(); !slices.Contains(l.Args, "--screen-info={1536x864 devicePixelRatio=1 colorDepth=24 workAreaBottom=48}") {
		t.Errorf("args %v", l.Args)
	}
	reported := &emulation.ScreenInfo{Width: 1536, Height: 864, AvailWidth: 1536, AvailHeight: 816, DevicePixelRatio: 1, ColorDepth: 24}
	if !screenMatches(reported, hs) {
		t.Error("the screen the switch gives does not match the check")
	}
	for dpr, want := range map[float64]float64{1.5: 2, 1.75: 2, 2.25: 2, 0.8: 1, 3: 3} {
		if got := headlessScreen(Screen{DPR: dpr}).DPR; got != want {
			t.Errorf("dpr %v: %v, want %v", dpr, got, want)
		}
	}
}
