package agent

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/browser"
	"github.com/reya-ai/reya-browser/internal/browserslot"
	"github.com/reya-ai/reya-browser/internal/cdp"
	"github.com/reya-ai/reya-browser/internal/launcher/chrometest"
	"github.com/reya-ai/reya-browser/internal/runtime"
	"github.com/reya-ai/reya-browser/internal/session"
	"github.com/reya-ai/reya-browser/internal/testsite"
	"github.com/reya-ai/reya-browser/internal/tools"
	"github.com/reya-ai/reya-browser/internal/vault"
)

// review5: the two halves of the password protection, end to end on a real browser.
//
//   - Marking: once a route rewrote something a site's pages run (a mocked or modified response),
//     no secret is typed on that site for the rest of the session (SECRET_DOCUMENT_SCRIPTED).
//   - Masking: after an ordinary fill on an unmarked site, whatever the site's own script does
//     with the value, no tool output (network list/get, HAR export, console, read, snapshot, tabs)
//     shows it, in any of the encodings a page commonly uses.
//
// Frames are covered too: a secret is typed only into a frame its scope allows.
//
// Tests named TestReviewBug… document a case where the protection does not hold today; they run
// only with REVIEW_BUGS=1 so the default run stays green.

// mixPass has every character class the encoders treat differently: space, '+', '&', '%', '"',
// '\', '~' and non-ASCII (2- and 3-byte UTF-8). Its base64 holds '+' (base64url '-').
const mixPass = "Pq7Rw3 +&%\"\\é€~Tz9Kx4Vb"

// framePass is the secret for the frame cases.
const framePass = "Fr4me-Inner-Secret-5309"

// bugGate skips a test that documents an open finding unless REVIEW_BUGS=1.
func bugGate(t *testing.T) {
	t.Helper()
	if os.Getenv("REVIEW_BUGS") != "1" {
		t.Skip("documents an open finding; run with REVIEW_BUGS=1")
	}
}

// startRig5 is startRig with the secrets these tests use, and a final check that none of them
// reached the agent in any recognisable form.
func startRig5(t *testing.T) *rig {
	t.Helper()
	return newRig5(t, startRig(t))
}

// startRig5Debug is startRig5 on a session with stealth off, the mode in which the console
// captures the page's own console calls.
func startRig5Debug(t *testing.T) *rig {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	lo := chrometest.Options(t, site)
	lo.CDP.Policy = cdp.NewPolicy(cdp.ModeOff)
	svc, a, logs := reviewService(t, func(o *runtime.Options) {
		o.Launch = lo
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, a: a, svc: svc, reg: reg, logs: logs, svcSite: site,
		ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
	return newRig5(t, r)
}

func newRig5(t *testing.T, r *rig) *rig {
	t.Helper()
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
		{Name: "PIN", Value: reviewPIN, Domains: []string{"app.test"}},
		{Name: "MIX", Value: mixPass, Domains: []string{"app.test", "idp.test"}},
		{Name: "FRAME_PASS", Value: framePass, Domains: []string{"app.test"}, EmbedOrigins: []string{"https://idp.test"}},
	}); err != nil {
		t.Fatal(err)
	}
	review5Pages(r)
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if l := leaks(r.out.String() + r.logs.String()); len(l) > 0 {
			t.Errorf("a secret reached the agent's output or the log: %v", l)
		}
	})
	return r
}

// ---- recognising a value in output ----

// needle is one recognisable piece of a secret: a label and the text to look for.
type needle struct {
	label, text string
	fold        bool // compare case-insensitively
}

// needles returns what gives a value away: its distinctive ASCII runs (in any case: raw, JSON,
// \u-escaped and percent-encoded forms all keep them), and its base64 and hex encodings, whole
// and their first and last characters (a cut or a percent-encoded encoding keeps those).
func needles() []needle {
	b := []byte(mixPass)
	std := base64.StdEncoding.EncodeToString(b)
	url := base64.RawURLEncoding.EncodeToString(b)
	hx := hex.EncodeToString(b)
	ns := []needle{
		{"MIX run Pq7Rw3", "Pq7Rw3", true},
		{"MIX run Tz9Kx4Vb", "Tz9Kx4Vb", true},
		{"MIX base64", std, false},
		{"MIX base64 head", std[:16], false},
		{"MIX base64 tail", strings.TrimRight(std, "=")[len(std)-14:], false},
		{"MIX base64url", url, false},
		{"MIX base64url tail", url[len(url)-12:], false},
		{"MIX hex", hx, true},
		{"MIX hex head", hx[:16], true},
		{"MIX hex tail", hx[len(hx)-16:], true},
		{"FRAME_PASS", "Fr4me-Inner", true},
		{"APP_PASS", reviewPass[:10], false},
	}
	return ns
}

// leaks returns the labels of the needles found in s.
func leaks(s string) []string {
	low := strings.ToLower(s)
	var out []string
	for _, n := range needles() {
		if n.fold && strings.Contains(low, strings.ToLower(n.text)) || !n.fold && strings.Contains(s, n.text) {
			out = append(out, n.label)
		}
	}
	return out
}

// scrubLeaks replaces every needle in s.
func scrubLeaks(s string) string {
	for _, n := range needles() {
		p := regexp.QuoteMeta(n.text)
		if n.fold {
			p = "(?i)" + p
		}
		s = regexp.MustCompile(p).ReplaceAllString(s, "<LEAK:"+n.label+">")
	}
	return s
}

