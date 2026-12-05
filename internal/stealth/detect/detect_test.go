package detect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/stealth"
)

// Real-browser tests. Each mode launches one browser and runs everything in
// it: the probes, the audit of the whole run, then the regression guards,
// which break one thing each and must be noticed. They skip without Chrome
// and in -short mode.

// testGeo puts the persona far from this host's own settings (unless the
// host is in Tokyo with a German locale), so values a page reads prove the
// persona was applied.
var testGeo = &stealth.Geo{Timezone: "Asia/Tokyo", Locale: "de-DE", City: "Tokyo"}

func startHarness(t *testing.T, headless bool) (*Harness, context.Context) {
	t.Helper()
	return startHarnessWith(t, headless, nil)
}

func startHarnessWith(t *testing.T, headless bool, mod func(*Options)) (*Harness, context.Context) {
	t.Helper()
	path := chrometest.Require(t)
	browserslot.Acquire(t) // before the browser starts, so it closes before the slot is given back
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	var vd *display.Lease
	if !headless {
		vd = virtualDisplay(t, ctx)
	}
	o := Options{
		BrowserPath: path,
		Headless:    headless,
		Geo:         testGeo,
		WorkDir:     t.TempDir(),
		NoSandbox:   os.Getenv("REYA_TEST_CHROME_NO_SANDBOX") == "1",
		SoftwareGL:  os.Getenv("CI") != "",
		Display:     vd,
	}
	if mod != nil {
		mod(&o)
	}
	h, err := Start(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if vd != nil {
		if s := h.persona.Screen; s.Width != vd.Size().Width || s.Height != vd.Size().Height {
			t.Fatalf("the virtual display is %s but the persona's screen is %dx%d", vd.Size(), s.Width, s.Height)
		}
		t.Logf("headed run on the virtual display %s (%s, Xvfb pid %d), no window manager", vd.Display(), vd.Size(), vd.PID())
	}
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return h, ctx
}

// assertReport fails the test for every failed check that is not an
// expected failure, and prints the table when it does.
func assertReport(t *testing.T, rep *Report, mode string) {
	t.Helper()
	// The expected failures (ExpectedFailures) are product findings, each with its cause: such a
	// check may fail without failing the test, and a listed check that passes is logged so that
	// the entry is removed.
	xf := ExpectedFailures(mode, runtime.GOOS)
	for id := range xf {
		if _, ok := rep.Check(id); !ok {
			t.Errorf("expected failure %s names no check of the report", id)
		}
	}
	var expected []string
	for _, c := range rep.Checks {
		reason, listed := xf[c.ID]
		switch {
		case c.Status == Fail && listed:
			expected = append(expected, c.ID+": "+reason+" [evidence: "+c.Evidence+"]")
		case c.Status == Fail:
			t.Errorf("%s failed: %s (evidence: %s)", c.ID, c.Note, c.Evidence)
		case listed:
			t.Logf("%s is listed as an expected failure but is %s this time; remove the entry once it is fixed", c.ID, c.Status)
		}
	}
	for _, e := range expected {
		t.Logf("EXPECTED FAILURE (product finding) %s", e)
	}
	if t.Failed() || testing.Verbose() {
		t.Log("\n" + rep.Table())
	}
}

// assertWindowPhase checks that the window-geometry phase ran in full and
// logs the cross-site popup limitation when it showed.
func assertWindowPhase(t *testing.T, rep *Report) {
	t.Helper()
	for id, want := range map[string]string{
		"environment.window-size":                  fmt.Sprintf("%d new windows (", DefaultWindowOpens+1),
		"environment.window-size-new-tab":          fmt.Sprintf("%d tabs opened", DefaultWindowOpens),
		"environment.window-size-cross-site-popup": fmt.Sprintf("%d cross-site popups opened", crossSiteOpens),
		"environment.window-size-background-tab": fmt.Sprintf("%d tabs opened behind the active one as a session does, %d by a modifier click",
			backgroundOpens, backgroundOpens),
	} {
		c, ok := rep.Check(id)
		switch {
		case !ok:
			t.Errorf("no check %s", id)
		case !strings.Contains(c.Evidence, want):
			t.Errorf("%s: the phase did not run in full: evidence %q, want %q", id, c.Evidence, want)
		case c.Status == Known:
			t.Logf("known limitation shown this run: %s: %s (%s)", id, c.Evidence, c.Note)
		}
	}
}

// assertWholeAudit checks every call made on the browser since it started,
// not just during one run: no banned method, nothing refused, no main-world
// call.
func assertWholeAudit(t *testing.T, a *cdp.AuditLog) {
	t.Helper()
	sent := 0
	for _, mc := range a.Counts() {
		sent += int(mc.Count)
		switch {
		case mc.Verdict == cdp.VerdictDenied:
			t.Errorf("our code asked for %s %d times (refused by the policy)", mc.Method, mc.Count)
		case mc.Verdict == cdp.VerdictWarned || outrightBan(mc.Method):
			t.Errorf("banned %s sent %d times", mc.Method, mc.Count)
		}
	}
	for _, e := range a.Entries() {
		if e.Grant == cdp.GrantMainWorld {
			t.Errorf("main-world call %s (%s)", e.Method, e.GrantReason)
		}
	}
	if sent == 0 {
		t.Error("the audit log is empty")
	}
}

// guard runs the probe page with one thing broken and asserts that the
// named checks fail.
func guard(t *testing.T, ctx context.Context, h *Harness, o probeOptions, mustFail ...string) {
	t.Helper()
	rep, err := h.run(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range mustFail {
		c, ok := rep.Check(id)
		if !ok {
			t.Errorf("no check %s", id)
			continue
		}
		if c.Status != Fail {
			t.Errorf("%s is %s although it was broken on purpose (evidence: %s)", id, c.Status, c.Evidence)
		}
	}
	if t.Failed() {
		t.Log("\n" + rep.Table())
	}
}

// policyOff turns the connection's stealth policy off for one call, as the
// debug mode does, and back on.
func policyOff(h *Harness, f func() error) error {
	p := h.Browser().Conn().Policy()
	p.SetMode(cdp.ModeOff)
	defer p.SetMode(cdp.ModeStandard)
	return f()
}

// mainWorldProbe is what a careless helper runs in the page's world.
const mainWorldProbe = "function () { return this.querySelector('body') ? 1 : 0; }"

// TestHeadless runs the whole suite in a headless browser carrying a
// persona: every check must pass, be a known tell of headless mode or not
// apply, apart from the listed expected failures; the protocol audit must
// be clean; and each deliberate break must be noticed.
func TestHeadless(t *testing.T) {
	h, ctx := startHarness(t, true)
	var rep *Report
	t.Run("probes", func(t *testing.T) {
		var err error
		if rep, err = h.Run(ctx); err != nil {
			t.Fatal(err)
		}
		assertReport(t, rep, "headless")
		assertWindowPhase(t, rep)
	})
	t.Run("cdp-audit", func(t *testing.T) {
		if rep == nil {
			t.Skip("no report")
		}
		a := rep.Audit
		if len(a.BannedSent) > 0 || len(a.Denied) > 0 || a.MainWorld > 0 || a.Truncated || a.Calls == 0 {
			t.Errorf("run audit %+v", a)
		}
		assertWholeAudit(t, h.Audit())
	})
	t.Run("regression-guards", func(t *testing.T) {
		regressionGuards(t, ctx, h)
	})
}

func regressionGuards(t *testing.T, ctx context.Context, h *Harness) {
	// A helper that evaluates in the page's world (the escape hatch with
	// its grant): the page's hooks see the call, and the audit counts it.
	t.Run("main-world-helper", func(t *testing.T) {
		guard(t, ctx, h, probeOptions{act: func(ctx context.Context, s *cdp.Session) error {
			var out int
			return h.Worlds().CallMainWorld(cdp.WithGrant(ctx, cdp.GrantMainWorld, "regression guard"), s, "", mainWorldProbe, nil, &out)
		}}, "automation.main-world-execution", "cdp.main-world-calls")
	})
	// The Runtime domain, through the debug mode's sanctioned path: the
	// page sees its console arguments serialized.
	t.Run("runtime-domain", func(t *testing.T) {
		guard(t, ctx, h, probeOptions{act: func(ctx context.Context, s *cdp.Session) error {
			return policyOff(h, func() error { return s.EnableDebugDomains(ctx, 0) })
		}}, "automation.runtime-enable", "cdp.banned-methods")
	})
	// A main-world script that names itself, as some libraries do: the
	// name shows in the page's stack traces.
	t.Run("named-script", func(t *testing.T) {
		named := "function () {\n//# sourceURL=pptr:evaluate;guard\nreturn this.querySelector('body') ? 1 : 0;\n}"
		guard(t, ctx, h, probeOptions{act: func(ctx context.Context, s *cdp.Session) error {
			return policyOff(h, func() error {
				var out int
				return h.Worlds().CallMainWorld(cdp.WithGrant(ctx, cdp.GrantMainWorld, "regression guard"), s, "", named, nil, &out)
			})
		}}, "automation.source-url", "automation.main-world-execution", "cdp.banned-methods")
	})
	// A tab the identity hook missed: headless Chrome's own client hints
	// (empty high-entropy values once the user agent switch is set) show.
	t.Run("identity-hook-missed", func(t *testing.T) {
		h.identityOff.Store(true)
		defer h.identityOff.Store(false)
		want := []string{"identity.client-hints"}
		if runtime.GOOS == "darwin" {
			// Headless macOS sets the Intl locale per page.
			want = append(want, "identity.intl-locale")
		}
		guard(t, ctx, h, probeOptions{}, want...)
	})
}

// headedEnv opts in to the headed run, which opens a visible window.
const headedEnv = "REYA_TEST_STEALTH_HEADED"

// virtualEnv=1 runs the headed checks on a virtual display (package display, Xvfb) even where
// there is a display, and makes a missing Xvfb a failure. Without it, a Linux machine without a
// display uses one when Xvfb is installed.
const virtualEnv = "REYA_TEST_VIRTUAL_DISPLAY"

// canVirtual reports whether the headed run can have a virtual display.
func canVirtual() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	_, err := display.FindXvfb("")
	return err == nil || os.Getenv(virtualEnv) == "1"
}

// virtualDisplay starts the virtual display a headed session would get on this machine, sized
// like the persona's screen, through the product's display manager; nil when the run uses the
// machine's own display.
func virtualDisplay(t *testing.T, ctx context.Context) *display.Lease {
	t.Helper()
	if runtime.GOOS != "linux" || (hasDisplay() && os.Getenv(virtualEnv) != "1") {
		return nil
	}
	m, err := display.New(display.Options{Mode: display.ModeVirtual, Dir: filepath.Join(t.TempDir(), "display")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	// The persona Start derives (same seed and location): its screen is the display's size.
	p, err := stealth.Derive(stealth.DetectHost(), stealth.DeriveOptions{Seed: defaultSeed, Geo: testGeo, Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	l, err := m.Acquire(ctx, display.Request{Session: "detect", Screen: display.Size{Width: p.Screen.Width, Height: p.Screen.Height}})
	if err != nil {
		t.Fatal(err)
	}
	if l == nil {
		t.Fatal("no virtual display")
	}
	t.Cleanup(l.Release)
	return l
}

func hasDisplay() bool {
	switch runtime.GOOS {
	case "darwin", "windows":
		return true
	}
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

// TestHeaded is TestHeadless with a visible window. It opens one on the
// screen, so it runs only when REYA_TEST_STEALTH_HEADED=1 and a display is
// available: the machine's, or on Linux a virtual one (see virtualDisplay).
func TestHeaded(t *testing.T) {
	if os.Getenv(headedEnv) != "1" {
		t.Skip("set " + headedEnv + "=1 to run the headed checks (opens a browser window)")
	}
	if !hasDisplay() && !canVirtual() {
		t.Skip("no display, and no Xvfb for a virtual one")
	}
	h, ctx := startHarness(t, false)
	rep, err := h.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertReport(t, rep, "headed")
	assertWindowPhase(t, rep)
	if a := rep.Audit; len(a.BannedSent) > 0 || len(a.Denied) > 0 || a.MainWorld > 0 {
		t.Errorf("run audit %+v", a)
	}
	assertWholeAudit(t, h.Audit())
	// Headed mode sends no identity override at all.
	for _, e := range h.Audit().Entries() {
		if strings.HasSuffix(e.Method, "UserAgentOverride") || strings.HasSuffix(e.Method, "DeviceMetricsOverride") {
			t.Errorf("headed browser was sent %s", e.Method)
		}
	}
	if c, _ := rep.Check("environment.window-frame"); c.Status != Pass {
		t.Errorf("a visible window has a frame: %+v", c)
	}
}

// The whole suite with every page DOM-recorded, as a session with record.visual = "dom" records
// them: every check holds as without recording, the recording checks pass, and the run's calls
// stay within the policy.
func TestHeadlessWithDOMRecording(t *testing.T) {
	h, ctx := startHarnessWith(t, true, func(o *Options) { o.RecordDOM = true; o.WindowOpens = -1 })
	rep, err := h.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertReport(t, rep, "headless")
	n := 0
	for _, c := range rep.Checks {
		if c.Group == "recording" {
			n++
			t.Logf("%s %s: %s %s", c.ID, c.Status, c.Evidence, c.Note)
			if c.Status != Pass {
				t.Errorf("%s: %s (%s)", c.ID, c.Note, c.Evidence)
			}
		}
	}
	if n != 6 {
		t.Errorf("%d recording checks", n)
	}
	a := rep.Audit
	if len(a.BannedSent) > 0 || len(a.Denied) > 0 || a.MainWorld > 0 || a.Truncated {
		t.Errorf("run audit %+v", a)
	}
	t.Logf("pass %d, fail %d, known %d, n/a %d; %d calls", rep.Summary.Pass, rep.Summary.Fail, rep.Summary.Known, rep.Summary.NA, a.Calls)
}

// A headless screen that contradicts itself, as the earlier Mac personas
// did: a 16-inch MacBook Pro's 1728x1117 at 30 bits (CSS still says 8 bits
// and sRGB) with a near-maximized window that reaches past the screen from
// Chrome's default place. The identity hook is off so nothing corrects the
// screen. The consistency check must fail (the window, not only the colour
// known in headless); on a Mac whose GPU is a base Apple chip, the hardware
// check too.
func TestHeadlessInconsistentScreen(t *testing.T) {
	old := stealth.Screen{Width: 1728, Height: 1117, AvailWidth: 1728, AvailHeight: 1079, AvailTop: 38, DPR: 2, ColorDepth: 30}
	h, ctx := startHarnessWith(t, true, func(o *Options) {
		o.WindowOpens = -1
		o.launchHook = func(lo *launcher.Options) {
			for i, a := range lo.EngineArgs {
				if strings.HasPrefix(a, "--screen-info=") {
					lo.EngineArgs[i] = "--screen-info={3456x2234 devicePixelRatio=2 colorDepth=30 workAreaTop=76}"
				}
			}
			lo.Window = browser.Size{Width: old.AvailWidth, Height: old.AvailHeight}
		}
	})
	h.identityOff.Store(true)
	defer h.identityOff.Store(false)
	rep, err := h.run(ctx, probeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := rep.Check("environment.screen-consistency")
	t.Logf("%s: %s (%s)", c.Status, c.Note, c.Evidence)
	// The window is the failure; the colour mismatch is a known tell of headless, kept in the
	// evidence.
	if c.Status != Fail || !strings.Contains(c.Evidence, "known in headless: screen.colorDepth 30 but CSS says 8 bits") ||
		!strings.Contains(c.Note, "reaches outside the available area") || strings.Contains(c.Note, "colorDepth") {
		t.Errorf("environment.screen-consistency %s: %s", c.Status, c.Note)
	}
	hw, _ := rep.Check("environment.screen-hardware")
	t.Logf("%s: %s (%s)", hw.Status, hw.Note, hw.Evidence)
	switch {
	case runtime.GOOS != "darwin":
		if hw.Status != NA {
			t.Errorf("environment.screen-hardware %s off macOS", hw.Status)
		}
	case hw.Status != Fail && strings.Contains(hw.Evidence, "Apple M") && !strings.Contains(hw.Evidence, " Pro") && !strings.Contains(hw.Evidence, " Max"):
		t.Errorf("environment.screen-hardware %s: a 1728x1117 screen on a base Apple chip", hw.Status)
	}
}

// A headless browser on an invented screen (no readable display: every
// Linux and Windows run, a Mac without a window server session): the page,
// its frames and its popups see one screen and one window on it, with no
// colour mismatch either, since invented screens are 24-bit like headless
// Chrome's CSS.
func TestHeadlessPersonaScreen(t *testing.T) {
	p, err := stealth.Derive(stealth.DetectHost(), stealth.DeriveOptions{Seed: defaultSeed + 1, Geo: testGeo, Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	h, ctx := startHarnessWith(t, true, func(o *Options) { o.Persona = p; o.WindowOpens = -1 })
	rep, err := h.run(ctx, probeOptions{popups: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"environment.screen-consistency", "environment.screen-hardware"} {
		c, _ := rep.Check(id)
		t.Logf("%s %s: %s %s", id, c.Status, c.Evidence, c.Note)
		if c.Status != Pass && !(c.Status == NA && runtime.GOOS != "darwin" && id == "environment.screen-hardware") {
			t.Errorf("%s is %s: %s", id, c.Status, c.Note)
		}
	}
}
