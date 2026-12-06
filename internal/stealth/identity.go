package stealth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// Runtime is the real environment a persona is applied in.
type Runtime struct {
	// Host is the machine (DetectHost).
	Host Host
	// Browser is the binary being launched.
	Browser BrowserInfo
	// Headless is true for --headless=new.
	Headless bool
	// Attached means the browser was not started by us, so its environment
	// and switches cannot be set: the time zone and locale are then set per
	// target instead (pages only; workers keep the browser's own values).
	Attached bool
}

// Identity applies one persona to one browser.
type Identity struct {
	p  Persona
	rt Runtime
	// ua is the user agent of a headless browser (nil when headful). Its client hints are
	// applied only once uaCH is set: a browser whose version (or, for Edge, Chromium build) was
	// not known keeps its own client hints until CompleteBrowser, and has a User-Agent string
	// only when its major version was known (see NewIdentity). uaMu guards both.
	uaMu sync.Mutex
	ua   *UserAgent
	uaCH bool
	// screen is the virtual screen of a headless browser.
	screen Screen

	// What the per-target calls do, decided once.
	localeOverride   string // ICU locale for Emulation.setLocaleOverride, or ""
	timezoneOverride string // IANA zone for Emulation.setTimezoneOverride, or ""

	// The virtual screen belongs to the whole browser: one page checks it.
	screenMu   sync.Mutex
	screenDone atomic.Bool

	// Outcome of the worker overrides, whose replies may come after the
	// hook returned.
	workerCalls  atomic.Uint64
	workerFailed atomic.Uint64
	workerErrMu  sync.Mutex
	workerErr    string
}

// WorkerStats counts the user agent overrides sent to workers. A worker's
// reply can come after its init hook has finished (a paused service worker
// answers only once it runs), so a failure there reaches no init event; it is
// counted here instead. Calls on a worker that went away are not failures.
type WorkerStats struct {
	Calls     uint64 // overrides sent
	Failed    uint64 // answered with an error, or not answered in time
	LastError string // the most recent failure, or ""
}

// WorkerStats returns the worker override counts so far.
func (id *Identity) WorkerStats() WorkerStats {
	id.workerErrMu.Lock()
	defer id.workerErrMu.Unlock()
	return WorkerStats{Calls: id.workerCalls.Load(), Failed: id.workerFailed.Load(), LastError: id.workerErr}
}

func (id *Identity) workerResult(method string, err error) {
	if err == nil || errors.Is(err, cdp.ErrSessionDetached) || errors.Is(err, cdp.ErrDisconnected) {
		return
	}
	id.workerFailed.Add(1)
	id.workerErrMu.Lock()
	id.workerErr = method + ": " + err.Error()
	id.workerErrMu.Unlock()
}

// NewIdentity checks p against the runtime and prepares its application. It
// refuses a persona made on another operating system.
func NewIdentity(p *Persona, rt Runtime) (*Identity, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if err := p.CheckHost(rt.Host); err != nil {
		return nil, err
	}
	id := &Identity{p: *p, rt: rt}
	if rt.Headless {
		ua, err := BuildUserAgent(rt.Host, rt.Browser)
		switch {
		case err == nil:
			id.ua, id.uaCH = &ua, true
		case action.CodeOf(err) == CodeBrowserInfoInvalid:
			// Not enough is known of the browser for its client hints (Edge without its
			// Chromium build, a version that could not be read): the reduced User-Agent string
			// when the major version is known, and the browser's own client hints until
			// CompleteBrowser gives the rest after launch.
			_, uaPlatform, perr := uaPlatforms(rt.Host.OS)
			if perr != nil {
				return nil, perr
			}
			id.ua = &UserAgent{}
			if major := rt.Browser.Major(); major > 0 {
				id.ua.String = reducedUA(uaPlatform, major, rt.Browser.Brand)
			}
		default:
			return nil, err
		}
		id.screen = headlessScreen(p.Screen)
		id.p.Window = headlessWindow(p.Window, id.screen, rt.Host.OS)
	}
	if p.Locale != "" && (rt.Attached || (rt.Headless && rt.Host.OS == OSMacOS)) {
		// Chrome on macOS takes its locale only from the system language
		// list. The per-process way to set it (-AppleLanguages) is an extra
		// command-line word that Chrome also opens as a start-up URL, which a
		// headless browser cannot suppress; headful launches pass
		// --no-startup-window and use it safely. Elsewhere the override is
		// the only way.
		id.localeOverride = icuLocale(ChromeUILocale(p.Locale))
	}
	if p.Timezone != "" && (rt.Attached || tzEnvIgnored(rt.Host.OS)) {
		// Chrome on Windows ignores TZ: ICU detects the zone there from the
		// system alone (uprv_tzname reads TZ only outside Win32), and no
		// switch sets it. The per-target override is then the way, in both
		// modes. It is per renderer process, so the dedicated, shared and
		// service workers that share a page's or frame's process see it too;
		// a worker alone in a process no page or frame has prepared keeps
		// the host's zone.
		id.timezoneOverride = p.Timezone
	}
	return id, nil
}

