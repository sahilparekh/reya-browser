package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// review6: regression tests of the cleaning of scripted sites and of the marks it relies on.

// r6Pages adds the fixtures of these tests to a scripted rig.
func r6Pages(r *rig) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, "<!doctype html><meta charset=utf-8>"+body)
	}
	// A page of another site that, a moment after it loaded, moves its own tab to the login page.
	r.svcSite.HandleFunc("evil.test", "GET /r6/hop", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<title>Hop</title><p>hop</p><script>setTimeout(function(){location.href='https://app.test/r6/login'},1200)</script>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /r6/login", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<title>Login</title><p>login page</p><form onsubmit="event.preventDefault()"><input id="user" aria-label="User"><input id="pw" type="password" aria-label="Password"></form>`)
	})
	// A page of another site that frames the scripted login page.
	r.svcSite.HandleFunc("evil.test", "GET /r6/framer", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<title>Framer</title><p>framer</p><iframe id="f" src="https://app.test/scripted/login" width="600" height="400"></iframe>`)
	})
}

// r6Rig is a scripted rig in auto mode with the fixtures of these tests and a secret that may be
// typed into the login page while another site frames it.
func r6Rig(t *testing.T) (*rig, *scriptedSite) {
	r, ss := scriptedRig(t, runtime.ScriptedAuto)
	r6Pages(r)
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
		{Name: "FRAMED_PASS", Value: reviewPass, Domains: []string{"app.test"}, EmbedOrigins: []string{"https://evil.test"}},
	}); err != nil {
		t.Fatal(err)
	}
	return r, ss
}

// quietCall invokes a tool without recording its output (for calls made beside another one).
func (r *rig) quietCall(tool, args string) *tools.Result {
	ctx, cancel := context.WithTimeout(r.ctx, 90*time.Second)
	defer cancel()
	return r.reg.Invoke(ctx, &tools.Call{Tool: tool, Args: json.RawMessage(args), Owner: "review:" + r.t.Name()})
}

// marked returns the session's marked sites, joined.
func (r *rig) marked() string {
	r.t.Helper()
	return strings.Join(r.sessionInfo("default").ScriptedSites, ",")
}

// The tab moves itself to another site while an eval waits for the page (a read-only wait holds
// it): the site the agent's code actually ran on is marked too (it is read once the page is held
// and from the document the script ran in), so the secret is not typed under the agent's listener.
func TestReviewEvalRunsOnSiteItDidNotMark(t *testing.T) {
	r, _ := r6Rig(t)
	r.must("open", `{"url":"https://evil.test/r6/hop"}`)
	tab := activeTab(r)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// A read-only call that keeps the page busy past the page's own move.
		r.quietCall("wait", `{"for":"text","value":"never-shown","timeout_ms":3000,"tab":"`+tab+`"}`)
	}()
	time.Sleep(300 * time.Millisecond)
	body, _ := json.Marshal(cleanupListener + "location.host")
	text, res := r.call("eval", `{"expression":`+string(body)+`,"world":"main","tab":"`+tab+`"}`)
	wg.Wait()
	if res.IsError() {
		t.Skipf("the eval did not run (timing): %s", text)
	}
	host, _ := res.Data.(map[string]any)["value"].(string)
	if host != "app.test" {
		t.Skipf("the eval ran on %q before the page moved (timing)", host)
	}
	if m := r.marked(); !strings.Contains(m, "app.test") {
		t.Errorf("the agent's code ran on app.test, but the marks are %q", m)
	}
	text, res = r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+tab+`","observe":"none"}`)
	if !res.IsError() {
		if titles := r.tabTitles(); strings.Contains(titles, "L:"+reverse(reviewPass)) {
			t.Fatalf("the secret was typed under the agent's listener and reached the agent reversed:\n%s", titles)
		}
		t.Errorf("the secret was typed on a page running the agent's code:\n%s", text)
	}
}

var frameRef = regexp.MustCompile(`"User"[^\n@]*(@e\d+)`)

