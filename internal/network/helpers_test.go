package network

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/events"
)

const testDeadline = 10 * time.Second

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	t.Cleanup(cancel)
	return ctx
}

// rig is a fake browser with one attached page and a recorder on it.
type rig struct {
	t    *testing.T
	conn *cdp.Conn
	fake *cdptest.Browser
	page *cdp.Session
	rec  *Recorder
	bus  *events.Broker
	ctx  context.Context
}

func newRig(t *testing.T, cfg Config) *rig { return newRigFrom(t, cfg, nil) }

// newRigFrom is newRig with the places the page's traffic comes from (Recorder.AttachFrom).
func newRigFrom(t *testing.T, cfg Config, where func() []string) *rig {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := testCtx(t)
	page, err := fake.Attach(ctx, conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	if cfg.Bus == nil {
		cfg.Bus = bus
	}
	if cfg.Session == "" {
		cfg.Session = "s_test"
	}
	rec := New(cfg)
	t.Cleanup(rec.Close)
	if err := rec.AttachFrom(ctx, page, "t1", where); err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, conn: conn, fake: fake, page: page, rec: rec, bus: bus, ctx: ctx}
}

func (g *rig) attach(sid target.SessionID, typ, tab string) *cdp.Session {
	g.t.Helper()
	s, err := g.fake.Attach(g.ctx, g.conn, "", sid, typ)
	if err != nil {
		g.t.Fatal(err)
	}
	if err := g.rec.Attach(g.ctx, s, tab); err != nil {
		g.t.Fatal(err)
	}
	return s
}

func (g *rig) emit(sid target.SessionID, method string, params any) {
	g.t.Helper()
	if err := g.fake.Emit(sid, method, params); err != nil {
		g.t.Fatal(err)
	}
}

// flush waits until every event emitted so far on sid has been handled:
// handlers of one session run in order, so once a marker event's handler
// runs, the recorder has seen everything before it.
func (g *rig) flush(sid target.SessionID) {
	g.t.Helper()
	s := g.conn.Session(sid)
	if s == nil {
		g.t.Fatalf("no session %s", sid)
	}
	done := make(chan struct{})
	var once sync.Once
	rm := s.OnEvent("Test.flushed", func(cdp.Event) { once.Do(func() { close(done) }) })
	defer rm()
	g.emit(sid, "Test.flushed", nil)
	select {
	case <-done:
	case <-g.ctx.Done():
		g.t.Fatal("timed out flushing events")
	}
}

// waitUntil waits, with a deadline, until cond holds, re-checking whenever an
// entry changes.
func (g *rig) waitUntil(what string, cond func() bool) {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(g.ctx, 5*time.Second)
	defer cancel()
	for {
		head := g.rec.Head()
		if cond() {
			return
		}
		if _, err := g.rec.Wait(ctx, &Filter{After: head}); err != nil {
			g.t.Fatal(err)
		}
		if ctx.Err() != nil {
			if cond() {
				return
			}
			g.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (g *rig) entry(id string) Entry {
	g.t.Helper()
	e, err := g.rec.Get(id)
	if err != nil {
		g.t.Fatal(err)
	}
	return e
}

// request emits a requestWillBeSent.
func request(id, method, url, typ string, extra map[string]any) map[string]any {
	p := map[string]any{
		"requestId": id, "loaderId": "L1", "documentURL": url, "timestamp": 100.0, "wallTime": 1.7e9, "type": typ,
		"frameId":   "T-S1",
		"initiator": map[string]any{"type": "other"},
		"request":   map[string]any{"url": url, "method": method, "headers": map[string]any{"Accept": "*/*"}},
	}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func response(id string, status int, mime string, headers map[string]any, extra map[string]any) map[string]any {
	resp := map[string]any{
		"url": "https://app.test/x", "status": status, "statusText": "", "headers": headers, "mimeType": mime,
		"remoteIPAddress": "127.0.0.1", "remotePort": 8443, "protocol": "h2", "encodedDataLength": 100,
		"connectionReused": false, "connectionId": 1, "securityState": "secure",
	}
	for k, v := range extra {
		resp[k] = v
	}
	return map[string]any{"requestId": id, "loaderId": "L1", "timestamp": 100.01, "type": "Fetch", "response": resp, "hasExtraInfo": false}
}

func finished(id string, ts float64, size int) map[string]any {
	return map[string]any{"requestId": id, "timestamp": ts, "encodedDataLength": size}
}

// busTypes returns the types of events published on the bus.
func busTypes(b *events.Broker) []string {
	p := b.Read(events.Filter{Session: events.AllSessions}, 0, 1000)
	out := make([]string, len(p.Events))
	for i, e := range p.Events {
		out[i] = e.Type
	}
	return out
}

func busData(b *events.Broker, typ string) []map[string]any {
	p := b.Read(events.Filter{Session: events.AllSessions}, 0, 1000)
	var out []map[string]any
	for _, e := range p.Events {
		if e.Type == typ {
			var m map[string]any
			_ = json.Unmarshal(e.Data, &m)
			out = append(out, m)
		}
	}
	return out
}

// stubMasker replaces a fixed secret, as the vault's mask table would.
type stubMasker struct{ secret, name string }

func (m stubMasker) MaskString(s string) string {
	return strings.ReplaceAll(s, m.secret, "[secret:"+m.name+"]")
}

func (m stubMasker) MaskBytes(b []byte) []byte { return []byte(m.MaskString(string(b))) }

// addEntry inserts a synthetic entry directly.
func addEntry(r *Recorder, fn func(e *Entry)) *Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.newEntryLocked(0)
	e.State, e.Method, e.Type, e.Tab, e.Target = StateDone, "GET", "fetch", "t1", "page"
	e.CDPRequestID = e.ID
	if fn != nil {
		fn(e)
	}
	r.touchLocked(e)
	return e
}

func fakeBody(body string) cdptest.Handler {
	return func(cdptest.Request) (any, error) {
		return map[string]any{"body": body, "base64Encoded": false}, nil
	}
}

func busFilterAll() events.Filter { return events.Filter{Session: events.AllSessions} }

// targetLookups returns how many lookups of a target are remembered as under way.
func (r *Recorder) targetLookups(sid target.SessionID) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ts := r.targets[sid]; ts != nil {
		return int(ts.lookups.n.Load())
	}
	return -1
}