// Persona returns a copy of the persona being applied. In headless mode its
// window is the one the browser shows (see headlessWindow).
func (id *Identity) Persona() Persona { return id.p }

// UserAgent returns the user agent given to a headless browser; ok is false
// in headful mode, where the browser's own is never touched. Its Metadata is
// empty while the client hints are the browser's own (ClientHintsPending).
func (id *Identity) UserAgent() (ua UserAgent, ok bool) {
	id.uaMu.Lock()
	defer id.uaMu.Unlock()
	if id.ua == nil {
		return UserAgent{}, false
	}
	return *id.ua, true
}

// ClientHintsPending reports a headless browser whose client hints cannot be
// made yet: not enough was known of its version before launch (see
// CompleteBrowser).
func (id *Identity) ClientHintsPending() bool {
	id.uaMu.Lock()
	defer id.uaMu.Unlock()
	return id.ua != nil && !id.uaCH
}

// CompleteBrowser gives a headless browser whose client hints were pending
// what was learnt of it after launch (Browser.getVersion, the browser's own
// client hints). From then on its targets get the full user agent and client
// hints. A major version other than the one the launch switch carries is an
// error, and nothing changes.
func (id *Identity) CompleteBrowser(b BrowserInfo) error {
	ua, err := BuildUserAgent(id.rt.Host, b)
	if err != nil {
		return err
	}
	id.uaMu.Lock()
	defer id.uaMu.Unlock()
	if id.ua == nil || id.uaCH {
		return nil
	}
	if id.ua.String != "" && id.ua.String != ua.String {
		return action.New(CodeBrowserInfoInvalid,
			fmt.Sprintf("the browser reports version %s, which does not match its launch user agent", b.Version), "")
	}
	id.ua, id.uaCH = &ua, true
	return nil
}

// reducedUA is the reduced User-Agent string of a major version.
func reducedUA(uaPlatform string, major int, brand string) string {
	ua := fmt.Sprintf("Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", uaPlatform, major)
	if brand == BrandEdge {
		ua += fmt.Sprintf(" Edg/%d.0.0.0", major)
	}
	return ua
}

// Launch is what a launch needs to carry the persona.
type Launch struct {
	// Env entries (KEY=value) for the browser process only.
	Env []string
	// Args are switches (and, on macOS, the language list argument) to pass
	// as trusted engine arguments, after the base flags.
	Args []string
	// Window is the window size for the launcher; Position its place
	// (headful; headless gets it in Args).
	Window   browser.Size
	Position *browser.Point
	// Prefs are profile preference keys (dotted paths) to merge into
	// Default/Preferences before launch (WritePrefs).
	Prefs map[string]any
}

