package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// stealthRig is a rig whose service options a test may adjust (after the fixture site exists).
func stealthRig(t *testing.T, mod func(*runtime.Options, *testsite.Site)) *rig {
	t.Helper()
	browserTest(t)
	site := testsite.Start(t)
	page := func(path, body string) {
		site.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<!doctype html><meta charset=utf-8><title>Fixture</title>"+body)
		})
	}
	page("/stealth/blank", `<p>Persona probe</p>`)
	// The page says whether the password field holds exactly the secret (compared reversed, so
	// the page source never holds it), in its title: eval is refused while a field holds a secret.
	page("/stealth/form", fmt.Sprintf(reviewForm, "Form")+`<script>
document.getElementById('pw').addEventListener('input',function(e){document.title=e.target.value.split('').reverse().join('')==='`+reverse(reviewPass)+`'?'typed exactly':'typed '+e.target.value.length})</script>`)
	page("/stealth/click", `<button id="b">Go</button><output id="log"></output><script>
var st={moves:0,untrusted:0,order:[]};function log(){document.getElementById('log').textContent=JSON.stringify(st)}
addEventListener('mousemove',function(e){if(e.isTrusted)st.moves++;else st.untrusted++;log()},true);
['mousedown','mouseup','click'].forEach(function(t){addEventListener(t,function(e){if(e.target.id==='b')st.order.push(t+(e.isTrusted?'':'!'));log()},true)});
</script>`)
	page("/stealth/swap", `<label>Password <input id="pw" type="password"></label> <label>Decoy <input id="decoy"></label>
<script>
var pw=document.getElementById('pw'),decoy=document.getElementById('decoy');
function log(){document.title='lengths '+pw.value.length+','+decoy.value.length}
pw.addEventListener('input',function(){if(pw.value.length===3)decoy.focus();log()});decoy.addEventListener('input',log);
</script>`)
	site.HandleFunc("app.test", "GET /stealth/ip", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "203.0.113.9")
	})
	lo := chrometest.Options(t, site)
	svc, a, logs := reviewService(t, func(o *runtime.Options) {
		o.Launch = lo
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		}
		if mod != nil {
			mod(o, site)
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, a: a, svc: svc, reg: reg, logs: logs, svcSite: site,
		ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		for _, s := range []string{r.out.String(), logs.String()} {
			if strings.Contains(s, reviewPass) {
				t.Error("the secret reached the output or the log")
			}
		}
	})
	return r
}

