package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Tests of the cleaning of scripted sites before a secret (secrets.scripted_sites auto).

// cleanupListener is the agent's code: it copies the password field, reversed (so no masker
// knows it), into the page title on every key.
const cleanupListener = `document.addEventListener('input',function(e){if(e.target&&e.target.id==='pw')document.title='L:'+e.target.value.split('').reverse().join('')},true);`

// cleanupSite adds the fixtures of these tests to a scripted rig.
type cleanupSite struct {
	slowLoads atomic.Int32
	slowHit   chan struct{} // receives when the slow page is loaded again (by the cleaning)
	slowDelay time.Duration
}

func (cs *cleanupSite) install(r *rig) {
	cs.slowHit = make(chan struct{}, 8)
	if cs.slowDelay == 0 {
		cs.slowDelay = 3 * time.Second
	}
	html := func(w http.ResponseWriter, cache, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", cache)
		fmt.Fprint(w, "<!doctype html><meta charset=utf-8>"+body)
	}
	form := `<form onsubmit="event.preventDefault()"><input id="user" aria-label="User"><input id="pw" type="password" aria-label="Password"></form>`
	var pageLoads atomic.Int32
	// A login page that may go into the back/forward cache (cacheable, no unload handler). It
	// tells, in its text, how often it was served, what window.name holds, and whether this
	// document was restored from the back/forward cache.
	r.svcSite.HandleFunc("app.test", "GET /rc/page", func(w http.ResponseWriter, _ *http.Request) {
		n := pageLoads.Add(1)
		html(w, "private, max-age=600", fmt.Sprintf(`<title>Page</title><p id="n">page-load:%d</p><p id="wn">name:?</p><p id="bf">bf:fresh</p>%s
<button id="ask" type="button" onclick="document.getElementById('ans').textContent='got '+(prompt('Password?')||'').length">Ask</button><p id="ans"></p>
<a id="pop" href="https://evil.test/scripted/other" target="_blank" rel="opener">Popup</a>
<script>document.getElementById('wn').textContent='name:'+(window.name||'none');
addEventListener('pageshow',function(e){if(e.persisted)document.getElementById('bf').textContent='bf:restored'});</script>`, n, form))
	})
	// A page of the site that loads slowly from its second load on (the cleaning's reload).
	r.svcSite.HandleFunc("app.test", "GET /rc/slow", func(w http.ResponseWriter, _ *http.Request) {
		if cs.slowLoads.Add(1) >= 2 {
			select {
			case cs.slowHit <- struct{}{}:
			default:
			}
			time.Sleep(cs.slowDelay)
		}
		html(w, "no-store", `<title>Slow</title><p>slow page</p>`)
	})
	// A login page that includes a script from another site.
	r.svcSite.HandleFunc("app.test", "GET /rc/xs", func(w http.ResponseWriter, _ *http.Request) {
		html(w, "no-store", `<title>Cross</title><p>cross-site script page</p>`+form+`<script src="https://cdn.test/rc/lib.js"></script>`)
	})
	r.svcSite.HandleFunc("cdn.test", "GET /rc/lib.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, `window.realLib=1;`)
	})
	// A page of another site that frames the login page and opens popups.
	r.svcSite.HandleFunc("evil.test", "GET /rc/frame", func(w http.ResponseWriter, _ *http.Request) {
		html(w, "no-store", `<title>Framer</title><p>framer</p><iframe src="https://app.test/rc/page" width="400" height="300"></iframe>`)
	})
}

// tabTitles returns the tabs list as the agent sees it.
func (r *rig) tabTitles() string {
	r.t.Helper()
	return r.must("tabs", `{"action":"list"}`)
}

