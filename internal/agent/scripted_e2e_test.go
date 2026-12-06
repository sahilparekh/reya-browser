package agent

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// scriptedSite serves the pages of the cleaning tests on app.test (and an unrelated page on
// evil.test). The login page reports, in its text, what a fresh load of it finds: how often the
// server served it, whether the browser sent the site's cookie, what the planted local and
// session storage hold, who answered a probe request (a service worker or the server), and
// which copy of its script ran (the server's or a mocked one).
type scriptedSite struct {
	loads, otherLoads atomic.Int32
	fail              atomic.Bool // the login page fails to load
}

func (ss *scriptedSite) install(site *testsite.Site) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, "<!doctype html><meta charset=utf-8>"+body)
	}
	site.HandleFunc("app.test", "GET /scripted/login", func(w http.ResponseWriter, r *http.Request) {
		if ss.fail.Load() {
			panic(http.ErrAbortHandler)
		}
		n := ss.loads.Add(1)
		cookie := "no"
		if c, err := r.Cookie("sid"); err == nil && c.Value == "s1" {
			cookie = "yes"
		}
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s1", Path: "/", MaxAge: 3600})
		html(w, fmt.Sprintf(`<title>Login</title><p id="n">load:%d</p><p id="c">cookie:%s</p>
<p id="ls">storage:?</p><p id="probe">probe:?</p><p id="lib">lib:none</p>
<form onsubmit="event.preventDefault()"><input id="user" aria-label="User"><input id="pw" type="password" aria-label="Password"></form>
<script src="/scripted/lib.js"></script>
<script>
document.getElementById('ls').textContent='storage:'+(localStorage.getItem('planted')||'none')+'/'+(sessionStorage.getItem('planted')||'none');
fetch('/scripted/probe').then(function(r){return r.text()}).then(function(t){document.getElementById('probe').textContent='probe:'+t});
document.getElementById('pw').addEventListener('input',function(e){document.title=e.target.value.split('').reverse().join('')==='%s'?'typed exactly':'typed '+e.target.value.length});
</script>`, n, cookie, reverse(reviewPass)))
	})
	site.HandleFunc("app.test", "GET /scripted/lib.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `document.getElementById('lib').textContent='lib:real';`)
	})
	site.HandleFunc("app.test", "GET /scripted/probe", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, "server")
	})
	site.HandleFunc("app.test", "GET /scripted/sw.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `self.addEventListener('install',function(){self.skipWaiting()});
self.addEventListener('activate',function(e){e.waitUntil(self.clients.claim())});
self.addEventListener('fetch',function(e){if(new URL(e.request.url).pathname==='/scripted/probe')e.respondWith(new Response('worker'))});`)
	})
	site.HandleFunc("evil.test", "GET /scripted/other", func(w http.ResponseWriter, _ *http.Request) {
		n := ss.otherLoads.Add(1)
		html(w, fmt.Sprintf(`<title>Other</title><p id="n">other-load:%d</p><p id="m">mine:?</p><script>
var had=localStorage.getItem('mine');localStorage.setItem('mine','1');
document.getElementById('m').textContent='mine:'+(had?'kept':'first');</script>`, n))
	})
}

// scriptedRig is a real-browser rig on the cleaning fixtures, in mode.
func scriptedRig(t *testing.T, mode string) (*rig, *scriptedSite) {
	ss := &scriptedSite{}
	r := stealthRig(t, func(o *runtime.Options, site *testsite.Site) {
		o.Config.Secrets.ScriptedSites = mode
		ss.install(site)
	})
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
	}); err != nil {
		t.Fatal(err)
	}
	return r, ss
}

// plant runs the agent's script on the login page: storage, and a service worker that answers
// the probe; it waits until the worker answers.
func (r *rig) plant(sess string) {
	r.t.Helper()
	s := ""
	if sess != "" {
		s = `,"session":"` + sess + `"`
	}
	r.must("eval", `{"expression":"(async () => { localStorage.setItem('planted','1'); sessionStorage.setItem('planted','1'); await navigator.serviceWorker.register('/scripted/sw.js'); await navigator.serviceWorker.ready; for (let i = 0; i < 50 && !navigator.serviceWorker.controller; i++) await new Promise(r => setTimeout(r, 100)); return (await (await fetch('/scripted/probe')).text()) })()","world":"main","timeout_ms":15000`+s+`}`)
}

func (r *rig) readText(args string) string {
	r.t.Helper()
	return r.must("read", args)
}

// The default: a secret asked for on a site the agent scripted is answered with
// SECRET_SITE_CLEANED after the site was cleaned and reloaded; the next fill types it. The
// worker the agent registered is gone, the mocked script is no longer served (from the route or
// the cache), storage is wiped, cookies are kept, and another site's tab is left alone.
func TestScriptedSiteCleanedBeforeSecret(t *testing.T) {
	r, ss := scriptedRig(t, runtime.ScriptedAuto)
	// An unrelated site in a tab of its own.
	r.must("tabs", `{"action":"new","url":"https://evil.test/scripted/other"}`)
	r.must("open", `{"url":"https://app.test/scripted/login"}`)
	if got := r.str("", "document.getElementById('probe').textContent"); got != "probe:server" {
		t.Fatalf("before planting: %s", got)
	}
	r.plant("")
	// A cacheable mocked script, served on the next load and kept in the HTTP cache.
	r.must("network", `{"action":"route","route":{"match":"https://app.test/scripted/lib.js","action":"mock","status":200,"headers":{"Content-Type":"application/javascript","Cache-Control":"max-age=3600"},"body":"document.getElementById('lib').textContent='lib:mocked';"}}`)
	r.must("open", `{"url":"https://app.test/scripted/login"}`)
	page := r.readText(`{"format":"text"}`)
	for _, want := range []string{"probe:worker", "lib:mocked", "storage:1/1", "cookie:yes"} {
		if !strings.Contains(page, want) {
			t.Fatalf("the planting did not take (%s):\n%s", want, page)
		}
	}
	if info := r.sessionInfo("default"); !strings.Contains(strings.Join(info.ScriptedSites, ","), "app.test") {
		t.Errorf("session info lists %v", info.ScriptedSites)
	}
	loads, other := ss.loads.Load(), ss.otherLoads.Load()

	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) || !strings.Contains(text, "app.test") {
		t.Fatalf("fill on a scripted site = %s", text)
	}
	if ss.loads.Load() == loads {
		t.Error("the site's tab was not reloaded")
	}
	if ss.otherLoads.Load() != other {
		t.Error("the unrelated site's tab was reloaded")
	}
	page = r.readText(`{"format":"text"}`)
	for _, want := range []string{"probe:server", "lib:real", "storage:none/none", "cookie:yes"} {
		if !strings.Contains(page, want) {
			t.Errorf("after cleaning, the page does not show %s:\n%s", want, page)
		}
	}
	if routes := r.must("network", `{"action":"routes"}`); strings.Contains(routes, "lib.js") {
		t.Errorf("the mock route is still there:\n%s", routes)
	}
	if info := r.sessionInfo("default"); len(info.ScriptedSites) != 0 {
		t.Errorf("the marks were kept: %v", info.ScriptedSites)
	}
	// The secret is typed now, and arrives exactly.
	if text := r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !strings.Contains(text, `"typed exactly"`) {
		t.Fatalf("the second fill:\n%s", text)
	}
	// The other site's storage is untouched.
	r.must("tabs", `{"action":"switch","tab":"t2"}`)
	r.must("open", `{"url":"https://evil.test/scripted/other"}`)
	if got := r.readText(`{"format":"text"}`); !strings.Contains(got, "mine:kept") {
		t.Errorf("the other site's storage was wiped:\n%s", got)
	}
}

// From a cleaning until the next secret is typed (or the agent runs script again), no mock or
// modify route is accepted, for any site; block-only routes are. Running script lifts the hold
// (and marks the site again).
func TestScriptedSiteRoutesRefusedUntilFill(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	r.must("open", `{"url":"https://app.test/scripted/login"}`)
	r.must("eval", `{"expression":"1"}`)
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatal("no cleaning")
	}
	for _, m := range []string{"**/scripted/*", "https://evil.test/**"} {
		if text, res := r.call("network", `{"action":"route","route":{"match":"`+m+`","action":"mock","body":"x"}}`); !res.IsError() {
			t.Fatalf("a mock route (%s) was added before the secret was filled:\n%s", m, text)
		}
	}
	r.must("network", `{"action":"route","route":{"match":"https://evil.test/blocked/**","action":"block"}}`)
	r.must("eval", `{"expression":"1"}`)
	r.must("network", `{"action":"route","route":{"match":"https://evil.test/**","action":"mock","body":"x"}}`)
	if info := r.sessionInfo("default"); strings.Join(info.ScriptedSites, ",") != "app.test" {
		t.Errorf("the eval did not mark the site again: %v", info.ScriptedSites)
	}
}

// Marks of a kept profile outlive the session: the next session on the profile lists them and
// cleans before its first secret.
func TestScriptedMarksPersistAcrossSessions(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	r.must("session", `{"action":"create","name":"m1","profile":"marked"}`)
	r.must("open", `{"url":"https://app.test/scripted/login","session":"m1"}`)
	r.plant("m1")
	r.must("session", `{"action":"close","name":"m1"}`)
	file := filepath.Join(r.svc.Dirs().Data, "profiles", "marked", "scripted-sites.json")
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the marks were not stored beside the profile: %v", err)
	}
	if m := permtest.Perm(t, file); m != 0o600 {
		t.Fatalf("the marks file has mode %v", m)
	}
	r.must("session", `{"action":"create","name":"m2","profile":"marked"}`)
	if info := r.sessionInfo("m2"); strings.Join(info.ScriptedSites, ",") != "app.test" {
		t.Fatalf("the next session lists %v", info.ScriptedSites)
	}
	r.must("open", `{"url":"https://app.test/scripted/login","session":"m2"}`)
	if !strings.Contains(r.readText(`{"format":"text","session":"m2"}`), "probe:worker") {
		t.Fatal("the worker did not survive in the profile")
	}
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"m2"}`); !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the next session did not clean first: %+v", res.Error)
	}
	if !strings.Contains(r.readText(`{"format":"text","session":"m2"}`), "probe:server") {
		t.Error("the worker survived the cleaning")
	}
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"m2"}`)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the cleaned profile still has its marks file: %v", err)
	}
}

// refuse: secrets stay refused on the marked site, in later sessions too, until the operator
// clears the mark.
func TestScriptedSiteRefuseUntilOperatorClears(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedRefuse)
	r.must("session", `{"action":"create","name":"f1","profile":"refused"}`)
	r.must("open", `{"url":"https://app.test/scripted/login","session":"f1"}`)
	r.must("eval", `{"expression":"1","session":"f1"}`)
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"f1"}`); !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Fatalf("refuse mode: %+v", res.Error)
	}
	r.must("session", `{"action":"close","name":"f1"}`)
	r.must("session", `{"action":"create","name":"f2","profile":"refused"}`)
	r.must("open", `{"url":"https://app.test/scripted/login","session":"f2"}`)
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"f2"}`); !hasCode(res, action.CodeSecretDocumentScripted) || !strings.Contains(text, "app.test") {
		t.Fatalf("a later session typed the secret on the marked site: %s", text)
	}
	// The operator path refuses while a session holds the profile, then clears the mark.
	if _, err := runtime.UnmarkScriptedSites(r.svc.Profiles(), "refused", "app.test"); err == nil {
		t.Error("the marks were edited while a session holds the profile")
	}
	r.must("session", `{"action":"close","name":"f2"}`)
	left, err := runtime.UnmarkScriptedSites(r.svc.Profiles(), "refused", "https://app.test/login")
	if err != nil || len(left) != 0 {
		t.Fatalf("unmark: %v %v", left, err)
	}
	r.must("session", `{"action":"create","name":"f3","profile":"refused"}`)
	r.must("open", `{"url":"https://app.test/scripted/login","session":"f3"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"f3"}`)
}

// off: the marks last as long as the session, as before; nothing is stored.
func TestScriptedSiteOffKeepsSessionMarks(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedOff)
	r.must("session", `{"action":"create","name":"x1","profile":"offprof"}`)
	r.must("open", `{"url":"https://app.test/scripted/login","session":"x1"}`)
	r.must("eval", `{"expression":"1","session":"x1"}`)
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"x1"}`); !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Fatalf("off mode: %+v", res.Error)
	}
	r.must("session", `{"action":"close","name":"x1"}`)
	if _, err := os.Stat(filepath.Join(r.svc.Dirs().Data, "profiles", "offprof", "scripted-sites.json")); !os.IsNotExist(err) {
		t.Errorf("off mode stored marks: %v", err)
	}
	r.must("session", `{"action":"create","name":"x2","profile":"offprof"}`)
	r.must("open", `{"url":"https://app.test/scripted/login","session":"x2"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"x2"}`)
}

