package cdp

// Review fuzz targets for the pipe framing, the policy's parameter parsing
// and the connection's handling of arbitrary incoming messages.
//
//	go test ./internal/cdp -run '^$' -fuzz FuzzPipeFraming -fuzztime 30s
//	go test ./internal/cdp -run '^$' -fuzz FuzzPolicyParams -fuzztime 30s
//	go test ./internal/cdp -run '^$' -fuzz FuzzConnIncoming -fuzztime 30s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// chunkReader returns data in pieces whose sizes cycle through sizes.
type chunkReader struct {
	data  []byte
	sizes []byte
	i     int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := 1
	if len(c.sizes) > 0 {
		n = int(c.sizes[c.i%len(c.sizes)]) + 1
		c.i++
	}
	n = min(n, len(p), len(c.data))
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func (c *chunkReader) Close() error { return nil }

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// FuzzPipeFraming checks the pipe reader against a reference split of the
// stream on NUL bytes, for any stream, any read fragmentation and any limit.
func FuzzPipeFraming(f *testing.F) {
	f.Add([]byte("{\"id\":1}\x00{\"id\":2}\x00"), []byte{0}, uint16(64))
	f.Add([]byte("\x00\x00 \x00{\"a\":1}"), []byte{2, 5}, uint16(3))
	f.Add([]byte("{\"big\":\""+strings.Repeat("x", 300)+"\"}\x00"), []byte{200}, uint16(100))
	f.Add([]byte("abc"), []byte{}, uint16(0))
	f.Fuzz(func(t *testing.T, stream, sizes []byte, limit uint16) {
		max := int(limit) + 1
		tr := NewPipeTransport(&chunkReader{data: bytes.Clone(stream), sizes: sizes}, nopWriteCloser{}, PipeOptions{MaxMessage: max})

		// Reference: frames are the NUL-separated pieces; whitespace-only
		// frames are skipped; a trailing piece without NUL is a truncated
		// message (or a clean EOF if it is empty).
		parts := bytes.Split(stream, []byte{0})
		tail := parts[len(parts)-1]
		parts = parts[:len(parts)-1]
		for _, p := range parts {
			if len(p) > max {
				_, err := readNonEmpty(tr)
				if !errors.Is(err, ErrMessageTooLarge) {
					t.Fatalf("oversized frame (%d > %d): got %v", len(p), max, err)
				}
				return
			}
			if len(bytes.TrimSpace(p)) == 0 {
				continue
			}
			got, err := readNonEmpty(tr)
			if err != nil {
				t.Fatalf("frame %q: %v", p, err)
			}
			if !bytes.Equal(got, p) {
				t.Fatalf("got %q, want %q", got, p)
			}
		}
		_, err := tr.ReadMessage()
		switch {
		case len(tail) > max:
			if !errors.Is(err, ErrMessageTooLarge) && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("oversized tail: %v", err)
			}
		case len(tail) > 0:
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("truncated tail %q: got %v, want ErrUnexpectedEOF", tail, err)
			}
		default:
			if !errors.Is(err, io.EOF) {
				t.Fatalf("clean end: got %v, want EOF", err)
			}
		}
	})
}

func readNonEmpty(tr *PipeTransport) ([]byte, error) { return tr.ReadMessage() }

// jsWhiteSpace is the WhiteSpace production of ECMAScript, which V8 uses when
// it parses //# sourceURL= magic comments.
func jsWhiteSpace(r rune) bool {
	switch r {
	case '\t', '\v', '\f', ' ', 0xA0, 0xFEFF:
		return true
	}
	return unicode.Is(unicode.Zs, r)
}

// v8NamesScript reports whether src carries a magic comment V8 would use to
// name the script: "//" or "/*", then "#" or "@", then one JS whitespace
// character, then "sourceURL=". It looks everywhere, including inside string
// literals, so it over-approximates like the policy does.
func v8NamesScript(src string) bool {
	for i := 0; i+2 < len(src); i++ {
		if src[i] != '/' || (src[i+1] != '/' && src[i+1] != '*') {
			continue
		}
		if src[i+2] != '#' && src[i+2] != '@' {
			continue
		}
		r, n := utf8.DecodeRuneInString(src[i+3:])
		if n == 0 || !jsWhiteSpace(r) {
			continue
		}
		if strings.HasPrefix(src[i+3+n:], "sourceURL=") {
			return true
		}
	}
	return false
}

