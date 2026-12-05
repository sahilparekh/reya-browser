package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// NoticeIdentity and NoticeProxy are the notice types of a session's persona and proxy.
const (
	NoticeIdentity = "session.identity"
	NoticeProxy    = "session.proxy"
)

// webRTCPrefs keep WebRTC from sending UDP outside the proxy, which would show the machine's own
// address to a page behind a proxy.
var webRTCPrefs = map[string]any{
	"webrtc.ip_handling_policy":      "disable_non_proxied_udp",
	"webrtc.multiple_routes_enabled": false,
	"webrtc.nonproxied_udp_enabled":  false,
}

// extras is what a session's runtime gets from the launch preparation: its persona, its input
// driver and its proxy forwarder. Set once before the browser starts; read afterwards.
type extras struct {
	mu            sync.Mutex
	identity      *stealth.Identity
	persona       *stealth.Persona // the persona applied; nil without one
	personaDir    string           // where it is stored; "" for a throwaway session
	observeScreen bool             // a headful first run: record the real display
	human         *input.Human
	inputMode     input.Mode
	fwd           *proxy.Forwarder
	upstream      *proxy.Upstream     // the session's proxy; nil without one
	exitIP        string              // the proxy's exit address when its check reported it
	proxyURL      string              // masked
	browserInfo   stealth.BrowserInfo // what was known of the browser before launch
	vdisplay      *display.Lease      // the virtual display it runs on; nil otherwise

	proxyFails   atomic.Uint64
	proxyLastErr atomic.Pointer[string]
	proxyNoticed uint64 // guarded by Session.mu (see Notices)

	// tabKeys names each page session by its tab label, so a tab's input stream does not depend
	// on the order tabs were used in.
	tabKeys sync.Map // target.SessionID -> tab label
}

// prepare readies a session's launch (session.Options.Prepare): its proxy forwarder, its
// persona and its input driver. Whatever it started is stopped by the cleanup it returns, or
// here when it fails.
func (s *Service) prepare(ctx context.Context, p *session.Prep) (func(), error) {
	if p.Warm != nil {
		return s.prepareWarm(ctx, p) // a warm pool's browser (pool.go)
	}
	rt := s.runtimeOf(p.Session.ID())
	if rt == nil {
		return nil, errors.New("runtime: the session's runtime is missing")
	}
	var cleanups []func()
	cleanup := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	proxied, err := s.prepareProxy(ctx, rt, p, &cleanups)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := s.prepareIdentity(ctx, rt, p, proxied); err != nil {
		cleanup()
		return nil, err
	}
	if err := s.prepareDisplay(ctx, rt, p, &cleanups); err != nil {
		cleanup()
		return nil, err
	}
	s.prepareInput(rt, p)
	stop, err := s.loadMarks(rt, p.Binding)
	if err != nil {
		cleanup()
		return nil, err
	}
	cleanups = append(cleanups, stop)
	return cleanup, nil
}

// ---- persona ----

