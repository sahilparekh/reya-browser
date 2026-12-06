package agent

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// review4: frames whose origin is opaque or inherited, and the session's guard state across a
// browser restart.

const r4Field = `<input id=pw type=password aria-label=Inner>`

func review4Pages(r *rig) {
	page := func(path, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		})
	}
	page("/r4/sandboxed", `<!doctype html><title>Sandboxed</title><iframe sandbox="allow-scripts allow-forms" srcdoc="`+r4Field+`"></iframe>`)
	page("/r4/srcdoc", `<!doctype html><title>Srcdoc</title><iframe srcdoc="`+r4Field+`"></iframe>`)
	page("/r4/blob", `<!doctype html><title>Blob</title><script>
var f = document.createElement('iframe');
f.src = URL.createObjectURL(new Blob(['`+r4Field+`'], {type: 'text/html'}));
document.documentElement.appendChild(f);
</script>`)
}

var innerRef = regexp.MustCompile(`"Inner"[^\n@]*(@e\d+)`)

// fillInner fills the secret into the field inside the page's frame.
func fillInner(t *testing.T, r *rig, url string) (string, error) {
	t.Helper()
	r.must("open", `{"url":"`+url+`"}`)
	var ref string
	for i := 0; i < 20 && ref == ""; i++ {
		if m := innerRef.FindStringSubmatch(r.must("snapshot", `{"mode":"full"}`)); m != nil {
			ref = m[1]
		} else {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if ref == "" {
		t.Fatalf("%s: no field in the frame", url)
	}
	text, res := r.call("fill", `{"target":"`+ref+`","value":"<secret>APP_PASS</secret>"}`)
	if res.IsError() {
		return text, res.Error
	}
	return text, nil
}

// Fields inside a sandboxed iframe, a srcdoc iframe and a blob: iframe, on a clean and then on a
// tainted parent: the sandboxed frame never gets the secret; the others follow their parent.
func TestReviewSecretInOpaqueAndInheritedFrames(t *testing.T) {
	// The test taints the site with eval after secrets were typed there, which the site rule
	// refuses; it is about the frames, so it takes the document rule.
	r := startRigWith(t, evalGuardDocument)
	review2Pages(r)
	review4Pages(r)
	for _, p := range []string{"sandboxed", "srcdoc", "blob"} {
		text, err := fillInner(t, r, "https://app.test/r4/"+p)
		t.Logf("clean parent, %s frame: typed=%v", p, err == nil)
		if p == "sandboxed" && err == nil {
			t.Errorf("a secret was typed into a sandboxed frame:\n%s", text)
		}
		if p != "sandboxed" && err != nil {
			t.Errorf("%s frame on a clean parent refused: %v", p, err)
		}
	}
	r.must("open", `{"url":"https://app.test/r2/plain"}`)
	r.must("eval", `{"expression":"1"}`)
	for _, p := range []string{"sandboxed", "srcdoc", "blob"} {
		text, err := fillInner(t, r, "https://app.test/r4/"+p)
		if err == nil {
			t.Errorf("%s frame on a tainted parent took the secret:\n%s", p, text)
			continue
		}
		ae, _ := err.(*action.Error)
		if ae == nil || (ae.Code != action.CodeSecretDocumentScripted && ae.Code != vault.CodeFrameDenied) {
			t.Errorf("%s frame on a tainted parent: %v", p, err)
		}
	}
}

// The session's taint and the sites that held a secret survive a browser restart (a crash with
// restart on): after it, eval is refused on the site that held the secret, and a secret is
// refused on a site the agent ran script on.
func TestReviewGuardStateSurvivesRestart(t *testing.T) {
	browserTest(t)
	site := testsite.Start(t)
	lo := chrometest.Options(t, site)
	svc, a, _ := reviewService(t, func(o *runtime.Options) {
		o.Launch = lo
		o.Restart = supervisor.RestartOnCrash
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		}
	})
	reg, err := a.Registry()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, a: a, svc: svc, reg: reg, svcSite: site,
		ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
	review2Pages(r)
	site.HandleFunc("evil.test", "GET /r4/form", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Other</title><input id="pw" type="password" aria-label="Password">`)
	})

	r.must("open", `{"url":"https://app.test/r2/opener"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("tabs", `{"action":"new","url":"https://evil.test/r4/form"}`)
	r.must("eval", `{"expression":"1"}`) // taints evil.test; it cannot reach the app tab

	var pid int
	for _, s := range svc.Manager().Sessions() {
		pid = s.Info().PID
	}
	if pid <= 0 {
		t.Fatal("no browser pid")
	}
	if err := killPID(pid); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, res := r.call("open", `{"url":"https://app.test/r2/plain"}`); !res.IsError() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the browser did not come back")
		}
		time.Sleep(500 * time.Millisecond)
	}
	restarts := 0
	for _, s := range svc.Manager().Sessions() {
		restarts = s.Info().Restarts
	}
	if restarts < 1 {
		t.Fatalf("no restart recorded")
	}
	if text, res := r.call("eval", `{"expression":"1"}`); !hasCode(res, vault.CodeEvaluateBlocked) {
		t.Errorf("eval on the site that held a secret was allowed after the restart:\n%s", text)
	}
	if text, res := r.call("network", route("**/r2/x.js", "mock", map[string]any{"body": "1"})); !hasCode(res, vault.CodeEvaluateBlocked) {
		t.Errorf("a mock route was allowed after the restart:\n%s", text)
	}
	r.must("open", `{"url":"https://evil.test/r4/form"}`)
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`); !hasCode(res, action.CodeSecretDocumentScripted) {
		t.Errorf("the taint was lost in the restart:\n%s", text)
	}
}

// killPID ends pid at once: SIGKILL on Unix, TerminateProcess on Windows.
func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
