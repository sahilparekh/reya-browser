package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth"
)

// warmLaunch is what a warm pool's browser was started with: the persona, and the preferences
// written into its profile, exactly as prepareIdentity makes them for a throwaway session.
type warmLaunch struct {
	identity *stealth.Identity // nil when personas are off
	persona  *stealth.Persona
	info     stealth.BrowserInfo
	prefs    map[string]any
}

// poolOptions maps pool.* onto the session manager's warm pool; it is off unless
// Options.WarmPool.
func (s *Service) poolOptions() session.PoolOptions {
	if !s.o.WarmPool {
		return session.PoolOptions{}
	}
	c := s.cfg.Pool
	return session.PoolOptions{
		Size: c.Size, MaxAge: c.MaxAge.Std(), MinFreeMemory: uint64(max(c.MinFreeMemoryMB, 0)) << 20,
		Key: s.poolKey, Prepare: s.prepareWarmLaunch,
	}
}

// poolKey is this layer's part of a create's launch (session.PoolOptions.Key). A session whose
// proxy would come from proxy.default is never pooled: its launch carries a forwarder of its
// own, and its credentials are the session's secrets. Everything else this layer decides at
// launch follows from the configuration, which a service keeps for its life.
func (s *Service) poolKey(cfg session.Config) (string, string) {
	if cfg.Proxy == "" && s.cfg.Proxy.Default != "" {
		return "", session.PoolMissSettings
	}
	return fmt.Sprintf("identity=%t", s.cfg.Stealth.Identity), ""
}

// prepareWarmLaunch readies a pooled browser's launch (session.PoolOptions.Prepare) as prepare
// readies a throwaway session's with the default settings: no proxy, a persona of its own,
// headless so no display. Nothing here resolves a secret or knows a session.
func (s *Service) prepareWarmLaunch(ctx context.Context, w *session.WarmPrep) (any, func(), error) {
	lo := w.Launch
	wl := &warmLaunch{prefs: map[string]any{}}
	if s.cfg.Stealth.Identity {
		host := stealth.DetectHost()
		info, err := browserInfo(ctx, w.Binary)
		if err != nil {
			s.log.Warn("the browser version is unknown; the persona is applied without it", "pool", w.ID, "err", err)
		}
		do := stealth.DeriveOptions{Engine: w.Binary.Engine, ChromeMajor: info.Major()}
		if sc, ok := stealth.HostScreen(ctx); ok {
			do.Screen = &sc // as prepare does: the real display when it can be read
		}
		persona, err := stealth.Derive(host, do)
		if err != nil {
			return nil, nil, personaError(err, "no persona could be made for the session")
		}
		id, err := stealth.NewIdentity(persona, stealth.Runtime{Host: host, Browser: info, Headless: lo.Headless})
		if err != nil {
			return nil, nil, personaError(err, "the session's persona cannot be applied to this browser")
		}
		applyIdentity(lo, id, w.Viewport != nil, wl.prefs)
		wl.identity, wl.persona, wl.info = id, persona, info
	}
	if err := profile.MergePrefs(lo.UserDataDir, wl.prefs); err != nil {
		return nil, nil, action.Wrap(err, action.CodeOf(err), "cannot write the browser preferences of a warm browser: "+err.Error(),
			"Check the permissions and free space of Reya Browser's cache directory.")
	}
	return wl, nil, nil
}

// prepareWarm is prepare for a session that gets a pooled browser (Prep.Warm): the same steps in
// the same order, but the persona is the one the browser was started with and nothing is
// written to its profile. Whatever would make the launch differ from the pooled browser's ends
// in session.ErrWarmMismatch, and the session starts a new browser instead; the manager also
// compares the finished launch with the pooled one.
func (s *Service) prepareWarm(ctx context.Context, p *session.Prep) (func(), error) {
	wl, ok := p.Warm.(*warmLaunch)
	if !ok {
		return nil, fmt.Errorf("%w: not a warm launch of this service", session.ErrWarmMismatch)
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
	fail := func(err error) (func(), error) {
		cleanup()
		return nil, err
	}
	proxied, err := s.prepareProxy(ctx, rt, p, &cleanups)
	if err != nil {
		return fail(err)
	}
	if proxied {
		return fail(fmt.Errorf("%w: the session has a proxy", session.ErrWarmMismatch))
	}
	if (wl.identity != nil) != s.cfg.Stealth.Identity {
		return fail(fmt.Errorf("%w: personas were turned on or off", session.ErrWarmMismatch))
	}
	prefs := map[string]any{}
	if wl.identity != nil {
		applyIdentity(&p.Supervisor.Launch, wl.identity, p.Session.Config().Viewport != nil, prefs)
		cp := *wl.persona
		rt.x.mu.Lock()
		rt.x.identity, rt.x.persona, rt.x.personaDir, rt.x.browserInfo = wl.identity, &cp, "", wl.info
		rt.x.observeScreen = false // a throwaway session never records its screen
		rt.x.mu.Unlock()
	}
	if !reflect.DeepEqual(prefs, wl.prefs) {
		return fail(fmt.Errorf("%w: the browser preferences differ", session.ErrWarmMismatch))
	}
	if err := s.prepareDisplay(ctx, rt, p, &cleanups); err != nil {
		return fail(err)
	}
	s.prepareInput(rt, p)
	stop, err := s.loadMarks(rt, p.Binding)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, stop)
	return cleanup, nil
}

// registerPoolMetrics adds the warm pool's families: its browsers, its target, and how creates
// fared. They read zero while the pool is off.
func (s *Service) registerPoolMetrics() {
	r := s.tel.reg
	status := func() session.PoolStatus {
		st, _ := s.mgr.PoolStatus()
		return st
	}
	r.NewGaugeFunc("reya_pool_browsers", "Browsers in the warm pool, ready or starting.", []string{"state"},
		func(emit func(float64, ...string)) {
			st := status()
			emit(float64(st.Ready), "ready")
			emit(float64(st.Starting), "starting")
		})
	r.NewGaugeFunc("reya_pool_target", "How many browsers the warm pool aims for now (pool.size, less what the session limit or memory leave).", nil,
		func(emit func(float64, ...string)) { emit(float64(status().Target)) })
	r.NewCounterFunc("reya_pool_hits_total", "Sessions that got a browser from the warm pool.", nil,
		func(emit func(float64, ...string)) { emit(float64(status().Hits)) })
	r.NewCounterFunc("reya_pool_misses_total", "Session creates that did not get a browser from the warm pool (pool on), by reason.", []string{"reason"},
		func(emit func(float64, ...string)) {
			m := status().Misses
			for _, why := range []string{session.PoolMissProfile, session.PoolMissSettings, session.PoolMissEmpty, session.PoolMissChanged, session.PoolMissUnusable} {
				emit(float64(m[why]), why)
			}
		})
	r.NewCounterFunc("reya_pool_discarded_total", "Warm pool browsers ended without being handed out, by reason.", []string{"reason"},
		func(emit func(float64, ...string)) {
			m := status().Discarded
			for _, why := range []string{session.PoolDropMaxAge, session.PoolDropCrashed, session.PoolDropHealth, session.PoolDropShrink, session.PoolDropChanged, session.PoolDropStop} {
				emit(float64(m[why]), why)
			}
		})
	r.NewCounterFunc("reya_pool_launches_total", "Browsers the warm pool started, by outcome.", []string{"outcome"},
		func(emit func(float64, ...string)) {
			st := status()
			emit(float64(st.Launched), "ok")
			emit(float64(st.Failed), "failed")
		})
}