// prepareIdentity loads (or derives) the session's persona, applies its launch settings and
// merges its preferences (and the WebRTC ones when proxied) after the profile's own
// preparation.
func (s *Service) prepareIdentity(ctx context.Context, rt *Session, p *session.Prep, proxied bool) error {
	cfg := p.Session.Config()
	lo := &p.Supervisor.Launch
	prefs := map[string]any{}
	if proxied {
		for k, v := range webRTCPrefs {
			prefs[k] = v
		}
	}
	// The preferences this feature writes are its own: recorded beside a kept profile, so a key
	// no longer wanted (the WebRTC ones once the proxy is gone, the language once personas are
	// off) is taken out again while it still holds the value written.
	merge := func() error {
		var err error
		if p.Binding != nil {
			err = profile.ApplyOwnedPrefs(lo.UserDataDir, filepath.Join(p.Binding.Dir(), ownedPrefsFile), prefs)
		} else {
			err = profile.MergePrefs(lo.UserDataDir, prefs)
		}
		if err != nil {
			return action.Wrap(err, action.CodeOf(err), "cannot write the browser preferences of the session: "+err.Error(),
				"Check the permissions and free space of Reya Browser's data directory.")
		}
		return nil
	}
	if !s.cfg.Stealth.Identity {
		if cfg.Locale != "" || cfg.Timezone != "" {
			p.Notice(NoticeIdentity, "locale and timezone were not applied: personas are off (stealth.identity)")
		}
		return merge()
	}
	host := stealth.DetectHost()
	info, err := browserInfo(ctx, p.Binary)
	if err != nil {
		s.log.Warn("the browser version is unknown; the persona is applied without it", "session", rt.id, "err", err)
	}
	var geo *stealth.Geo
	if cfg.Locale != "" || cfg.Timezone != "" {
		geo = &stealth.Geo{Locale: cfg.Locale, Timezone: cfg.Timezone, Source: stealth.GeoManual}
	}
	// Behind a proxy, and unless the user chose them, the time zone and language are those of
	// the country the proxy exits in.
	var located *stealth.Geo
	if geo == nil && proxied {
		located = s.proxyGeo(ctx, rt, p)
	}
	now := time.Now()
	// The real display, when it can be read before launch, is the persona's screen: a visible
	// browser shows it whatever the persona says (and its window is then chosen inside it, so
	// the window the persona describes is the one the browser opens), and a headless one shows
	// it rather than an invented screen that the rest of the machine a page sees (GPU, CPU,
	// fonts) would have to match.
	var realScreen *stealth.Screen
	if sc, ok := stealth.HostScreen(ctx); ok {
		realScreen = &sc
	}
	var persona *stealth.Persona
	dir := ""
	if p.Binding != nil {
		dir = p.Binding.Dir()
		o := stealth.DeriveOptions{Engine: p.Binary.Engine, ChromeMajor: info.Major(), Geo: cmp.Or(geo, located), Pinned: geo != nil,
			Screen: realScreen}
		var created bool
		if persona, created, err = stealth.LoadOrDerive(dir, host, o); err != nil {
			return personaError(err, "the profile's persona could not be loaded")
		}
		changed := false
		if located != nil {
			moved, err := relocate(persona, located, created, now)
			if err != nil {
				return personaError(err, "the proxy's country could not be applied to the profile's persona")
			}
			changed = changed || (moved && !created)
			switch {
			case moved:
				geoNotice(p, located, true)
			case persona.Pinned:
				p.Notice(NoticeGeo, fmt.Sprintf("the proxy exits in %s; this profile's time zone and language were chosen by the user and are kept", located.Country))
			case persona.Geo != nil && persona.Geo.Country == located.Country:
				geoNotice(p, located, false)
			default:
				p.Notice(NoticeGeo, fmt.Sprintf("the proxy exits in %s but this profile's persona is located elsewhere; it is kept (its geo policy is %s)",
					located.Country, cmp.Or(persona.GeoPolicy, stealth.GeoPolicyWarn)))
			}
		}
		if !created && geo != nil {
			g := *geo
			if g.Locale == "" {
				g.Locale = persona.Locale
			}
			if g.Timezone == "" {
				g.Timezone = persona.Timezone
			}
			q := *persona
			q.Pinned = false
			if err := q.Relocate(g, now); err != nil {
				return personaError(err, "the locale or timezone could not be applied to the profile's persona")
			}
			q.Pinned = true
			*persona, changed = q, true
		}
		if major := info.Major(); !created && major != 0 && persona.Host.ChromeMajor != major {
			if persona.ChromeChanged(major) {
				p.Notice(NoticeIdentity, fmt.Sprintf("the browser was updated from version %d to %d since this profile's persona was made; the persona is kept and the user agent follows the browser",
					persona.Host.ChromeMajor, major))
			}
			persona.Host.ChromeMajor, persona.UpdatedAt, changed = major, now.UTC().Truncate(time.Second), true
		}
		if realScreen != nil && !created && !sameScreen(persona.Screen, *realScreen) {
			if err := persona.SetObservedScreen(*realScreen, now); err != nil {
				return personaError(err, "the display could not be recorded in the profile's persona")
			}
			changed = true
		}
		if changed {
			if err := stealth.SavePersona(dir, persona); err != nil {
				return personaError(err, "the profile's persona could not be saved")
			}
		}
	} else {
		// A throwaway session gets a persona of its own, never stored.
		o := stealth.DeriveOptions{Engine: p.Binary.Engine, ChromeMajor: info.Major(), Geo: cmp.Or(geo, located), Pinned: geo != nil,
			Screen: realScreen}
		if persona, err = stealth.Derive(host, o); err != nil {
			return personaError(err, "no persona could be made for the session")
		}
		if located != nil {
			geoNotice(p, located, true)
		}
	}
	id, err := stealth.NewIdentity(persona, stealth.Runtime{Host: host, Browser: info, Headless: lo.Headless})
	if err != nil {
		// Like a persona that cannot be loaded: the session does not start as some other browser
		// than the one asked for.
		s.log.Warn("the session's persona cannot be applied", "session", rt.id, "code", action.CodeOf(err), "err", err)
		return personaError(err, "the session's persona cannot be applied to this browser")
	}
	applyIdentity(lo, id, cfg.Viewport != nil, prefs)
	if err := merge(); err != nil {
		return err
	}
	cp := *persona
	rt.x.mu.Lock()
	rt.x.identity, rt.x.persona, rt.x.personaDir, rt.x.browserInfo = id, &cp, dir, info
	rt.x.observeScreen = !lo.Headless && dir != "" && !persona.Screen.Observed
	rt.x.mu.Unlock()
	return nil
}

