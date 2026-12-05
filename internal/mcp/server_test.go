package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

type echoParams struct {
	Text string `json:"text,omitempty" jsonschema:"Text to echo"`
}

type waitParams struct {
	MS  int    `json:"ms,omitempty" jsonschema:"How long to wait" min:"0" max:"60000"`
	Tag string `json:"tag,omitempty" jsonschema:"Reported on slowEnded when the call is cancelled"`
}

type callerKey struct{}

// slowEnded receives the tag of each tagged slow call that returns because it was cancelled.
var slowEnded = make(chan string, 64)

// fakeRegistry has an echo tool, a slow tool that reports progress and waits for cancellation,
// and a tool that reports the caller it saw.
func fakeRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	r := tools.NewRegistry()
	r.MustRegister(&tools.ToolSpec{Name: "echo", Title: "Echo", Description: "Echo the text back.", Params: echoParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			p, err := tools.Decode[echoParams](c.Args)
			if err != nil {
				return nil, err
			}
			return &tools.Result{OK: true, Text: "echo " + p.Text}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "slow", Title: "Slow", Description: "Wait, reporting progress.", Params: waitParams{},
		Handler: func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			p, _ := tools.Decode[waitParams](c.Args)
			c.Report(1, 3, "step one TOPSECRET")
			c.Report(1, 3, "repeated value is dropped")
			c.Report(2, 3, "step two")
			select {
			case <-ctx.Done():
				if p.Tag != "" {
					defer func() { slowEnded <- p.Tag }()
				}
				return nil, ctx.Err()
			case <-time.After(time.Duration(p.MS) * time.Millisecond):
			}
			return &tools.Result{OK: true, Text: "waited"}, nil
		}})
	r.MustRegister(&tools.ToolSpec{Name: "whoami", Title: "Who am I", Description: "Report the caller.", Params: echoParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			cl, _ := ctx.Value(callerKey{}).(session.Caller)
			return &tools.Result{OK: true, Text: "owner=" + c.Owner + " ctx=" + cl.Owner}, nil
		}})
	return r
}

// client drives a server over pipes.
type client struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
	mu  sync.Mutex
	got []map[string]any
}

func startServer(t *testing.T, o Options) (*client, <-chan error, *[]session.Caller) {
	t.Helper()
	var disconnected []session.Caller
	if o.Registry == nil {
		o.Registry = fakeRegistry(t)
	}
	o.WithCaller = func(ctx context.Context, c session.Caller) context.Context {
		return context.WithValue(ctx, callerKey{}, c)
	}
	o.OnDisconnect = func(_ context.Context, c session.Caller) { disconnected = append(disconnected, c) }
	if o.EOFGrace == 0 {
		o.EOFGrace = 2 * time.Second
	}
	if o.Mask == nil {
		o.Mask = func(s string) string { return strings.ReplaceAll(s, "TOPSECRET", "[secret:X]") }
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(context.Background(), inR, outW)
		_ = outW.Close()
	}()
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	t.Cleanup(func() { _ = inW.Close() })
	return &client{t: t, in: inW, out: sc}, done, &disconnected
}

