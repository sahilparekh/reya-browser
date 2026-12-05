package network

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// The page engine's network tracker.
var _ interface{ Inflight(target.ID) int } = (*Recorder)(nil)

func TestInflightCountsPageRequestsOnly(t *testing.T) {
	clock := time.Unix(1_700_000_001, 0) // one second after the test requests' wall time
	g := newRig(t, Config{Now: func() time.Time { return clock }})
	g.attach("S2", "iframe", "t1")
	g.attach("S3", "worker", "t1")
	g.attach("S4", "page", "t2")
	g.emit("S1", "Network.requestWillBeSent", request("A", "GET", "https://app.test/api", "Fetch", nil))
	g.emit("S2", "Network.requestWillBeSent", request("B", "GET", "https://frame.test/x", "XHR", map[string]any{"frameId": "T-S2"}))
	g.emit("S1", "Network.requestWillBeSent", request("ES", "GET", "https://app.test/events", "EventSource", nil))
	g.emit("S1", "Network.webSocketCreated", map[string]any{"requestId": "WS", "url": "wss://app.test/ws"})
	g.emit("S1", "Network.requestWillBeSent", request("P", "POST", "https://app.test/beacon", "Ping", nil))
	g.emit("S1", "Network.requestWillBeSent", request("NTP", "GET", "https://www.google.com/async/newtab", "Fetch",
		map[string]any{"documentURL": "chrome://new-tab-page/"}))
	g.emit("S3", "Network.requestWillBeSent", request("W", "GET", "https://app.test/worker", "Fetch", nil))
	g.emit("S4", "Network.requestWillBeSent", request("O", "GET", "https://other.test/", "Fetch", nil))
	g.emit("S1", "Network.requestWillBeSent", request("D", "GET", "https://app.test/done", "Fetch", nil))
	g.emit("S1", "Network.responseReceived", response("D", 200, "application/json", nil, nil))
	g.emit("S1", "Network.loadingFinished", finished("D", 100.1, 1))
	for _, s := range []target.SessionID{"S1", "S2", "S3", "S4"} {
		g.flush(s)
	}
	if n := g.rec.Inflight("T-S1"); n != 2 {
		t.Fatalf("inflight %d, want 2 (page fetch and iframe XHR)", n)
	}
	if n := g.rec.Inflight("T-S4"); n != 1 {
		t.Fatalf("other tab %d", n)
	}
	if n := g.rec.Inflight("T-nope"); n != 0 {
		t.Fatalf("unknown target %d", n)
	}
	clock = clock.Add(time.Minute) // past the cutoff: long polls stop counting
	if n := g.rec.Inflight("T-S1"); n != 0 {
		t.Fatalf("after cutoff %d", n)
	}
}

func TestAbortsAndDownloadsAreNotFailures(t *testing.T) {
	g := newRig(t, Config{})
	// A download: 200 with an attachment, then aborted by the browser.
	g.emit("S1", "Network.requestWillBeSent", request("DL", "GET", "https://app.test/report.csv", "Document", nil))
	g.emit("S1", "Network.responseReceived", response("DL", 200, "text/csv", map[string]any{"Content-Disposition": "attachment; filename=r.csv"}, nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "DL", "timestamp": 100.2, "type": "Document", "errorText": "net::ERR_ABORTED", "canceled": true})
	// A binary document without a disposition is a download too.
	g.emit("S1", "Network.requestWillBeSent", request("Z", "GET", "https://app.test/a.zip", "Document", nil))
	g.emit("S1", "Network.responseReceived", response("Z", 200, "application/zip", nil, nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "Z", "timestamp": 100.2, "type": "Document", "errorText": "net::ERR_ABORTED"})
	// A 200 whose transfer broke off is aborted, never failed.
	g.emit("S1", "Network.requestWillBeSent", request("T", "GET", "https://app.test/big.json", "Fetch", nil))
	g.emit("S1", "Network.responseReceived", response("T", 200, "application/json", nil, nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "T", "timestamp": 100.2, "type": "Fetch", "errorText": "net::ERR_CONTENT_LENGTH_MISMATCH"})
	// A blocked request is still a failure.
	g.emit("S1", "Network.requestWillBeSent", request("B", "GET", "https://app.test/x.js", "Script", nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "B", "timestamp": 100.2, "type": "Script", "errorText": "net::ERR_BLOCKED_BY_CLIENT", "canceled": true, "blockedReason": "inspector"})
	g.flush("S1")
	for id, want := range map[string]string{"r1": StateDownload, "r2": StateDownload, "r3": StateAborted, "r4": StateFailed} {
		e := g.entry(id)
		if e.State != want {
			t.Errorf("%s: state %s want %s", id, e.State, want)
		}
		if e.Status/100 == 2 && e.Failed() {
			t.Errorf("%s: a 2xx reported as failed", id)
		}
	}
	line, _ := g.rec.Notice(0, NoticesErrors)
	if line != "net: 1 failed (1 static)" {
		t.Errorf("notice %q", line)
	}
	st := g.rec.Stats()
	if st.Failed != 1 || st.Aborted != 1 || st.Downloads != 2 {
		t.Errorf("stats failed %d aborted %d downloads %d", st.Failed, st.Aborted, st.Downloads)
	}
	f, _ := ParseQuery(Query{Scope: "session", Status: "download", Type: "all"}, time.Now())
	if res := g.rec.List(f); res.Total != 2 {
		t.Errorf("download filter %d", res.Total)
	}
	if l := ListLine(g.rec.List(f).Entries[0]); !containsAll(l, "200", "download") {
		t.Errorf("line %q", l)
	}
	if busCount(g, "network.failed") != 1 || busCount(g, "network.download") != 2 || busCount(g, "network.aborted") != 1 {
		t.Errorf("events %v", busTypes(g.bus))
	}
}