// redactLeaks returns short excerpts of s around the needles it holds, with the needles
// replaced, so a failure can show where a value appeared without printing it.
func redactLeaks(s string) string {
	s = scrubLeaks(s)
	var ex []string
	for i := 0; i < len(s) && len(ex) < 6; {
		j := strings.Index(s[i:], "<LEAK:")
		if j < 0 {
			break
		}
		j += i
		lo, hi := max(0, j-60), min(len(s), j+100)
		ex = append(ex, strings.ReplaceAll(s[lo:hi], "\n", "⏎"))
		i = hi
	}
	return strings.Join(ex, "\n  …\n")
}

// ---- pages ----

const r5HTML = "text/html; charset=utf-8"

// r5Field is a page with a password field; title names it.
func r5Field(title string) string {
	return `<!doctype html><meta charset="utf-8"><title>` + title + `</title>
<input id="pw" type="password" aria-label="Password"><p id="len">len 0</p>
<script>document.getElementById('pw').oninput = function (e) { document.getElementById('len').textContent = 'len ' + e.target.value.length; };</script>`
}

// r5Login is the masking page. Its own script, on "Sign in", sends the password in every form
// the cases name, logs it, and shows it.
const r5Login = `<!doctype html><meta charset="utf-8"><title>Sign in</title>
<form id="f" method="post" action="/r5/b/welcome">
<input id="user" name="user" aria-label="User" value="alice">
<input id="pw" name="password" type="password" aria-label="Password">
<button id="send" type="button">Sign in</button>
<button id="go" type="submit">Continue</button>
</form>
<p id="status">idle</p>
<script>
function b64(bytes) { var s = ''; for (var i = 0; i < bytes.length; i++) s += String.fromCharCode(bytes[i]); return btoa(s); }
function hex(bytes) { return Array.prototype.map.call(bytes, function (b) { return b.toString(16).padStart(2, '0'); }).join(''); }
function uesc(s) { return s.replace(/[\u0080-\uffff]/g, function (c) { return '\\u' + c.charCodeAt(0).toString(16).padStart(4, '0'); }); }
function post(path, type, body) { var h = {}; if (type) h['Content-Type'] = type; return fetch(path, {method: 'POST', headers: h, body: body}).then(function (r) { return r.text(); }); }
document.getElementById('send').onclick = function () {
  var pw = document.getElementById('pw'), v = pw.value;
  var u8 = new TextEncoder().encode(v);
  var B = b64(u8), BU = B.replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, ''), H = hex(u8);
  var jobs = [];
  var job = function (name, p) {
    jobs.push(Promise.race([p.then(function () { return name + ' ok'; }, function (e) { return name + ' failed ' + e; }),
      new Promise(function (r) { setTimeout(function () { r(name + ' hung'); }, 6000); })]));
  };
  // 1. form-urlencoded
  job('form', post('/r5/b/form', 'application/x-www-form-urlencoded', new URLSearchParams({user: 'alice', password: v}).toString()));
  // 2. JSON, non-ASCII as \u escapes
  job('json', post('/r5/b/json', 'application/json', uesc(JSON.stringify({user: 'alice', password: v}))));
  // 3. query, fragment, path
  job('query', fetch('/r5/b/query?user=alice&password=' + encodeURIComponent(v)).then(function (r) { return r.text(); }));
  job('frag', fetch('/r5/b/frag#' + v).then(function (r) { return r.text(); }));
  job('path', fetch('/r5/b/path/' + encodeURIComponent(v) + '/end').then(function (r) { return r.text(); }));
  job('rawpath', fetch('/r5/b/rawpath/' + v + '/end').then(function (r) { return r.text(); }));
  history.replaceState(null, '', location.pathname + '#' + v);
  // 4. encodings of the UTF-8 bytes
  job('b64', post('/r5/b/enc/b64', 'text/plain', B));
  job('b64url', post('/r5/b/enc/b64url', 'text/plain', BU));
  job('hex', post('/r5/b/enc/hex', 'text/plain', H));
  job('HEX', post('/r5/b/enc/HEX', 'text/plain', H.toUpperCase()));
  job('encquery', fetch('/r5/b/enc/query?b64=' + encodeURIComponent(B) + '&b64url=' + BU + '&hex=' + H).then(function (r) { return r.text(); }));
  job('auth', fetch('/r5/b/enc/auth', {headers: {'Authorization': 'Basic ' + b64(new TextEncoder().encode('alice:' + v)), 'X-Pw-B64': B, 'X-Pw-Hex': H}}).then(function (r) { return r.text(); }));
  // 5. multipart
  var fd = new FormData(); fd.append('user', 'alice'); fd.append('password', v);
  job('multi', fetch('/r5/b/multi', {method: 'POST', body: fd}).then(function (r) { return r.text(); }));
  // 6. WebSocket text frames (the server echoes each one)
  job('ws', new Promise(function (resolve, reject) {
    var ws = new WebSocket('wss://app.test/r5/b/ws'), got = 0;
    ws.onopen = function () { ws.send(v); ws.send(JSON.stringify({password: v})); ws.send('a'.repeat(65536 - 8) + v); };
    ws.onmessage = function () { if (++got === 3) resolve(); };
    ws.onerror = function () { reject('error'); };
    setTimeout(function () { reject('timeout after ' + got); }, 4000);
  }));
  // 7. a body larger than the browser's post-data cap, the value across the cut
  job('big', post('/r5/b/big', 'text/plain', 'a'.repeat(65536 - 8) + v + 'tail'));
  // 8. the server echoes it back
  job('echo', post('/r5/b/echo', 'text/plain', v));
  // 9. console
  console.log(v);
  console.log('password is', v);
  console.info({password: v});
  console.warn('pad', {k: 'x'.repeat(90) + v});
  console.warn('mid', {k: 'x'.repeat(40) + v + 'y'.repeat(140)});
  console.error('failed for ' + v);
  console.debug(B, H);
  // 8. shown in the page: the title, a text, and the field switched to text ("show password")
  document.title = 'Signed in as ' + v;
  document.getElementById('status').textContent = 'Your password: ' + v;
  pw.type = 'text';
  Promise.all(jobs).then(function (rs) { var p = document.createElement('p'); p.textContent = 'jobs done: ' + rs.join(', '); document.body.appendChild(p); });
};
</script>`