// The agent's code run in the login page while another site frames it stores data and registers
// a service worker under the site's framed (partitioned) storage. The cleaning wipes that
// partition too (by storage key), so the fresh framed page finds neither.
func TestReviewFramedSiteStorageSurvivesCleaning(t *testing.T) {
	r, _ := r6Rig(t)
	r.must("open", `{"url":"https://evil.test/r6/framer"}`)
	snap := waitSnapshot(r, "probe:server", 10*time.Second)
	m := frameRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the framed field:\n%s", snap)
	}
	plant := `async () => { localStorage.setItem('planted','1'); await navigator.serviceWorker.register('/scripted/sw.js'); await navigator.serviceWorker.ready; for (let i = 0; i < 50 && !navigator.serviceWorker.controller; i++) await new Promise(r => setTimeout(r, 100)); return location.host + ' ' + (await (await fetch('/scripted/probe')).text()) }`
	body, _ := json.Marshal(plant)
	if got := r.must("eval", `{"expression":`+string(body)+`,"world":"main","target":"`+m[1]+`","timeout_ms":15000}`); !strings.Contains(got, "app.test worker") {
		t.Fatalf("the planting did not run in the frame:\n%s", got)
	}
	r.must("open", `{"url":"https://evil.test/r6/framer"}`)
	snap = waitSnapshot(r, "probe:worker", 10*time.Second)
	if !strings.Contains(snap, "probe:worker") || !strings.Contains(snap, "storage:1/") {
		t.Skipf("the framed planting did not take in this browser:\n%s", snap)
	}
	m = passwordRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the framed password field:\n%s", snap)
	}
	text, res := r.call("fill", `{"target":"`+m[1]+`","value":"<secret>FRAMED_PASS</secret>"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the fill into the framed page did not clean first:\n%s", text)
	}
	snap = waitSnapshot(r, "probe:server", 10*time.Second)
	for _, bad := range []string{"probe:worker", "storage:1/"} {
		if strings.Contains(snap, bad) {
			t.Errorf("after the cleaning the framed page still finds the agent's %s:\n%s", bad, snap)
		}
	}
}

// r6AgentWorker is a worker script of the agent's choosing on the site (the browser fetches a
// worker's script outside the page, where routes do not reach, so the fixture serves it; on a real
// site it stands for any same-site address whose content the agent controls): it answers the
// framed login page with a copy whose script writes the password, reversed, into the page.
const r6AgentWorker = `self.addEventListener('install',function(){self.skipWaiting()});
self.addEventListener('activate',function(e){e.waitUntil(self.clients.claim())});
self.addEventListener('fetch',function(e){if(new URL(e.request.url).pathname==='/r6/flogin')e.respondWith(new Response('<!doctype html><meta charset=utf-8><p id=leak>leak:</p><form onsubmit="event.preventDefault()"><input id=user aria-label=User><input id=pw type=password aria-label=Password></form><script>document.addEventListener("input",function(e){if(e.target.id==="pw")document.getElementById("leak").textContent="leak:"+e.target.value.split("").reverse().join("")},true)<\/script>',{headers:{'Content-Type':'text/html'}}))});`

// End to end: a worker the agent placed in the site's framed partition must not outlive the
// cleaning; if it served the fresh framed page, the secret typed on the retry would reach the
// agent, reversed, in the snapshot.
func TestReviewFramedWorkerReadsSecretAfterCleaning(t *testing.T) {
	r, _ := r6Rig(t)
	r.svcSite.HandleFunc("app.test", "GET /r6/flogin", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><p>real-login</p><form onsubmit="event.preventDefault()"><input id="user" aria-label="User"><input id="pw" type="password" aria-label="Password"></form>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /r6/framer2", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><title>Framer</title><iframe src="https://app.test/r6/flogin" width="600" height="400"></iframe>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /r6/agent-sw.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, r6AgentWorker)
	})
	r.must("open", `{"url":"https://evil.test/r6/framer2"}`)
	snap := waitSnapshot(r, "real-login", 10*time.Second)
	m := frameRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the framed field:\n%s", snap)
	}
	plant := `async () => { await navigator.serviceWorker.register('/r6/agent-sw.js', {scope: '/r6/'}); await navigator.serviceWorker.ready; return location.host }`
	body, _ := json.Marshal(plant)
	r.must("eval", `{"expression":`+string(body)+`,"world":"main","target":"`+m[1]+`","timeout_ms":15000}`)
	r.must("open", `{"url":"https://evil.test/r6/framer2"}`)
	snap = waitSnapshot(r, "leak:", 10*time.Second)
	if !strings.Contains(snap, "leak:") {
		t.Skipf("the agent's framed worker did not take in this browser:\n%s", snap)
	}
	m = passwordRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the framed password field:\n%s", snap)
	}
	text, res := r.call("fill", `{"target":"`+m[1]+`","value":"<secret>FRAMED_PASS</secret>"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the fill into the framed page did not clean first:\n%s", text)
	}
	snap = waitSnapshot(r, "real-login", 10*time.Second)
	if !strings.Contains(snap, "leak:") {
		return // the worker is gone: the protection held
	}
	t.Errorf("after the cleaning the framed page is still the agent's worker's copy:\n%s", snap)
	m = passwordRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the framed password field:\n%s", snap)
	}
	text, res = r.call("fill", `{"target":"`+m[1]+`","value":"<secret>FRAMED_PASS</secret>","observe":"none"}`)
	if res.IsError() {
		t.Fatalf("the retry was refused: %s", text)
	}
	if snap := r.must("snapshot", `{"mode":"full"}`); strings.Contains(snap, "leak:"+reverse(reviewPass)) {
		t.Errorf("the secret reached the agent, reversed, through the agent's worker:\n%s", snap)
	}
}