// sameScreen reports whether a stored screen is the display read now.
func sameScreen(a, b stealth.Screen) bool {
	a.Observed, b.Observed = true, true
	return a == b
}

// applyIdentity puts a persona's launch settings into a launch (its environment and switches,
// and its window unless the session chose one) and its preferences into prefs. A cold start and
// a warm pool's browser both get them from here.
func applyIdentity(lo *launcher.Options, id *stealth.Identity, ownWindow bool, prefs map[string]any) {
	l := id.Launch()
	lo.Env = append(lo.Env, l.Env...)
	for _, a := range l.Args {
		// A headless browser started with a window position stops acknowledging mouse moves
		// after a few, so a pointer that travels hangs; the window keeps its default place.
		if lo.Headless && strings.HasPrefix(a, "--window-position=") {
			continue
		}
		lo.EngineArgs = append(lo.EngineArgs, a)
	}
	if !ownWindow {
		lo.Window, lo.Position = l.Window, l.Position
	}
	for k, v := range l.Prefs {
		prefs[k] = v
	}
}

// ownedPrefsFile records, beside a profile, the browser preferences written for its personas and
// proxies.
const ownedPrefsFile = "owned-prefs.json"

// personaError is the error a session create gets when personas are on and the session's
// persona cannot be loaded, made or applied: the cause's code, a message that says what failed,
// and a hint with the ways out.
func personaError(err error, what string) error {
	code := action.CodeOf(err)
	if code == "" {
		code = stealth.CodePersonaInvalid
	}
	return action.Wrap(err, code, what+": "+errMessage(err)+"; the session was not started.",
		"Ask the user to check the browser and the profile's persona; personas can be turned off with the "+
			"stealth.identity setting. A session without a profile gets a fresh persona.")
}

// browserInfo is what the persona needs to know of the browser binary: its four-part version
// (asked from the binary when discovery did not say) and its brand.
func browserInfo(ctx context.Context, bin browser.Binary) (stealth.BrowserInfo, error) {
	version, channel := bin.Version, bin.Channel
	if version == "" || channel == "" {
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		v, _, ch, err := browser.ProbeVersion(pctx, bin.Path)
		cancel()
		if err != nil {
			return stealth.BrowserInfo{Version: version, Brand: stealth.BrandForChannel(string(channel))}, err
		}
		if version == "" {
			version = v
		}
		if channel == "" {
			channel = ch
		}
	}
	return stealth.BrowserInfo{Version: version, Brand: stealth.BrandForChannel(string(channel))}, nil
}

// errMessage is an error's message for an agent: an action error's message, else the text.
func errMessage(err error) string {
	var ae *action.Error
	if errors.As(err, &ae) {
		return ae.Message
	}
	return err.Error()
}