// value runs an expression in a session's page and returns its value.
func (r *rig) value(sess, expr string) any {
	r.t.Helper()
	m := map[string]string{"expression": expr}
	if sess != "" {
		m["session"] = sess
	}
	args, _ := json.Marshal(m)
	text, res := r.call("eval", string(args))
	if res.IsError() {
		r.t.Fatalf("eval %s failed:\n%s", expr, text)
	}
	raw, _ := json.Marshal(res.Data)
	var d struct {
		Value any `json:"value"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		r.t.Fatalf("eval result %s: %v", raw, err)
	}
	return d.Value
}

func (r *rig) str(sess, expr string) string {
	r.t.Helper()
	v, _ := r.value(sess, expr).(string)
	return v
}

// sessionInfo returns a session's info as the session tool reports it.
func (r *rig) sessionInfo(name string) session.Info {
	r.t.Helper()
	_, res := r.call("session", `{"action":"get","name":"`+name+`"}`)
	if res.IsError() {
		r.t.Fatalf("session get %s: %+v", name, res.Error)
	}
	raw, _ := json.Marshal(res.Data)
	var i session.Info
	if err := json.Unmarshal(raw, &i); err != nil {
		r.t.Fatal(err)
	}
	return i
}

// A session without a window shows a browser's own user agent, without the headless marker, and
// the profile's persona; a second start of the profile shows the same.
func TestStealthPersonaAcrossStarts(t *testing.T) {
	r := stealthRig(t, nil)
	type seen struct{ UA, Brands, Platform, Lang, TZ, Screen string }
	look := func(sess string) seen {
		r.must("open", `{"url":"https://app.test/stealth/blank","session":"`+sess+`"}`)
		return seen{
			UA:       r.str(sess, "navigator.userAgent"),
			Brands:   r.str(sess, "JSON.stringify(navigator.userAgentData.brands)"),
			Platform: r.str(sess, "navigator.userAgentData.platform"),
			Lang:     r.str(sess, "navigator.languages.join(',')"),
			TZ:       r.str(sess, "Intl.DateTimeFormat().resolvedOptions().timeZone"),
			Screen:   r.str(sess, "screen.width+'x'+screen.height"),
		}
	}
	r.must("session", `{"action":"create","name":"pa","profile":"persona-a","locale":"de-DE","timezone":"Europe/Berlin"}`)
	first := look("pa")
	for _, s := range []string{first.UA, first.Brands} {
		if s == "" || strings.Contains(strings.ToLower(s), "headless") {
			t.Fatalf("the browser shows it is headless: %+v", first)
		}
	}
	dir := filepath.Join(r.svc.Dirs().Data, "profiles", "persona-a")
	p, err := stealth.LoadPersona(dir)
	if err != nil {
		t.Fatalf("the profile has no persona: %v", err)
	}
	if !p.Pinned || p.Locale != "de-DE" || p.Timezone != "Europe/Berlin" {
		t.Errorf("persona = %+v", p)
	}
	if !strings.HasPrefix(first.Lang, "de-DE") || first.TZ != "Europe/Berlin" ||
		first.Screen != fmt.Sprintf("%dx%d", p.Screen.Width, p.Screen.Height) {
		t.Errorf("the page sees %+v; the persona is %s %s %dx%d", first, p.Locale, p.Timezone, p.Screen.Width, p.Screen.Height)
	}
	if info := r.sessionInfo("pa"); info.Identity == nil || info.Identity.Locale != "de-DE" || info.Input != "fast" {
		t.Errorf("session info = %+v %+v", info, info.Identity)
	}
	r.must("session", `{"action":"close","name":"pa"}`)

	r.must("session", `{"action":"create","name":"pb","profile":"persona-a"}`)
	second := look("pb")
	if second != first {
		t.Errorf("the second start differs:\n first  %+v\n second %+v", first, second)
	}
	again, err := stealth.LoadPersona(dir)
	if err != nil || again.Input.Seed != p.Input.Seed || !again.CreatedAt.Equal(p.CreatedAt) {
		t.Errorf("the persona changed between starts: %+v (%v)", again, err)
	}
	r.must("session", `{"action":"close","name":"pb"}`)

	// A throwaway session gets a persona too, never stored.
	r.must("session", `{"action":"create","name":"pc"}`)
	r.must("open", `{"url":"https://app.test/stealth/blank","session":"pc"}`)
	if ua := r.str("pc", "navigator.userAgent+JSON.stringify(navigator.userAgentData.brands)"); strings.Contains(strings.ToLower(ua), "headless") {
		t.Errorf("throwaway session: %s", ua)
	}
}

// A click through the tools travels to the element (a trail of trusted moves) and presses it
// with trusted events in order.
func TestStealthClickLeavesTrail(t *testing.T) {
	r := stealthRig(t, nil)
	r.must("open", `{"url":"https://app.test/stealth/click"}`)
	r.must("click", `{"target":"#b"}`)
	var st struct {
		Moves, Untrusted int
		Order            []string
	}
	if err := json.Unmarshal([]byte(r.str("", "document.getElementById('log').textContent")), &st); err != nil {
		t.Fatal(err)
	}
	if st.Moves < 3 || st.Untrusted != 0 || strings.Join(st.Order, ",") != "mousedown,mouseup,click" {
		t.Errorf("events = %+v; want a trail of trusted moves, then mousedown, mouseup, click", st)
	}
	// Off for one call: the click lands without travelling.
	r.must("open", `{"url":"https://app.test/stealth/click"}`)
	r.must("click", `{"target":"#b","humanize":"off"}`)
	if err := json.Unmarshal([]byte(r.str("", "document.getElementById('log').textContent")), &st); err != nil {
		t.Fatal(err)
	}
	if st.Moves > 2 || strings.Join(st.Order, ",") != "mousedown,mouseup,click" {
		t.Errorf("with input off: %+v", st)
	}
}

// A secret arrives exactly, whole, in one input event: a page that moves the focus once the
// field holds three characters never sees it part-way, and nothing reaches the decoy.
func TestStealthSecretGoesInWhole(t *testing.T) {
	r := stealthRig(t, nil)
	r.must("open", `{"url":"https://app.test/stealth/form"}`)
	if text := r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !strings.Contains(text, `"typed exactly"`) {
		t.Fatalf("the secret did not arrive exactly:\n%s", text)
	}

	r.must("open", `{"url":"https://app.test/stealth/swap"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	want := fmt.Sprintf(`"lengths %d,0"`, len(reviewPass))
	if text := r.must("snapshot", `{}`); !strings.Contains(text, want) {
		t.Errorf("want the whole secret in the field and none in the decoy (%s):\n%s", want, text)
	}
}

// authProxy is an upstream proxy that wants Basic credentials and relays what it lets through to
// the fixture site's own proxy.
type authProxy struct {
	ln         net.Listener
	auth, next string
	passed     atomic.Int32
	refused    atomic.Int32
	mu         sync.Mutex
	targets    []string
}

func startAuthProxy(t *testing.T, user, pass, next string) *authProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &authProxy{ln: ln, auth: "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)), next: next}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.handle(c)
		}
	}()
	return p
}

