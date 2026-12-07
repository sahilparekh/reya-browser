package console

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/events"
)

type rig struct {
	t    *testing.T
	ctx  context.Context
	conn *cdp.Conn
	fake *cdptest.Browser
	page *cdp.Session
	c    *Capture
	bus  *events.Broker
}

func newRig(t *testing.T, mode cdp.Mode, cfg Config) *rig {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{Policy: cdp.NewPolicy(mode)})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	page, err := fake.Attach(ctx, conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	if cfg.Bus == nil {
		cfg.Bus = bus
	}
	cfg.Session = "s_test"
	c := New(cfg)
	t.Cleanup(c.Close)
	if err := c.Attach(ctx, page, "t1"); err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, ctx: ctx, conn: conn, fake: fake, page: page, c: c, bus: bus}
}

func (g *rig) emit(sid target.SessionID, method string, params any) {
	g.t.Helper()
	if err := g.fake.Emit(sid, method, params); err != nil {
		g.t.Fatal(err)
	}
}

// flush waits until every event emitted so far on sid was handled.
func (g *rig) flush(sid target.SessionID) {
	g.t.Helper()
	done := make(chan struct{})
	var once sync.Once
	rm := g.conn.Session(sid).OnEvent("Test.flushed", func(cdp.Event) { once.Do(func() { close(done) }) })
	defer rm()
	g.emit(sid, "Test.flushed", nil)
	select {
	case <-done:
	case <-g.ctx.Done():
		g.t.Fatal("timed out flushing")
	}
}