// chromeParams decodes params as Chrome reads them: exact names, the last of
// repeated names wins.
func chromeParams(b []byte) (map[string]json.RawMessage, bool) {
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]json.RawMessage{}, true
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func cpString(m map[string]json.RawMessage, k string) string {
	var s string
	if v, ok := m[k]; ok {
		_ = json.Unmarshal(v, &s)
	}
	return s
}

func cpNumber(m map[string]json.RawMessage, k string) float64 {
	var f float64
	if v, ok := m[k]; ok {
		_ = json.Unmarshal(v, &f)
	}
	return f
}

var fuzzMethods = []string{
	"Runtime.evaluate", "Runtime.callFunctionOn", "Page.addScriptToEvaluateOnNewDocument",
	"Runtime.addBinding", "Target.setAutoAttach", "Target.attachToTarget",
	"DOM.resolveNode", "Emulation.setAutomationOverride",
}

// FuzzPolicyParams checks that whenever the policy allows a call (strict
// mode, no grants), Chrome reading the same params would not do the detectable
// thing the rule exists to stop.
func FuzzPolicyParams(f *testing.F) {
	f.Add(uint8(0), []byte(`{"contextId":3,"expression":"1"}`), false)
	f.Add(uint8(0), []byte(`{"contextId":3,"expression":"//# sourceURL=x"}`), false)
	f.Add(uint8(0), []byte("{\"contextId\":3,\"expression\":\"//#\tsourceURL=x\"}"), false)
	f.Add(uint8(2), []byte(`{"source":"1","worldName":"w"}`), false)
	f.Add(uint8(3), []byte(`{"name":"b","executionContextName":"w"}`), false)
	f.Add(uint8(4), []byte(`{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":true}`), false)
	f.Add(uint8(6), []byte(`{"backendNodeId":1,"executionContextId":2}`), false)
	f.Add(uint8(7), []byte(`{"enabled":false}`), false)
	f.Add(uint8(1), []byte(`{"objectId":"1","functionDeclaration":"function(){}"}`), true)
	f.Fuzz(func(t *testing.T, mi uint8, params []byte, worker bool) {
		method := fuzzMethods[int(mi)%len(fuzzMethods)]
		tt := "page"
		if worker {
			tt = "worker"
		}
		p := NewPolicy(ModeStrict)
		d := p.Check(context.Background(), CallInfo{TargetType: tt, Method: method, Params: params})
		if !d.Allowed() {
			if d.Err() == nil {
				t.Fatal("denied without an error")
			}
			return
		}
		m, ok := chromeParams(params)
		if !ok {
			return // Chrome rejects params it cannot parse
		}
		fail := func(why string) {
			t.Fatalf("%s allowed but Chrome would %s: %s", method, why, params)
		}
		switch method {
		case "Runtime.evaluate":
			if worker || (cpNumber(m, "contextId") == 0 && cpString(m, "uniqueContextId") == "") {
				fail("evaluate in the main world")
			}
			if v8NamesScript(cpString(m, "expression")) {
				fail("name the script with sourceURL")
			}
		case "Runtime.callFunctionOn":
			if worker || (cpString(m, "objectId") == "" && cpNumber(m, "executionContextId") == 0 && cpString(m, "uniqueContextId") == "") {
				fail("call in the main world")
			}
			if v8NamesScript(cpString(m, "functionDeclaration")) {
				fail("name the script with sourceURL")
			}
		case "Page.addScriptToEvaluateOnNewDocument":
			if cpString(m, "worldName") == "" {
				fail("inject into the main world")
			}
			if v8NamesScript(cpString(m, "source")) {
				fail("name the script with sourceURL")
			}
		case "Runtime.addBinding":
			if cpString(m, "executionContextName") == "" || cpNumber(m, "executionContextId") != 0 {
				fail("expose the binding in the main world")
			}
		case "Target.setAutoAttach", "Target.attachToTarget":
			if string(bytes.TrimSpace(m["flatten"])) != "true" {
				fail("create a non-flat session")
			}
		case "DOM.resolveNode":
			if cpNumber(m, "executionContextId") == 0 {
				fail("resolve into the main world")
			}
		case "Emulation.setAutomationOverride":
			if string(bytes.TrimSpace(m["enabled"])) == "true" {
				fail("set navigator.webdriver")
			}
		}
	})
}