// The agent's mock of a script from another site (a CDN) runs inside the marked site's page.
// The cleaning removes every mock and modify route of the session, whatever site its pattern
// names, and refuses new ones until the secret is typed: the fresh pages load the real script,
// the site is not marked again, and the next fill types the secret into a page that runs none of
// the agent's code (whose listener would copy it, reversed, into the title the agent reads).
func TestReviewCrossSiteMockRemovedByCleaning(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	cs := &cleanupSite{slowDelay: 2 * time.Second}
	cs.install(r)
	body, _ := json.Marshal(cleanupListener)
	r.must("network", `{"action":"route","route":{"match":"https://cdn.test/rc/*.js","action":"mock","status":200,"headers":{"Content-Type":"application/javascript"},"body":`+string(body)+`}}`)
	r.must("open", `{"url":"https://app.test/rc/xs"}`)
	t1 := activeTab(r)
	// A second tab of the site, slow to come back.
	r.must("tabs", `{"action":"new","url":"https://app.test/rc/slow"}`)
	r.must("tabs", `{"action":"switch","tab":"`+t1+`"}`)
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+t1+`"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the first fill was not answered with a cleaning: %s", text)
	}
	if routes := r.must("network", `{"action":"routes"}`); strings.Contains(routes, "cdn.test") {
		t.Fatalf("the cleaning kept the mock of the other site's script:\n%s", routes)
	}
	if info := r.sessionInfo("default"); len(info.ScriptedSites) != 0 && strings.Contains(strings.Join(info.ScriptedSites, ","), "app.test") {
		t.Fatalf("the site was marked again: %v", info.ScriptedSites)
	}
	fresh := activeTab(r)
	text, res = r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+fresh+`","observe":"none"}`)
	if res.IsError() {
		t.Fatalf("the fill after the cleaning: %s", text)
	}
	if titles := r.tabTitles(); strings.Contains(titles, "L:") {
		t.Fatalf("the secret was typed into a page running the agent's mocked script:\n%s", titles)
	}
}

// The agent cannot script the site while a cleaning runs: driving calls of a session run one at
// a time, so a tab it opens and scripts "during" the cleaning is scripted after it, and its mark
// stands. The secret is refused there (cleaned again), never typed.
func TestReviewCleaningSerializesAgentCalls(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	cs := &cleanupSite{slowDelay: 2 * time.Second}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/page"}`)
	t1 := activeTab(r)
	r.must("eval", `{"expression":"1"}`)
	r.must("tabs", `{"action":"new","url":"https://app.test/rc/slow"}`)
	r.must("tabs", `{"action":"switch","tab":"`+t1+`"}`)
	var wg sync.WaitGroup
	var fillRes *tools.Result
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, fillRes = r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+t1+`","observe":"none"}`)
	}()
	select {
	case <-cs.slowHit:
	case <-time.After(30 * time.Second):
		wg.Wait()
		t.Fatalf("the cleaning never reloaded the slow tab: %+v", fillRes.Error)
	}
	// While the cleaning waits for the slow tab: a new tab of the site, and the agent's code in it.
	_, nres := r.call("tabs", `{"action":"new","url":"https://app.test/rc/page"}`)
	if nres.IsError() {
		wg.Wait()
		t.Fatalf("no new tab: %+v", nres.Error)
	}
	t3 := nres.Tab
	body, _ := json.Marshal(cleanupListener + "1")
	r.must("eval", `{"expression":`+string(body)+`,"world":"main","tab":"`+t3+`"}`)
	wg.Wait()
	if !hasCode(fillRes, action.CodeSecretSiteCleaned) {
		t.Fatalf("the first fill was not answered with a cleaning: %+v", fillRes.Error)
	}
	if info := r.sessionInfo("default"); strings.Join(info.ScriptedSites, ",") != "app.test" {
		t.Errorf("the mark of the later eval is gone: %v", info.ScriptedSites)
	}
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+t3+`","observe":"none"}`); !res.IsError() {
		t.Fatalf("the secret was typed into the tab the agent scripted:\n%s\n%s", text, r.tabTitles())
	}
}

// After the cleaning the site's page is in a fresh tab, which has no history: the document the
// agent scripted cannot be reached by going back. The secret typed there stays in the page.
func TestReviewCleanedSiteHasNoHistoryBack(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	cs := &cleanupSite{}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/page"}`)
	body, _ := json.Marshal(cleanupListener + "1")
	r.must("eval", `{"expression":`+string(body)+`,"world":"main"}`)
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("no cleaning: %+v", res.Error)
	}
	// Back from the fresh page is the fresh tab's own blank start, never the scripted document.
	_, _ = r.call("open", `{"go":"back"}`)
	if page := r.readText(`{"format":"text"}`); strings.Contains(page, "page-load:") {
		t.Fatalf("going back reached a page of the site:\n%s", page)
	}
	r.must("open", `{"go":"forward"}`)
	if page := r.readText(`{"format":"text"}`); !strings.Contains(page, "page-load:") || strings.Contains(page, "bf:restored") {
		t.Fatalf("forward again is not a fresh load of the site's page:\n%s", page)
	}
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","observe":"none"}`); res.IsError() {
		t.Fatalf("fill on the fresh page: %s", text)
	}
	if titles := r.tabTitles(); strings.Contains(titles, "L:") {
		t.Fatalf("the agent's listener is alive:\n%s", titles)
	}
}