// init initializes the connection, as a client must before anything but ping.
func (c *client) init() {
	c.t.Helper()
	c.send(`{"jsonrpc":"2.0","id":999999,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	c.reply(999999)
}

func (c *client) send(s string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, s+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

// next reads the next message.
func (c *client) next() map[string]any {
	c.t.Helper()
	if !c.out.Scan() {
		c.t.Fatalf("no message: %v", c.out.Err())
	}
	line := c.out.Text()
	if strings.Contains(line, "\n") {
		c.t.Fatalf("message spans lines: %q", line)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		c.t.Fatalf("bad JSON %q: %v", line, err)
	}
	if m["jsonrpc"] != "2.0" {
		c.t.Fatalf("missing jsonrpc: %q", line)
	}
	return m
}

// reply reads messages until the response with id, returning it and the notifications seen.
func (c *client) reply(id float64) (map[string]any, []map[string]any) {
	c.t.Helper()
	var notes []map[string]any
	for {
		m := c.next()
		if _, ok := m["method"]; ok {
			notes = append(notes, m)
			continue
		}
		if m["id"] == id {
			return m, notes
		}
		c.got = append(c.got, m)
	}
}

func resultText(t *testing.T, m map[string]any) (string, bool) {
	t.Helper()
	res, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", m)
	}
	content := res["content"].([]any)
	first := content[0].(map[string]any)
	isErr, _ := res["isError"].(bool)
	return first["text"].(string), isErr
}

func TestInitializeAndList(t *testing.T) {
	c, done, disc := startServer(t, Options{Version: "1.2.3", Instructions: "Use the tools."})
	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test:client","version":"1"}}}`)
	m, _ := c.reply(1)
	res := m["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v", res["protocolVersion"])
	}
	if res["instructions"] != "Use the tools." {
		t.Errorf("instructions = %v", res["instructions"])
	}
	if si := res["serverInfo"].(map[string]any); si["name"] != "reya-browser" || si["version"] != "1.2.3" {
		t.Errorf("serverInfo = %v", si)
	}
	if _, ok := res["capabilities"].(map[string]any)["tools"]; !ok {
		t.Errorf("no tools capability: %v", res["capabilities"])
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	m, _ = c.reply(2)
	list := m["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, x := range list {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "echo,slow,whoami" {
		t.Errorf("tools = %v", names)
	}
	c.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`)
	m, _ = c.reply(3)
	text, isErr := resultText(t, m)
	if isErr || !strings.Contains(text, "owner=mcp:test-client:") || !strings.Contains(text, "ctx=mcp:test-client:") {
		t.Errorf("whoami = %q", text)
	}
	_ = c.in.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(*disc) != 1 || !strings.HasPrefix((*disc)[0].Owner, "mcp:test-client:") || (*disc)[0].Conn == nil {
		t.Errorf("disconnect callers = %+v", *disc)
	}
}

func TestUnknownVersionGetsLatest(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	m, _ := c.reply(1)
	if v := m["result"].(map[string]any)["protocolVersion"]; v != protocolVersions[0] {
		t.Errorf("protocolVersion = %v", v)
	}
}

func TestErrorsAndPing(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	// Before initialize only ping is served.
	c.send(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`)
	if m, _ := c.reply(5); m["error"] == nil || m["error"].(map[string]any)["code"].(float64) != codeNotInitialized {
		t.Errorf("tools/list before initialize = %v", m)
	}
	c.init()
	c.send(`this is not json`)
	m := c.next()
	if e := m["error"].(map[string]any); e["code"].(float64) != codeParse {
		t.Errorf("parse error = %v", m)
	}
	c.send(`{"jsonrpc":"2.0","id":"a","method":"resources/list"}`)
	m = c.next()
	if m["id"] != "a" || m["error"].(map[string]any)["code"].(float64) != codeMethodNotFound {
		t.Errorf("unknown method = %v", m)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/whatever"}`)
	c.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	m, _ = c.reply(7)
	if _, ok := m["result"].(map[string]any); !ok {
		t.Errorf("ping = %v", m)
	}
	c.send(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	m, _ = c.reply(8)
	text, isErr := resultText(t, m)
	if !isErr || !strings.Contains(text, "UNKNOWN_TOOL") {
		t.Errorf("unknown tool = %q", text)
	}
	c.send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"echo","arguments":{"bogus":1}}}`)
	m, _ = c.reply(9)
	if text, isErr := resultText(t, m); !isErr || !strings.Contains(text, "INVALID_PARAMS") {
		t.Errorf("bad args = %q", text)
	}
	c.send(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"echo"}}`)
	m, _ = c.reply(10)
	if text, isErr := resultText(t, m); isErr || text != "ok\necho" && !strings.Contains(text, "echo") {
		t.Errorf("no arguments = %q", text)
	}
}

func TestProgressIsMaskedAndIncreasing(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.init()
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{"ms":1},"_meta":{"progressToken":"p1"}}}`)
	m, notes := c.reply(1)
	if text, isErr := resultText(t, m); isErr || !strings.Contains(text, "waited") {
		t.Fatalf("slow = %q", text)
	}
	if len(notes) != 2 {
		t.Fatalf("progress notifications = %v", notes)
	}
	for i, n := range notes {
		p := n["params"].(map[string]any)
		if n["method"] != "notifications/progress" || p["progressToken"] != "p1" || p["progress"].(float64) != float64(i+1) {
			t.Errorf("notification %d = %v", i, n)
		}
		if strings.Contains(p["message"].(string), "TOPSECRET") {
			t.Errorf("unmasked progress message: %v", p["message"])
		}
	}
}

func TestCancellation(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.init()
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{"ms":60000,"tag":"cancellation"}}}`)
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"user"}}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	m, _ := c.reply(2)
	if _, ok := m["result"]; !ok {
		t.Fatalf("ping = %v", m)
	}
	// The cancelled call gets no response: once its handler has returned, the next message
	// after a second ping is that ping's.
	for tag := ""; tag != "cancellation"; {
		select {
		case tag = <-slowEnded:
		case <-time.After(10 * time.Second):
			t.Fatal("the cancelled call did not end")
		}
	}
	c.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	m, _ = c.reply(3)
	if len(c.got) != 0 {
		t.Errorf("unexpected responses: %v", c.got)
	}
	_ = m
}