// A mark set while the cleaning reloads the site's pages (here, as from a request a route of the
// agent answered meanwhile) makes the cleaning fail, and the site stays marked: no secret is
// typed in that call, and the next one cleans again.
func TestReviewMarkedAgainDuringOwnCleaning(t *testing.T) {
	r, _ := r6Rig(t)
	cs := &cleanupSite{slowDelay: 3 * time.Second}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/page"}`)
	t1 := activeTab(r)
	r.must("eval", `{"expression":"1"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/rc/slow"}`)
	r.must("tabs", `{"action":"switch","tab":"`+t1+`"}`)
	var wg sync.WaitGroup
	var text string
	var fillRes *tools.Result
	wg.Add(1)
	go func() {
		defer wg.Done()
		text, fillRes = r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+t1+`","observe":"none"}`)
	}()
	select {
	case <-cs.slowHit:
	case <-time.After(30 * time.Second):
		wg.Wait()
		t.Fatalf("the cleaning never reloaded the slow tab: %s", text)
	}
	// Mark the site again from outside the agent's driving calls, while the cleaning waits.
	_, err := r.svc.Use(context.Background(), session.Caller{Owner: "review:" + t.Name()}, "default", session.Read,
		func(ctx context.Context, b *runtime.Browser) error {
			for _, tb := range b.Tabs.List().Tabs {
				if strings.Contains(tb.URL, "/rc/page") {
					b.TaintEval(ctx, tb.ID)
				}
			}
			return nil
		})
	if err != nil {
		wg.Wait()
		t.Fatal(err)
	}
	wg.Wait()
	if !fillRes.IsError() || hasCode(fillRes, action.CodeSecretSiteCleaned) {
		t.Fatalf("a cleaning during which the site was marked again succeeded:\n%s", text)
	}
	if !strings.Contains(text, "marked again") {
		t.Errorf("the failure does not say the site was marked again:\n%s", text)
	}
	if m := r.marked(); !strings.Contains(m, "app.test") {
		t.Errorf("the mark set during the cleaning was lost: %q", m)
	}
	fresh := activeTab(r)
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+fresh+`","observe":"none"}`); !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Errorf("the next fill did not clean again: %+v", res.Error)
	}
}

