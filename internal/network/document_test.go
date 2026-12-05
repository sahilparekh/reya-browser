package network

import (
	"sync"
	"testing"
)

// Main-frame document responses of a tab, redirect hops included, reach OnDocument; sub-resources
// and iframe documents do not.
func TestOnDocumentReportsMainFrameDocuments(t *testing.T) {
	var mu sync.Mutex
	var got []DocumentResponse
	g := newRig(t, Config{OnDocument: func(d DocumentResponse) {
		mu.Lock()
		got = append(got, d)
		mu.Unlock()
	}})
	hop := map[string]any{"url": "https://app.test/a", "status": 302, "statusText": "Found",
		"headers": map[string]any{"Location": "/b"}, "mimeType": "", "protocol": "http/1.1"}
	g.emit("S1", "Network.requestWillBeSent", request("D", "GET", "https://app.test/a", "Document", nil))
	g.emit("S1", "Network.requestWillBeSent", request("D", "GET", "https://app.test/b", "Document",
		map[string]any{"redirectResponse": hop}))
	g.emit("S1", "Network.responseReceived", response("D", 429, "text/html",
		map[string]any{"Retry-After": "7", "Content-Type": "text/html"}, map[string]any{"url": "https://app.test/b"}))
	// A script and an iframe document are not the tab's document.
	g.emit("S1", "Network.requestWillBeSent", request("S", "GET", "https://app.test/s.js", "Script", nil))
	g.emit("S1", "Network.responseReceived", response("S", 503, "text/javascript", map[string]any{}, nil))
	g.emit("S1", "Network.requestWillBeSent", request("F", "GET", "https://app.test/f", "Document", map[string]any{"frameId": "child"}))
	g.emit("S1", "Network.responseReceived", response("F", 403, "text/html", map[string]any{}, nil))
	g.flush("S1")

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("got %d document responses: %+v", len(got), got)
	}
	if got[0].Status != 302 || got[0].Tab != "t1" || got[0].URL != "https://app.test/a" {
		t.Errorf("redirect hop: %+v", got[0])
	}
	if got[1].Status != 429 || got[1].Header.Get("Retry-After") != "7" {
		t.Errorf("final response: %+v", got[1])
	}
}
