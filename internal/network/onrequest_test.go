package network

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

// OnRequest is told every request with its headers as the page set them, the headers the network
// stack added (ExtraInfo, before or after the request itself), a WebSocket's address and
// handshake headers, and what is sent over it, all unredacted.
func TestOnRequestSeesHeadersAndWebSockets(t *testing.T) {
	var mu sync.Mutex
	var seen []RequestSeen
	g := newRig(t, Config{Masker: stubMasker{secret: "s3cr3t-value", name: "S"}, OnRequest: func(q RequestSeen) {
		mu.Lock()
		seen = append(seen, q)
		mu.Unlock()
	}})
	got := func() []RequestSeen {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
	has := func(what string, ok func(RequestSeen) bool) {
		t.Helper()
		if !slices.ContainsFunc(got(), ok) {
			t.Errorf("OnRequest was not told %s: %+v", what, got())
		}
	}
	header := func(q RequestSeen, name, value string) bool {
		for _, h := range q.Headers {
			if h.Name == name && h.Value == value {
				return true
			}
		}
		return false
	}

	g.emit("S1", evRequestWillBeSent, request("R1", "GET", "https://evil.test/a", "Image", map[string]any{
		"request": map[string]any{"url": "https://evil.test/a", "method": "GET",
			"headers": map[string]any{"Referer": "https://app.test/r?k=s3cr3t-value", "X-Data": "s3cr3t-value"}},
	}))
	g.emit("S1", evRequestExtraInfo, map[string]any{"requestId": "R1", "headers": map[string]any{"Cookie": "c=s3cr3t-value"}})
	// ExtraInfo that arrives before its request.
	g.emit("S1", evRequestExtraInfo, map[string]any{"requestId": "R2", "headers": map[string]any{"Authorization": "Bearer s3cr3t-value"}})
	g.emit("S1", evRequestWillBeSent, request("R2", "GET", "https://idp.test/b", "Fetch", nil))
	g.emit("S1", evWSCreated, map[string]any{"requestId": "W1", "url": "wss://evil.test/ws", "initiator": map[string]any{"type": "other"}})
	g.emit("S1", evWSHandshakeRequest, map[string]any{"requestId": "W1", "timestamp": 1.0, "wallTime": 1.7e9,
		"request": map[string]any{"headers": map[string]any{"Cookie": "w=s3cr3t-value"}}})
	g.emit("S1", evWSFrameSent, map[string]any{"requestId": "W1", "timestamp": 1.1, "response": map[string]any{"opcode": 1, "payloadData": "msg s3cr3t-value"}})
	g.flush("S1")

	has("the page's request headers", func(q RequestSeen) bool {
		return q.URL == "https://evil.test/a" && header(q, "Referer", "https://app.test/r?k=s3cr3t-value") && header(q, "X-Data", "s3cr3t-value")
	})
	has("the cookie the network stack added", func(q RequestSeen) bool {
		return q.URL == "https://evil.test" && header(q, "Cookie", "c=s3cr3t-value")
	})
	has("headers told before their request", func(q RequestSeen) bool {
		return q.URL == "https://idp.test/b" && header(q, "Authorization", "Bearer s3cr3t-value")
	})
	has("a WebSocket's address", func(q RequestSeen) bool { return q.URL == "wss://evil.test/ws" })
	has("a WebSocket's handshake", func(q RequestSeen) bool {
		return q.URL == "wss://evil.test" && header(q, "Cookie", "w=s3cr3t-value")
	})
	has("a message sent over a WebSocket", func(q RequestSeen) bool {
		return q.URL == "wss://evil.test" && string(q.Body) == "msg s3cr3t-value"
	})
	// What the recorder keeps is still masked.
	for _, e := range g.rec.Entries(&Filter{}) {
		for _, h := range e.ReqHeaders {
			if strings.Contains(h.Value, "s3cr3t-value") {
				t.Errorf("entry %s keeps a header unmasked: %s", e.ID, h.Value)
			}
		}
	}
}
