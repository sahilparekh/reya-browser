package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// hostileRecording is a recording of a page that tries to run script and load from another site
// in every way a replay could: an event handler, a script, a style sheet, an image, a background,
// a frame, a refresh and a form.
func hostileRecording() []map[string]any {
	n := 0
	id := func() int { n++; return n }
	text := func(s string) map[string]any { return map[string]any{"type": 3, "textContent": s, "id": id()} }
	elem := func(tag string, attrs map[string]any, kids ...map[string]any) map[string]any {
		if kids == nil {
			kids = []map[string]any{}
		}
		return map[string]any{"type": 2, "tagName": tag, "attributes": attrs, "childNodes": kids, "id": id()}
	}
	pwn := "document.documentElement.setAttribute('data-pwned','1')"
	doc := map[string]any{"type": 0, "id": id(), "childNodes": []map[string]any{
		elem("html", map[string]any{},
			elem("head", map[string]any{},
				elem("meta", map[string]any{"http-equiv": "refresh", "content": "0;url=https://evil.test/refresh"}),
				elem("link", map[string]any{"rel": "stylesheet", "href": "https://evil.test/sheet.css"}),
				elem("style", map[string]any{}, text("body{background:url(https://evil.test/bg.png)}"))),
			elem("body", map[string]any{"onload": pwn},
				elem("p", map[string]any{"id": "hello"}, text("Hello replay")),
				elem("img", map[string]any{"src": "https://evil.test/img.png", "onerror": pwn}),
				elem("script", map[string]any{}, text(pwn)),
				elem("iframe", map[string]any{"src": "https://evil.test/frame.html"}),
				elem("form", map[string]any{"action": "https://evil.test/form", "id": "f"}, elem("input", map[string]any{"name": "q"})),
				elem("a", map[string]any{"href": "javascript:" + pwn, "id": "a"}, text("link")))),
	}}
	return []map[string]any{
		{"type": 4, "timestamp": 1000, "data": map[string]any{"href": "https://app.test/hostile", "width": 800, "height": 600}},
		{"type": 2, "timestamp": 1001, "data": map[string]any{"node": doc, "initialOffset": map[string]any{"left": 0, "top": 0}}},
		{"type": 3, "timestamp": 1500, "data": map[string]any{"source": 0, "texts": []any{}, "attributes": []any{}, "removes": []any{},
			"adds": []any{map[string]any{"parentId": 2, "nextId": nil, "node": elem("img", map[string]any{"src": "x", "onerror": pwn})}}}},
	}
}