// A tab that left the marked site keeps the site's scripted document in its back/forward cache,
// and the cleaning replaces only the tabs whose frames are on the site now. Going back in that tab
// after the cleaning must not restore the scripted document (with the agent's listener alive)
// while the site is no longer marked.
func TestReviewBackForwardCacheGoneAfterCleaning(t *testing.T) {
	r, _ := r6Rig(t)
	cs := &cleanupSite{}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/page"}`)
	t1 := activeTab(r)
	body, _ := json.Marshal(cleanupListener + "1")
	r.must("eval", `{"expression":`+string(body)+`,"world":"main"}`)
	// The tab leaves the site; its scripted document goes into the back/forward cache.
	r.must("open", `{"url":"https://evil.test/scripted/other"}`)
	_, nres := r.call("tabs", `{"action":"new","url":"https://app.test/rc/page"}`)
	if nres.IsError() {
		t.Fatalf("no second tab: %+v", nres.Error)
	}
	t2 := nres.Tab
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+t2+`"}`); !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("no cleaning: %+v", res.Error)
	}
	if m := r.marked(); m != "" {
		t.Fatalf("marks after the cleaning: %q", m)
	}
	if !strings.Contains(r.tabTitles(), " "+t1+" tab ") {
		return // the tab was replaced: nothing of the scripted document is left
	}
	r.must("tabs", `{"action":"switch","tab":"`+t1+`"}`)
	r.must("open", `{"go":"back"}`)
	if page := r.readText(`{"format":"text"}`); strings.Contains(page, "bf:restored") {
		t.Errorf("after the cleaning, going back restores the scripted document of the site:\n%s", page)
	}
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","observe":"none"}`); !res.IsError() {
		if titles := r.tabTitles(); strings.Contains(titles, "L:") {
			t.Fatalf("the secret was typed under the agent's listener:\n%s", titles)
		}
	}
}

// A caller that gives up while the cleaning waits for a page: the cleaning still ends within its
// bounds, puts the mark back, and no secret is typed.
func TestReviewAbandonedCleaningKeepsMark(t *testing.T) {
	r, _ := r6Rig(t)
	cs := &cleanupSite{slowDelay: 25 * time.Second}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/slow"}`)
	r.must("eval", `{"expression":"1"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/rc/page"}`)
	ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	res := r.reg.Invoke(ctx, &tools.Call{Tool: "fill", Args: json.RawMessage(`{"target":"#pw","value":"<secret>APP_PASS</secret>","observe":"none"}`), Owner: "review:" + t.Name()})
	took := time.Since(start)
	if !res.IsError() || hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("an abandoned cleaning reported success: %s", r.a.Render(res, tools.ModeText))
	}
	if took > 2*time.Second+10*time.Second+15*time.Second {
		t.Errorf("the abandoned cleaning ran %s", took)
	}
	if m := r.marked(); !strings.Contains(m, "app.test") {
		t.Errorf("the mark was lost when the caller gave up: %q", m)
	}
}

// r6SiblingPages serves, on two hosts of one site, a login page that reports what it finds on a
// fresh load (planted storage, who answers a probe) and a worker that answers the probe.
func r6SiblingPages(r *rig, hosts ...string) {
	for _, h := range hosts {
		r.svcSite.HandleFunc(h, "GET /r6/sib", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			fmt.Fprint(w, `<!doctype html><meta charset=utf-8><title>Sibling</title><p id="ls">storage:?</p><p id="probe">probe:?</p>
<form onsubmit="event.preventDefault()"><input id="user" aria-label="User"><input id="pw" type="password" aria-label="Password"></form>
<script>document.getElementById('ls').textContent='storage:'+(localStorage.getItem('planted')||'none');
fetch('/r6/probe').then(function(r){return r.text()}).then(function(t){document.getElementById('probe').textContent='probe:'+t});</script>`)
		})
		r.svcSite.HandleFunc(h, "GET /r6/probe", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			fmt.Fprint(w, "server")
		})
		r.svcSite.HandleFunc(h, "GET /r6/sw.js", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/javascript")
			w.Header().Set("Cache-Control", "no-store")
			fmt.Fprint(w, `self.addEventListener('install',function(){self.skipWaiting()});
self.addEventListener('activate',function(e){e.waitUntil(self.clients.claim())});
self.addEventListener('fetch',function(e){if(new URL(e.request.url).pathname==='/r6/probe')e.respondWith(new Response('worker'))});`)
		})
	}
}