// Launch returns the launch-level settings. They reach every frame and every
// worker, including service workers that start before anything can attach:
//
//   - time zone: TZ in the environment (honoured on macOS and Linux for
//     pages and all workers; Windows ignores it, see NewIdentity);
//   - language list: the intl.accept_languages preference (navigator.languages
//     and Accept-Language everywhere);
//   - interface and Intl locale: --lang plus LANG/LANGUAGE on Linux and
//     Windows; on headful macOS the per-process system language list
//     (-AppleLanguages); on headless macOS see NewIdentity;
//   - window: size and position from the persona; a headless window gets
//     no position (one given a position stops acknowledging mouse moves
//     after a few) and stays at Chrome's default place, which the persona's
//     window was fitted to (headlessWindow);
//   - headless only: the user agent without the headless marker
//     (--user-agent, which also covers service workers and requests no
//     session sees), and the persona's screen (--screen-info, in device
//     pixels; see HeadlessScreen for screens with a fractional ratio and
//     the colour depth). The screen is the real display's when one could be
//     read (HostScreen), else the persona's own.
//
// The request for a service worker's main script carries the user agent but
// no Sec-CH-UA headers; Chrome sends none there even with no override at all.
//
// Attached browsers cannot take launch settings; Launch is then empty apart
// from the preferences, which only apply after a restart.
func (id *Identity) Launch() Launch {
	p, rt := id.p, id.rt
	l := Launch{
		Window:   browser.Size{Width: p.Window.Width, Height: p.Window.Height},
		Position: &browser.Point{X: p.Window.X, Y: p.Window.Y},
		Prefs:    map[string]any{},
	}
	if p.AcceptLanguage != "" {
		l.Prefs["intl.accept_languages"] = p.AcceptLanguage
	}
	if rt.Attached {
		return l
	}
	if p.Timezone != "" && !tzEnvIgnored(rt.Host.OS) {
		l.Env = append(l.Env, "TZ="+p.Timezone)
	}
	if p.Locale != "" {
		switch rt.Host.OS {
		case OSMacOS:
			if !rt.Headless {
				l.Args = append(l.Args, "-AppleLanguages", "("+p.Locale+")")
			}
		default:
			// An inherited LC_ALL or LC_MESSAGES would take precedence over
			// LANG; empty values count as unset.
			l.Env = append(l.Env, "LANG="+posixLocale(p.Locale), "LANGUAGE="+languageEnv(p.Locale),
				"LC_ALL=", "LC_MESSAGES=")
			l.Args = append(l.Args, "--lang="+p.Locale)
		}
	}
	if rt.Headless {
		id.uaMu.Lock()
		if id.ua.String != "" {
			l.Args = append(l.Args, "--user-agent="+id.ua.String)
		}
		id.uaMu.Unlock()
		l.Args = append(l.Args, "--screen-info="+screenInfoSwitch(id.screen))
		l.Position = nil
	}
	return l
}

// HeadlessScreen returns the screen a headless browser shows for a
// persona. Headless Chrome only has whole device pixel ratios: the
// --screen-info switch ignores a fractional one and Emulation.updateScreen
// refuses it. A screen observed on a display scaled to 125% or 150% keeps
// its CSS size and gets the nearest whole ratio (at least 1).
//
// The colour depth is kept, although headless Chrome tells CSS it has 8 bits
// per colour and an sRGB gamut whatever its screen says: a real display's
// 30-bit depth then disagrees with (color: 8) in the same page, a tell of
// headless mode that cannot be removed, but the depth is the one this
// machine's own browser shows, and measured on public detection pages a
// real display with its real depth looked least tampered with.
func (id *Identity) HeadlessScreen() Screen { return id.screen }

func headlessScreen(s Screen) Screen {
	s.DPR = math.Max(1, math.Round(s.DPR))
	return s
}

// devicePx converts CSS pixels to device pixels.
func devicePx(css int, dpr float64) int64 { return int64(math.Round(float64(css) * dpr)) }

