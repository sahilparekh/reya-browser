package agent

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// Placeholders are refused in every session field but a new session's proxy, and in a field
// named proxy of any other tool.
func TestReviewPlaceholdersOnlyInCreateProxy(t *testing.T) {
	const ph = "<secret>PX</secret>"
	for _, f := range []string{"name", "profile", "engine", "viewport", "proxy_secret", "humanize", "locale", "timezone"} {
		args := map[string]any{"action": "create", "proxy": "http://" + ph + "@proxy.example:8080", f: ph}
		if err := checkPlaceholders("session", args); err == nil {
			t.Errorf("session create: a placeholder in %s was let through", f)
		}
	}
	for _, a := range []string{"list", "get", "close", "release", "renew", "configure", ""} {
		if err := checkPlaceholders("session", map[string]any{"action": a, "proxy": "http://" + ph + "@p.example:1"}); err == nil {
			t.Errorf("session %q: a placeholder in proxy was let through", a)
		}
	}
	// Nested or listed values of the proxy are not the proxy URL.
	for _, v := range []any{map[string]any{"url": ph}, []any{ph}} {
		if err := checkPlaceholders("session", map[string]any{"action": "create", "proxy": v}); err == nil {
			t.Errorf("session create: a placeholder inside proxy %v was let through", v)
		}
	}
	for _, tool := range []string{"open", "click", "eval", "profile", "batch", "tabs", "wait"} {
		if err := checkPlaceholders(tool, map[string]any{"action": "create", "proxy": ph}); err == nil {
			t.Errorf("%s: a placeholder in proxy was let through", tool)
		}
	}
	// A batch step cannot name the session tool to reach the exception either (the step's
	// tool list has no session, and the walk does not treat it as the session tool's create).
	steps := map[string]any{"steps": []any{map[string]any{"tool": "open", "args": map[string]any{"action": "create", "proxy": ph}}}}
	if err := checkPlaceholders("batch", steps); err == nil {
		t.Error("batch: a placeholder in a step's proxy was let through")
	}
}

// proxyGoroutines lists the goroutines running in the proxy package.
func proxyGoroutines() string {
	var b bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&b, 2)
	var out []string
	for _, g := range strings.Split(b.String(), "\n\n") {
		if strings.Contains(g, "internal/stealth/proxy.") && !strings.Contains(g, "testing.tRunner") {
			out = append(out, g)
		}
	}
	return strings.Join(out, "\n\n")
}

// waitNoProxyGoroutines waits a moment for goroutines of closed forwarders to end.
func waitNoProxyGoroutines(t *testing.T, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		g := proxyGoroutines()
		if g == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: forwarder goroutines are left running:\n%s", what, g)
		}
		goruntime.Gosched()
		time.Sleep(50 * time.Millisecond)
	}
}

