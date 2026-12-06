package network

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Requests captured while a person has the session under a private pause are tagged then, and
// stay out of the list, get, bodies and HAR export (only aggregate counts include them).
func TestPrivateRequestsStayOutOfAgentViews(t *testing.T) {
	var private atomic.Bool
	dir := t.TempDir()
	g := newRig(t, Config{ExportDir: filepath.Join(dir, "exports"), Private: private.Load})
	addEntry(g.rec, func(e *Entry) { e.URL = "https://app.test/api/before" })
	private.Store(true)
	hidden := addEntry(g.rec, func(e *Entry) { e.URL = "https://app.test/api/statement?acct=1" })
	private.Store(false)
	addEntry(g.rec, func(e *Entry) { e.URL = "https://app.test/api/after" })
	if !hidden.Private {
		t.Fatal("a request made during the private pause was not tagged")
	}
	f, err := ParseQuery(Query{Scope: "session", Type: "all"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	res := g.rec.List(f)
	var urls []string
	for _, e := range res.Entries {
		urls = append(urls, e.URL)
	}
	if got := strings.Join(urls, " "); strings.Contains(got, "statement") || !strings.Contains(got, "before") || !strings.Contains(got, "after") {
		t.Errorf("list = %s", got)
	}
	if _, err := g.rec.Get(hidden.ID); err == nil {
		t.Errorf("get returned the private request")
	}
	har, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Bodies: HARBodiesNone})
	if err != nil {
		t.Fatal(err)
	}
	if har.Entries != 2 {
		t.Errorf("HAR holds %d entries, want 2", har.Entries)
	}
}

// While a secret is being typed, what a page sends is hidden like what is private, whatever it
// holds: requests of a script, and pages loaded into a frame. The request that loads the tab's
// own page is listed. Under a private pause that one is hidden too.
func TestRequestsWhileTypingStayOutOfAgentViews(t *testing.T) {
	var private, typing atomic.Bool
	g := newRig(t, Config{Private: private.Load, Typing: typing.Load})
	send := func(id, method, url, typ, frame string) {
		g.emit("S1", "Network.requestWillBeSent", request(id, method, url, typ, map[string]any{"frameId": frame}))
		g.flush("S1")
	}
	send("A", "GET", "https://app.test/api/before", "XHR", "T-S1")
	typing.Store(true)
	send("B", "GET", "https://app.test/api/check?start=Sup3", "XHR", "T-S1")
	send("C", "GET", "https://app.test/frame?start=Sup3r", "Document", "F2")
	send("D", "POST", "https://app.test/session", "Document", "T-S1")
	private.Store(true)
	send("E", "POST", "https://app.test/paused", "Document", "T-S1")
	private.Store(false)
	typing.Store(false)
	send("F", "GET", "https://app.test/api/after", "XHR", "T-S1")

	f, err := ParseQuery(Query{Scope: "session", Type: "all"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, e := range g.rec.List(f).Entries {
		urls = append(urls, e.URL)
	}
	got := strings.Join(urls, " ")
	for _, want := range []string{"api/before", "app.test/session", "api/after"} {
		if !strings.Contains(got, want) {
			t.Errorf("list has no %s: %s", want, got)
		}
	}
	for _, hidden := range []string{"start=", "paused"} {
		if strings.Contains(got, hidden) {
			t.Errorf("list shows %s: %s", hidden, got)
		}
	}
	if len(urls) != 3 {
		t.Errorf("list holds %d entries, want 3: %s", len(urls), got)
	}
}