// screenInfoSwitch renders the headless screen description, in device pixels
// as headless Chrome expects: "{2880x1800 devicePixelRatio=2 colorDepth=30
// workAreaTop=50}".
func screenInfoSwitch(s Screen) string {
	parts := []string{fmt.Sprintf("%dx%d", devicePx(s.Width, s.DPR), devicePx(s.Height, s.DPR)),
		"devicePixelRatio=" + strconv.FormatFloat(s.DPR, 'f', -1, 64),
		"colorDepth=" + strconv.Itoa(s.ColorDepth)}
	in := insets(s)
	for _, x := range []struct {
		name string
		v    int64
	}{{"workAreaLeft", in.Left}, {"workAreaTop", in.Top}, {"workAreaRight", in.Right}, {"workAreaBottom", in.Bottom}} {
		if x.v > 0 {
			parts = append(parts, x.name+"="+strconv.FormatInt(x.v, 10))
		}
	}
	return "{" + strings.Join(parts, " ") + "}"
}

// insets returns the parts of the screen outside the available area, in
// device pixels.
func insets(s Screen) emulation.WorkAreaInsets {
	return emulation.WorkAreaInsets{
		Left:   devicePx(s.AvailLeft, s.DPR),
		Top:    devicePx(s.AvailTop, s.DPR),
		Right:  devicePx(s.Width-s.AvailLeft-s.AvailWidth, s.DPR),
		Bottom: devicePx(s.Height-s.AvailTop-s.AvailHeight, s.DPR),
	}
}

// HookTypes are the target types the identity hook prepares.
var HookTypes = []string{"page", "iframe", "worker", "shared_worker", "service_worker"}

// HookName names the identity hook in target events.
const HookName = "stealth-identity"

// Hook returns the init hook for package targets. It runs at
// targets.PriorityStealth on every page, frame and worker while the target is
// still paused, so its calls take effect before the target runs a script. In
// headful mode with a launched browser it sends nothing but the time zone on
// Windows.
func (id *Identity) Hook() targets.Hook {
	return targets.Hook{Name: HookName, Priority: targets.PriorityStealth, Types: HookTypes,
		Run: func(ctx context.Context, t *targets.Target) error { return id.Apply(ctx, t.Session(), t.Type()) }}
}

// Call is one protocol call the identity makes on a target.
type Call struct {
	Method string
	Params any
}

// grantReason is recorded in the audit log for every identity call.
const grantReason = "stealth persona"

// Calls returns the calls Apply sends on a target of type typ, apart from the
// once-per-browser screen check. Nothing for a launched headful browser,
// apart from the time zone on Windows.
func (id *Identity) Calls(typ string) []Call {
	var calls []Call
	id.uaMu.Lock()
	var ua *UserAgent
	if id.ua != nil && id.uaCH {
		ua = id.ua
	}
	id.uaMu.Unlock()
	switch typ {
	case "page", "iframe":
		if ua != nil {
			// No acceptLanguage: the preference already sets the language
			// list, and the override keeps it.
			calls = append(calls, Call{"Emulation.setUserAgentOverride", uaOverride{UserAgent: ua.String, Metadata: &ua.Metadata}})
		}
		if id.localeOverride != "" {
			calls = append(calls, Call{emulation.CommandSetLocaleOverride, emulation.SetLocaleOverrideParams{Locale: id.localeOverride}})
		}
		if id.timezoneOverride != "" {
			calls = append(calls, Call{emulation.CommandSetTimezoneOverride, emulation.SetTimezoneOverrideParams{TimezoneID: id.timezoneOverride}})
		}
	case "worker", "shared_worker", "service_worker":
		if ua != nil {
			// Workers have no Emulation domain; the network override sets
			// their navigator.userAgentData and request headers. A dedicated
			// worker would inherit its page's override anyway; setting the
			// same values on it keeps it right if it starts on its own.
			calls = append(calls, Call{"Network.setUserAgentOverride", uaOverride{UserAgent: ua.String, Metadata: &ua.Metadata}})
		}
	}
	return calls
}