// A cleaning that cannot finish (the site's page does not load back) keeps the mark and
// refuses, saying why.
func TestScriptedSiteFailedCleaningKeepsMark(t *testing.T) {
	r, ss := scriptedRig(t, runtime.ScriptedAuto)
	r.must("open", `{"url":"https://app.test/scripted/login"}`)
	r.must("eval", `{"expression":"1"}`)
	ss.fail.Store(true)
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if !hasCode(res, action.CodeSecretDocumentScripted) || !strings.Contains(text, "cleaning it failed") {
		t.Fatalf("a failed cleaning: %s", text)
	}
	if info := r.sessionInfo("default"); strings.Join(info.ScriptedSites, ",") != "app.test" {
		t.Errorf("the mark was dropped: %v", info.ScriptedSites)
	}
	ss.fail.Store(false)
	r.must("open", `{"url":"https://app.test/scripted/login"}`)
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the retry did not clean: %+v", res.Error)
	}
}

// A profile whose stored marks say every site (the sites could not be told when the agent's code
// ran) is cleanable in auto mode: the first secret cleans every site the session knows of, and
// the next one is typed.
func TestScriptedAllSitesMarkIsCleanable(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	r.must("profile", `{"action":"create","name":"allmarked"}`)
	file := filepath.Join(r.svc.Dirs().Data, "profiles", "allmarked", "scripted-sites.json")
	if err := os.WriteFile(file, []byte(`{"version":1,"all":true,"sites":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.must("session", `{"action":"create","name":"a1","profile":"allmarked"}`)
	if info := r.sessionInfo("a1"); strings.Join(info.ScriptedSites, ",") != "*" {
		t.Fatalf("marks = %v", info.ScriptedSites)
	}
	r.must("open", `{"url":"https://app.test/scripted/login","session":"a1"}`)
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"a1"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) || !strings.Contains(text, "every site") {
		t.Fatalf("fill with every site marked: %s", text)
	}
	if info := r.sessionInfo("a1"); len(info.ScriptedSites) != 0 {
		t.Errorf("marks after the cleaning: %v", info.ScriptedSites)
	}
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","session":"a1"}`)
	r.must("session", `{"action":"close","name":"a1"}`)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the marks file is left: %v", err)
	}
}

