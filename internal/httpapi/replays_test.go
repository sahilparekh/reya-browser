package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

func replayFixture(t *testing.T) (*fixture, *runtime.Service) {
	t.Helper()
	svc := reviewService(t, func(*config.Config) {})
	srv, err := ForAgent(agent.New(svc), Options{AgentToken: agentTok, OperatorToken: opTok})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, srv: srv, ts: httptest.NewServer(srv)}
	t.Cleanup(func() {
		f.ts.Close()
		srv.Close()
	})
	return f, svc
}

// The library routes take the operator token; scripts are made from a recording, stored with
// a strict check and never overwritten unless asked.
func TestReplayRoutes(t *testing.T) {
	f, svc := replayFixture(t)
	st := svc.Recordings()
	if st == nil {
		t.Fatal("no action log")
	}
	ref := record.SessionRef{ID: "s_rp1", Name: "work"}
	for _, e := range []*record.Entry{
		{Tool: "open", OK: true, Args: json.RawMessage(`{"url":"https://app.test/login"}`), URLAfter: "https://app.test/login"},
		{Tool: "snapshot", OK: true, Args: json.RawMessage(`{}`), URLAfter: "https://app.test/login"},
		{Tool: "fill", OK: true, Args: json.RawMessage(`{"target":"#email","value":"ops@app.test"}`), URLAfter: "https://app.test/login",
			Targets: []record.Target{{Role: "textbox", Name: "Email", Locators: json.RawMessage(`{"tag":"input","css":"#email","unique":{"css":true}}`)}}},
		{Tool: "click", OK: true, Args: json.RawMessage(`{"target":"text=Sign in"}`), URLAfter: "https://app.test/home"},
	} {
		if _, _, err := st.Append(ref, e); err != nil {
			t.Fatal(err)
		}
	}

	for _, q := range []req{
		{method: http.MethodGet, path: "/v1/replays"},
		{method: http.MethodGet, path: "/v1/replays/x"},
		{method: http.MethodPut, path: "/v1/replays/x", body: `{}`},
		{method: http.MethodDelete, path: "/v1/replays/x"},
		{method: http.MethodPost, path: "/v1/sessions/work/replay", body: `{"name":"x"}`},
	} {
		q.token = agentTok
		if r := f.do(q); r.status != http.StatusForbidden || r.code() != string(CodeOperatorOnly) {
			t.Errorf("%s %s with the agent token: %d %s", q.method, q.path, r.status, r.body)
		}
	}

	save := func(body string) resp {
		return f.do(req{method: http.MethodPost, path: "/v1/sessions/work/replay", body: body, token: opTok})
	}
	r := save(`{"name":"app.test/sign-in","params":{"email":"ops@app.test"},"description":"Sign in"}`)
	if r.status != 200 || !strings.Contains(r.body, `"steps":3`) || !strings.Contains(r.body, `"email"`) {
		t.Fatalf("save: %d %s", r.status, r.body)
	}
	path := filepath.Join(runtime.ReplaysDir(svc.Dirs()), "app.test", "sign-in.json")
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), `"{{email}}"`) {
		t.Fatalf("file: %v %s", err, b)
	}
	if r := save(`{"name":"app.test/sign-in"}`); r.status != http.StatusConflict || r.code() != "REPLAY_EXISTS" {
		t.Errorf("save again: %d %s", r.status, r.body)
	}
	if r := save(`{"name":"app.test/sign-in","force":true,"last":1}`); r.status != 200 || !strings.Contains(r.body, `"steps":1`) {
		t.Errorf("save with force: %d %s", r.status, r.body)
	}
	for _, body := range []string{`{"name":"../x"}`, `{"name":"x","params":{"email":"nowhere"}}`, `{"name":"x","bogus":1}`, `{}`} {
		if r := save(body); r.status != http.StatusBadRequest {
			t.Errorf("save %s: %d %s", body, r.status, r.body)
		}
	}
	if r := f.do(req{method: http.MethodPost, path: "/v1/sessions/nobody/replay", body: `{"name":"x"}`, token: opTok}); r.status != 404 {
		t.Errorf("save from a missing recording: %d %s", r.status, r.body)
	}

	// Read, list, store, delete.
	r = f.do(req{method: http.MethodGet, path: "/v1/replays/app.test/sign-in", token: opTok})
	if r.status != 200 || !strings.Contains(r.body, `"format":"reya-replay"`) {
		t.Fatalf("get: %d %s", r.status, r.body)
	}
	var env struct {
		Data struct {
			Replay json.RawMessage `json:"replay"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(r.body), &env)
	doc := strings.Replace(string(env.Data.Replay), `"name":"app.test/sign-in"`, `"name":"copy"`, 1)
	put := func(name, body string, force bool) resp {
		p := "/v1/replays/" + name
		if force {
			p += "?force=true"
		}
		return f.do(req{method: http.MethodPut, path: p, body: body, token: opTok})
	}
	if r := put("copy", doc, false); r.status != 200 {
		t.Errorf("put: %d %s", r.status, r.body)
	}
	if r := put("copy", doc, false); r.status != http.StatusConflict {
		t.Errorf("put again: %d %s", r.status, r.body)
	}
	if r := put("copy", doc, true); r.status != 200 {
		t.Errorf("put with force: %d %s", r.status, r.body)
	}
	if r := put("other", doc, false); r.status != 400 || !strings.Contains(r.body, "calls itself") {
		t.Errorf("put under another name: %d %s", r.status, r.body)
	}
	for _, bad := range []string{
		strings.Replace(doc, `"tool":"click"`, `"tool":"eval"`, 1),
		strings.Replace(doc, `"version":1`, `"version":9`, 1),
		strings.Replace(doc, `"format"`, `"extra":1,"format"`, 1),
		`[]`,
	} {
		if r := put("copy", bad, true); r.status != 400 || r.code() != "REPLAY_SCRIPT_INVALID" {
			t.Errorf("put %.60s: %d %s", bad, r.status, r.body)
		}
	}
	for _, p := range []string{"/v1/replays/" + url.PathEscape("../../etc/passwd"), "/v1/replays/a/b/c", "/v1/replays/UP"} {
		if r := f.do(req{method: http.MethodGet, path: p, token: opTok}); r.status != 400 && r.status != 404 {
			t.Errorf("get %s: %d %s", p, r.status, r.body)
		}
	}
	r = f.do(req{method: http.MethodGet, path: "/v1/replays", token: opTok})
	if r.status != 200 || !strings.Contains(r.body, `"name":"app.test/sign-in"`) || !strings.Contains(r.body, `"name":"copy"`) {
		t.Errorf("list: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: http.MethodDelete, path: "/v1/replays/copy", token: opTok}); r.status != 200 {
		t.Errorf("delete: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: http.MethodDelete, path: "/v1/replays/copy", token: opTok}); r.status != 404 || r.code() != "REPLAY_NOT_FOUND" {
		t.Errorf("delete again: %d %s", r.status, r.body)
	}
}