func TestBrowserInternalTrafficHiddenByDefault(t *testing.T) {
	g := newRig(t, Config{})
	g.emit("S1", "Network.requestWillBeSent", request("A", "GET", "https://app.test/", "Document", nil))
	g.emit("S1", "Network.requestWillBeSent", request("N", "GET", "https://www.google.com/async/newtab_promos", "Fetch",
		map[string]any{"documentURL": "chrome://new-tab-page/"}))
	g.emit("S1", "Network.requestWillBeSent", request("E", "GET", "https://update.ext.test/check", "Fetch",
		map[string]any{"documentURL": "chrome-extension://abcdef/background.js"}))
	g.emit("S1", "Network.requestWillBeSent", request("C", "GET", "chrome://resources/x.js", "Script", nil))
	g.emit("S1", "Network.requestWillBeSent", request("U", "GET", "chrome-untrusted://new-tab-page/one", "Document", nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "N", "timestamp": 100.1, "errorText": "net::ERR_FAILED"})
	g.flush("S1")
	f, _ := ParseQuery(Query{Scope: "session", Type: "all"}, time.Now())
	if res := g.rec.List(f); res.Total != 1 || res.Entries[0].ID != "r1" {
		t.Fatalf("default view: %+v", res.Entries)
	}
	f, _ = ParseQuery(Query{Scope: "session", Type: "all", Internal: true}, time.Now())
	if res := g.rec.List(f); res.Total != 5 {
		t.Fatalf("with internal: %d", res.Total)
	}
	if line, _ := g.rec.Notice(0, NoticesErrors); line != "" {
		t.Fatalf("internal failure noticed: %q", line)
	}
}

// overflowSession lets a test fire the connection's shed-event signal.
type overflowSession struct {
	*cdp.Session
	mu sync.Mutex
	fn func(int)
}

func (o *overflowSession) OnOverflow(fn func(int)) func() {
	o.mu.Lock()
	o.fn = fn
	o.mu.Unlock()
	return func() { o.mu.Lock(); o.fn = nil; o.mu.Unlock() }
}

func (o *overflowSession) fire(n int) {
	o.mu.Lock()
	fn := o.fn
	o.mu.Unlock()
	if fn != nil {
		fn(n)
	}
}

func TestShedEventsReportedAsDropped(t *testing.T) {
	g := newRig(t, Config{})
	s, err := g.fake.Attach(g.ctx, g.conn, "", "S9", "page")
	if err != nil {
		t.Fatal(err)
	}
	os := &overflowSession{Session: s}
	if err := g.rec.Attach(g.ctx, os, "t9"); err != nil {
		t.Fatal(err)
	}
	os.fire(7)
	os.fire(3) // within the second: reported by the deferred flush
	// Wait on the bus, with a deadline, until both counts are reported.
	ctx, cancel := context.WithTimeout(g.ctx, 5*time.Second)
	defer cancel()
	var total float64
	var since uint64
	for total < 10 {
		p, err := g.bus.Wait(ctx, busFilterAll(), since, 100)
		if err != nil || ctx.Err() != nil {
			t.Fatalf("events reported %v, want 10: %v", total, err)
		}
		for _, e := range p.Events {
			if e.Type == "network.dropped" {
				var d map[string]any
				_ = json.Unmarshal(e.Data, &d)
				total += d["events"].(float64)
			}
		}
		since = p.Next
	}
	if total != 10 {
		t.Fatalf("events reported %v, want 10", total)
	}
	if st := g.rec.Stats(); st.Store.EventsDropped != 10 {
		t.Fatalf("stats %d", st.Store.EventsDropped)
	}
	g.rec.Close()
	os.fire(5) // after Close: ignored, no panic
}

func containsAll(s string, subs ...string) bool {
	for _, x := range subs {
		if !contains(s, x) {
			return false
		}
	}
	return true
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func busCount(g *rig, typ string) int { return len(busData(g.bus, typ)) }