// The player, framed as the dashboard frames it, replays a hostile recording without running any
// of its script and without a single request to the recorded site, and cannot connect anywhere
// itself.
func TestChromePlayerSandbox(t *testing.T) {
	chrometest.Require(t)
	site := testsite.Start(t)
	h := New(Options{Backend: &fakeBackend{}, Version: "test"})
	t.Cleanup(h.Close)
	site.Handle("app.test", "/ui/", h)
	var hits atomic.Int64
	var hitPaths atomic.Value
	site.HandleFunc("evil.test", "/", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		hitPaths.Store(r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	evs, _ := json.Marshal(hostileRecording())
	site.HandleFunc("app.test", "GET /host", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><title>host</title><link rel="icon" href="data:,">
<iframe id="p" sandbox="allow-scripts allow-same-origin" src="/ui/player" style="width:900px;height:700px"></iframe>
<script>
var events = %s, state = { ready: false };
addEventListener('message', function (e) {
  var f = document.getElementById('p');
  if (e.source !== f.contentWindow || !e.data || e.data.type !== 'ready') return;
  state.ready = true;
  f.contentWindow.postMessage({ type: 'load', events: events }, location.origin);
  setTimeout(function () { f.contentWindow.postMessage({ type: 'seek', ts: 1500 }, location.origin); }, 300);
});
window.hostState = state;
</script>`, evs)
	})
	b := chrometest.Launch(t, chrometest.Options(t, site))
	reg, err := worlds.New(b.Conn(), worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	m := targets.New(b.Conn(), targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			reg.Track(tg.Session())
		}
	}})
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
	s := tg.Session()
	if res, err := cdproto.Call(ctx, s, page.Navigate, page.NavigateParams{URL: "https://app.test/host"}); err != nil || res.ErrorText != "" {
		t.Fatalf("navigate: %v %v", err, res)
	}

	// The player's frame: its own target when the browser isolates sandboxed frames, else a frame
	// of the page.
	type inner struct {
		Hello   string `json:"hello"`
		Pwned   bool   `json:"pwned"`
		Href    string `json:"href"`
		Sandbox string `json:"sandbox"`
		Frames  int    `json:"frames"`
		Imgs    int    `json:"imgs"`
	}
	const probe = `function () {
		var f = document.querySelector('#stage iframe');
		var d = f && f.contentDocument;
		if (!d || !d.getElementById('hello')) return null;
		return { hello: d.getElementById('hello').textContent, sandbox: f.getAttribute('sandbox'),
			pwned: d.documentElement.hasAttribute('data-pwned') || document.documentElement.hasAttribute('data-pwned'),
			href: d.location.href, frames: d.querySelectorAll('iframe').length, imgs: d.querySelectorAll('img').length };
	}`
	// where finds the player's frame: its own target if the browser runs it out of process, else
	// a frame of the page.
	where := func() (*cdp.Session, cdproto.FrameID) {
		for _, info := range m.Targets() {
			if info.Type == "iframe" && strings.HasSuffix(info.URL, "/ui/player") {
				if ft := m.Target(info.TargetID); ft != nil {
					return ft.Session(), ""
				}
			}
		}
		if ft, err := cdproto.Call(ctx, s, page.GetFrameTree, cdproto.Empty{}); err == nil {
			for _, c := range ft.FrameTree.ChildFrames {
				if strings.HasSuffix(c.Frame.URL, "/ui/player") {
					return s, c.Frame.ID
				}
			}
		}
		return nil, ""
	}
	var got *inner
	deadline := time.Now().Add(20 * time.Second)
	for got == nil && time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		if ps, pf := where(); ps != nil {
			var v *inner
			if reg.CallValue(ctx, ps, pf, probe, nil, &v) == nil && v != nil {
				got = v
			}
		}
	}
	if got == nil {
		t.Fatal("the player never showed the recording")
	}
	time.Sleep(time.Second) // give anything that would load or run the time to
	ps, pf := where()
	var again inner
	_ = reg.CallValue(ctx, ps, pf, probe, nil, &again)
	t.Logf("player: %+v", *got)
	if got.Hello != "Hello replay" || got.Sandbox != "allow-same-origin" || strings.Contains(again.Href, "evil") || again.Imgs < 2 {
		t.Errorf("player frame %+v then %+v", *got, again)
	}
	// The player's own page can connect nowhere, the API included.
	var conn string
	if err := reg.CallMainWorld(cdp.WithGrant(ctx, cdp.GrantMainWorld, "test"), ps, pf, `function () {
		try { var x = new XMLHttpRequest(); x.open('GET', '/ui/api/me', false); x.send(); return 'answered ' + x.status; } catch (e) { return 'blocked'; }
	}`, nil, &conn); err != nil {
		t.Fatal(err)
	}
	if conn != "blocked" {
		t.Errorf("the player could reach the API: %s", conn)
	}
	if got.Pwned || again.Pwned {
		t.Error("script in the recording ran")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the replay made %d requests to the recorded site (last %v)", n, hitPaths.Load())
	}
	var host struct {
		Ready bool `json:"ready"`
	}
	if err := reg.CallMainWorld(cdp.WithGrant(ctx, cdp.GrantMainWorld, "test"), s, "", `function () { return window.hostState }`, nil, &host); err != nil {
		t.Fatal(err)
	}
	if !host.Ready {
		t.Errorf("host: %+v", host)
	}
}