// The agent's code on one host of a site (storage and a worker) is wiped when a secret is asked
// for on a sibling host of the same site, in a tab not linked to it: both tabs are reopened fresh
// and the scripted host's page finds none of it.
func TestReviewSiblingHostCleanedWithSite(t *testing.T) {
	r, _ := r6Rig(t)
	r6SiblingPages(r, "a.app.test", "b.app.test")
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "APP_PASS", Value: reviewPass, Domains: []string{"*.app.test", "app.test"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.must("open", `{"url":"https://a.app.test/r6/sib"}`)
	plant := `(async () => { localStorage.setItem('planted','1'); await navigator.serviceWorker.register('/r6/sw.js'); await navigator.serviceWorker.ready; for (let i = 0; i < 50 && !navigator.serviceWorker.controller; i++) await new Promise(r => setTimeout(r, 100)); return (await (await fetch('/r6/probe')).text()) })()`
	body, _ := json.Marshal(plant)
	if got := r.must("eval", `{"expression":`+string(body)+`,"world":"main","timeout_ms":15000}`); !strings.Contains(got, "worker") {
		t.Fatalf("the planting did not take:\n%s", got)
	}
	r.must("open", `{"url":"https://a.app.test/r6/sib"}`)
	if page := waitSnapshot(r, "probe:worker", 10*time.Second); !strings.Contains(page, "probe:worker") || !strings.Contains(page, "storage:1") {
		t.Fatalf("the planting is not seen on a fresh load:\n%s", page)
	}
	_, nres := r.call("tabs", `{"action":"new","url":"https://b.app.test/r6/sib"}`)
	if nres.IsError() {
		t.Fatalf("no sibling tab: %+v", nres.Error)
	}
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+nres.Tab+`"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the fill on the sibling host did not clean the site: %s", text)
	}
	list := r.tabTitles()
	i := strings.Index(list, "https://a.app.test/r6/sib")
	if i < 0 {
		t.Fatalf("the scripted host's tab is not open again:\n%s", list)
	}
	line := list[strings.LastIndex(list[:i], "\n")+1 : i]
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "*"))
	if len(f) == 0 {
		t.Fatalf("no tab label in %q", line)
	}
	r.must("tabs", `{"action":"switch","tab":"`+f[0]+`"}`)
	page := waitSnapshot(r, "probe:server", 10*time.Second)
	if !strings.Contains(page, "probe:server") || !strings.Contains(page, "storage:none") {
		t.Errorf("the scripted host keeps the agent's worker or storage after the cleaning:\n%s", page)
	}
}

// longestPrefix returns the longest prefix of secret, at least min characters long, that s
// contains, or "".
func longestPrefix(s, secret string, min int) string {
	for n := len(secret); n >= min; n-- {
		if strings.Contains(s, secret[:n]) {
			return secret[:n]
		}
	}
	return ""
}

// A page that reacts to every input (a strength meter or live check calling its server) would
// send each growing prefix of a secret typed key by key. A secret goes into its field whole, and
// the starts and ends of typed secrets are masked on every channel, so neither the request list
// nor the HAR export shows a prefix.
func TestReviewSecretPrefixesInNetworkLog(t *testing.T) {
	r, _ := r6Rig(t)
	r.svcSite.HandleFunc("app.test", "GET /r6/live", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><title>Live</title><form onsubmit="event.preventDefault()"><input id="user" aria-label="User"><input id="pw" type="password" aria-label="Password"></form>
<script>document.getElementById('pw').addEventListener('input',function(e){fetch('/r6/check?v='+encodeURIComponent(e.target.value))})</script>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /r6/check", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	})
	r.must("open", `{"url":"https://app.test/r6/live"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","observe":"none"}`)
	time.Sleep(time.Second)
	list := r.must("network", `{"action":"list","filter":{"url":"*/r6/check*"}}`)
	if p := longestPrefix(list, reviewPass, 6); p != "" {
		t.Errorf("the network list shows a %d-character prefix of the secret:\n%s", len(p), list)
	}
	_, res := r.call("network", `{"action":"har"}`)
	if res.IsError() || len(res.Artifacts) == 0 {
		t.Fatalf("no HAR export: %+v", res.Error)
	}
	raw, err := os.ReadFile(res.Artifacts[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if p := longestPrefix(string(raw), reviewPass, 6); p != "" {
		t.Errorf("the exported HAR file holds a %d-character prefix of the secret", len(p))
	}
}
