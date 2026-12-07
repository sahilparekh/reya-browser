package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// progressRegistry is fakeRegistry with a tool that reports progress, a secret in one message.
func progressRegistry(t *testing.T) *tools.Registry {
	r := fakeRegistry(t)
	r.MustRegister(&tools.ToolSpec{Name: "steps", Title: "Steps", Description: "Report progress.", Params: echoParams{},
		Handler: func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			c.Report(1, 2, "half way TOPSECRET")
			c.Report(2, 2, "done")
			return &tools.Result{OK: true, Text: "stepped TOPSECRET", Image: &tools.Image{MIME: "image/png", Data: []byte{1, 2, 3}}}, nil
		}})
	return r
}

func mcpLines(t *testing.T, body string) []MCPLine {
	t.Helper()
	var out []MCPLine
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			t.Fatalf("an empty line in a format=mcp answer: %q", body)
		}
		var l MCPLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("not a line of the format: %q", sc.Text())
		}
		out = append(out, l)
	}
	return out
}

// format=mcp: progress lines while the call runs (masked), then the text and the envelope the
// MCP server would render, in one answer that says its format.
func TestFormatMCPStreamsProgressThenTheResult(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Registry = progressRegistry(t) })
	a := f.client("front")
	r := f.do(req{method: "POST", path: "/v1/steps?format=mcp", body: `{}`, token: agentTok, client: a})
	if r.status != 200 || r.header.Get(FormatHeader) != FormatMCP || r.header.Get("Content-Type") != MCPContentType {
		t.Fatalf("answer: %d %v %s", r.status, r.header, r.body)
	}
	if strings.Contains(r.body, "TOPSECRET") {
		t.Fatalf("a secret reached the answer: %s", r.body)
	}
	lines := mcpLines(t, r.body)
	if len(lines) != 3 || lines[0].Progress == nil || lines[0].Progress.Message != "half way [secret:X]" ||
		lines[0].Progress.Total != 2 || lines[1].Progress == nil || lines[1].Progress.Progress != 2 {
		t.Fatalf("progress lines: %s", r.body)
	}
	last := lines[2]
	want := &tools.Result{OK: true, Text: "stepped TOPSECRET"}
	if last.Progress != nil || last.Text != strings.ReplaceAll(tools.Render(want, tools.ModeText), "TOPSECRET", "[secret:X]") {
		t.Fatalf("text: %q", last.Text)
	}
	var env struct {
		OK    bool        `json:"ok"`
		Text  string      `json:"text"`
		Image tools.Image `json:"image"`
	}
	if err := json.Unmarshal(last.Result, &env); err != nil || !env.OK || env.Text != "stepped [secret:X]" || string(env.Image.Data) != "\x01\x02\x03" {
		t.Fatalf("envelope: %s", last.Result)
	}

	// Without progress, one line.
	r = f.do(req{method: "POST", path: "/v1/echo?format=mcp", body: `{"text":"hi"}`, token: agentTok, client: a})
	if lines := mcpLines(t, r.body); r.status != 200 || len(lines) != 1 || !strings.HasPrefix(lines[0].Text, "ok") {
		t.Fatalf("echo: %d %s", r.status, r.body)
	}
	// Without the format the answers are as before.
	r = f.call(a, "steps", `{}`)
	if r.header.Get(FormatHeader) != "" || !strings.HasPrefix(r.header.Get("Content-Type"), "application/json") || strings.Contains(r.body, "progress") {
		t.Fatalf("plain answer: %v %s", r.header, r.body)
	}
}

// Every answer to a format=mcp request is in the format, refusals before any call too, with the
// status and error header they always have.
func TestFormatMCPRefusals(t *testing.T) {
	f := newFixture(t, nil)
	r := f.do(req{method: "POST", path: "/v1/echo?format=mcp", body: `{}`})
	lines := mcpLines(t, r.body)
	if r.status != 401 || r.header.Get(FormatHeader) != FormatMCP || r.header.Get("X-Reya-Error") != "UNAUTHORIZED" ||
		len(lines) != 1 || !strings.HasPrefix(lines[0].Text, "error UNAUTHORIZED") {
		t.Fatalf("no token: %d %v %s", r.status, r.header, r.body)
	}
	r = f.do(req{method: "POST", path: "/v1/echo?format=mcp", body: `{}`, token: agentTok, client: "c_nope"})
	if lines := mcpLines(t, r.body); r.status != 404 || len(lines) != 1 || !strings.HasPrefix(lines[0].Text, "error "+string(CodeClientUnknown)) {
		t.Fatalf("unknown client: %d %s", r.status, r.body)
	}
	r = f.do(req{method: "POST", path: "/v1/clients?format=mcp", body: `{"name":"x"}`, token: agentTok})
	if lines := mcpLines(t, r.body); r.status != 200 || len(lines) != 1 || !strings.Contains(string(lines[0].Result), `"client":"c_`) {
		t.Fatalf("client: %d %s", r.status, r.body)
	}
}
