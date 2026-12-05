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