// A session whose browser cannot start, after the proxy forwarder was started for it, closes the
// forwarder: no listener or goroutine of it is left, with the check off, on warn, and with a
// profile. No browser is needed: the binary does not exist.
func TestReviewForwarderClosedWhenLaunchFails(t *testing.T) {
	for _, check := range []string{"off", "warn"} {
		t.Run(check, func(t *testing.T) {
			// A dead upstream: the warn check fails fast and the session goes on to its launch.
			svc, a, logs := reviewService(t, func(o *runtime.Options) {
				o.Config.Proxy.Check = check
				o.Resolve = func(context.Context, string) (browser.Binary, error) {
					return browser.Binary{Engine: browser.EngineChrome, Path: filepath.Join(t.TempDir(), "no-such-chrome"), Version: "131.0.6778.85"}, nil
				}
				o.ProxyProbe = proxy.Probe{URL: "http://check.invalid/", Timeout: 2 * time.Second}
			})
			reg, err := a.Registry()
			if err != nil {
				t.Fatal(err)
			}
			r := &rig{t: t, a: a, svc: svc, reg: reg, logs: logs, ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
			waitNoProxyGoroutines(t, "before")
			for i, args := range []string{
				`{"action":"create","name":"fw1","proxy":"http://127.0.0.1:9"}`,
				`{"action":"create","name":"fw2","profile":"fw-prof","proxy":"socks5://127.0.0.1:9"}`,
			} {
				text, res := r.call("session", args)
				if !res.IsError() {
					t.Fatalf("%d: a session started without a browser:\n%s", i, text)
				}
				waitNoProxyGoroutines(t, args)
			}
		})
	}
}

// A profile that once ran behind a proxy loses the WebRTC restrictions written for it once the
// proxy is turned off: a later session without a proxy has direct WebRTC again.
func TestReviewWebRTCPrefsGoWithProxy(t *testing.T) {
	const user, pass = "px-user", "Px-Pass-Secret-7731"
	var up *authProxy
	r := stealthRig(t, func(o *runtime.Options, site *testsite.Site) {
		up = startAuthProxy(t, user, pass, strings.TrimPrefix(site.ProxyURL(), "http://"))
		tr := site.Client().Transport.(*http.Transport)
		o.ProxyProbe = proxy.Probe{URL: "https://app.test/stealth/ip", TLSConfig: tr.TLSClientConfig}
	})
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "PROXY_LOGIN", Value: user + ":" + pass, Domains: []string{"127.0.0.1"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.must("session", `{"action":"create","name":"w1","profile":"w-prof","proxy":"http://`+up.addr()+`","proxy_secret":"PROXY_LOGIN"}`)
	r.must("session", `{"action":"close","name":"w1"}`)
	r.must("session", `{"action":"create","name":"w2","profile":"w-prof","proxy":"off"}`)
	if info := r.sessionInfo("w2"); info.Proxy != "" {
		t.Fatalf("proxy off, yet session proxy = %q", info.Proxy)
	}
	r.must("session", `{"action":"close","name":"w2"}`)
	prefs, err := os.ReadFile(filepath.Join(r.svc.Dirs().Data, "profiles", "w-prof", "user-data", "Default", "Preferences"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(prefs), "disable_non_proxied_udp") {
		t.Fatal("a profile whose proxy was turned off still disables WebRTC UDP outside a proxy")
	}
}

// A proxy named for a profile session becomes the profile's own once the session starts with
// it; a session whose browser never started leaves the profile's proxy as it was.
func TestReviewProfileKeepsOnlyStartedProxy(t *testing.T) {
	svc, a, logs := reviewService(t, func(o *runtime.Options) {
		o.Config.Proxy.Check = "off"
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: filepath.Join(t.TempDir(), "no-such-chrome"), Version: "131.0.6778.85"}, nil
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, a: a, svc: svc, reg: reg, logs: logs, ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
	if _, res := r.call("session", `{"action":"create","name":"k1","profile":"keep-prof","proxy":"http://127.0.0.1:9"}`); !res.IsError() {
		t.Fatal("a session started without a browser")
	}
	if got := r.must("profile", `{"action":"get","name":"keep-prof"}`); strings.Contains(got, "127.0.0.1:9") {
		t.Fatalf("the profile kept the proxy of a session that never started:\n%s", got)
	}
}

// "off" named for a profile session becomes the profile's own once the session has started, like
// any proxy: the profile's next session (naming no proxy) runs without one rather than through
// proxy.default. Seen through the check's warning for the (dead) default proxy.
func TestReviewProfileProxyOffWinsOverDefault(t *testing.T) {
	r := stealthRig(t, func(o *runtime.Options, _ *testsite.Site) {
		o.Config.Proxy.Check = "warn"
		o.Config.Proxy.Default = "http://127.0.0.1:9"
		o.ProxyProbe = proxy.Probe{URL: "http://check.invalid/", Timeout: 2 * time.Second}
	})
	r.must("session", `{"action":"create","name":"o1","profile":"off-prof","proxy":"off"}`)
	if strings.Contains(r.logs.String(), "proxy check failed") {
		t.Fatal("proxy off still used the default proxy")
	}
	r.must("session", `{"action":"close","name":"o1"}`)
	if meta, err := os.ReadFile(filepath.Join(r.svc.Dirs().Data, "profiles", "off-prof", "profile.json")); err != nil ||
		!strings.Contains(strings.Join(strings.Fields(string(meta)), ""), `"proxy":{"off":true}`) {
		t.Errorf("the profile does not record its proxy as off (%v):\n%s", err, meta)
	}
	r.must("session", `{"action":"create","name":"o2","profile":"off-prof"}`)
	if strings.Contains(r.logs.String(), "proxy check failed") {
		t.Fatal("the profile's proxy was turned off, yet its next session went through proxy.default")
	}
	if info := r.sessionInfo("o2"); info.Proxy != "" {
		t.Fatalf("session proxy = %q", info.Proxy)
	}
	r.must("session", `{"action":"close","name":"o2"}`)
	// A profile that never chose falls through to the default.
	r.must("session", `{"action":"create","name":"o3","profile":"other-prof"}`)
	if !strings.Contains(r.logs.String(), "proxy check failed") {
		t.Fatal("a profile without a choice did not use proxy.default")
	}
}