// recordScreen stores the real display of a visible browser in the profile's persona the first
// time the profile runs with a window (the window picked for it is moved inside if needed, from
// the next start on). sess is any page session of the browser.
func (rt *Session) recordScreen(ctx context.Context, sess *cdp.Session) {
	rt.x.mu.Lock()
	if !rt.x.observeScreen || rt.x.persona == nil {
		rt.x.mu.Unlock()
		return
	}
	rt.x.observeScreen = false
	q, dir := *rt.x.persona, rt.x.personaDir
	rt.x.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scr, err := stealth.ObservedScreen(sctx, sess)
	if err == nil {
		err = q.SetObservedScreen(scr, time.Now())
	}
	if err == nil {
		err = stealth.SavePersona(dir, &q)
	}
	if err != nil {
		rt.svc.log.Warn("could not record the display in the profile's persona", "session", rt.id, "err", err)
		return
	}
	rt.x.mu.Lock()
	rt.x.persona = &q
	rt.x.mu.Unlock()
}

// ---- input ----

// prepareInput gives the session its humanized input driver: seeded from its persona and its
// id, at the configured speed (else the persona's), in the session's mode (else the configured
// one).
func (s *Service) prepareInput(rt *Session, p *session.Prep) {
	mode, err := input.ParseMode(p.Session.Config().Input)
	if p.Session.Config().Input == "" || err != nil {
		mode, _ = input.ParseMode(s.cfg.Input.Mode)
	}
	rt.x.mu.Lock()
	defer rt.x.mu.Unlock()
	seed := uint64(time.Now().UnixNano())
	speed := s.cfg.Input.Speed
	if pe := rt.x.persona; pe != nil {
		seed = pe.Input.Seed
		if speed == 0 {
			speed = pe.Input.SpeedFactor
		}
	}
	rt.x.inputMode = mode
	rt.x.human = input.NewHuman(input.HumanOptions{
		Mode: mode, Seed: input.MixSeed(seed, "session:"+rt.id), Platform: input.HostPlatform, Speed: speed,
		TabKey: rt.tabKey,
	})
}

// tabKey names a page session by its tab label.
func (rt *Session) tabKey(s *cdp.Session) string {
	if v, ok := rt.x.tabKeys.Load(s.ID()); ok {
		return v.(string)
	}
	return string(s.TargetID())
}

// driver returns the session's input driver for a tab's page session (nil before the
// session is prepared: the page engine then uses a plain one). The tab's input state is dropped
// when its page session ends.
func (rt *Session) driver(tab string, s *cdp.Session) input.Driver {
	rt.x.mu.Lock()
	h := rt.x.human
	rt.x.mu.Unlock()
	if h == nil {
		return nil
	}
	if _, loaded := rt.x.tabKeys.LoadOrStore(s.ID(), tab); !loaded {
		go func() {
			<-s.Done()
			h.Forget(s)
			rt.x.tabKeys.Delete(s.ID())
		}()
	}
	return h
}

// InputMode returns the session's input mode.
func (rt *Session) InputMode() input.Mode {
	rt.x.mu.Lock()
	defer rt.x.mu.Unlock()
	return rt.x.inputMode
}

// ---- proxy ----