// uaOverride is the parameter shape of both user agent overrides. It is
// written out here because the generated types lack fullVersion.
type uaOverride struct {
	UserAgent string      `json:"userAgent"`
	Metadata  *UAMetadata `json:"userAgentMetadata,omitempty"`
}

// Apply sends the identity calls for a target of type typ on s. Independent
// calls are sent together, so that on a target whose replies the browser holds
// until it runs they are all on their way before it is resumed. In headless
// mode the first page also checks the virtual screen (Emulation.getScreenInfos)
// and corrects it with Emulation.updateScreen if the --screen-info switch was
// not honoured; the screen belongs to the whole browser, so later pages skip
// this.
func (id *Identity) Apply(ctx context.Context, s *cdp.Session, typ string) error {
	ctx = cdp.WithGrant(ctx, cdp.GrantFingerprint, grantReason)
	calls := id.Calls(typ)
	n := len(calls)
	screen := id.rt.Headless && typ == "page" && !id.screenDone.Load()
	if screen {
		n++
	}
	if n == 0 {
		return nil
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	worker := typ != "page" && typ != "iframe"
	for i, c := range calls {
		wg.Go(func() {
			var err error
			if worker {
				err = id.callUntilSent(ctx, s, c.Method, c.Params)
			} else {
				err = s.Call(ctx, c.Method, c.Params, nil)
			}
			if err != nil && !harmless(c.Method, err) {
				errs[i] = fmt.Errorf("%s: %w", c.Method, err)
			}
		})
	}
	if screen {
		wg.Go(func() { errs[n-1] = id.ensureScreen(ctx, s) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// sentPoll is how often callUntilSent looks for its call in the audit log.
const sentPoll = 2 * time.Millisecond

// workerReplyTimeout bounds the wait for a worker's reply after the hook
// has returned.
const workerReplyTimeout = 10 * time.Second

// callUntilSent makes a call and returns once the connection has taken it
// for writing, or when its reply comes first. A paused service worker answers
// only after it is resumed, so waiting for the reply would hold the target
// until the init deadline; the call only has to be written before the resume,
// which the connection's single writer then sends after it. The reply is
// still awaited in the background, past the hook's deadline, and counted in
// WorkerStats.
func (id *Identity) callUntilSent(ctx context.Context, s *cdp.Session, method string, params any) error {
	audit := s.Conn().Audit()
	head := lastSeq(audit)
	id.workerCalls.Add(1)
	done := make(chan error, 1)
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerReplyTimeout)
	go func() {
		defer cancel()
		err := s.Call(callCtx, method, params, nil)
		id.workerResult(method, err)
		done <- err
	}()
	tick := time.NewTicker(sentPoll)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if sentSince(audit, string(s.ID()), method, head) {
				return nil
			}
		}
	}
}

func lastSeq(a *cdp.AuditLog) uint64 {
	e := a.Entries()
	if len(e) == 0 {
		return 0
	}
	return e[len(e)-1].Seq
}

// sentSince reports whether a call of method on session sid was written
// after audit sequence number after.
func sentSince(a *cdp.AuditLog, sid, method string, after uint64) bool {
	e := a.Entries()
	for i := len(e) - 1; i >= 0 && e[i].Seq > after; i-- {
		if e[i].SessionID == sid && e[i].Method == method && e[i].Verdict != cdp.VerdictDenied {
			return true
		}
	}
	return false
}

// harmless reports errors that leave the wanted state in place: the locale
// and time zone overrides are per renderer process, and a second page in the
// same process that sets the same value is told one is already in effect.
func harmless(method string, err error) bool {
	return (method == emulation.CommandSetLocaleOverride || method == emulation.CommandSetTimezoneOverride) &&
		strings.Contains(err.Error(), "already in effect")
}

// tzEnvIgnored reports an OS whose Chrome takes no time zone from TZ.
func tzEnvIgnored(os string) bool { return os == OSWindows }

// ensureScreen makes the headless virtual screen match the persona. While
// another page is checking, it returns at once rather than wait: that page's
// replies may be held until it runs. The check is made once per browser: a
// browser that cannot report or set its screen (an error other than the page
// going away) gives the error once, on the first page, and is not asked
// again; the --screen-info switch then stands alone.
func (id *Identity) ensureScreen(ctx context.Context, s *cdp.Session) error {
	if !id.screenMu.TryLock() {
		return nil
	}
	defer id.screenMu.Unlock()
	if id.screenDone.Load() {
		return nil
	}
	err := id.checkScreen(ctx, s)
	if err == nil || !retryable(ctx, err) {
		id.screenDone.Store(true)
	}
	return err
}

// retryable reports errors that say nothing about the browser: the page or
// connection went away, or the hook ran out of time.
func retryable(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, cdp.ErrSessionDetached) || errors.Is(err, cdp.ErrDisconnected)
}

func (id *Identity) checkScreen(ctx context.Context, s *cdp.Session) error {
	var infos emulation.GetScreenInfosResult
	if err := s.Call(ctx, emulation.CommandGetScreenInfos, nil, &infos); err != nil {
		return fmt.Errorf("%s: %w", emulation.CommandGetScreenInfos, err)
	}
	cur := primaryScreen(infos.ScreenInfos)
	if cur == nil {
		return errors.New("the browser reported no screen")
	}
	if screenMatches(cur, id.screen) {
		return nil
	}
	sc := id.screen
	in := insets(sc)
	err := s.Call(ctx, emulation.CommandUpdateScreen, emulation.UpdateScreenParams{
		ScreenID: cur.ID, Width: devicePx(sc.Width, sc.DPR), Height: devicePx(sc.Height, sc.DPR),
		DevicePixelRatio: sc.DPR, ColorDepth: int64(sc.ColorDepth), WorkAreaInsets: &in,
	}, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", emulation.CommandUpdateScreen, err)
	}
	return nil
}

func primaryScreen(infos []*emulation.ScreenInfo) *emulation.ScreenInfo {
	for _, s := range infos {
		if s != nil && s.IsPrimary {
			return s
		}
	}
	for _, s := range infos {
		if s != nil {
			return s
		}
	}
	return nil
}

// screenMatches compares a reported screen (CSS pixels) with the one
// wanted. Both the switch and the check use the headless screen, whose ratio
// is whole, so the sizes are exact.
func screenMatches(cur *emulation.ScreenInfo, want Screen) bool {
	return cur.Width == int64(want.Width) && cur.Height == int64(want.Height) &&
		cur.AvailWidth == int64(want.AvailWidth) && cur.AvailHeight == int64(want.AvailHeight) &&
		cur.AvailLeft-cur.Left == int64(want.AvailLeft) && cur.AvailTop-cur.Top == int64(want.AvailTop) &&
		math.Abs(cur.DevicePixelRatio-want.DPR) < 0.01 && cur.ColorDepth == int64(want.ColorDepth)
}

// ObservedScreen reads the primary display a headful browser runs on, for
// Persona.SetObservedScreen. s is any page session.
func ObservedScreen(ctx context.Context, s *cdp.Session) (Screen, error) {
	var infos emulation.GetScreenInfosResult
	if err := s.Call(ctx, emulation.CommandGetScreenInfos, nil, &infos); err != nil {
		return Screen{}, err
	}
	cur := primaryScreen(infos.ScreenInfos)
	if cur == nil {
		return Screen{}, errors.New("the browser reported no screen")
	}
	return Screen{
		Width: int(cur.Width), Height: int(cur.Height),
		AvailWidth: int(cur.AvailWidth), AvailHeight: int(cur.AvailHeight),
		AvailLeft: int(cur.AvailLeft - cur.Left), AvailTop: int(cur.AvailTop - cur.Top),
		DPR: cur.DevicePixelRatio, ColorDepth: int(cur.ColorDepth), Observed: true,
	}, nil
}
