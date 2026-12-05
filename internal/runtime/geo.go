package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/stealth/geo"
)

// NoticeGeo is the notice type of the location a proxied session's persona takes on.
const NoticeGeo = "session.geo"

// geoTimeout bounds learning a session's exit country before its browser starts. A database
// download that takes longer goes on in the background for the next session.
const geoTimeout = 20 * time.Second

// geoState is the service's country database, opened on first use.
type geoState struct {
	mu   sync.Mutex
	prov *geo.Provider
	err  error
}

// GeoDir returns the directory the country database is kept in.
func GeoDir(cacheDir string) string { return filepath.Join(cacheDir, "geo") }

// GeoOptions returns the country database settings for a geo.mode and geo.url.
func GeoOptions(cacheDir, mode, url string) geo.Options {
	o := geo.Options{Dir: GeoDir(cacheDir), URL: url}
	if mode == "offline" {
		o.Mode = geo.ModeNever
	}
	return o
}

// geoProvider returns the service's country database.
func (s *Service) geoProvider() (*geo.Provider, error) {
	s.geo.mu.Lock()
	defer s.geo.mu.Unlock()
	if s.geo.prov != nil || s.geo.err != nil {
		return s.geo.prov, s.geo.err
	}
	o := GeoOptions(s.o.Dirs.Cache, s.cfg.Geo.Mode, s.cfg.Geo.URL)
	if s.o.Geo != nil {
		s.o.Geo(&o)
	}
	s.geo.prov, s.geo.err = geo.New(o)
	return s.geo.prov, s.geo.err
}

func (s *Service) closeGeo() {
	s.geo.mu.Lock()
	defer s.geo.mu.Unlock()
	if s.geo.prov != nil {
		_ = s.geo.prov.Close()
	}
}

// proxyGeo returns the country the session's proxy exits in, as a location for its persona, or
// nil when it is not wanted or cannot be learned. Nothing here stops the session from starting:
// a failure is a notice and the persona keeps the time zone and language it has.
func (s *Service) proxyGeo(ctx context.Context, rt *Session, p *session.Prep) *stealth.Geo {
	if s.cfg.Geo.Mode == "off" {
		return nil
	}
	rt.x.mu.Lock()
	up, exit := rt.x.upstream, rt.x.exitIP
	rt.x.mu.Unlock()
	if up == nil {
		return nil
	}
	fail := func(what string, err error) *stealth.Geo {
		s.log.Warn("the session's location could not be learned", "session", rt.id, "step", what, "code", action.CodeOf(err))
		p.Notice(NoticeGeo, fmt.Sprintf("the persona keeps its time zone and language: %s (%s)", what, geoReason(err)))
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, geoTimeout)
	defer cancel()
	ip, err := netip.ParseAddr(exit)
	if err != nil {
		eo, ok := s.exitIPSource()
		if !ok {
			p.Notice(NoticeGeo, "the persona keeps its time zone and language: its location could not be aligned with the proxy, "+
				"whose exit address is unknown and is not asked of an outside service (geo.mode is offline, or proxy.check is off and proxy.check_url is not set)")
			return nil
		}
		if ip, err = geo.ExitIP(ctx, up.DialContext, eo); err != nil {
			return fail("the proxy's exit address is unknown", err)
		}
	}
	prov, err := s.geoProvider()
	if err != nil {
		return fail("the country database cannot be used", err)
	}
	res, err := prov.LookupCountry(ctx, ip)
	if err != nil {
		return fail("the exit address has no known country", err)
	}
	g := res.Geo
	return &g
}

// exitIPSource says where a proxied session's exit address is asked when the proxy check did
// not learn it: the user's proxy.check_url when set (to other than the default); the built-in public echo services
// (geo.DefaultEchoEndpoints, unless the service options name others) only when geo.mode is auto
// and proxy.check is not off. In offline mode, and with the check off and no check URL, nothing
// is asked (ok is false).
func (s *Service) exitIPSource() (geo.ExitIPOptions, bool) {
	eo := s.o.GeoExitIP
	switch {
	case s.cfg.Geo.Mode == "offline":
		return eo, false
	case s.cfg.Proxy.CheckURL != "" && s.cfg.Proxy.CheckURL != config.DefaultProxyCheckURL:
		eo.Endpoints = []string{s.cfg.Proxy.CheckURL}
		return eo, true
	case (s.cfg.Geo.Mode == "" || s.cfg.Geo.Mode == "auto") && s.cfg.Proxy.Check != "off":
		return eo, true
	}
	return eo, false
}

// geoReason is a short, safe reason for a notice: the error's code, or that it took too long.
func geoReason(err error) string {
	switch {
	case err == nil:
		return "unknown"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	}
	if c := action.CodeOf(err); c != "" {
		return string(c)
	}
	return "failed"
}

// geoNotice tells the session which country its persona follows.
func geoNotice(p *session.Prep, g *stealth.Geo, moved bool) {
	what := "takes the time zone and language of"
	if !moved {
		what = "already matches"
	}
	p.Notice(NoticeGeo, fmt.Sprintf("the persona %s the proxy's exit country %s (%s, %s). %s", what, g.Country, g.Timezone, g.Locale, geo.Attribution))
}

// relocate moves a profile's persona to the proxy's country: a persona made just now already is
// there; one that never had a location, or whose geo policy is follow, is moved; a pinned one
// (the user chose its time zone or language) and one located elsewhere under the warn or strict
// policy are kept. It reports whether the persona was moved.
func relocate(persona *stealth.Persona, g *stealth.Geo, created bool, now time.Time) (bool, error) {
	if created {
		return true, nil
	}
	if persona.Pinned {
		return false, nil
	}
	if persona.Geo != nil && persona.Geo.Country == g.Country && persona.Timezone == g.Timezone && persona.Locale == g.Locale {
		return false, nil
	}
	if persona.Geo != nil && persona.GeoPolicy != stealth.GeoPolicyFollow {
		return false, nil
	}
	if err := persona.Relocate(*g, now); err != nil {
		return false, err
	}
	return true, nil
}