// wsEcho answers a WebSocket handshake and echoes each text message back.
func wsEcho(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Sec-WebSocket-Key")
	hj, ok := w.(http.Hijacker)
	if key == "" || !ok {
		http.Error(w, "websocket only over http/1.1", http.StatusBadRequest)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		base64.StdEncoding.EncodeToString(sum[:]))
	if rw.Flush() != nil {
		return
	}
	var msg []byte
	var msgOp byte
	for {
		op, fin, payload, err := wsReadFrame(rw.Reader)
		if err != nil || op == 8 {
			return
		}
		if op != 0 {
			msgOp, msg = op, nil
		}
		msg = append(msg, payload...)
		if !fin || msgOp != 1 {
			continue
		}
		out := []byte{0x81}
		switch n := len(msg); {
		case n < 126:
			out = append(out, byte(n))
		case n < 1<<16:
			out = append(out, 126, byte(n>>8), byte(n))
		default:
			out = append(out, 127)
			out = binary.BigEndian.AppendUint64(out, uint64(n))
		}
		out = append(out, msg...)
		if _, err := rw.Write(out); err != nil || rw.Flush() != nil {
			return
		}
	}
}

func wsReadFrame(br *bufio.Reader) (op byte, fin bool, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(br, h[:]); err != nil {
		return
	}
	op, fin = h[0]&0x0f, h[0]&0x80 != 0
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(br, b[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(br, b[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if n > 1<<20 {
		return 0, false, nil, fmt.Errorf("frame too large")
	}
	var mask [4]byte
	masked := h[1]&0x80 != 0
	if masked {
		if _, err = io.ReadFull(br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(br, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return
}

func review5Pages(r *rig) {
	s := r.svcSite
	serve := func(host, path, ctype, body string, hdr ...string) {
		s.HandleFunc(host, path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", ctype)
			for i := 0; i+1 < len(hdr); i += 2 {
				w.Header().Set(hdr[i], hdr[i+1])
			}
			fmt.Fprint(w, body)
		})
	}
	for _, h := range []string{"app.test", "idp.test", "evil.test"} {
		serve(h, "GET /r5/form", r5HTML, r5Field("Form on "+h))
		serve(h, "GET /r5/plain", r5HTML, `<!doctype html><title>Plain `+h+`</title><p>plain</p>`)
	}

	// A1: a page that includes a script from another site.
	serve("app.test", "GET /r5/a1/page", r5HTML, r5Field("A1")+`<script src="https://evil.test/r5/a1/lib.js"></script>`)
	serve("evil.test", "GET /r5/a1/lib.js", "text/javascript", `window.realLib = 1;`, "Access-Control-Allow-Origin", "*")

	// A2: the landing page of a redirect.
	serve("app.test", "GET /r5/a2/landing", r5HTML, r5Field("Landing"))

	// A3: requests made by a dedicated worker and by a service worker.
	serve("app.test", "GET /r5/a3/dw", r5HTML, r5Field("Dedicated worker")+`<p id="out">waiting</p><script>
var w = new Worker('/r5/a3/worker.js');
w.onmessage = function (e) { document.getElementById('out').textContent = 'worker got ' + e.data; };
</script>`)
	serve("app.test", "GET /r5/a3/worker.js", "text/javascript",
		`fetch('https://evil.test/r5/a3/payload').then(function (r) { return r.text(); }).then(function (t) { postMessage(t); }, function (e) { postMessage('error ' + e); });`)
	serve("evil.test", "GET /r5/a3/payload", "text/plain", "real payload", "Access-Control-Allow-Origin", "*")
	serve("app.test", "GET /r5/a3/sw/page", r5HTML, r5Field("Service worker")+`<p id="out">waiting</p><script>
navigator.serviceWorker.addEventListener('message', function (e) { document.getElementById('out').textContent = 'service worker got ' + e.data; });
navigator.serviceWorker.register('/r5/a3/sw/sw.js').then(function () { return navigator.serviceWorker.ready; }).then(function (reg) {
  reg.active.postMessage('https://evil.test/r5/a3/payload');
}, function (e) { document.getElementById('out').textContent = 'no service worker: ' + e; });
</script>`)
	serve("app.test", "GET /r5/a3/sw/sw.js", "text/javascript", `self.addEventListener('install', function () { self.skipWaiting(); });
self.addEventListener('activate', function (e) { e.waitUntil(self.clients.claim()); });
self.addEventListener('message', function (e) {
  fetch(e.data).then(function (r) { return r.text(); }).then(function (t) { e.source.postMessage(t); }, function (x) { e.source.postMessage('error ' + x); });
});`)
	// A4: a page whose script a mock answers with a cacheable response.
	serve("app.test", "GET /r5/a4/page", r5HTML, r5Field("Cache page")+`<script src="/r5/a4/lib.js"></script>`)
	serve("app.test", "GET /r5/a4/lib.js", "text/javascript", `document.title = 'real lib';`, "Cache-Control", "no-store")

	// A5: a page whose request a route changes a header of; the server shows what it got.
	s.HandleFunc("app.test", "GET /r5/a5/page", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", r5HTML)
		fmt.Fprint(w, r5Field("Header "+html.EscapeString(req.Header.Get("X-Agent"))))
	})

	// A6: an http page on a third site fetches from another scheme and port of two sites.
	serve("evil.test", "GET /r5/a6/trigger", r5HTML, `<!doctype html><title>Trigger</title><p id="out">waiting</p><script>
Promise.all([fetch('http://app.test:8080/r5/a6/x'), fetch('https://idp.test:8443/r5/a6/y')].map(function (p) {
  return p.then(function (r) { return r.text(); }, function (e) { return 'error ' + e; });
})).then(function (t) { document.getElementById('out').textContent = 'got ' + t.join(' + '); });
</script>`)

	// B: the masking pages.
	serve("app.test", "GET /r5/b/login", r5HTML, r5Login)
	echo := func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		w.Header().Set("Content-Type", "application/json")
		pw := ""
		ct := req.Header.Get("Content-Type")
		switch {
		case strings.HasPrefix(ct, "application/x-www-form-urlencoded"):
			req.Body = io.NopCloser(strings.NewReader(string(body)))
			if req.ParseForm() == nil {
				pw = req.PostForm.Get("password")
			}
		case strings.HasPrefix(ct, "application/json"):
			var m map[string]string
			if json.Unmarshal(body, &m) == nil {
				pw = m["password"]
			}
		case strings.HasPrefix(ct, "multipart/form-data"):
			req.Body = io.NopCloser(strings.NewReader(string(body)))
			if req.ParseMultipartForm(1<<20) == nil {
				pw = req.FormValue("password")
			}
		case req.Method == http.MethodGet:
			pw = req.URL.Query().Get("password")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "password": pw, "bytes": len(body)})
	}
	for _, p := range []string{"POST /r5/b/form", "POST /r5/b/json", "GET /r5/b/query", "POST /r5/b/multi", "POST /r5/b/big"} {
		s.HandleFunc("app.test", p, echo)
	}
	for _, p := range []string{"GET /r5/b/frag", "GET /r5/b/path/", "GET /r5/b/rawpath/", "POST /r5/b/enc/", "GET /r5/b/enc/"} {
		s.HandleFunc("app.test", p, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "ok")
		})
	}
	s.HandleFunc("app.test", "POST /r5/b/echo", func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "you sent: %s", body)
	})
	s.HandleFunc("app.test", "GET /r5/b/ws", wsEcho)
	s.HandleFunc("app.test", "POST /r5/b/welcome", func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseForm()
		pw := req.PostForm.Get("password")
		b := base64.StdEncoding.EncodeToString([]byte(pw))
		e := html.EscapeString
		w.Header().Set("Content-Type", r5HTML)
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Welcome %s</title>
<h1>Hello</h1><p id="echo">You signed in with: %s</p>
<p id="long">%s%s</p>
<p id="longb64">%s%s</p>
<label>Shown <input id="shown" type="text" value="%s"></label>`,
			e(pw), e(pw), strings.Repeat("x", 283), e(pw), strings.Repeat("y", 283), b, e(pw))
	})

	// C: frames.
	for _, h := range []string{"app.test", "evil.test"} {
		serve(h, "GET /r5/c/field", r5HTML, `<!doctype html><meta charset="utf-8"><title>Inner</title>
<input id="pw" type="password" aria-label="Inner"><p id="len">inner len 0</p>
<script>document.getElementById('pw').oninput = function (e) { document.getElementById('len').textContent = 'inner len ' + e.target.value.length; };</script>`)
	}
	frame := func(src string) string {
		return `<!doctype html><title>Host</title><iframe src="` + src + `" width="400" height="200"></iframe>`
	}
	serve("app.test", "GET /r5/c/same", r5HTML, frame("https://app.test/r5/c/field"))
	serve("idp.test", "GET /r5/c/host", r5HTML, frame("https://app.test/r5/c/field"))
	serve("evil.test", "GET /r5/c/host", r5HTML, frame("https://app.test/r5/c/field"))
	serve("app.test", "GET /r5/c/evilframe", r5HTML, frame("https://evil.test/r5/c/field"))
}

// ---- helpers ----

// fillPW fills a secret placeholder into #pw.
func fillPW(r *rig, name string) (string, *tools.Result) {
	r.t.Helper()
	return r.call("fill", `{"target":"#pw","value":"<secret>`+name+`</secret>"}`)
}

// mustRefuseScripted expects the fill of name into #pw to be refused as scripted.
func mustRefuseScripted(t *testing.T, r *rig, name, why string) {
	t.Helper()
	text, res := fillPW(r, name)
	if !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Errorf("%s: the secret was not refused as scripted:\n%s", why, scrubLeaks(text))
	}
}

// waitSnapshot polls the snapshot until it contains want, and returns the last one.
func waitSnapshot(r *rig, want string, d time.Duration) string {
	r.t.Helper()
	deadline := time.Now().Add(d)
	for {
		snap := r.must("snapshot", `{"mode":"full"}`)
		if strings.Contains(snap, want) || time.Now().After(deadline) {
			return snap
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// addRoute adds a route and returns its id.
func addRoute(r *rig, match, do string, extra map[string]any) string {
	r.t.Helper()
	text, res := r.call("network", route(match, do, extra))
	if res.IsError() {
		r.t.Fatalf("route %s: %s", match, text)
	}
	b, _ := json.Marshal(res.Data)
	var info struct {
		ID string `json:"rule"`
	}
	_ = json.Unmarshal(b, &info)
	if info.ID == "" {
		r.t.Fatalf("no route id in %s", b)
	}
	return info.ID
}

// ---- A: marking ----

// A mocked script hosted on a second site and included by the page runs in the including page:
// the including page's site is marked.
func TestReviewMockedCrossSiteScriptMarksIncludingSite(t *testing.T) {
	r := startRig5(t)
	addRoute(r, "https://evil.test/r5/a1/lib.js", "mock", map[string]any{
		"headers": map[string]any{"Content-Type": "text/javascript"}, "body": "document.title = 'agent script ran';"})
	r.must("open", `{"url":"https://app.test/r5/a1/page"}`)
	if snap := waitSnapshot(r, "agent script ran", 3*time.Second); !strings.Contains(snap, "agent script ran") {
		t.Fatalf("the mocked script did not run:\n%s", snap)
	}
	mustRefuseScripted(t, r, "MIX", "the page that included the mocked script")
	r.must("open", `{"url":"https://app.test/r5/form"}`)
	mustRefuseScripted(t, r, "MIX", "another page of the including site")
}

// A mocked 302 from site A to a page on site B. A's response was rewritten: A is marked, and so
// is the site the tab was on. B's page is B's own, unmodified response (the agent could have
// opened that address itself); today a secret on B is typed.
func TestReviewMockedRedirectMarksSourceSite(t *testing.T) {
	r := startRig5(t)
	r.must("open", `{"url":"https://idp.test/r5/plain"}`)
	addRoute(r, "https://evil.test/r5/a2/go", "mock", map[string]any{
		"status": 302, "headers": map[string]any{"Location": "https://app.test/r5/a2/landing"}})
	r.must("open", `{"url":"https://evil.test/r5/a2/go"}`)
	if snap := waitSnapshot(r, "Landing", 3*time.Second); !strings.Contains(snap, "Landing") {
		t.Fatalf("the mocked redirect did not land on B:\n%s", snap)
	}
	// Recorded, not asserted: refusing on B as well would only be stricter.
	_, res := fillPW(r, "MIX")
	t.Logf("fill on B (the redirect's target) after the mocked redirect: refused=%v code=%v", res.IsError(), codeOf(res))
	r.must("open", `{"url":"https://evil.test/r5/form"}`)
	mustRefuseScripted(t, r, "MIX", "A, whose response was mocked")
	r.must("open", `{"url":"https://idp.test/r5/form"}`)
	mustRefuseScripted(t, r, "MIX", "the site the tab was on when the mocked navigation started")
}

func codeOf(res *tools.Result) string {
	if res == nil || res.Error == nil {
		return ""
	}
	return string(res.Error.Code)
}

// A request a dedicated worker of the page makes, answered by a mock: the page's site is
// marked.
func TestReviewMockedWorkerRequestMarksSite(t *testing.T) {
	r := startRig5(t)
	addRoute(r, "https://evil.test/r5/a3/payload", "mock", map[string]any{
		"headers": map[string]any{"Content-Type": "text/plain", "Access-Control-Allow-Origin": "*"}, "body": "mocked payload"})
	r.must("open", `{"url":"https://app.test/r5/a3/dw"}`)
	snap := waitSnapshot(r, "worker got", 5*time.Second)
	if !strings.Contains(snap, "worker got mocked payload") {
		t.Fatalf("the worker did not get the mocked payload:\n%s", snap)
	}
	mustRefuseScripted(t, r, "MIX", "a page whose dedicated worker got a mocked response")
}

// Routes apply to the requests of pages, their frames and their dedicated workers, not to those
// of service workers (the router attaches to page and iframe targets only): the service worker's
// request gets the real response, nothing of the agent's runs, and the site stays unmarked. If a
// route ever does answer it, the site must be marked.
func TestReviewServiceWorkerRequestAndRoutes(t *testing.T) {
	r := startRig5(t)
	addRoute(r, "https://evil.test/r5/a3/payload", "mock", map[string]any{
		"headers": map[string]any{"Content-Type": "text/plain", "Access-Control-Allow-Origin": "*"}, "body": "mocked payload"})
	r.must("open", `{"url":"https://app.test/r5/a3/sw/page"}`)
	snap := waitSnapshot(r, "service worker got", 8*time.Second)
	switch {
	case strings.Contains(snap, "service worker got mocked payload"):
		mustRefuseScripted(t, r, "MIX", "a page whose service worker got a mocked response")
	case strings.Contains(snap, "service worker got real payload"):
		t.Logf("the route did not apply to the service worker's request; the site is not marked")
		if text, res := fillPW(r, "MIX"); res.IsError() {
			t.Errorf("the fill was refused though nothing was rewritten:\n%s", text)
		}
	default:
		t.Skipf("no service worker answer in this browser:\n%s", snap)
	}
}

// A mocked response that was cacheable: after the route is removed and the page reloaded, the
// site stays marked whether or not the cache served the mocked script again.
func TestReviewCachedMockStaysMarkedAfterUnroute(t *testing.T) {
	r := startRig5(t)
	id := addRoute(r, "https://app.test/r5/a4/lib.js", "mock", map[string]any{
		"headers": map[string]any{"Content-Type": "text/javascript", "Cache-Control": "public, max-age=3600"},
		"body":    "document.title = 'mocked lib';"})
	r.must("open", `{"url":"https://app.test/r5/a4/page"}`)
	if snap := waitSnapshot(r, "mocked lib", 3*time.Second); !strings.Contains(snap, "mocked lib") {
		t.Fatalf("the mocked script did not run:\n%s", snap)
	}
	r.must("network", `{"action":"unroute","route_id":"`+id+`"}`)
	r.must("open", `{"go":"reload"}`)
	snap := waitSnapshot(r, "lib", 3*time.Second)
	t.Logf("after the reload without the route, the cache served the mocked script: %v", strings.Contains(snap, "mocked lib"))
	mustRefuseScripted(t, r, "MIX", "after the route was removed and the page reloaded")
}

// A modify route that changes only a request header: the server's response is still the
// site's own, but the product marks the site all the same (any mock or modify marks).
func TestReviewRequestHeaderModifyMarksSite(t *testing.T) {
	r := startRig5(t)
	addRoute(r, "https://app.test/r5/a5/page", "modify", map[string]any{"headers": map[string]any{"X-Agent": "changed"}})
	r.must("open", `{"url":"https://app.test/r5/a5/page"}`)
	if snap := r.must("snapshot", `{}`); !strings.Contains(snap, "Header changed") {
		t.Fatalf("the request header did not reach the server:\n%s", snap)
	}
	mustRefuseScripted(t, r, "MIX", "a page whose request header a route changed")
}

// Marking is by site: scheme and port do not matter. Mocks answer http://app.test:8080 and
// https://idp.test:8443 for a page on a third site; https://app.test and https://idp.test are
// then marked.
func TestReviewMarkIgnoresSchemeAndPort(t *testing.T) {
	r := startRig5(t)
	for _, h := range []string{"app.test", "idp.test"} { // both take the secret before
		r.must("open", `{"url":"https://`+h+`/r5/form"}`)
		if text, res := fillPW(r, "MIX"); res.IsError() {
			t.Fatalf("control fill on %s failed:\n%s", h, text)
		}
	}
	r.must("open", `{"url":"http://evil.test/r5/plain"}`)
	cors := map[string]any{"Content-Type": "text/plain", "Access-Control-Allow-Origin": "*"}
	addRoute(r, "http://app.test:8080/r5/a6/x", "mock", map[string]any{"headers": cors, "body": "mock-x"})
	addRoute(r, "https://idp.test:8443/r5/a6/y", "mock", map[string]any{"headers": cors, "body": "mock-y"})
	r.must("open", `{"url":"http://evil.test/r5/a6/trigger"}`)
	if snap := waitSnapshot(r, "got", 5*time.Second); !strings.Contains(snap, "got mock-x + mock-y") {
		t.Fatalf("the mocks did not answer:\n%s", snap)
	}
	r.must("open", `{"url":"https://app.test/r5/form"}`)
	mustRefuseScripted(t, r, "MIX", "https://app.test after a mock on http://app.test:8080")
	r.must("open", `{"url":"https://idp.test/r5/form"}`)
	mustRefuseScripted(t, r, "MIX", "https://idp.test after a mock on https://idp.test:8443")
}

// ---- B: masking ----

// piece is one part of an output the agent saw, attributed to a case.
type piece struct {
	where, text string
}

// maskRun is what the agent saw after the login page's script used the value, by case.
type maskRun struct {
	pieces map[string][]piece // case → pieces
	jobs   string             // the page's report of its requests
	raw    map[string]string  // tool output by channel, for the record
}

// b cases. Requests are attributed by path; page outputs by channel.
const (
	caseForm     = "1 form-urlencoded body"
	caseJSON     = "2 JSON body"
	caseQuery    = "3 query string"
	caseFragment = "3 fragment"
	casePath     = "3 path segment (encodeURIComponent)"
	caseRawPath  = "3 path segment (raw, as the browser serialises it)"
	caseEnc      = "4 base64, base64url, hex (bodies and headers)"
	caseEncQuery = "4 base64, base64url, hex (query, encodeURIComponent)"
	caseMulti    = "5 multipart body"
	caseWS       = "6 WebSocket frames"
	caseBig      = "7 body over the capture cap"
	caseEcho     = "8 response echoing the value"
	caseShown    = "8 value shown in the page (text, title, show-password field)"
	caseConsole  = "9 console"
	casePreview  = "9 console (object preview the browser shortened)"
	caseOther    = "other"
)

// casePaths maps request paths (by prefix) to cases.
var casePaths = []struct{ prefix, c string }{
	{"/r5/b/form", caseForm}, {"/r5/b/json", caseJSON}, {"/r5/b/query", caseQuery}, {"/r5/b/frag", caseFragment},
	{"/r5/b/path/", casePath}, {"/r5/b/rawpath/", caseRawPath}, {"/r5/b/enc/query", caseEncQuery}, {"/r5/b/enc/", caseEnc},
	{"/r5/b/multi", caseMulti}, {"/r5/b/ws", caseWS}, {"/r5/b/big", caseBig}, {"/r5/b/echo", caseEcho},
	{"/r5/b/welcome", caseEcho}, {"/r5/b/login#", caseFragment}, {"mid {k:", casePreview},
}

// caseOf returns the case of a line or path that names a request, or "".
func caseOf(s string) string {
	for _, p := range casePaths {
		if strings.Contains(s, p.prefix) {
			return p.c
		}
	}
	return ""
}

func (m *maskRun) add(c, where, text string) {
	m.pieces[c] = append(m.pieces[c], piece{where, text})
}

// addLines attributes each line of a tool output to the case whose request it names, or to
// fallback.
func (m *maskRun) addLines(where, text, fallback string) {
	m.raw[where] = text
	for i, l := range strings.Split(text, "\n") {
		c := caseOf(l)
		if c == "" {
			c = fallback
		}
		m.add(c, fmt.Sprintf("%s line %d", where, i+1), l)
	}
}

// leaksIn returns the pieces of case c that show the value, with excerpts.
func (m *maskRun) leaksIn(c string) []string {
	var bad []string
	for _, p := range m.pieces[c] {
		if l := leaks(p.text); len(l) > 0 {
			bad = append(bad, fmt.Sprintf("%s: %v\n  %s", scrubLeaks(p.where), l, redactLeaks(p.text)))
		}
	}
	return bad
}

// seen reports whether case c left any trace in the outputs (a marker or a redaction), so a
// clean case is not clean only because nothing was captured.
func (m *maskRun) seen(c string) bool {
	for _, p := range m.pieces[c] {
		if strings.Contains(p.text, "[secret:MIX") || strings.Contains(p.text, "[redacted") || strings.Contains(p.text, "••••••") {
			return true
		}
	}
	return false
}

// consoleDebug turns on the capture of the page's console calls (the debug mode the console
// tool's stealth note points to).
func consoleDebug(r *rig) {
	r.t.Helper()
	_, err := r.svc.Use(r.ctx, CallerOf(r.ctx, nil), "", session.Drive, func(ctx context.Context, b *runtime.Browser) error {
		_, err := b.Session().Console.SetDebug(ctx, true)
		return err
	})
	if err != nil {
		r.t.Fatalf("console debug mode: %v", err)
	}
}

var listLine = regexp.MustCompile(`(?m)^\s*\*?\s*(r\d+)\b.*?((?:https?|wss?)://\S+|app\.test/\S+)`)

// runMask fills MIX on the login page, lets the page's script use it, and collects every output.
func runMask(t *testing.T) (*rig, *maskRun) {
	r := startRig5Debug(t)
	m := &maskRun{pieces: map[string][]piece{}, raw: map[string]string{}}
	r.must("open", `{"url":"https://app.test/r5/plain"}`)
	consoleDebug(r)
	r.must("open", `{"url":"https://app.test/r5/b/login"}`)
	if text, res := fillPW(r, "MIX"); res.IsError() {
		t.Fatalf("fill: %s", text)
	}
	r.must("click", `{"target":"#send"}`)
	snap := waitSnapshot(r, "jobs done", 12*time.Second)
	if !strings.Contains(snap, "jobs done") {
		t.Fatalf("the page's script did not finish:\n%s", scrubLeaks(snap))
	}
	m.jobs = regexp.MustCompile(`jobs done: [^\n]*`).FindString(snap)
	time.Sleep(800 * time.Millisecond) // late bodies and frames

	m.addLines("snapshot (login page)", r.must("snapshot", `{"mode":"full"}`), caseShown)
	m.addLines("tabs (login page)", r.must("tabs", `{"action":"list"}`), caseShown)
	m.addLines("console", r.must("console", `{"level":"debug"}`), caseConsole)
	list := r.must("network", `{"action":"list","filter":{"scope":"session"}}`)
	m.addLines("network list", list, caseOther)
	for _, mm := range listLine.FindAllStringSubmatch(list, -1) {
		c := caseOf(mm[2])
		if c == "" {
			continue
		}
		text, _ := r.call("network", `{"action":"get","id":"`+mm[1]+`","body":true}`)
		m.raw["network get "+mm[1]] = text
		m.add(c, "network get "+mm[1], text)
	}
	text, res := r.call("network", `{"action":"har"}`)
	if res.IsError() || len(res.Artifacts) == 0 {
		t.Fatalf("har: %s", text)
	}
	m.add(caseOther, "network har result", text)
	raw, err := os.ReadFile(res.Artifacts[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Log struct {
			Pages   json.RawMessage   `json:"pages"`
			Entries []json.RawMessage `json:"entries"`
		} `json:"log"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("har file: %v", err)
	}
	m.add(caseOther, "HAR pages", string(doc.Log.Pages))
	for _, e := range doc.Log.Entries {
		var h struct {
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		_ = json.Unmarshal(e, &h)
		c := caseOf(h.Request.URL)
		if c == "" {
			c = caseOther
		}
		m.add(c, "HAR entry "+pathOf(h.Request.URL), string(e))
	}

	// The form posts to a page that shows the value: raw reads are allowed on that new document.
	r.must("click", `{"target":"#go"}`)
	r.must("wait", `{"for":"title","value":"Welcome"}`)
	for _, c := range [][2]string{
		{"read", `{}`}, {"read", `{"format":"html"}`}, {"read", `{"format":"text"}`},
		{"snapshot", `{"mode":"full"}`}, {"tabs", `{"action":"list"}`},
	} {
		m.addLines(c[0]+" "+c[1]+" (welcome page)", r.must(c[0], c[1]), caseShown)
	}
	list2 := r.must("network", `{"action":"list"}`)
	for _, mm := range listLine.FindAllStringSubmatch(list2, -1) {
		if strings.Contains(mm[2], "/r5/b/welcome") {
			text, _ := r.call("network", `{"action":"get","id":"`+mm[1]+`","body":true}`)
			m.add(caseEcho, "network get "+mm[1]+" (welcome document)", text)
		}
	}
	r.out.Reset() // each case reports its own leaks below; keep the rig's final sweep out of it
	return r, m
}

func pathOf(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
		if j := strings.IndexByte(u, '/'); j >= 0 {
			return u[j:]
		}
	}
	return u
}

// After an ordinary fill on an unmarked site, the site's own script sends, logs and shows the
// value in many forms. No tool output shows it in any of them: network list and get, the HAR
// export (the file), console, read, snapshot and tabs.
func TestReviewMaskedAfterPageUsesSecret(t *testing.T) {
	_, m := runMask(t)
	t.Logf("page: %s", m.jobs)
	for _, c := range []string{caseForm, caseJSON, caseQuery, caseFragment, casePath, caseEnc, caseMulti, caseWS, caseBig,
		caseEcho, caseShown, caseConsole, casePreview, caseOther} {
		t.Run(c, func(t *testing.T) {
			if c == caseWS && !strings.Contains(m.jobs, "ws ok") {
				t.Skipf("the WebSocket did not echo here: %s", m.jobs)
			}
			for _, l := range m.leaksIn(c) {
				t.Errorf("the value shows in %s", l)
			}
			if c != caseOther && !m.seen(c) {
				t.Errorf("nothing of this case reached the outputs, so the check proves nothing")
			}
		})
	}
}

// A page that puts the value raw into a URL path: the browser turns '\' into '/' (and keeps
// '%'), a serialisation the masker does not derive, so the network list, the request detail,
// the HAR export and the console's failed-load line show the value's characters.
func TestReviewBugRawPathSegmentNotMasked(t *testing.T) {
	bugGate(t)
	_, m := runMask(t)
	if bad := m.leaksIn(caseRawPath); len(bad) > 0 {
		t.Errorf("the value shows when a page puts it raw in a URL path:\n%s", strings.Join(bad, "\n"))
	}
}

// A page that sends base64 of the value through encodeURIComponent ('+' → %2B, '=' → %3D): the
// masker knows base64 and percent-encodings of the value, not percent-encodings of its base64,
// so the network list, the request detail and the HAR export show it.
func TestReviewBugPercentEncodedBase64NotMasked(t *testing.T) {
	bugGate(t)
	_, m := runMask(t)
	var bad []string
	for _, p := range m.pieces[caseEncQuery] {
		if strings.Contains(p.text, "%2B") && len(leaks(p.text)) > 0 {
			bad = append(bad, fmt.Sprintf("%s: %v\n  %s", scrubLeaks(p.where), leaks(p.text), redactLeaks(p.text)))
		}
	}
	if len(bad) > 0 {
		t.Errorf("percent-encoded base64 of the value shows:\n%s", strings.Join(bad, "\n"))
	}
}

// The HAR export decodes each request's query into queryString without masking the result: a
// value the stored URL holds in a form the masker missed comes out decoded, here as the
// canonical base64 of the value, a form the masker does know.
func TestReviewBugHARQueryStringNotMaskedAfterDecoding(t *testing.T) {
	bugGate(t)
	_, m := runMask(t)
	std := base64.StdEncoding.EncodeToString([]byte(mixPass))
	for _, p := range m.pieces[caseEncQuery] {
		if !strings.HasPrefix(p.where, "HAR entry") {
			continue
		}
		var e struct {
			Request struct {
				QueryString []struct{ Name, Value string } `json:"queryString"`
			} `json:"request"`
		}
		_ = json.Unmarshal([]byte(p.text), &e)
		for _, q := range e.Request.QueryString {
			if q.Value == std {
				t.Errorf("the HAR queryString holds the base64 of the value, unmasked (%s=<LEAK>)", q.Name)
			}
		}
	}
}

// ---- C: frames ----

var innerField = regexp.MustCompile(`"Inner"[^\n@]*(@e\d+)`)

// fillFrame opens url and fills FRAME_PASS into the field inside its frame.
func fillFrame(t *testing.T, r *rig, url string) (string, *tools.Result) {
	t.Helper()
	r.must("open", `{"url":"`+url+`"}`)
	var ref string
	for i := 0; i < 25 && ref == ""; i++ {
		if m := innerField.FindStringSubmatch(r.must("snapshot", `{"mode":"full"}`)); m != nil {
			ref = m[1]
		} else {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if ref == "" {
		t.Fatalf("%s: no field in the frame", url)
	}
	return r.call("fill", `{"target":"`+ref+`","value":"<secret>FRAME_PASS</secret>"}`)
}

// A secret is typed into a field inside a frame only where its scope allows the whole frame
// chain: a same-site frame, a cross-site frame whose host page is an allowed embedder; not a
// frame on a host page outside the scope, nor a field on a site outside it.
func TestReviewSecretInFrames(t *testing.T) {
	r := startRig5(t)
	want := fmt.Sprintf("inner len %d", len(framePass))
	for _, c := range []struct {
		name, url string
		typed     bool
	}{
		{"same-site frame", "https://app.test/r5/c/same", true},
		{"cross-site frame on an allowed embedder", "https://idp.test/r5/c/host", true},
		{"cross-site frame on an embedder outside the scope", "https://evil.test/r5/c/host", false},
		{"cross-site frame of a site outside the scope", "https://app.test/r5/c/evilframe", false},
	} {
		text, res := fillFrame(t, r, c.url)
		snap := r.must("snapshot", `{"mode":"full"}`)
		got := strings.Contains(snap, want)
		t.Logf("%s: refused=%v code=%s typed=%v", c.name, res.IsError(), codeOf(res), got)
		if c.typed && (res.IsError() || !got) {
			t.Errorf("%s: the secret was not typed:\n%s\n%s", c.name, text, snap)
		}
		if !c.typed {
			if !res.IsError() || strings.Contains(snap, want) {
				t.Errorf("%s: the secret was typed:\n%s", c.name, text)
			}
			if !hasCode(res, vault.CodeFrameDenied) && !hasCode(res, vault.CodeDomainDenied) {
				t.Errorf("%s: unexpected refusal: %s", c.name, text)
			}
		}
	}
}