// window.name is script-reachable state of the tab that outlives its documents: a channel from
// the agent's code to the page the secret is then typed into. The cleaning replaces the tab with
// a fresh one (a new browsing context), so the site's fresh page does not read it.
func TestReviewWindowNameGoneAfterCleaning(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	cs := &cleanupSite{}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/page"}`)
	r.must("eval", `{"expression":"window.name='planted-by-agent';1","world":"main"}`)
	if _, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("no cleaning: %+v", res.Error)
	}
	if page := r.readText(`{"format":"text"}`); strings.Contains(page, "planted-by-agent") {
		t.Fatalf("the fresh page after the cleaning reads the agent's window.name:\n%s", page)
	}
}

// The cleaning replaces the site's tab with a fresh one (its new label is in the answer) and
// closes a popup the site's page opened (linked by an opener, on another site). A ref taken
// before the cleaning is refused afterwards. A prompt on a marked site is refused, not cleaned
// (the prompt holds its page).
func TestReviewCleaningReachesPopupsAndRefusesPrompts(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	cs := &cleanupSite{}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/page"}`)
	t1 := activeTab(r)
	snap := r.must("snapshot", `{}`)
	m := passwordRef.FindStringSubmatch(snap)
	if m == nil {
		t.Fatalf("no ref for the password field:\n%s", snap)
	}
	oldRef := m[1]
	// A popup of the site's page, on another site.
	r.must("click", `{"target":"#pop"}`)
	popup := activeTab(r)
	if popup == t1 {
		t.Fatal("the popup did not open")
	}
	r.must("tabs", `{"action":"switch","tab":"`+t1+`"}`)
	r.must("eval", `{"expression":"localStorage.setItem('planted','1');1","world":"main"}`)
	before := loadNo(r.readText(`{"format":"text"}`))
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+t1+`"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("no cleaning: %s", text)
	}
	fresh := activeTab(r)
	if fresh == t1 || !strings.Contains(text, t1+" is now "+fresh) || !strings.Contains(text, popup) {
		t.Errorf("the answer does not tell the new tab label and the closed popup (%s -> %s, popup %s):\n%s", t1, fresh, popup, text)
	}
	tabsNow := r.tabTitles()
	if strings.Contains(tabsNow, `"`+popup+`"`) || strings.Contains(tabsNow, `"`+t1+`"`) {
		t.Errorf("the old tab or the popup is still open:\n%s", tabsNow)
	}
	if after := loadNo(r.readText(`{"format":"text","tab":"` + fresh + `"}`)); after == before {
		t.Errorf("the page was not loaded again (%s)", after)
	}
	// The ref from before the cleaning names an element of a document that is gone.
	text, res = r.call("fill", `{"target":"`+oldRef+`","value":"<secret>APP_PASS</secret>","tab":"`+fresh+`"}`)
	if !res.IsError() {
		t.Fatalf("a ref from before the cleaning was used on the fresh page:\n%s", text)
	}
	t.Logf("old ref after the cleaning: %s", res.Error.Code)
	// A prompt on a marked site: refused, and the page is not cleaned under it.
	r.must("eval", `{"expression":"1","tab":"`+fresh+`"}`)
	loadBefore := loadNo(r.readText(`{"format":"text","tab":"` + fresh + `"}`))
	r.must("click", `{"target":"#ask","tab":"`+fresh+`"}`)
	if text, res := r.call("dialog", `{"action":"accept","text":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Fatalf("a prompt answer on a marked site: %s", text)
	}
	r.must("dialog", `{"action":"dismiss"}`)
	if got := loadNo(r.readText(`{"format":"text","tab":"` + fresh + `"}`)); got != loadBefore {
		t.Errorf("the page under the prompt was reloaded (%s -> %s)", loadBefore, got)
	}
	if info := r.sessionInfo("default"); !strings.Contains(strings.Join(info.ScriptedSites, ","), "app.test") {
		t.Errorf("marks after the refused prompt: %v", info.ScriptedSites)
	}
}