// memTransport is an in-memory peer that answers every call with {} and lets
// the test inject raw incoming messages.
type memTransport struct {
	mu     sync.Mutex
	cond   *sync.Cond
	q      [][]byte
	closed bool
}

func newMemTransport() *memTransport {
	m := &memTransport{}
	m.cond = sync.NewCond(&m.mu)
	return m
}

func (m *memTransport) push(b []byte) {
	m.mu.Lock()
	m.q = append(m.q, b)
	m.cond.Signal()
	m.mu.Unlock()
}

func (m *memTransport) ReadMessage() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.q) == 0 && !m.closed {
		m.cond.Wait()
	}
	if m.closed {
		return nil, io.EOF
	}
	b := m.q[0]
	m.q = m.q[1:]
	return b, nil
}

func (m *memTransport) WriteMessage(msg []byte) error {
	var req struct {
		ID        int64  `json:"id"`
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg, &req); err != nil {
		return err
	}
	m.push(fmt.Appendf(nil, `{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID))
	return nil
}

func (m *memTransport) Close() error {
	m.mu.Lock()
	m.closed = true
	m.cond.Broadcast()
	m.mu.Unlock()
	return nil
}

// FuzzConnIncoming feeds one arbitrary message to a connection. The reader
// must not panic, and the browser session must keep working afterwards.
func FuzzConnIncoming(f *testing.F) {
	f.Add([]byte(`{"method":"Target.attachedToTarget","params":{"sessionId":"A","targetInfo":{"targetId":"T","type":"page"}}}`))
	f.Add([]byte(`{"method":"Target.detachedFromTarget","params":{"sessionId":""}}`))
	f.Add([]byte(`{"method":"Target.attachedToTarget","sessionId":"","params":{"sessionId":"","targetInfo":{}}}`))
	f.Add([]byte(`{"id":1,"error":{"code":1,"message":"x","data":{"a":[1]}}}`))
	f.Add([]byte(`{"id":1,"result":null}`))
	f.Add([]byte(`{"id":1,"method":"X.y"}`))
	f.Add([]byte(`{"method":"","id":0}`))
	f.Add([]byte("\xff\xfe"))
	f.Fuzz(func(t *testing.T, msg []byte) {
		tr := newMemTransport()
		c := NewConn(tr, Options{CallTimeout: 5 * time.Second})
		defer c.Close()
		tr.push(bytes.Clone(msg))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// The first call may be answered by the injected message if it
		// carries the same id; the second cannot be.
		_ = c.Browser().Call(ctx, "Test.ping", nil, nil)
		if err := c.Browser().Call(ctx, "Test.ping", nil, nil); err != nil {
			t.Fatalf("connection broken by %q: %v", msg, err)
		}
	})
}

// The repository lint (TestNoBannedMethodsOutsidePolicy) is a review-time
// net, not a guarantee. This pins its known limits so they stay deliberate:
// it misses names built at run time or reached through a dot import or a
// constant. It checks only strings that are exactly a method name, so a
// user-facing hint or log line that mentions a banned method, and an event
// name of a banned domain ("Debugger.paused"), are not flagged; debug mode
// goes through Session.EnableDebugDomains instead of spelling the names.
func TestReviewLintLimits(t *testing.T) {
	src := `package x
import (
	"fmt"
	. "github.com/chromedp/cdproto/debugger"
)
const dom = "Runtime"
var (
	evade1 = "Runtime." + "enable"
	evade2 = fmt.Sprintf("%s.enable", dom)
	evade3 = Enable
	evade4 = dom + ".enable"
	hint   = "console capture needs stealth=off because Runtime.enable is detectable"
	event  = "Debugger.paused"
)`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := scanBanned(t, fset, f)
	var flagged []string
	for _, fd := range got {
		flagged = append(flagged, fd.what)
	}
	t.Logf("flagged: %q", flagged)
	if len(got) != 0 {
		t.Fatalf("lint behavior changed: flagged %d (%q); update this test and the review notes", len(got), flagged)
	}
}
