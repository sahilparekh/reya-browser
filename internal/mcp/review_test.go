package mcp

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

const initMsg = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"rv","version":"1"}}}`

// A tools/call before initialize is a protocol violation; it must be refused, not run under a
// placeholder identity.
func TestReviewCallBeforeInitializeRuns(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{"text":"x"}}}`)
	m, _ := c.reply(7)
	if m["error"] == nil {
		t.Errorf("a call before initialize ran: %v", m)
	}
}

// The connection's lease owner id is rebuilt at every initialize (it embeds the client name), so one
// connection becomes two owners: a session leased before the second initialize belongs to a different owner than the
// connection's later calls (they get default-2 instead of default).
func TestReviewInitializeChangesOwner(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	owner := func(id int) string {
		c.send(`{"jsonrpc":"2.0","id":` + string(rune('0'+id)) + `,"method":"tools/call","params":{"name":"whoami"}}`)
		m, _ := c.reply(float64(id))
		text, _ := resultText(t, m)
		return text
	}
	c.send(initMsg)
	c.reply(1)
	a := owner(2)
	c.send(strings.Replace(strings.Replace(initMsg, `"id":1`, `"id":3`, 1), `"rv"`, `"other"`, 1))
	c.reply(3)
	b := owner(4)
	if a != b {
		t.Errorf("owner changed within one connection: %q then %q", a, b)
	}
}

func TestReviewMalformedInput(t *testing.T) {
	c, done, _ := startServer(t, Options{})
	c.send(initMsg)
	c.reply(1)
	for _, bad := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"ping"`,    // truncated
		`[{"jsonrpc":"2.0","id":3,"method":"ping"}]`, // batch
		`5`, `"x"`, `{`,
	} {
		c.send(bad)
		m := c.next()
		if m["error"] == nil || m["id"] != nil {
			t.Errorf("%s -> %v", bad, m)
		}
	}
	// Not-requests are ignored without a reply: null, empty object, unknown notification,
	// a stray response.
	for _, quiet := range []string{`null`, `{}`, `{"jsonrpc":"2.0","method":"notifications/whatever"}`, `{"jsonrpc":"2.0","id":99,"result":{}}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`} {
		c.send(quiet)
	}
	// Wrong shapes for a request get errors with the id echoed.
	c.send(`{"jsonrpc":"1.0","id":10,"method":"ping"}`)
	if m, _ := c.reply(10); m["error"] == nil {
		t.Errorf("jsonrpc 1.0 accepted: %v", m)
	}
	c.send(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":"nope"}`)
	if m, _ := c.reply(11); m["error"] == nil {
		t.Errorf("string params accepted: %v", m)
	}
	// Argument shapes that are not objects are tool errors, never a crash.
	for i, args := range []string{`"str"`, `[1]`, `5`, `true`, `{"text":5}`, `{"nope":1}`} {
		id := 20 + i
		c.send(`{"jsonrpc":"2.0","id":` + string(rune('0'+id/10)) + string(rune('0'+id%10)) + `,"method":"tools/call","params":{"name":"echo","arguments":` + args + `}}`)
		m, _ := c.reply(float64(id))
		if _, isErr := resultText(t, m); !isErr {
			t.Errorf("arguments %s were accepted", args)
		}
	}
	// ids: a string id and a fractional id are echoed exactly; 0 is an id.
	c.send(`{"jsonrpc":"2.0","id":"abc-1","method":"ping"}`)
	if m := c.next(); m["id"] != "abc-1" {
		t.Errorf("string id = %v", m)
	}
	c.send(`{"jsonrpc":"2.0","id":0,"method":"ping"}`)
	if m := c.next(); m["id"] != float64(0) || m["result"] == nil {
		t.Errorf("id 0 = %v", m)
	}
	select {
	case err := <-done:
		t.Fatalf("server stopped: %v", err)
	default:
	}
}