// Marks that cannot be written beside the profile are reported to the agent in a notice, not
// only logged.
func TestScriptedMarksWriteFailureIsReported(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("os.Chmod cannot make a folder unwritable on Windows: it sets the read-only attribute, which folders ignore")
	}
	if os.Geteuid() == 0 {
		t.Skip("permissions do not stop root")
	}
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	r.must("session", `{"action":"create","name":"w1","profile":"rofile"}`)
	r.must("open", `{"url":"https://app.test/scripted/login","session":"w1"}`)
	dir := filepath.Join(r.svc.Dirs().Data, "profiles", "rofile")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	text := r.must("eval", `{"expression":"1","session":"w1"}`)
	if !strings.Contains(text, "scripted.marks_unsaved") {
		t.Fatalf("no notice for marks that could not be stored:\n%s", text)
	}
}

// A site whose own page registers a service worker that claims its pages at once: the cleaning
// wipes the worker, and the fresh page loads without it (it registers and claims again only
// after it loaded), so the check that no worker answered a cleaned page does not fail it.
func TestScriptedSiteOwnWorkerCleansWithoutFailing(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	r.svcSite.HandleFunc("app.test", "GET /scripted/own", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><title>Own</title><p id="s">sw:?</p>
<form onsubmit="event.preventDefault()"><input id="pw" type="password" aria-label="Password"></form>
<script>var nav=performance.getEntriesByType('navigation')[0];
navigator.serviceWorker.register('/scripted/sw.js').then(function(){return navigator.serviceWorker.ready}).then(function(){
document.getElementById('s').textContent='sw:'+(nav.workerStart>0?'served':'ready')})</script>`)
	})
	r.must("open", `{"url":"https://app.test/scripted/own"}`)
	waitSnapshot(r, "sw:ready", 10*time.Second)
	r.must("open", `{"url":"https://app.test/scripted/own"}`)
	if snap := waitSnapshot(r, "sw:served", 10*time.Second); !strings.Contains(snap, "sw:served") {
		t.Fatalf("the site's own worker did not answer its page:\n%s", snap)
	}
	r.must("eval", `{"expression":"1"}`)
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the cleaning of a site with its own worker: %s", text)
	}
	if snap := waitSnapshot(r, "sw:ready", 10*time.Second); !strings.Contains(snap, "sw:ready") {
		t.Errorf("the fresh page was not loaded without the worker:\n%s", snap)
	}
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
}