func TestConcurrentCalls(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.init()
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{"ms":300}}}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"text":"fast"}}}`)
	first := c.next()
	if first["id"] != float64(2) {
		t.Errorf("a slow call blocked a fast one: first reply %v", first)
	}
	m, _ := c.reply(1)
	if text, _ := resultText(t, m); !strings.Contains(text, "waited") {
		t.Errorf("slow = %q", text)
	}
}

func TestToolFilterAndPrefix(t *testing.T) {
	if _, err := New(Options{Registry: fakeRegistry(t), Tools: "echo,nope"}); err == nil {
		t.Error("an unknown tool in the filter was accepted")
	}
	c, _, _ := startServer(t, Options{Tools: "echo", Prefix: "browser_"})
	c.init()
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	m, _ := c.reply(1)
	list := m["result"].(map[string]any)["tools"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "browser_echo" {
		t.Errorf("tools = %v", list)
	}
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"browser_echo","arguments":{"text":"hi"}}}`)
	m, _ = c.reply(2)
	if text, isErr := resultText(t, m); isErr || !strings.Contains(text, "echo hi") {
		t.Errorf("prefixed call = %q", text)
	}
	c.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"browser_slow","arguments":{}}}`)
	m, _ = c.reply(3)
	if text, isErr := resultText(t, m); !isErr || !strings.Contains(text, "TOOL_DISABLED") {
		t.Errorf("disabled tool = %q", text)
	}
	c.send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	m, _ = c.reply(4)
	if text, isErr := resultText(t, m); !isErr || !strings.Contains(text, "UNKNOWN_TOOL") {
		t.Errorf("unprefixed call = %q", text)
	}
}

func TestStructuredContent(t *testing.T) {
	c, _, _ := startServer(t, Options{Structured: true})
	c.init()
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"text":"x"}}}`)
	m, _ := c.reply(1)
	sc, ok := m["result"].(map[string]any)["structuredContent"].(map[string]any)
	if !ok || sc["ok"] != true {
		t.Errorf("structuredContent = %v", m["result"])
	}
}

func TestInstructionsBudget(t *testing.T) {
	// Tokens are estimated as characters / 4.
	if n := len([]rune(Instructions)) / 4; n > 450 {
		t.Errorf("instructions are about %d tokens; keep them under 450", n)
	}
	// The instructions speak to agents about tools only: no file paths or internal references.
	if strings.Contains(Instructions, ".md") || strings.Contains(Instructions, "internal/") {
		t.Error("instructions mention project files")
	}
}

func TestOversizedLine(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.init()
	c.send(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", maxMessage+10) + `"}}`)
	m := c.next()
	if m["error"] == nil {
		t.Errorf("oversized message = %v", m)
	}
	c.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if m, _ := c.reply(2); m["result"] == nil {
		t.Errorf("server did not recover: %v", m)
	}
}

// A one-shot client writes its requests and closes its input at once: calls still running then
// finish and answer within the grace period.
func TestEOFLetsRunningCallsFinish(t *testing.T) {
	c, done, _ := startServer(t, Options{EOFGrace: 10 * time.Second})
	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"oneshot","version":"1"}}}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{"ms":300}}}`)
	_ = c.in.Close()
	c.reply(1)
	m, _ := c.reply(2)
	if text, isErr := resultText(t, m); isErr || !strings.Contains(text, "waited") {
		t.Errorf("the call was not allowed to finish: %q", text)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

// After the grace period, calls still running are cancelled and the server stops.
func TestEOFGraceEnds(t *testing.T) {
	c, done, _ := startServer(t, Options{EOFGrace: 200 * time.Millisecond})
	c.init()
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{"ms":60000}}}`)
	_ = c.in.Close()
	go func() {
		for c.out.Scan() {
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the grace period")
	}
}