// prepareProxy starts the session's proxy forwarder, when the session, its profile or the
// configuration names a proxy, and points the browser at it. The proxy is checked with one
// request first. A proxy named for a profile session becomes the profile's own.
func (s *Service) prepareProxy(ctx context.Context, rt *Session, p *session.Prep, cleanups *[]func()) (bool, error) {
	cfg := p.Session.Config()
	raw, secret := cfg.Proxy, cfg.ProxySecret
	// A proxy the session names (or "off") becomes the profile's own once the browser has
	// started with it: a launch that fails, or a proxy that fails its check, changes nothing.
	if p.Binding != nil {
		var keep *profile.ProxySetting
		switch raw {
		case "":
			meta, err := p.Binding.Meta()
			if err != nil {
				return false, err
			}
			if mp := meta.Proxy; mp != nil && mp.Off {
				raw = session.ProxyOff
			} else if mp != nil {
				raw, secret = mp.URL, mp.Secret
			}
		case session.ProxyOff:
			keep = &profile.ProxySetting{Off: true}
		default:
			keep = &profile.ProxySetting{URL: raw, Secret: secret}
		}
		if keep != nil {
			b, sessID := p.Binding, rt.id
			p.OnStarted(func() {
				if err := b.SetProxy(keep); err != nil {
					s.log.Warn("could not store the profile's proxy", "session", sessID, "profile", b.Name(), "err", err)
				}
			})
		}
	}
	if raw == "" {
		raw, secret = s.cfg.Proxy.Default, s.cfg.Proxy.DefaultSecret
	}
	if raw == "" || raw == session.ProxyOff {
		return false, nil
	}
	spec, err := proxy.ParseSpec(raw)
	if err != nil {
		return false, action.ProxyInvalid(err.Error())
	}
	user, pass, err := s.proxyCredentials(ctx, p.Session, spec, secret)
	if err != nil {
		return false, err
	}
	var opts []proxy.UpstreamOption
	if spec.UserInfo == "" && user != "" {
		// The login comes from a named secret rather than placeholders in the URL.
		opts = append(opts, proxy.WithCredentials(user, pass))
	}
	up, err := spec.Upstream(user, pass, opts...)
	if err != nil {
		return false, action.ProxyInvalid(err.Error())
	}
	masked := spec.String()
	if check := s.cfg.Proxy.Check; check != "off" {
		probe := s.o.ProxyProbe
		if probe.URL == "" {
			probe.URL = s.cfg.Proxy.CheckURL
		}
		if probe.Timeout == 0 {
			probe.Timeout = 15 * time.Second
		}
		res := proxy.CheckHealth(ctx, up, probe)
		if res.OK {
			rt.x.mu.Lock()
			rt.x.exitIP = res.ExitIP
			rt.x.mu.Unlock()
		}
		switch {
		case res.OK:
			s.log.Debug("the session's proxy answered", "session", rt.id, "proxy", masked, "exit_ip", res.ExitIP, "latency", res.Latency)
		case check == "warn":
			err := proxyError(masked, res)
			s.log.Warn("the session's proxy check failed; starting anyway", "session", rt.id, "proxy", masked, "code", action.CodeOf(err))
			p.Notice(NoticeProxy, errMessage(err)+" (started anyway: proxy.check is warn)")
		default:
			return false, proxyError(masked, res)
		}
	}
	fwd, err := proxy.NewForwarder(proxy.Options{Upstream: up, Logger: s.log,
		OnUpstreamResult: func(_ *proxy.Upstream, err error) { rt.proxyResult(err) }})
	if err != nil {
		return false, action.Wrap(err, action.CodeProxyUnreachable, "the session's proxy forwarder could not start: "+err.Error(),
			"Retry; if it keeps failing, create the session without a proxy.")
	}
	*cleanups = append(*cleanups, func() { _ = fwd.Close() })
	p.Supervisor.Launch.EngineArgs = append(p.Supervisor.Launch.EngineArgs, "--proxy-server="+fwd.ProxyURL())
	rt.x.mu.Lock()
	rt.x.fwd, rt.x.proxyURL, rt.x.upstream = fwd, masked, up
	rt.x.mu.Unlock()
	return true, nil
}

