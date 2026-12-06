package agent

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// review8Pages adds the pages of the screenshot reviews. Every page draws whatever must not show
// in textBlue and nothing else in that colour, so any textBlue pixel in a capture is a leak.
func review8Pages(r *rig) {
	page := func(path, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>R8</title>
<style>body{margin:20px;font:28px sans-serif;background:#fff}
#pw{display:block;width:420px;height:44px;border:0;background:#00ff00;color:#00ff00}
.s{color:#0096ff}#ctl{color:#ff0000}</style>
<p id="ctl">Control line</p>`+body)
		})
	}
	// The page shows the typed password through generated content: no DOM text node holds it.
	page("/r8/pseudo", `<style>#out::after{content:attr(data-v);color:#0096ff}</style>
<input id="pw" type="password" aria-label="Password"><p id="out" data-v=""></p>
<script>document.getElementById('pw').addEventListener('input', e => { document.getElementById('out').dataset.v = e.target.value; });</script>`)
	// The page re-renders an element showing the typed password every few milliseconds, as a
	// live preview would: the node found holding the secret is gone by the time it is measured.
	page("/r8/rerender", `<input id="pw" type="password" aria-label="Password"><div id="out"></div>
<script>setInterval(() => { const v = document.getElementById('pw').value; if (!v) return;
const p = document.createElement('p'); p.className = 's'; p.textContent = v; document.getElementById('out').replaceChildren(p); }, 4);</script>`)
	// The same, rendered once: the control for the re-rendering page.
	page("/r8/once", `<input id="pw" type="password" aria-label="Password"><div id="out"></div>
<script>let timer; document.getElementById('pw').addEventListener('input', () => { clearTimeout(timer); timer = setTimeout(() => {
const p = document.createElement('p'); p.className = 's'; p.textContent = document.getElementById('pw').value;
document.getElementById('out').replaceChildren(p); }, 50); });</script>`)
	// The page copies the typed password into another field's placeholder.
	page("/r8/placeholder", `<style>#ph::placeholder{color:#0096ff;opacity:1}#ph{display:block;width:600px;height:44px;font-size:24px;border:0}</style>
<input id="pw" type="password" aria-label="Password"><input id="ph" aria-label="Echo">
<script>document.getElementById('pw').addEventListener('input', e => { document.getElementById('ph').placeholder = e.target.value; });</script>`)
	// A known secret shown in a closed shadow root and in SVG text.
	page("/r8/static", `<div id="host"></div><svg width="700" height="60"><text x="0" y="40" fill="#0096ff" font-size="28">`+reviewPass+`</text></svg>
<script>const root = document.getElementById('host').attachShadow({mode: 'closed'});
root.innerHTML = '<p style="color:#0096ff">`+reviewPass+`</p>';</script>`)
}

// shotLeak takes a PNG of the active tab and returns how many textBlue and control-red pixels
// it shows.
func (r *rig) shotLeak() (blue, red int, text string) {
	r.t.Helper()
	img, text := r.pixelsOf(`{"format":"png"}`)
	return countNear(img, textBlue, 24), countNear(img, [3]int{0xff, 0, 0}, 24), text
}

// fillEcho opens one of the review pages and types the host secret into its password field.
func (r *rig) fillEcho(path string) {
	r.t.Helper()
	r.must("open", `{"url":"https://app.test`+path+`"}`)
	if blue, red, text := r.shotLeak(); blue != 0 || red == 0 {
		r.t.Fatalf("before typing: %d secret-colour and %d control pixels; the page proves nothing:\n%s", blue, red, text)
	}
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	time.Sleep(200 * time.Millisecond) // let the page echo it
}

// A typed password echoed through CSS generated content (content: attr(...)) is painted over:
// the masker reads attributes and the layout's generated text, not only text nodes and values.
func TestReviewScreenshotShowsSecretInGeneratedContent(t *testing.T) {
	r := startRig(t)
	review8Pages(r)
	r.fillEcho("/r8/pseudo")
	if blue, _, text := r.shotLeak(); blue != 0 {
		t.Errorf("%d pixels of the typed secret, drawn by ::after, show:\n%s", blue, text)
	}
}

// A page that re-renders the element showing the typed secret every few milliseconds gets it
// painted over: what is rendered is matched again at every measurement, before and after the
// capture, with its boxes from the same snapshot.
func TestReviewScreenshotShowsSecretInReRenderedNode(t *testing.T) {
	r := startRig(t)
	review8Pages(r)
	r.fillEcho("/r8/rerender")
	leaks := 0
	for range 3 {
		if blue, _, _ := r.shotLeak(); blue > 0 {
			leaks++
		}
	}
	if leaks > 0 {
		t.Errorf("%d of 3 screenshots show the typed secret in a re-rendered element", leaks)
	}
}

// A typed password the page shows once, in an element it adds, is painted over: the control for
// the re-rendering page.
func TestReviewScreenshotMasksSecretEchoedOnce(t *testing.T) {
	r := startRig(t)
	review8Pages(r)
	r.fillEcho("/r8/once")
	if snap := r.must("snapshot", `{"mode":"full"}`); !strings.Contains(snap, "secret:APP_PASS") {
		t.Fatalf("the page did not echo the value:\n%s", snap)
	}
	if blue, _, text := r.shotLeak(); blue != 0 {
		t.Errorf("%d pixels of the echoed secret show:\n%s", blue, text)
	}
}

// A typed password copied into another field's placeholder is painted over: attributes that
// render (the placeholder here) are matched with the full masker.
func TestReviewScreenshotShowsSecretInPlaceholder(t *testing.T) {
	r := startRig(t)
	review8Pages(r)
	r.fillEcho("/r8/placeholder")
	if blue, _, text := r.shotLeak(); blue != 0 {
		t.Errorf("%d pixels of the typed secret, shown as a placeholder, show:\n%s", blue, text)
	}
}

// A known secret shown inside a closed shadow root and as SVG text is painted over.
func TestReviewScreenshotMasksShadowAndSVGText(t *testing.T) {
	r := startRig(t)
	review8Pages(r)
	r.must("open", `{"url":"https://app.test/r8/static"}`)
	blue, red, text := r.shotLeak()
	if red == 0 {
		t.Fatalf("the page did not render:\n%s", text)
	}
	if blue != 0 {
		t.Errorf("%d pixels of the secret in a closed shadow root or SVG text show:\n%s", blue, text)
	}
	// The full page and an element capture of the shadow host too.
	if _, res := r.call("screenshot", `{"full_page":true,"format":"png","save":true}`); res.IsError() || len(res.Artifacts) != 1 {
		t.Fatalf("full page with save: %+v", res.Error)
	} else if m := permtest.Perm(t, res.Artifacts[0].Path); m != 0o600 {
		t.Errorf("saved screenshot %s: mode %v", res.Artifacts[0].Path, m)
	}
}

// After a secret was typed in the session, read shows no part of the same secret when a page
// splits it with markup: the HTML is fetched unmasked by an internal path and masked with the
// page's full scrub once the converter has joined the text, in every format and when saved.
func TestReviewReadShowsMiddleOfSplitSecretAfterTyping(t *testing.T) {
	r := startRig(t)
	readPages(r)
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("open", `{"url":"https://app.test/read/article"}`)
	middle := reviewPass[7:15]
	for _, args := range []string{`{}`, `{"format":"text"}`, `{"target":"main"}`} {
		text := r.must("read", args)
		if strings.Contains(text, middle) {
			t.Errorf("read %s shows %q, the middle of the typed secret:\n%s", args, middle, text)
		}
	}
	// The same for a link whose text splits the value, and for content saved to a file.
	r.svcSite.HandleFunc("app.test", "GET /r8/link", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Links</title><main><p><a href="/x">Key `+
			reviewPass[:7]+`<b>`+reviewPass[7:15]+`</b><span>`+reviewPass[15:]+`</span></a></p></main>`)
	})
	for _, c := range []struct{ url, args string }{
		{"/r8/link", `{"format":"links"}`},
		{"/r8/link", `{"format":"links","save":true}`},
		{"/read/article", `{"save":true}`},
		{"/read/article", `{"format":"text","save":true}`},
	} {
		r.must("open", `{"url":"https://app.test`+c.url+`"}`)
		text, res := r.call("read", c.args)
		if res.IsError() {
			t.Fatalf("read %s on %s:\n%s", c.args, c.url, text)
		}
		if strings.Contains(c.args, "save") {
			if len(res.Artifacts) != 1 {
				t.Fatalf("read %s: no file: %+v", c.args, res)
			}
			b, err := os.ReadFile(res.Artifacts[0].Path)
			if err != nil {
				t.Fatal(err)
			}
			text = string(b)
		}
		if !strings.Contains(text, "Key") {
			t.Errorf("read %s on %s shows nothing of the page:\n%s", c.args, c.url, text)
		}
		if strings.Contains(text, middle) {
			t.Errorf("read %s on %s shows %q, the middle of the typed secret:\n%s", c.args, c.url, middle, text)
		}
	}
}

