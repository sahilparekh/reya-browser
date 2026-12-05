package agent

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/stealth/geo"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// A session behind a proxy takes the time zone and language of the country its proxy exits in,
// learned from an echo server through the proxy and a local country database, unless the user
// chose them; a database that cannot be used does not stop the session.
func TestGeoFollowsProxyExit(t *testing.T) {
	const user, pass = "geo-user", "Geo-Pass-Secret-5521"
	db := filepath.Join(t.TempDir(), "countries.csv")
	if err := os.WriteFile(db, []byte("81.2.69.0,81.2.69.255,DE\n81.2.70.0,81.2.70.255,JP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var up *authProxy
	r := stealthRig(t, func(o *runtime.Options, site *testsite.Site) {
		up = startAuthProxy(t, user, pass, strings.TrimPrefix(site.ProxyURL(), "http://"))
		site.HandleFunc("app.test", "GET /geo/ip", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "81.2.69.160\n")
		})
		tr := site.Client().Transport.(*http.Transport)
		// The proxy check here does not echo an address, so the exit address is asked for.
		o.ProxyProbe = proxy.Probe{URL: "https://app.test/stealth/blank", TLSConfig: tr.TLSClientConfig}
		o.GeoExitIP = geo.ExitIPOptions{Endpoints: []string{"https://app.test/geo/ip"}, TLSConfig: tr.TLSClientConfig}
		o.Config.Geo.Mode, o.Config.Geo.URL = "auto", db
		o.Geo = func(g *geo.Options) { g.Limits.MinRows = -1 }
	})
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "PROXY_LOGIN", Value: user + ":" + pass, Domains: []string{"127.0.0.1"}},
	}); err != nil {
		t.Fatal(err)
	}
	proxyURL := "http://" + up.addr()
	zone := func(session string) string {
		t.Helper()
		r.must("open", `{"url":"https://app.test/stealth/blank","session":"`+session+`"}`)
		return r.must("eval", `{"session":"`+session+`","expression":"Intl.DateTimeFormat().resolvedOptions().timeZone + ' ' + navigator.language"}`)
	}

	text := r.must("session", `{"action":"create","name":"g1","proxy":"`+proxyURL+`","proxy_secret":"PROXY_LOGIN"}`)
	if !strings.Contains(text, "exit country DE") || !strings.Contains(text, geo.Attribution) {
		t.Errorf("no location notice:\n%s", text)
	}
	if got := zone("g1"); !strings.Contains(got, "Europe/Berlin") || !strings.Contains(got, "de-DE") {
		t.Errorf("the page sees %s", got)
	}
	if strings.Contains(text, pass) || strings.Contains(r.logs.String(), pass) {
		t.Error("the proxy password shows")
	}

	// The user's own choice wins.
	text = r.must("session", `{"action":"create","name":"g2","proxy":"`+proxyURL+`","proxy_secret":"PROXY_LOGIN","timezone":"Asia/Tokyo","locale":"ja-JP"}`)
	if strings.Contains(text, "exit country") {
		t.Errorf("a chosen time zone was replaced:\n%s", text)
	}
	if got := zone("g2"); !strings.Contains(got, "Asia/Tokyo") {
		t.Errorf("the page sees %s", got)
	}
}

// With no usable database the session starts anyway and says why its persona was not moved.
func TestGeoFailureDoesNotBlockStart(t *testing.T) {
	const user, pass = "geo-user", "Geo-Pass-Secret-5521"
	var up *authProxy
	r := stealthRig(t, func(o *runtime.Options, site *testsite.Site) {
		up = startAuthProxy(t, user, pass, strings.TrimPrefix(site.ProxyURL(), "http://"))
		site.HandleFunc("app.test", "GET /geo/ip", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "81.2.69.160")
		})
		tr := site.Client().Transport.(*http.Transport)
		o.ProxyProbe = proxy.Probe{URL: "https://app.test/geo/ip", TLSConfig: tr.TLSClientConfig}
		o.Config.Geo.Mode, o.Config.Geo.URL = "offline", filepath.Join(t.TempDir(), "missing.csv")
	})
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "PROXY_LOGIN", Value: user + ":" + pass, Domains: []string{"127.0.0.1"}},
	}); err != nil {
		t.Fatal(err)
	}
	text := r.must("session", `{"action":"create","name":"g3","proxy":"http://`+up.addr()+`","proxy_secret":"PROXY_LOGIN"}`)
	if !strings.Contains(text, "keeps its time zone and language") || !strings.Contains(text, string(geo.CodeUnavailable)) {
		t.Errorf("no failure notice:\n%s", text)
	}
	r.must("open", `{"url":"https://app.test/stealth/blank","session":"g3"}`)
}