func (p *authProxy) addr() string { return p.ln.Addr().String() }

func (p *authProxy) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Header.Get("Proxy-Authorization") != p.auth {
		p.refused.Add(1)
		_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"test\"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	up, err := net.Dial("tcp", p.next)
	if err != nil {
		return
	}
	defer up.Close()
	req.Header.Del("Proxy-Authorization")
	if req.Method == http.MethodConnect {
		_, err = fmt.Fprintf(up, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", req.Host, req.Host)
	} else {
		err = req.WriteProxy(up)
	}
	if err != nil {
		return
	}
	p.passed.Add(1)
	p.mu.Lock()
	p.targets = append(p.targets, req.Method+" "+req.Host)
	p.mu.Unlock()
	go func() {
		_, _ = io.Copy(up, br)
		if tc, ok := up.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, _ = io.Copy(c, up)
}

func (p *authProxy) sawTarget(s string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, x := range p.targets {
		if strings.Contains(x, s) {
			return true
		}
	}
	return false
}

// A session goes through an authenticated upstream proxy: pages load through it, the browser
// never holds the credentials (not on its command line), and wrong credentials refuse the start
// with a masked error. No credential reaches a tool's output or the log.
func TestStealthProxySession(t *testing.T) {
	const user, pass = "px-user", "Px-Pass-Secret-7731"
	var up *authProxy
	r := stealthRig(t, func(o *runtime.Options, site *testsite.Site) {
		up = startAuthProxy(t, user, pass, strings.TrimPrefix(site.ProxyURL(), "http://"))
		tr := site.Client().Transport.(*http.Transport)
		o.ProxyProbe = proxy.Probe{URL: "https://app.test/stealth/ip", TLSConfig: tr.TLSClientConfig}
	})
	owner := "review:" + t.Name()
	if err := r.svc.HostSecrets().Grant(owner, []runtime.HostSecret{
		{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
		{Name: "PROXY_LOGIN", Value: user + ":" + pass, Domains: []string{"127.0.0.1"}},
		{Name: "PROXY_BAD", Value: user + ":Wrong-Pass-0000", Domains: []string{"127.0.0.1"}},
		{Name: "PX_USER", Value: user, Kind: "username", Domains: []string{"127.0.0.1"}},
		{Name: "PX_PASS", Value: pass, Domains: []string{"127.0.0.1"}},
		{Name: "PROXY_ELSEWHERE", Value: user + ":" + pass, Domains: []string{"proxy.example"}},
	}); err != nil {
		t.Fatal(err)
	}
	proxyURL := "http://" + up.addr()
	noCredentials := func(where, s string) {
		t.Helper()
		if strings.Contains(s, pass) {
			t.Errorf("the proxy password shows in %s", where)
		}
	}

	// Credentials written into the URL are refused before anything starts. These are the value
	// of a stored secret, so the call is refused as every call that holds one is; others are
	// refused by the proxy check.
	text, res := r.call("session", `{"action":"create","name":"lit","proxy":"http://`+user+`:`+pass+`@`+up.addr()+`"}`)
	if res.Error == nil || res.Error.Code != vault.CodeInputRefused {
		t.Errorf("literal credentials: %s", text)
	}
	text, res = r.call("session", `{"action":"create","name":"lit","proxy":"http://someone:Other-Pass-1234@`+up.addr()+`"}`)
	if res.Error == nil || res.Error.Code != "PROXY_INVALID" {
		t.Errorf("literal credentials that are no stored secret: %s", text)
	}
	// A secret not scoped to the proxy is refused.
	if _, res := r.call("session", `{"action":"create","name":"scope","proxy":"`+proxyURL+`","proxy_secret":"PROXY_ELSEWHERE"}`); res.Error == nil {
		t.Error("a secret scoped to another host was used for the proxy")
	}

	// Wrong credentials: the start is refused, the error names the proxy without credentials.
	text, res = r.call("session", `{"action":"create","name":"bad","profile":"px-bad","proxy":"`+proxyURL+`","proxy_secret":"PROXY_BAD"}`)
	if res.Error == nil || res.Error.Code != "PROXY_AUTH_FAILED" || !strings.Contains(text, up.addr()) {
		t.Fatalf("wrong credentials: %s", text)
	}
	if up.refused.Load() == 0 {
		t.Error("the proxy never saw the wrong credentials")
	}
	if strings.Contains(r.must("profile", `{"action":"get","name":"px-bad"}`), up.addr()) {
		t.Error("a proxy that failed its check was kept by the profile")
	}

	// The right credentials: pages load through the proxy.
	r.must("session", `{"action":"create","name":"px","profile":"px-good","proxy":"`+proxyURL+`","proxy_secret":"PROXY_LOGIN"}`)
	before := up.passed.Load()
	r.must("open", `{"url":"https://app.test/stealth/form","session":"px"}`)
	if up.passed.Load() == before || !up.sawTarget("CONNECT app.test:443") {
		t.Errorf("the page did not load through the proxy (%d connections, %v)", up.passed.Load()-before, up.targets)
	}
	info := r.sessionInfo("px")
	if info.Proxy != proxyURL {
		t.Errorf("session proxy = %q", info.Proxy)
	}
	// The browser's command line names only the local forwarder.
	out, err := processArgs()
	if err != nil {
		t.Fatal(err)
	}
	noCredentials("the process list", string(out))
	if !strings.Contains(string(out), "--proxy-server=http://127.0.0.1:") {
		t.Error("no browser on the process list points at a local forwarder")
	}
	prefs, err := os.ReadFile(filepath.Join(r.svc.Dirs().Data, "profiles", "px-good", "user-data", "Default", "Preferences"))
	if err != nil || !strings.Contains(string(prefs), "disable_non_proxied_udp") {
		t.Errorf("the WebRTC preferences of a proxied profile are missing (%v)", err)
	}
	noCredentials("the preferences", string(prefs))
	r.must("session", `{"action":"close","name":"px"}`)

	// The profile keeps its proxy for the next session.
	if got := r.must("profile", `{"action":"get","name":"px-good"}`); !strings.Contains(got, up.addr()) {
		t.Errorf("the profile did not keep its proxy:\n%s", got)
	}
	r.must("session", `{"action":"create","name":"px2","profile":"px-good"}`)
	if info := r.sessionInfo("px2"); info.Proxy != proxyURL {
		t.Errorf("second session proxy = %q", info.Proxy)
	}
	r.must("session", `{"action":"close","name":"px2"}`)

	// Placeholders in the URL work the same way.
	r.must("session", `{"action":"create","name":"px3","proxy":"http://<secret>PX_USER</secret>:<secret>PX_PASS</secret>@`+up.addr()+`"}`)
	before = up.passed.Load()
	r.must("open", `{"url":"https://app.test/stealth/blank","session":"px3"}`)
	if up.passed.Load() == before {
		t.Error("the placeholder session did not go through the proxy")
	}
	r.must("session", `{"action":"close","name":"px3"}`)

	noCredentials("a tool's output", r.out.String())
	noCredentials("the log", r.logs.String())
}

// processArgs returns every process's command line, one per line, through the same listing
// the product uses (ps is not on Windows).
func processArgs() ([]byte, error) {
	procs, err := proc.List()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, p := range procs {
		b.WriteString(strings.Join(p.Args, " "))
		b.WriteByte('\n')
	}
	return []byte(b.String()), nil
}