// proxyCredentials resolves the proxy's credentials: the URL's placeholders, or the secret named
// for it. Either is scoped like any secret: the proxy's origin (http://host:port unless it is an
// https proxy) must be among the secret's domains. A basic_auth secret gives its two fields;
// another kind holds user:password.
func (s *Service) proxyCredentials(ctx context.Context, ss *session.Session, spec proxy.Spec, secret string) (string, string, error) {
	tmpl := spec.UserInfo
	if tmpl == "" {
		if secret == "" {
			return "", "", nil
		}
		tmpl = "<secret>" + secret + "</secret>"
	}
	// One whole placeholder: a basic_auth secret is used by its two fields.
	if name, ok := strings.CutPrefix(tmpl, "<secret>"); ok {
		if name, ok = strings.CutSuffix(name, "</secret>"); ok && !strings.ContainsAny(name, "<>:.") {
			if m, err := s.secrets.Describe(ss.Name(), name); err == nil && m.Kind == vault.KindBasicAuth {
				tmpl = "<secret>" + name + ".username</secret>:<secret>" + name + ".password</secret>"
			}
		}
	}
	// The creator's host secrets reach the session now, as they would on its first call.
	if s.host != nil {
		s.host.Attach(ss.CreatedBy(), ss.ID())
	}
	segs, err := s.secrets.Expand(ctx, vault.Use{Session: ss.Name(), Profile: ss.Profile(), Origins: []string{spec.Origin()},
		Action: vault.ActionProxyAuth, Actor: vault.ActorAgent}, tmpl)
	if err != nil {
		var ae *action.Error
		if errors.As(err, &ae) {
			return "", "", action.Wrap(err, ae.Code, "the proxy's credentials: "+ae.Message, ae.Hint)
		}
		return "", "", action.ProxyInvalid("its credentials could not be resolved")
	}
	defer WipeSecretSegments(segs)
	var b strings.Builder
	for _, sg := range segs {
		if sg.Secret {
			b.Write(sg.Value)
		} else {
			b.WriteString(sg.Literal)
		}
	}
	user, pass, ok := strings.Cut(b.String(), ":")
	if !ok || user == "" {
		return "", "", action.ProxyInvalid("the credentials secret holds no user:password (or use a basic_auth secret)")
	}
	return user, pass, nil
}

// proxyError turns a failed start-up check into the error an agent gets. Nothing in it carries a
// credential: proxy is the masked URL and upstream errors mask their own.
func proxyError(masked string, res proxy.HealthResult) error {
	err := res.Err
	var ue *proxy.UpstreamError
	switch {
	case errors.Is(err, proxy.ErrAuthFailed):
		e := action.ProxyAuthFailed(masked)
		return action.Wrap(err, e.Code, e.Message, e.Hint)
	case errors.Is(err, proxy.ErrTimeout):
		e := action.ProxyUnreachable(masked, "it did not answer in time")
		return action.Wrap(err, e.Code, e.Message, e.Hint)
	case errors.Is(err, proxy.ErrUnreachable):
		e := action.ProxyUnreachable(masked, "the connection failed")
		return action.Wrap(err, e.Code, e.Message, e.Hint)
	case errors.Is(err, proxy.ErrTargetRefused):
		e := action.ProxyCheckFailed(masked, "the proxy refused to connect to the check's site")
		return action.Wrap(err, e.Code, e.Message, e.Hint)
	case errors.As(err, &ue), errors.Is(err, proxy.ErrProtocol):
		e := action.ProxyCheckFailed(masked, "the proxy answered with something that is not a proxy reply")
		return action.Wrap(err, e.Code, e.Message, e.Hint)
	case res.StatusCode != 0:
		e := action.ProxyCheckFailed(masked, fmt.Sprintf("the check's site answered with status %d", res.StatusCode))
		return action.Wrap(err, e.Code, e.Message, e.Hint)
	}
	e := action.ProxyCheckFailed(masked, "the request failed")
	return action.Wrap(err, e.Code, e.Message, e.Hint)
}

// proxyResult counts the forwarder's upstream failures for the session's notices. A site the
// proxy refuses is the site's matter, not the proxy's.
func (rt *Session) proxyResult(err error) {
	if err == nil || errors.Is(err, proxy.ErrTargetRefused) {
		return
	}
	what := "failed"
	switch {
	case errors.Is(err, proxy.ErrAuthFailed):
		what = "rejected the credentials"
	case errors.Is(err, proxy.ErrTimeout):
		what = "did not answer in time"
	case errors.Is(err, proxy.ErrUnreachable):
		what = "could not be reached"
	}
	rt.x.proxyLastErr.Store(&what)
	rt.x.proxyFails.Add(1)
}

