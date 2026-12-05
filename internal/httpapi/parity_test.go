package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// TestSameResultAsDirectDispatch runs tools that need no browser over HTTP and directly through
// the registry with the same caller, and compares both renderings byte for byte.
func TestSameResultAsDirectDispatch(t *testing.T) {
	svc := hostService(t, runtime.SourceHost, nil)
	ag := agent.New(svc)
	srv, err := ForAgent(ag, Options{AgentToken: agentTok, OperatorToken: opTok})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(func() {
		ts.Close()
		srv.Close()
	})
	f := &fixture{t: t, srv: srv, ts: ts}
	c := f.client("parity")
	reg, err := ag.Registry()
	if err != nil {
		t.Fatal(err)
	}
	var owner string
	srv.clients.mu.Lock()
	owner = srv.clients.byID[c].caller.Owner
	caller := srv.clients.byID[c].caller
	srv.clients.mu.Unlock()
	if !strings.HasPrefix(owner, "api:parity:") {
		t.Fatalf("owner %q", owner)
	}
	// direct runs the call through the registry and renders it as MCP does.
	direct := func(tool, args string, mode tools.Mode) string {
		ctx := agent.WithCaller(context.Background(), session.Caller{Owner: owner, Conn: caller.Conn})
		r := reg.Invoke(ctx, &tools.Call{Tool: tool, Args: json.RawMessage(args), Owner: owner})
		return ag.Render(r, mode)
	}
	for _, c2 := range []struct {
		tool, args string
		status     int
	}{
		{"session", `{"action":"list"}`, 200},
		{"profile", `{"action":"list"}`, 200},
		{"secret", `{"action":"list"}`, 200},
		{"profile", `{"action":"get"}`, 400},
		{"session", `{"action":"fly"}`, 400},
		{"click", `{"target":"@e1","extra":true}`, 400},
		{"opn", `{}`, 404},
		{"record", `{"action":"status"}`, 501},
	} {
		for _, mode := range []tools.Mode{tools.ModeJSON, tools.ModeText} {
			path := "/v1/" + c2.tool
			if mode == tools.ModeText {
				path += "?format=text"
			}
			r := f.do(req{method: "POST", path: path, body: c2.args, token: agentTok, client: c})
			want := direct(c2.tool, c2.args, mode)
			if got := strings.TrimSuffix(r.body, "\n"); got != want {
				t.Errorf("%s %s mode %d:\nhttp   %s\ndirect %s", c2.tool, c2.args, mode, got, want)
			}
			if r.status != c2.status {
				t.Errorf("%s %s: status %d, want %d", c2.tool, c2.args, r.status, c2.status)
			}
		}
	}
	// The session aliases are the session tool.
	r := f.do(req{method: "GET", path: "/v1/sessions", token: agentTok, client: c})
	if !strings.Contains(r.body, `"text":"`) {
		t.Errorf("the session list has no text: %s", r.body)
	}
	if want := direct("session", `{"action":"list"}`, tools.ModeJSON); strings.TrimSpace(r.body) != want {
		t.Errorf("GET /v1/sessions:\n%s\n%s", r.body, want)
	}
	if r := f.do(req{method: "GET", path: "/v1/sessions/nope", token: agentTok, client: c}); r.status != 404 || r.code() != "SESSION_NOT_FOUND" {
		t.Errorf("get unknown session: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "DELETE", path: "/v1/sessions/nope", token: agentTok, client: c}); r.status != 404 {
		t.Errorf("close unknown session: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "POST", path: "/v1/sessions", body: `{"action":"list"}`, token: agentTok, client: c}); r.status != 400 {
		t.Errorf("create with another action: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: "POST", path: "/v1/sessions", body: `{"name":"bad name!"}`, token: agentTok, client: c}); r.env.OK {
		t.Errorf("create with a bad name: %d %s", r.status, r.body)
	}
	// Tools listed over HTTP are the ones MCP lists.
	r = f.do(req{method: "GET", path: "/v1/tools", token: agentTok})
	var d struct {
		Tools []tools.MCPTool `json:"tools"`
	}
	if err := json.Unmarshal(r.env.Data, &d); err != nil || len(d.Tools) != len(reg.MCPTools()) {
		t.Errorf("tools: %d listed, %d in the registry", len(d.Tools), len(reg.MCPTools()))
	}
}
