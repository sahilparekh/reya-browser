package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// The shared dispatcher refuses a known tool the filter turns off, lets an unknown name reach
// the registry's UNKNOWN_TOOL, turns missing or null arguments into {} and lists only enabled
// tools.
func TestReviewDispatcherFilter(t *testing.T) {
	d, err := NewDispatcher(fakeRegistry(t), "echo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := session.Caller{Owner: "t"}
	if r := d.Dispatch(ctx, c, "whoami", nil, nil); r.Error == nil || r.Error.Code != tools.CodeToolDisabled {
		t.Errorf("disabled tool: %+v", r.Error)
	}
	if r := d.Dispatch(ctx, c, "nope", nil, nil); r.Error == nil || r.Error.Code != tools.CodeUnknownTool {
		t.Errorf("unknown tool: %+v", r.Error)
	}
	for _, args := range []json.RawMessage{nil, json.RawMessage(" null "), json.RawMessage("")} {
		if r := d.Dispatch(ctx, c, "echo", args, nil); r.IsError() {
			t.Errorf("args %q: %+v", args, r.Error)
		}
	}
	if ts := d.Tools(); len(ts) != 1 || ts[0].Name != "echo" {
		t.Errorf("tools: %v", ts)
	}
	if _, err := NewDispatcher(fakeRegistry(t), "echo,missing", "", nil); err == nil {
		t.Error("a filter naming an unknown tool was accepted")
	}
}

// With structured content on, a result whose content is all in Text (read, network, console,
// events) carries it once, as the text content: an MCP client that passed both to the model
// would pay for the page text twice.
func TestReviewStructuredContentRepeatsText(t *testing.T) {
	c, _, _ := startServer(t, Options{Structured: true})
	c.init()
	payload := strings.Repeat("page-text ", 200)
	b, _ := json.Marshal(map[string]any{"text": payload})
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":` + string(b) + `}}`)
	m, _ := c.reply(1)
	text, _ := resultText(t, m)
	sc, _ := m["result"].(map[string]any)["structuredContent"].(map[string]any)
	st, _ := sc["text"].(string)
	if strings.Contains(text, payload) && strings.Contains(st, payload) {
		t.Errorf("the tool's text is sent twice (%d bytes each)", len(payload))
	}
}