func TestStealthCaptureEnablesOnlyLogAndAudits(t *testing.T) {
	g := newRig(t, cdp.ModeStandard, Config{RequestRef: func(id string) string {
		if id == "R9" {
			return "r9"
		}
		return ""
	}})
	methods := strings.Join(g.fake.Methods(), ",")
	if !strings.Contains(methods, "Log.enable") || !strings.Contains(methods, "Audits.enable") || strings.Contains(methods, "Runtime") {
		t.Fatalf("methods %s", methods)
	}
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "network", "level": "error",
		"text": "Failed to load resource: the server responded with a status of 500 ()", "timestamp": 1.7e12,
		"url": "https://app.test/api/x", "networkRequestId": "R9"}})
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "deprecation", "level": "warning",
		"text": "document.write is deprecated", "timestamp": 1.7e12}})
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "verbose", "text": "chatter"}})
	g.emit("S1", "Audits.issueAdded", map[string]any{"issue": map[string]any{"code": "CorsIssue", "details": map[string]any{
		"corsIssueDetails": map[string]any{"corsErrorStatus": map[string]any{"corsError": "MissingAllowOriginHeader"},
			"request": map[string]any{"requestId": "R9", "url": "https://api.test/x"}}}}})
	g.flush("S1")

	res, err := g.c.List(Query{Scope: "session"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 3 || res.Debug {
		t.Fatalf("default level warning: %+v", res.Entries)
	}
	e := res.Entries[0]
	if e.Source != SourceBrowser || e.Level != LevelError || e.RequestRef != "r9" || e.ID != "c1" {
		t.Fatalf("log entry %+v", e)
	}
	if got := Line(e); got != "c1 error browser t1 Failed to load resource: the server responded with a status of 500 () (r9) app.test/api/x" {
		t.Fatalf("line %q", got)
	}
	issue := res.Entries[2]
	if issue.Source != SourceIssue || issue.Text != "Cors: MissingAllowOriginHeader" || issue.RequestRef != "r9" {
		t.Fatalf("issue %+v", issue)
	}
	if res.Notes[len(res.Notes)-1] != StealthNote || !strings.Contains(Render(res, 0), StealthNote) {
		t.Fatalf("notes %v", res.Notes)
	}
	if res, _ := g.c.List(Query{Scope: "session", Level: "verbose"}); len(res.Entries) != 4 {
		t.Fatalf("verbose %d", len(res.Entries))
	}
	if res, _ := g.c.List(Query{Scope: "session", Level: "error", Source: "issue,browser"}); len(res.Entries) != 1 {
		t.Fatalf("error only %d", len(res.Entries))
	}
	for _, src := range []string{"console", "exception", "browser,console"} {
		if _, err := g.c.List(Query{Source: src}); action.CodeOf(err) != CodeDebugRequired {
			t.Fatalf("source=%s in stealth: %v", src, err)
		}
	}
	for _, q := range []Query{{Level: "loud"}, {Source: "dom"}, {Since: "x"}, {After: "y"}, {Q: "/(/"}, {Scope: "tab"}, {Limit: -1}} {
		if _, err := g.c.List(q); action.CodeOf(err) != CodeBadFilter {
			t.Errorf("%+v: %v", q, err)
		}
	}
	line, next := g.c.Notice(0)
	if line != "console: 1 error — c1 Failed to load resource: the server responded with a status of 500 () (r9)" || next != 4 {
		t.Fatalf("notice %q %d", line, next)
	}
	if line, _ := g.c.Notice(next); line != "" {
		t.Fatalf("notice after cursor %q", line)
	}
	// Console API events arriving without debug mode are still recorded
	// (only debug mode makes the browser send them).
	if n := len(g.fake.Methods()); n == 0 {
		t.Fatal("no calls")
	}
}

func TestDebugRefusedInStealthMode(t *testing.T) {
	g := newRig(t, cdp.ModeStandard, Config{})
	_, err := g.c.SetDebug(g.ctx, true)
	if action.CodeOf(err) != cdp.CodePolicyDenied {
		t.Fatalf("debug in standard mode: %v", err)
	}
	if on, degraded := g.c.Status(); on || degraded {
		t.Fatal("debug state changed after refusal")
	}
	for _, m := range g.fake.Methods() {
		if strings.HasPrefix(m, "Runtime.") || strings.HasPrefix(m, "Debugger.") {
			t.Fatalf("sent %s", m)
		}
	}
}

func TestDebugModeCapturesConsoleAndExceptions(t *testing.T) {
	g := newRig(t, cdp.ModeOff, Config{Masker: stubMasker{}})
	notice, err := g.c.SetDebug(g.ctx, true)
	if err != nil || !strings.HasPrefix(notice, "STEALTH_DEGRADED") {
		t.Fatalf("debug on: %q %v", notice, err)
	}
	if runtimeEnables(g.fake) != 1 {
		t.Fatalf("debug domains not enabled: %v", g.fake.Methods())
	}
	g.emit("S1", "Runtime.consoleAPICalled", map[string]any{"type": "log", "timestamp": 1.7e12, "executionContextId": 1, "args": []any{
		map[string]any{"type": "string", "value": "user"},
		map[string]any{"type": "object", "preview": map[string]any{"overflow": false, "properties": []any{
			map[string]any{"name": "a", "type": "number", "value": "1"}, map[string]any{"name": "b", "type": "string", "value": "x"}}}},
		map[string]any{"type": "number", "value": 3},
		map[string]any{"type": "undefined"},
		map[string]any{"type": "string", "value": "pw=hunter2"},
	}, "stackTrace": map[string]any{"callFrames": []any{map[string]any{"functionName": "f", "url": "https://app.test/app.js", "lineNumber": 9, "columnNumber": 4}}}})
	g.emit("S1", "Runtime.consoleAPICalled", map[string]any{"type": "warning", "args": []any{
		map[string]any{"type": "object", "subtype": "array", "preview": map[string]any{"overflow": true, "properties": []any{
			map[string]any{"name": "0", "type": "number", "value": "1"}}}}}})
	g.emit("S1", "Runtime.exceptionThrown", map[string]any{"timestamp": 1.7e12, "exceptionDetails": map[string]any{
		"text": "Uncaught", "lineNumber": 43, "columnNumber": 8, "url": "https://app.test/app.js",
		"exception":  map[string]any{"type": "object", "subtype": "error", "description": "TypeError: x is undefined\n    at f (app.js:44:9)"},
		"stackTrace": map[string]any{"callFrames": []any{map[string]any{"url": "https://app.test/app.js", "lineNumber": 43, "columnNumber": 8}, map[string]any{"url": "https://app.test/b.js"}}},
	}})
	g.flush("S1")
	res, err := g.c.List(Query{Scope: "session", Level: "info", Source: "console,exception"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 3 || !res.Debug {
		t.Fatalf("entries %+v", res.Entries)
	}
	if got := res.Entries[0].Text; got != "user {a: 1, b: \"x\"} 3 undefined pw=[secret:PW]" {
		t.Fatalf("args %q", got)
	}
	if got := res.Entries[1].Text; got != "[1, …]" || res.Entries[1].Level != LevelWarning {
		t.Fatalf("array %q %s", got, res.Entries[1].Level)
	}
	if got := Line(res.Entries[2]); got != "c3 error exception t1 Uncaught TypeError: x is undefined @ app.js:44:9 (+1 frames)" {
		t.Fatalf("exception line %q", got)
	}
	for _, n := range res.Notes {
		if n == StealthNote {
			t.Fatal("stealth note in debug mode")
		}
	}
	// A target attached later gets debug mode too.
	s2, err := g.fake.Attach(g.ctx, g.conn, "", "S2", "worker")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.c.Attach(g.ctx, s2, "t1"); err != nil {
		t.Fatal(err)
	}
	if runtimeEnables(g.fake) != 2 || g.fake.Count("Audits.enable") != 1 {
		t.Fatalf("worker attach: %v", g.fake.Methods())
	}
	if _, err := g.c.SetDebug(g.ctx, false); err != nil {
		t.Fatal(err)
	}
	if on, degraded := g.c.Status(); on || !degraded {
		t.Fatalf("after off: on=%v degraded=%v", on, degraded)
	}
}

func TestWaitAndRetention(t *testing.T) {
	g := newRig(t, cdp.ModeStandard, Config{MaxEntries: 3})
	done := make(chan Result, 1)
	go func() {
		res, _ := g.c.Wait(g.ctx, Query{Scope: "session", After: "n0", Level: "error"})
		done <- res
	}()
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "info", "text": "x"}})
	g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "error", "text": "boom"}})
	select {
	case res := <-done:
		if len(res.Entries) != 1 || res.Entries[0].Text != "boom" {
			t.Fatalf("wait %+v", res.Entries)
		}
	case <-g.ctx.Done():
		t.Fatal("wait did not return")
	}
	for i := 0; i < 5; i++ {
		g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "error", "text": strings.Repeat("y", 10_000)}})
	}
	g.flush("S1")
	res, _ := g.c.List(Query{Scope: "session", Level: "verbose", After: "n1"})
	if len(res.Entries) != 3 || res.Gap == nil || res.Gap.Dropped != 3 {
		t.Fatalf("retention %d %+v", len(res.Entries), res.Gap)
	}
	if !res.Entries[0].Truncated || len(res.Entries[0].Text) != 8<<10 {
		t.Fatalf("text cap %d", len(res.Entries[0].Text))
	}
	if out := Render(res, 100); len(out) > 400 {
		t.Fatalf("render budget %d", len(out))
	}
	ctx, cancel := context.WithTimeout(g.ctx, 20*time.Millisecond)
	defer cancel()
	res, err := g.c.Wait(ctx, Query{Scope: "session", After: res.Cursor})
	if err != nil || len(res.Entries) != 0 {
		t.Fatalf("timeout wait %+v %v", res, err)
	}
}

type stubMasker struct{}

func (stubMasker) MaskString(s string) string { return strings.ReplaceAll(s, "hunter2", "[secret:PW]") }

func FuzzFormatArg(f *testing.F) {
	f.Add("object", "array", `"x"`, "desc", "1")
	f.Add("string", "", `1`, "", "")
	f.Fuzz(func(t *testing.T, typ, sub, value, desc, prop string) {
		o := remoteObject{Type: typ, Subtype: sub, Value: []byte(value), Description: desc,
			Preview: &objectPreview{Properties: []struct {
				Name  string `json:"name"`
				Type  string `json:"type"`
				Value string `json:"value"`
			}{{Name: prop, Type: typ, Value: value}}}}
		_ = formatArg(o)
	})
}

// runtimeEnables counts the debug-mode Runtime enables the fake received.
func runtimeEnables(b *cdptest.Browser) int {
	n := 0
	for _, m := range b.Methods() {
		if strings.HasPrefix(m, "Runtime.") && strings.HasSuffix(m, ".enable") {
			n++
		}
	}
	return n
}