// open with an address without a scheme is paced like the https:// address it navigates to.
func TestReviewPacingSkipsSchemelessAddress(t *testing.T) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Pace.Mode = "standard" })
	wallPages(r)
	r.must("open", `{"url":"about:blank"}`) // starts the browser; a page without a host is not paced
	start := time.Now()
	paced := false
	for i := range 5 {
		_, res := r.call("open", fmt.Sprintf(`{"url":"app.test/wall/plain?n=%d"}`, i))
		if res.IsError() {
			t.Fatalf("open %d: %+v", i, res.Error)
		}
		paced = paced || noticeOf(res, "stealth.paced") != nil
	}
	// The budget (12 a minute, a burst of 3) refills while the opens run: five of them need no
	// pacing only when they took 10 s on their own.
	if took := time.Since(start); !paced && took < 10*time.Second {
		t.Errorf("five quick page loads of one site without a scheme were never paced (%s)", took)
	}
}

// After a secret was typed, a wall notice goes through the page's scrub like every other text
// of the page, and that scrub knows whole values only: a piece of the value in the address (put
// there by the agent here) is reported as it was written, with no label and no strike. Nothing
// reacts to part of a value.
func TestReviewWallNoticeDoesNotReactToAPieceOfATypedSecret(t *testing.T) {
	r := startRig(t)
	readPages(r)
	piece := reviewPass[:12]
	r.svcSite.HandleFunc("app.test", "GET /wall/"+piece+"/captcha", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-DataDome", "protected")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<!doctype html><title>app.test</title><p>Please enable JS and disable any ad blocker</p>
<iframe src="https://geo.captcha-delivery.com/captcha/?initialCid=x" width="400" height="300"></iframe>`)
	})
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	text, res := r.call("open", `{"url":"https://app.test/wall/`+piece+`/captcha"}`)
	n := noticeOf(res, "stealth.bot_wall")
	if n == nil {
		t.Fatalf("no wall notice:\n%s", text)
	}
	raw := fmt.Sprintf("%s %+v %+v", text, res.Notices, res.Data)
	if !strings.Contains(raw, "/wall/"+piece+"/captcha") || strings.Contains(raw, "[secret") || strings.Contains(raw, "withheld") {
		t.Errorf("the wall report reacted to %q, a piece of the typed secret:\n%s", piece, raw)
	}
	noStrikes(t, r, "an address that holds a piece of the value")
	// The session's event log gets the same report.
	evs, _, _ := r.svc.Bus().ReadSince(events.Filter{Session: events.AllSessions, Types: []string{runtime.EventWall}}, 0, 100)
	if len(evs) == 0 {
		t.Fatal("no wall event")
	}
	for _, e := range evs {
		if !strings.Contains(string(e.Data), piece) || strings.Contains(string(e.Data), "[secret") {
			t.Errorf("the wall event reacted to %q, a piece of the typed secret: %s", piece, e.Data)
		}
	}
}