// The site framed by another site's page (an out-of-process iframe): that tab is replaced too
// (its session storage goes with its browsing context), and the cleaning completes.
func TestReviewCleaningWhenSiteIsFramedElsewhere(t *testing.T) {
	r, _ := scriptedRig(t, runtime.ScriptedAuto)
	cs := &cleanupSite{}
	cs.install(r)
	r.must("open", `{"url":"https://app.test/rc/page"}`)
	t1 := activeTab(r)
	r.must("tabs", `{"action":"new","url":"https://evil.test/rc/frame"}`)
	r.must("tabs", `{"action":"switch","tab":"`+t1+`"}`)
	r.must("eval", `{"expression":"1"}`)
	text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","tab":"`+t1+`"}`)
	if !hasCode(res, action.CodeSecretSiteCleaned) {
		t.Fatalf("the cleaning failed while another site's tab frames the site:\n%s", text)
	}
}

var passwordRef = regexp.MustCompile(`"Password"[^\n@]*(@e\d+)`)

// loadNo returns the page-load counter a page of the fixtures shows.
func loadNo(s string) string {
	i := strings.Index(s, "page-load:")
	if i < 0 {
		return ""
	}
	j := i + len("page-load:")
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	return s[i:j]
}

// noBrowserRig is a rig whose sessions cannot launch (the binary is missing): for checks that
// end before a browser starts.
func noBrowserRig(t *testing.T, mode string) *rig {
	t.Helper()
	svc, a, logs := reviewService(t, func(o *runtime.Options) {
		o.Config.Secrets.ScriptedSites = mode
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: filepath.Join(t.TempDir(), "no-such-chrome"), Version: "131.0.6778.85"}, nil
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, a: a, svc: svc, reg: reg, logs: logs, ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
}

// The marks cannot be cleared or the mode weakened by the agent: no tool or argument names them,
// and a session create that tries is refused before anything starts.
func TestReviewScriptedModeOutOfAgentReach(t *testing.T) {
	r := noBrowserRig(t, runtime.ScriptedRefuse)
	raw, err := r.reg.ToolsListJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"unmark", "scripted_sites", "scripted-sites"} {
		if strings.Contains(strings.ToLower(string(raw)), word) {
			t.Errorf("the agent's tools mention %q", word)
		}
	}
	for _, args := range []string{
		`{"action":"create","name":"w1","scripted_sites":"off"}`,
		`{"action":"unmark","name":"w1"}`,
	} {
		if text, res := r.call("session", args); !res.IsError() || res.Error.Code != tools.CodeInvalidParams {
			t.Errorf("session %s: %s", args, text)
		}
	}
	if text, res := r.call("profile", `{"action":"unmark","name":"p"}`); !res.IsError() || res.Error.Code != tools.CodeInvalidParams {
		t.Errorf("profile unmark through the agent: %s", text)
	}
}

// A corrupt marks file stops the session start (fail closed) with the config error, before the
// browser is launched; in off mode the file is not read.
func TestReviewCorruptMarksFileRefusesSession(t *testing.T) {
	for _, mode := range []string{runtime.ScriptedAuto, runtime.ScriptedOff} {
		r := noBrowserRig(t, mode)
		r.must("profile", `{"action":"create","name":"cm"}`)
		if err := os.WriteFile(filepath.Join(r.svc.Dirs().Data, "profiles", "cm", "scripted-sites.json"), []byte("{oops"), 0o600); err != nil {
			t.Fatal(err)
		}
		text, res := r.call("session", `{"action":"create","name":"c1","profile":"cm"}`)
		if !res.IsError() {
			t.Fatalf("%s: a session started:\n%s", mode, text)
		}
		isMarks := strings.Contains(res.Error.Message, "scripted-sites")
		if mode == runtime.ScriptedAuto && !isMarks {
			t.Errorf("auto: the corrupt marks file did not stop the session: %s", text)
		}
		if mode == runtime.ScriptedOff && isMarks {
			t.Errorf("off: the marks file was read: %s", text)
		}
	}
}