// When the proxy check gives no exit address, the address is asked of the user's
// proxy.check_url when set, of the built-in echo services only in auto mode with the check on,
// and of nobody otherwise: the session then says its location could not be aligned.
func TestGeoExitAddressSources(t *testing.T) {
	const user, pass = "geo-user", "Geo-Pass-Secret-5521"
	db := filepath.Join(t.TempDir(), "countries.csv")
	if err := os.WriteFile(db, []byte("81.2.69.0,81.2.69.255,DE\n81.2.70.0,81.2.70.255,JP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, mode, check, checkURL string
		blankProbe                  bool // the check runs against a page that echoes no address
		wantOwn, wantBuiltin        bool
		want                        string
	}{
		{name: "check-url", mode: "auto", check: "off", checkURL: "https://app.test/geo/own", wantOwn: true, want: "exit country DE"},
		{name: "builtin", mode: "auto", check: "warn", blankProbe: true, wantBuiltin: true, want: "exit country DE"},
		{name: "check-off", mode: "auto", check: "off", want: "could not be aligned"},
		{name: "offline", mode: "offline", check: "warn", blankProbe: true, want: "could not be aligned"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var own, builtin atomic.Int32
			var up *authProxy
			r := stealthRig(t, func(o *runtime.Options, site *testsite.Site) {
				up = startAuthProxy(t, user, pass, strings.TrimPrefix(site.ProxyURL(), "http://"))
				site.HandleFunc("app.test", "GET /geo/own", func(w http.ResponseWriter, _ *http.Request) {
					own.Add(1)
					fmt.Fprint(w, "81.2.69.160")
				})
				site.HandleFunc("app.test", "GET /geo/builtin", func(w http.ResponseWriter, _ *http.Request) {
					builtin.Add(1)
					fmt.Fprint(w, "81.2.69.160")
				})
				tr := site.Client().Transport.(*http.Transport)
				if c.blankProbe {
					o.ProxyProbe = proxy.Probe{URL: "https://app.test/stealth/blank", TLSConfig: tr.TLSClientConfig}
				}
				o.GeoExitIP = geo.ExitIPOptions{Endpoints: []string{"https://app.test/geo/builtin"}, TLSConfig: tr.TLSClientConfig}
				o.Config.Geo.Mode, o.Config.Geo.URL = c.mode, db
				o.Config.Proxy.Check, o.Config.Proxy.CheckURL = c.check, c.checkURL
				o.Geo = func(g *geo.Options) { g.Limits.MinRows = -1 }
			})
			if c.mode == "offline" {
				// Offline mode uses a copy already in the cache: put one there.
				o := runtime.GeoOptions(r.svc.Dirs().Cache, "auto", db)
				o.Limits.MinRows = -1
				p, err := geo.New(o)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := p.Ensure(r.ctx); err != nil {
					t.Fatal(err)
				}
				_ = p.Close()
			}
			if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
				{Name: "PROXY_LOGIN", Value: user + ":" + pass, Domains: []string{"127.0.0.1"}},
			}); err != nil {
				t.Fatal(err)
			}
			text := r.must("session", `{"action":"create","name":"g","proxy":"http://`+up.addr()+`","proxy_secret":"PROXY_LOGIN"}`)
			if !strings.Contains(text, c.want) {
				t.Errorf("want %q:\n%s", c.want, text)
			}
			if got := own.Load() > 0; got != c.wantOwn {
				t.Errorf("the check URL was asked %d times", own.Load())
			}
			if got := builtin.Load() > 0; got != c.wantBuiltin {
				t.Errorf("the built-in echo services were asked %d times", builtin.Load())
			}
		})
	}
}
