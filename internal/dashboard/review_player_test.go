package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// reviewProxy sits in front of the test site's proxy and notes every host the browser asks it
// for (CONNECT targets and absolute-URI requests), so a connection that never becomes an HTTP
// request (a preconnect) is seen too.
type reviewProxy struct {
	ln    net.Listener
	mu    sync.Mutex
	hosts []string
}

func startReviewProxy(t *testing.T, upstream string) *reviewProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &reviewProxy{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c, upstream)
		}
	}()
	return p
}

func (p *reviewProxy) serve(c net.Conn, upstream string) {
	defer c.Close()
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	if f := strings.Fields(line); len(f) >= 2 {
		host := f[1]
		if f[0] != http.MethodConnect {
			host = strings.TrimPrefix(strings.TrimPrefix(host, "http://"), "https://")
		}
		p.mu.Lock()
		p.hosts = append(p.hosts, f[0]+" "+host)
		p.mu.Unlock()
	}
	u, err := net.Dial("tcp", strings.TrimPrefix(upstream, "http://"))
	if err != nil {
		return
	}
	defer u.Close()
	if _, err := io.WriteString(u, line); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(u, br); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, u); done <- struct{}{} }()
	<-done
}

func (p *reviewProxy) seen(sub string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, h := range p.hosts {
		if strings.Contains(h, sub) {
			out = append(out, h)
		}
	}
	return out
}

// reviewRecording is a full snapshot of a page whose head holds the hints real sites put there
// and rrweb keeps (slimDOMOptions "all" drops only script preloads, favicons and some metas).
func reviewRecording(head ...map[string]any) []map[string]any {
	n := 100
	id := func() int { n++; return n }
	text := func(s string) map[string]any { return map[string]any{"type": 3, "textContent": s, "id": id()} }
	elem := func(tag string, attrs map[string]any, kids ...map[string]any) map[string]any {
		if kids == nil {
			kids = []map[string]any{}
		}
		return map[string]any{"type": 2, "tagName": tag, "attributes": attrs, "childNodes": kids, "id": id()}
	}
	for _, h := range head {
		h["id"] = id()
		h["type"] = 2
		h["childNodes"] = []map[string]any{}
	}
	doc := map[string]any{"type": 0, "id": id(), "childNodes": []map[string]any{
		elem("html", map[string]any{},
			elem("head", map[string]any{}, head...),
			elem("body", map[string]any{}, elem("p", map[string]any{"id": "hello"}, text("Hello replay")))),
	}}
	return []map[string]any{
		{"type": 4, "timestamp": 1000, "data": map[string]any{"href": "https://shop.example/", "width": 800, "height": 600}},
		{"type": 2, "timestamp": 1001, "data": map[string]any{"node": doc, "initialOffset": map[string]any{"left": 0, "top": 0}}},
	}
}

func link(attrs map[string]any) map[string]any {
	return map[string]any{"tagName": "link", "attributes": attrs}
}

// replayInPlayer frames /ui/player as the dashboard does, hands it events and waits until the
// replay shows them; it returns what the front proxy saw and the paths the dashboard was asked
// for.
func replayInPlayer(t *testing.T, events []map[string]any) (*reviewProxy, func() []string) {
	t.Helper()
	chrometest.Require(t)
	site := testsite.Start(t)
	h := New(Options{Backend: &fakeBackend{}, Version: "test"})
	t.Cleanup(h.Close)
	var mu sync.Mutex
	var paths []string
	site.Handle("app.test", "/ui/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path+" fetch-dest="+r.Header.Get("Sec-Fetch-Dest"))
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	evs, _ := json.Marshal(events)
	site.HandleFunc("app.test", "GET /host", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><title>host</title><link rel="icon" href="data:,">
<iframe id="p" sandbox="allow-scripts allow-same-origin" src="/ui/player" style="width:900px;height:700px"></iframe>
<script>
var events = %s;
addEventListener('message', function (e) {
  var f = document.getElementById('p');
  if (e.source !== f.contentWindow || !e.data || e.data.type !== 'ready') return;
  f.contentWindow.postMessage({ type: 'load', events: events }, location.origin);
  setTimeout(function () { f.contentWindow.postMessage({ type: 'seek', ts: 5000 }, location.origin); }, 300);
});
</script>`, evs)
	})
	px := startReviewProxy(t, site.ProxyURL())
	o := chrometest.Options(t, site)
	for i, a := range o.ExtraArgs {
		if strings.HasPrefix(a, "--proxy-server=") {
			o.ExtraArgs[i] = "--proxy-server=http://" + px.ln.Addr().String()
		}
	}
	b := chrometest.Launch(t, o)
	m := targets.New(b.Conn(), targets.Options{})
	t.Cleanup(m.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	tg, err := m.Open(ctx, "", targets.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := cdproto.Call(ctx, tg.Session(), page.Navigate, page.NavigateParams{URL: "https://app.test/host"}); err != nil || res.ErrorText != "" {
		t.Fatalf("navigate: %v %v", err, res)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := strings.Join(paths, "\n")
		mu.Unlock()
		if strings.Contains(got, "/ui/assets/player.js") {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(3 * time.Second) // the replay, and anything it would load
	return px, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// A recording replayed in the player makes the operator's browser open a connection to a third
// party: rrweb keeps <link rel=preconnect> (common on real sites: fonts, analytics, ad CDNs),
// the replayer rebuilds it in the inner frame, and the player's Content-Security-Policy does not
// cover preconnects. A hostile site learns that, when and from where an operator watches the
// recording; any site's hints reach their hosts.
func TestReviewPlayerPreconnectsToRecordedHosts(t *testing.T) {
	px, _ := replayInPlayer(t, reviewRecording(
		link(map[string]any{"rel": "preconnect", "href": "https://evil.test/"}),
		link(map[string]any{"rel": "dns-prefetch", "href": "https://evil.test/"}),
	))
	if hits := px.seen("evil.test"); len(hits) > 0 {
		t.Errorf("replaying the recording made the operator's browser connect to the recorded site's host: %v", hits)
	}
}

// A recording can make the operator's browser send credentialed GETs to the dashboard's own
// API: the inner frame has the dashboard's origin, the player's policy allows script-src 'self',
// and a <link rel=preload as=Script> is fetched under script-src with the dashboard cookie.
// rrweb's slimDOM drops a script preload only when its as attribute is exactly "script", so a page
// that writes "Script" (as is case-insensitive) keeps it in the recording. No dashboard GET
// changes state today, so this is a request the policy was meant to rule out, not an exploit.
func TestReviewPlayerFetchesDashboardURLs(t *testing.T) {
	_, paths := replayInPlayer(t, reviewRecording(
		link(map[string]any{"rel": "modulepreload", "href": "https://app.test/ui/api/sessions"}),
		link(map[string]any{"rel": "preload", "as": "Script", "href": "https://app.test/ui/api/me"}),
	))
	var api []string
	for _, p := range paths() {
		if strings.Contains(p, "/ui/api/") {
			api = append(api, p)
		}
	}
	if len(api) > 0 {
		t.Errorf("replaying the recording sent requests to the dashboard API: %v", api)
	}
}