// EOF in the middle of a message ends the connection cleanly.
func TestReviewEOFMidMessage(t *testing.T) {
	c, done, disc := startServer(t, Options{})
	c.send(initMsg)
	c.reply(1)
	if _, err := io.WriteString(c.in, `{"jsonrpc":"2.0","id":2,"meth`); err != nil {
		t.Fatal(err)
	}
	_ = c.in.Close()
	go func() { // a client that is gone still has its output side drained by the OS
		for c.out.Scan() {
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after EOF")
	}
	if len(*disc) != 1 {
		t.Errorf("OnDisconnect ran %d times", len(*disc))
	}
}

// A slow call does not hold up answers to later requests, and cancelling it sends no response.
func TestReviewNoHeadOfLineBlocking(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.send(initMsg)
	c.reply(1)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{"ms":60000}}}`)
	c.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if m, _ := c.reply(3); m["result"] == nil {
		t.Fatalf("ping = %v", m)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	c.send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	m, _ := c.reply(4)
	if m["result"] == nil {
		t.Fatal(m)
	}
	for _, g := range c.got {
		if g["id"] == float64(2) {
			t.Errorf("a cancelled call was answered: %v", g)
		}
	}
}

// Many concurrent calls: every request gets exactly one response and the writer never
// interleaves two messages on a line.
func TestReviewConcurrentCallsOneResponseEach(t *testing.T) {
	c, _, _ := startServer(t, Options{})
	c.send(initMsg)
	c.reply(1)
	const n = 60
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 100 + i, "method": "tools/call",
				"params": map[string]any{"name": "echo", "arguments": map[string]any{"text": strings.Repeat("é", 2000)}}})
			c.mu.Lock()
			_, _ = io.WriteString(c.in, string(b)+"\n")
			c.mu.Unlock()
		}(i)
	}
	seen := map[float64]int{}
	for len(seen) < n {
		m := c.next()
		id, _ := m["id"].(float64)
		seen[id]++
	}
	wg.Wait()
	for id, k := range seen {
		if k != 1 {
			t.Errorf("id %v answered %d times", id, k)
		}
	}
}

var toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// The tool list as a client sees it: names clients accept, object schemas, required keys that
// exist, and only plain JSON Schema keywords.
func TestReviewToolListShape(t *testing.T) {
	s, err := New(Options{Registry: tools.Default()})
	if err != nil {
		t.Fatal(err)
	}
	list := s.toolList()
	b, _ := json.Marshal(map[string]any{"tools": list})
	t.Logf("tools/list: %d bytes, about %d tokens at 4 bytes a token", len(b), len(b)/4)
	if len(list) != 21 {
		t.Errorf("%d tools", len(list))
	}
	banned := regexp.MustCompile(`"(\$ref|\$defs|\$schema|oneOf|allOf|not|if|then|else|patternProperties|const)":`)
	for _, tl := range list {
		if !toolName.MatchString(tl.Name) || tl.Description == "" {
			t.Errorf("tool %q", tl.Name)
		}
		raw, _ := json.Marshal(tl.InputSchema)
		var sch struct {
			Type       string         `json:"type"`
			Required   []string       `json:"required"`
			Properties map[string]any `json:"properties"`
			Addl       *bool          `json:"additionalProperties"`
		}
		if err := json.Unmarshal(raw, &sch); err != nil || sch.Type != "object" {
			t.Errorf("%s: schema = %s", tl.Name, raw)
		}
		for _, r := range sch.Required {
			if _, ok := sch.Properties[r]; !ok {
				t.Errorf("%s requires %q, which is not a property", tl.Name, r)
			}
		}
		if banned.Match(raw) {
			t.Errorf("%s: schema uses a keyword some clients reject: %s", tl.Name, banned.Find(raw))
		}
	}
	if len(b)/4 > 5000 {
		t.Errorf("tool list over budget: %d tokens", len(b)/4)
	}
}

// Every tool example's arguments run through the real server and engine: none is refused as
// invalid, unknown or unimplemented. Examples that wait for a person or need the network are
// skipped.
func TestReviewExamplesRunForReal(t *testing.T) {
	e := startE2E(t, runtime.SourceVault)
	e.must("open", map[string]any{"url": url("app.test", "/e2e/login")})
	skip := map[string]bool{"human wait": true, "human login": true, "secret request": true, "wait human": true, "wait download": true, "downloads wait": true,
		"session attach": true, "tabs new": true, "open https": true, "record run": true, "record export": true, "wait url": true}
	ran := 0
	var notImpl []string
	for _, s := range tools.Default().All() {
		for _, ex := range s.Examples {
			key := strings.Join(strings.Fields(ex.CLI)[:min(2, len(strings.Fields(ex.CLI)))], " ")
			if skip[key] || skip[s.Name] {
				continue
			}
			var args map[string]any
			if err := json.Unmarshal([]byte(ex.Args), &args); err != nil {
				t.Fatalf("%s: %v", ex.CLI, err)
			}
			text, isErr := e.call(s.Name, args)
			ran++
			for _, bad := range []string{"INVALID_PARAMS", "UNKNOWN_TOOL", "INTERNAL"} {
				if isErr && strings.Contains(text, bad) {
					t.Errorf("example %q -> %s", ex.CLI, strings.SplitN(text, "\n", 2)[0])
				}
			}
			if isErr && strings.Contains(text, "NOT_IMPLEMENTED") {
				notImpl = append(notImpl, ex.CLI)
			}
			if testing.Verbose() {
				t.Logf("%-60s %v %.90s", ex.CLI, isErr, strings.SplitN(text, "\n", 2)[0])
			}
		}
	}
	t.Logf("%d examples run; %d answer NOT_IMPLEMENTED: %q", ran, len(notImpl), notImpl)
}

// The session tool's block list takes the values its schema advertises.
func TestReviewSessionBlockEnumRefused(t *testing.T) {
	e := startE2E(t, runtime.SourceVault)
	e.must("open", map[string]any{"url": url("app.test", "/e2e/login")})
	for _, kind := range []string{"images", "fonts", "media", "ads"} {
		if text, isErr := e.call("session", map[string]any{"action": "configure", "block": []string{kind}}); isErr {
			t.Errorf("block %q is in the schema but refused: %.160s", kind, text)
		}
	}
}

// Tools the list advertises (and pays tokens for) answer NOT_IMPLEMENTED.
func TestReviewAdvertisedActionsNotImplemented(t *testing.T) {
	e := startE2E(t, runtime.SourceVault)
	e.must("open", map[string]any{"url": url("app.test", "/e2e/login")})
	listed := e.listed()
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"screenshot", map[string]any{}},
		{"profile", map[string]any{"action": "check", "name": "x", "domain": "app.test"}},
		{"profile", map[string]any{"action": "export", "name": "x", "domain": "app.test"}},
		{"profile", map[string]any{"action": "import", "name": "x", "path": "c.json"}},
	} {
		if !listed[c.tool] {
			// Not advertised: a tool that is not built is left out of the list, and calling it
			// by name answers NOT_IMPLEMENTED (see TestEndToEndAgentFlows).
			continue
		}
		if text, isErr := e.call(c.tool, c.args); isErr && strings.Contains(text, "NOT_IMPLEMENTED") {
			t.Errorf("%s %v is advertised but not implemented", c.tool, c.args)
		}
	}
}
