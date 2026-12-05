package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/httpapi"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// daemonPass is handed over by the operator; it may appear in nothing printed or logged.
const daemonPass = "Daemon-Handed-Over-77"

// browsersUnder lists live processes whose command line names dir (the browsers of a daemon
// whose profiles live there).
func browsersUnder(t *testing.T, dir string) []int {
	t.Helper()
	ps, err := proc.List()
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, p := range ps {
		if !p.Zombie && p.PID != os.Getpid() && strings.Contains(p.Cmdline, dir) {
			out = append(out, p.PID)
		}
	}
	return out
}

// start → status → a tool call over HTTP on real Chrome → a secrets hand-over with the operator
// token → stop, then nothing is left running and nothing is left open.
func TestDaemonEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	slow := time.Duration(1)
	if os.Getenv("CI") != "" {
		slow = 3
	}
	site := testsite.Start(t)
	posted := make(chan string, 4)
	site.HandleFunc("app.test", "GET /daemon/login", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Sign in</title><form method="post" action="/daemon/in">
<label>Password <input name="password" type="password"></label><button type="submit">Go</button></form>`)
	})
	site.HandleFunc("app.test", "POST /daemon/in", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		posted <- r.PostForm.Get("password")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><title>In</title><h1>Signed in</h1><p>%s</p>`, r.PostForm.Get("password"))
	})

	home, _, _ := daemonHome(t)
	t.Setenv("REYA_BROWSER_SECRETS_SOURCE", "host")
	_, cfg, dirs := reloadHome(t)
	lo := chrometest.Options(t, site)
	headless := true
	p := newInProc(t, func(s *daemonSetup) {
		s.Runtime = func(o *runtime.Options) {
			o.Launch, o.Headless, o.NoVault = lo, &headless, true
			o.Resolve = func(context.Context, string) (browser.Binary, error) {
				return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
			}
		}
	})
	paths := pathsFor(cfg, dirs)
	var printed bytes.Buffer
	var out, errb bytes.Buffer
	if code := startWith(nil, &out, &errb, p.spawn); code != 0 {
		t.Fatalf("start: %d\n%s\n%s\n%s", code, out.String(), errb.String(), p.logs.String())
	}
	printed.WriteString(out.String() + errb.String())
	code, sout, serr := cmd("status", "--json")
	printed.WriteString(sout + serr)
	var rep struct {
		Answering bool
		Health    health
	}
	if code != 0 || json.Unmarshal([]byte(sout), &rep) != nil || !rep.Answering {
		t.Fatalf("status: %d %s %s", code, sout, serr)
	}
	base := ""
	for _, l := range rep.Health.Listeners {
		if l.Network == "tcp" {
			base = "http://" + l.Address
		}
	}
	if base == "" {
		t.Fatalf("no TCP listener: %s", sout)
	}
	agentTok, opTok := readToken(t, paths.AgentTokenFile), readToken(t, paths.OperatorTokenFile)

	seen := &bytes.Buffer{}
	do := func(method, path, token, client, body string) (int, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second*slow)
		defer cancel()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		hr, _ := http.NewRequestWithContext(ctx, method, base+path, rd)
		hr.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			hr.Header.Set("Content-Type", "application/json")
		}
		if client != "" {
			hr.Header.Set(httpapi.ClientHeader, client)
		}
		res, err := http.DefaultClient.Do(hr)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		seen.Write(b)
		return res.StatusCode, string(b)
	}
	st, body := do("POST", "/v1/clients", agentTok, "", `{"name":"e2e"}`)
	var hs struct {
		Data struct {
			Client string `json:"client"`
		} `json:"data"`
	}
	if st != 200 || json.Unmarshal([]byte(body), &hs) != nil || hs.Data.Client == "" {
		t.Fatalf("handshake: %d %s", st, body)
	}
	client := hs.Data.Client

	st, body = do("POST", "/v1/open", agentTok, client, `{"url":"https://app.test/daemon/login"}`)
	var opened struct {
		OK      bool   `json:"ok"`
		Session string `json:"session"`
	}
	if st != 200 || json.Unmarshal([]byte(body), &opened) != nil || !opened.OK || opened.Session == "" {
		t.Fatalf("open: %d %s", st, body)
	}
	if pids := browsersUnder(t, home); len(pids) == 0 {
		t.Fatal("no browser process found under the daemon's home; the leftover check would prove nothing")
	}

	secrets := `[{"name":"DAEMON_PASS","value":"` + daemonPass + `","domains":["app.test"]}]`
	if st, body := do("PUT", "/v1/sessions/"+opened.Session+"/secrets", agentTok, client, secrets); st != 403 {
		t.Fatalf("hand-over with the agent token: %d %s", st, body)
	}
	if st, body := do("PUT", "/v1/sessions/"+opened.Session+"/secrets", opTok, "", secrets); st != 200 || !strings.Contains(body, `"DAEMON_PASS"`) {
		t.Fatalf("hand-over with the operator token: %d %s", st, body)
	}
	st, body = do("POST", "/v1/fill", agentTok, client,
		`{"fields":{"input[name=password]":"<secret>DAEMON_PASS</secret>"},"submit":"button[type=submit]"}`)
	if st != 200 {
		t.Fatalf("fill: %d %s", st, body)
	}
	select {
	case v := <-posted:
		if v != daemonPass {
			t.Fatal("the page did not receive the handed-over value")
		}
	case <-time.After(30 * time.Second * slow):
		t.Fatalf("the form was not posted: %s", body)
	}
	do("POST", "/v1/wait", agentTok, client, `{"for":"text","value":"Signed in","timeout_ms":20000}`)
	st, body = do("POST", "/v1/read", agentTok, client, `{"format":"text"}`)
	if st != 200 || !strings.Contains(body, "[secret:DAEMON_PASS]") || !strings.Contains(body, `"text":`) {
		t.Errorf("read over HTTP: %d %s", st, body)
	}
	code, sout, serr = cmd("status")
	printed.WriteString(sout + serr)
	if code != 0 || !strings.Contains(sout, "sessions        1") {
		t.Errorf("status with a session: %d %s", code, sout)
	}

	code, sout, serr = cmd("stop")
	printed.WriteString(sout + serr)
	if code != 0 {
		t.Fatalf("stop: %d %s %s", code, sout, serr)
	}
	if code, ok := p.last(60 * time.Second); !ok || code != 0 {
		t.Fatalf("the daemon did not return cleanly: %d %v", code, ok)
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(browsersUnder(t, home)) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if pids := browsersUnder(t, home); len(pids) > 0 {
		t.Errorf("browser processes left after stop: %v", pids)
	}
	for _, gone := range []string{paths.Socket, paths.State} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is left after stop", gone)
		}
	}
	if held(paths) || profile.LockHeld(paths.Socket+".lock") {
		t.Error("a lock is still held after stop")
	}
	for _, f := range []string{paths.AgentTokenFile, paths.OperatorTokenFile} {
		if m := mode(t, f); m != 0o600 {
			t.Errorf("%s: mode %v after stop", f, m)
		}
	}
	all := printed.String() + seen.String() + p.logs.String() + p.stderr.String()
	for name, v := range map[string]string{"the agent token": agentTok, "the operator token": opTok, "the handed-over value": daemonPass} {
		if strings.Contains(all, v) {
			t.Errorf("%s reached an output, a response or the log", name)
		}
	}
}