// proxyNoticeLocked returns the notice for proxy failures since the last call, or nil. The
// caller holds rt.mu.
func (rt *Session) proxyNoticeLocked() *action.Notice {
	n := rt.x.proxyFails.Load()
	if n == rt.x.proxyNoticed {
		return nil
	}
	rt.x.proxyNoticed = n
	what := "failed"
	if p := rt.x.proxyLastErr.Load(); p != nil {
		what = *p
	}
	rt.x.mu.Lock()
	masked := rt.x.proxyURL
	rt.x.mu.Unlock()
	return &action.Notice{Type: "proxy.failed", Text: fmt.Sprintf("the proxy %s %s; pages that need it fail to load", masked, what)}
}

// describe adds the session's input mode, proxy and persona to its Info (session.Options.Describe).
func (s *Service) describe(ss *session.Session, i *session.Info) {
	rt := s.runtimeOf(ss.ID())
	if rt == nil {
		return
	}
	rt.x.mu.Lock()
	defer rt.x.mu.Unlock()
	i.Input = string(rt.x.inputMode)
	i.Proxy = rt.x.proxyURL
	i.ScriptedSites = rt.ScriptedSites()
	if id, pe := rt.x.identity, rt.x.persona; id != nil && pe != nil {
		// The identity's window is the one the browser shows (a headless one is fitted to
		// Chrome's default place).
		w := id.Persona().Window
		ii := &session.IdentityInfo{Locale: pe.Locale, Timezone: pe.Timezone,
			Window: fmt.Sprintf("%dx%d", w.Width, w.Height)}
		if ua, ok := id.UserAgent(); ok {
			ii.UserAgent = ua.String
		}
		ws := id.WorkerStats()
		ii.WorkerOverrides, ii.WorkerFailures, ii.WorkerError = ws.Calls, ws.Failed, ws.LastError
		i.Identity = ii
	}
}

// completeBrowser runs after a headless launch whose client hints could not be made before it
// (a version that could not be read; Edge, whose Chromium build discovery does not report): it
// asks the browser (Browser.getVersion) and completes the identity before any page target is
// resumed. Edge reports only its own version there, and its own client hints cannot be read
// without loading a secure page (about:blank is not one), so Edge keeps the reduced
// User-Agent switch and its own client hints, which are real for it; so does a browser whose
// version cannot be read. Either way the session starts, with a notice.
func (rt *Session) completeBrowser(ctx context.Context, inst *supervisor.Instance, id *stealth.Identity) {
	rt.x.mu.Lock()
	info := rt.x.browserInfo
	rt.x.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	full, err := readBrowserInfo(ctx, inst, info)
	if err == nil {
		err = id.CompleteBrowser(full)
	}
	if err != nil {
		rt.svc.log.Info("the browser keeps its own client hints", "session", rt.id, "why", err)
		rt.lateNotice(action.Notice{Type: NoticeIdentity, Text: "the browser keeps its own client hints (" + errMessage(err) +
			"); its User-Agent string is the reduced one of its version, without the headless marker"})
	}
}

// fourPartVersion matches a full browser version.
var fourPartVersion = regexp.MustCompile(`^[1-9][0-9]*\.[0-9]+\.[0-9]+\.[0-9]+$`)

// readBrowserInfo completes info from the running browser's Browser.getVersion.
func readBrowserInfo(ctx context.Context, inst *supervisor.Instance, info stealth.BrowserInfo) (stealth.BrowserInfo, error) {
	if info.Brand == stealth.BrandEdge {
		return info, errors.New("Microsoft Edge does not report the Chromium build it is built on")
	}
	var v struct {
		Product string `json:"product"`
	}
	if err := inst.Browser.Conn().Browser().Call(ctx, "Browser.getVersion", nil, &v); err != nil {
		return info, fmt.Errorf("its version could not be read: %w", err)
	}
	if !fourPartVersion.MatchString(info.Version) {
		_, pv, _ := strings.Cut(v.Product, "/")
		if !fourPartVersion.MatchString(pv) {
			return info, fmt.Errorf("it reports version %q", v.Product)
		}
		info.Version = pv
	}
	return info, nil
}

// lateNotice queues a notice for the session's next call.
func (rt *Session) lateNotice(n action.Notice) {
	rt.mu.Lock()
	rt.late = append(rt.late, n)
	rt.mu.Unlock()
}
