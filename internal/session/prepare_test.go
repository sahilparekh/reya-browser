package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

// Prepare sees the profile and the launch, may change the launch and queue notices, and its
// cleanup runs once the browser is gone.
func TestPrepareChangesLaunchAndCleansUp(t *testing.T) {
	var cleaned, started atomic.Int32
	var sawBinding, sawUserData atomic.Bool
	var launched atomic.Pointer[supervisor.Options]
	h := newHarness(t, func(o *Options) {
		o.Prepare = func(_ context.Context, p *Prep) (func(), error) {
			launched.Store(p.Supervisor)
			sawBinding.Store(p.Binding != nil && p.Binding.Name() == "acme")
			sawUserData.Store(p.Supervisor.Launch.UserDataDir != "")
			p.Supervisor.Launch.EngineArgs = append(p.Supervisor.Launch.EngineArgs, "--prepared-by-test")
			p.Notice(EventCreated, "prepared for "+p.Session.Name())
			p.OnStarted(func() { started.Add(1) })
			return func() { cleaned.Add(1) }, nil
		}
		o.Describe = func(s *Session, i *Info) { i.Input = "fast"; i.Proxy = "http://***@proxy.test:8080" }
	})
	c, _ := caller("agent-a")
	s, notices, err := h.m.Create(ctxT(t), c, Config{Name: "p1", Profile: "acme", CreateProfile: true})
	if err != nil {
		t.Fatal(err)
	}
	if started.Load() != 1 {
		t.Errorf("OnStarted ran %d times, want once", started.Load())
	}
	if !sawBinding.Load() || !sawUserData.Load() {
		t.Error("Prepare did not see the profile binding and the user data directory")
	}
	if !hasNotice(notices, EventCreated, "prepared for p1") {
		t.Errorf("notices = %+v", notices)
	}
	if args := launched.Load().Launch.EngineArgs; !slices.Contains(args, "--prepared-by-test") {
		t.Errorf("engine args = %v", args)
	}
	if i := s.Info(); i.Input != "fast" || i.Proxy != "http://***@proxy.test:8080" {
		t.Errorf("info = %+v", i)
	}
	if cleaned.Load() != 0 {
		t.Fatal("cleanup ran while the session is open")
	}
	if _, _, err := h.m.Close(ctxT(t), c, "p1", false); err != nil {
		t.Fatal(err)
	}
	<-s.freed
	if n := cleaned.Load(); n != 1 {
		t.Errorf("cleanup ran %d times, want once", n)
	}
}

// A failed Prepare stops the launch: no browser starts, the profile is free again, and nothing
// is left to clean up by the manager (Prepare undoes its own work).
func TestPrepareFailureStopsLaunch(t *testing.T) {
	var cleaned atomic.Int32
	h := newHarness(t, func(o *Options) {
		o.Prepare = func(_ context.Context, p *Prep) (func(), error) {
			return func() { cleaned.Add(1) }, action.ProxyAuthFailed("http://***@proxy.test:8080")
		}
	})
	c, _ := caller("agent-a")
	_, _, err := h.m.Create(ctxT(t), c, Config{Name: "p2", Profile: "acme", CreateProfile: true})
	wantCode(t, err, action.CodeProxyAuthFailed)
	if len(h.m.Sessions()) != 0 {
		t.Error("the failed session is still listed")
	}
	if cleaned.Load() != 1 {
		t.Errorf("cleanup ran %d times, want once (the manager runs what it was given)", cleaned.Load())
	}
	// The profile is free for the next session.
	h.m.o.Prepare = nil
	h.create(t, c, Config{Name: "p3", Profile: "acme"})
}

// A launch that fails after Prepare runs the cleanup too, and nothing queued for a started
// browser.
func TestPrepareCleanupAfterFailedStart(t *testing.T) {
	var cleaned, started atomic.Int32
	h := newHarness(t, func(o *Options) {
		o.Prepare = func(_ context.Context, p *Prep) (func(), error) {
			p.Supervisor.Launch.Path = "/nonexistent/browser"
			p.OnStarted(func() { started.Add(1) })
			return func() { cleaned.Add(1) }, nil
		}
	})
	c, _ := caller("agent-a")
	if _, _, err := h.m.Create(ctxT(t), c, Config{Name: "p4"}); err == nil {
		t.Fatal("a launch of a missing binary succeeded")
	}
	if cleaned.Load() != 1 {
		t.Errorf("cleanup ran %d times, want once", cleaned.Load())
	}
	if started.Load() != 0 {
		t.Error("OnStarted ran for a browser that never started")
	}
}

func TestConfigProxyAndInputValidation(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		code action.Code
	}{
		{Config{Input: "slow"}, CodeConfigInvalid},
		{Config{Proxy: "http://alice:hunter2@proxy.test:8080"}, action.CodeProxyInvalid},
		{Config{Proxy: "ftp://proxy.test"}, action.CodeProxyInvalid},
		{Config{ProxySecret: "PX"}, action.CodeProxyInvalid},
		{Config{Proxy: ProxyOff, ProxySecret: "PX"}, action.CodeProxyInvalid},
		{Config{Proxy: "http://proxy.test:8080", ProxySecret: "<secret>PX</secret>"}, action.CodeProxyInvalid},
		{Config{Proxy: "http://<secret>PX</secret>@proxy.test:8080", ProxySecret: "PX"}, action.CodeProxyInvalid},
	} {
		err := tc.cfg.validate()
		if action.CodeOf(err) != tc.code {
			t.Errorf("%+v: %v, want %s", tc.cfg, err, tc.code)
		}
		var ae *action.Error
		if errors.As(err, &ae) && (contains(ae.Message, "hunter2") || contains(ae.Hint, "hunter2")) {
			t.Errorf("the error shows the password: %v", err)
		}
	}
	for _, cfg := range []Config{
		{Input: "careful"}, {Proxy: ProxyOff}, {Proxy: "socks5://proxy.test:1080", ProxySecret: "PROXY_LOGIN"},
		{Proxy: "http://<secret>PU</secret>:<secret>PP</secret>@proxy.test:8080"},
	} {
		if err := cfg.validate(); err != nil {
			t.Errorf("%+v: %v", cfg, err)
		}
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
