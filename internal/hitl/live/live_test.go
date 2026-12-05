package live

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cdpinput "github.com/chromedp/cdproto/input"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/wsock"
)

func TestFrameRoundTrip(t *testing.T) {
	m := Meta{DeviceWidth: 800, DeviceHeight: 600, PageScale: 1, ScrollY: 12, TS: 99, Tab: "T1", Still: true}
	b := encodeFrame(7, m, []byte{0xff, 0xd8, 1, 2})
	seq, got, jpeg, ok := DecodeFrame(b)
	if !ok || seq != 7 || got != m || string(jpeg) != string([]byte{0xff, 0xd8, 1, 2}) {
		t.Fatalf("decoded %d %+v %v %v", seq, got, jpeg, ok)
	}
	for _, bad := range [][]byte{nil, {2, 0, 0, 0, 1, 0, 0}, {1, 0, 0, 0, 1, 0, 9, '{'}} {
		if _, _, _, ok := DecodeFrame(bad); ok {
			t.Fatalf("decoded %v", bad)
		}
	}
}

func TestMapPoint(t *testing.T) {
	m := Meta{DeviceWidth: 1000, DeviceHeight: 500, PageScale: 2, OffsetTop: 20}
	for _, c := range []struct{ nx, ny, x, y float64 }{
		{0.5, 0.5, 250, 115},
		{0, 0, 0, 0}, // above the offset clamps to 0
		{1, 1, 500, 240},
		{-3, 7, 0, 240},
		{math.NaN(), math.NaN(), 0, 0},
	} {
		x, y := MapPoint(m, c.nx, c.ny)
		if x != c.x || y != c.y {
			t.Errorf("MapPoint(%v, %v) = %v, %v; want %v, %v", c.nx, c.ny, x, y, c.x, c.y)
		}
	}
	if x, y := MapPoint(Meta{DeviceWidth: 100, DeviceHeight: 100}, 0.5, 0.5); x != 50 || y != 50 {
		t.Errorf("no page scale: %v %v", x, y)
	}
}

func TestKeyParams(t *testing.T) {
	p, err := keyParams(inMsg{E: "down", Key: "a", Code: "KeyA", KC: 65, Text: "a"}, "linux")
	if err != nil || p.Type != cdpinput.DispatchKeyEventTypeKeyDown || p.Text != "a" || p.Commands != nil {
		t.Fatalf("printable key: %+v %v", p, err)
	}
	p, err = keyParams(inMsg{E: "down", Key: "a", Code: "KeyA", KC: 65, Text: "a", Mods: int64(input.ModMeta)}, "darwin")
	if err != nil || p.Type != cdpinput.DispatchKeyEventTypeRawKeyDown || p.Text != "" || !slices.Equal(p.Commands, []string{"selectAll"}) {
		t.Fatalf("Meta+A on macOS: %+v %v", p, err)
	}
	p, err = keyParams(inMsg{E: "down", Key: "Enter", Code: "Enter", KC: 13, Text: "\r", Repeat: true}, "linux")
	if err != nil || p.Type != cdpinput.DispatchKeyEventTypeKeyDown || p.AutoRepeat == nil || !*p.AutoRepeat {
		t.Fatalf("Enter: %+v %v", p, err)
	}
	p, err = keyParams(inMsg{E: "up", Key: "a", Code: "KeyA", Loc: 9}, "linux")
	if err != nil || p.Type != cdpinput.DispatchKeyEventTypeKeyUp || p.Location != 3 {
		t.Fatalf("key up: %+v %v", p, err)
	}
	for _, bad := range []inMsg{{E: "down"}, {E: "press", Key: "a"}, {E: "down", Key: strings.Repeat("k", 33)},
		{E: "down", Key: "a", Text: strings.Repeat("x", 17)}} {
		if _, err := keyParams(bad, "linux"); !errors.Is(err, errBadInput) {
			t.Errorf("keyParams(%+v) = %v", bad, err)
		}
	}
}

// fakeSource is a session with one tab on a fake browser.
type fakeSource struct {
	cs *cdp.Session

	mu        sync.Mutex
	paused    *session.PauseInfo
	pauseCh   chan struct{}
	done      chan struct{}
	takeovers int // pauses Take started
	handbacks int
	held      map[string]string // pause id -> person state, as Take and Release left it
}

func newFakeSource(cs *cdp.Session) *fakeSource {
	return &fakeSource{cs: cs, pauseCh: make(chan struct{}), done: make(chan struct{}), held: map[string]string{}}
}

func (f *fakeSource) Tab(id, tab string) (*cdp.Session, string, error) {
	if id != "S" || (tab != "" && tab != "T1") {
		return nil, "", errors.New("no such tab")
	}
	return f.cs, "T1", nil
}

func (f *fakeSource) Tabs(string) ([]TabInfo, error) {
	return []TabInfo{{ID: "T1", URL: "https://app.test/?token=SECRET", Title: "App", Active: true}}, nil
}

func (f *fakeSource) Paused(string) (session.PauseInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paused == nil {
		return session.PauseInfo{}, false
	}
	return *f.paused, true
}

func (f *fakeSource) Changed(id string) (<-chan struct{}, <-chan struct{}, bool) {
	if id != "S" {
		return nil, nil, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pauseCh, f.done, true
}

func (f *fakeSource) takeoverCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.takeovers
}

func (f *fakeSource) handbackCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handbacks
}

func (f *fakeSource) setPaused(p *session.PauseInfo) {
	f.mu.Lock()
	f.paused = p
	close(f.pauseCh)
	f.pauseCh = make(chan struct{})
	f.mu.Unlock()
}

func (f *fakeSource) Take(context.Context, string) (session.PauseInfo, error) {
	f.mu.Lock()
	if f.paused != nil {
		p := *f.paused
		f.held[p.ID] = session.PersonInControl
		f.mu.Unlock()
		return p, nil
	}
	f.takeovers++
	f.held["p1"] = session.PersonInControl
	f.mu.Unlock()
	p := session.PauseInfo{ID: "p1", By: session.PauseByOperator, Kind: session.PauseTakeover}
	f.setPaused(&p)
	return p, nil
}

func (f *fakeSource) Release(_, pauseID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.held[pauseID]; ok {
		f.held[pauseID] = session.PersonAway
	}
}

func (f *fakeSource) heldState(pauseID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held[pauseID]
}

func (f *fakeSource) Handback(context.Context, string) (session.PauseInfo, error) {
	f.mu.Lock()
	f.handbacks++
	f.mu.Unlock()
	f.setPaused(nil)
	return session.PauseInfo{}, nil
}

type rig struct {
	t    *testing.T
	fake *cdptest.Browser
	src  *fakeSource
	hub  *Hub
	url  string
}

func newRig(t *testing.T, o Options) *rig {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cs, err := fake.Attach(ctx, conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	fake.Handle("Page.getLayoutMetrics", func(cdptest.Request) (any, error) {
		return map[string]any{
			"layoutViewport":    map[string]any{"pageX": 0, "pageY": 0, "clientWidth": 800, "clientHeight": 600},
			"visualViewport":    map[string]any{"offsetX": 0, "offsetY": 0, "pageX": 0, "pageY": 0, "clientWidth": 800, "clientHeight": 600, "scale": 1},
			"contentSize":       map[string]any{"x": 0, "y": 0, "width": 800, "height": 600},
			"cssLayoutViewport": map[string]any{"pageX": 0, "pageY": 0, "clientWidth": 800, "clientHeight": 600},
			"cssVisualViewport": map[string]any{"offsetX": 0, "offsetY": 0, "pageX": 0, "pageY": 0, "clientWidth": 800, "clientHeight": 600, "scale": 1},
			"cssContentSize":    map[string]any{"x": 0, "y": 0, "width": 800, "height": 600},
		}, nil
	})
	fake.Handle("Page.captureScreenshot", func(cdptest.Request) (any, error) {
		return map[string]any{"data": "/9hTVElMTA=="}, nil // "\xff\xd8STILL"
	})
	fake.Handle("Page.getNavigationHistory", func(cdptest.Request) (any, error) {
		return map[string]any{"currentIndex": 1, "entries": []map[string]any{
			{"id": 10, "url": "https://app.test/a", "userTypedURL": "", "title": "", "transitionType": "link"},
			{"id": 11, "url": "https://app.test/b", "userTypedURL": "", "title": "", "transitionType": "link"},
		}}, nil
	})
	src := newFakeSource(cs)
	if o.Mask == nil {
		o.Mask = func(s string) string { return strings.ReplaceAll(s, "SECRET", "********") }
	}
	hub := New(src, o)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := wsock.Accept(w, r)
		if err != nil {
			return
		}
		hub.Serve(r.Context(), c, r.URL.Query().Get("s"), r.URL.Query().Get("tab"))
	}))
	t.Cleanup(func() {
		hub.Close()
		ts.Close()
	})
	return &rig{t: t, fake: fake, src: src, hub: hub, url: "ws" + strings.TrimPrefix(ts.URL, "http")}
}

type client struct {
	t *testing.T
	c *wsock.Conn
}

func (r *rig) dial(query string) *client {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := wsock.Dial(ctx, r.url+"/?"+query, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(c.Close)
	return &client{t: r.t, c: c}
}

func (c *client) send(m map[string]any) {
	c.t.Helper()
	b, _ := json.Marshal(m)
	if err := c.c.WriteMessage(wsock.Text, b); err != nil {
		c.t.Fatal(err)
	}
}

// next returns the next message that satisfies match: a decoded JSON object, or for a binary
// frame a map with "t": "frame".
func (c *client) next(match func(map[string]any) bool) map[string]any {
	c.t.Helper()
	_ = c.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		typ, b, err := c.c.ReadMessage()
		if err != nil {
			c.t.Fatalf("waiting for a message: %v", err)
		}
		var m map[string]any
		if typ == wsock.Binary {
			seq, meta, jpeg, ok := DecodeFrame(b)
			if !ok {
				c.t.Fatal("undecodable frame")
			}
			m = map[string]any{"t": "frame", "seq": seq, "meta": meta, "jpeg": string(jpeg)}
		} else if err := json.Unmarshal(b, &m); err != nil {
			c.t.Fatal(err)
		}
		if match(m) {
			return m
		}
	}
}

func isT(t string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["t"] == t }
}

func isErr(code string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["t"] == "error" && m["code"] == code }
}

func waitCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func emitFrame(t *testing.T, fake *cdptest.Browser, n int, data string) {
	t.Helper()
	err := fake.Emit("S1", "Page.screencastFrame", map[string]any{
		"data": data, "sessionId": n,
		"metadata": map[string]any{"offsetTop": 0, "pageScaleFactor": 1, "deviceWidth": 1000, "deviceHeight": 500,
			"scrollOffsetX": 0, "scrollOffsetY": 0, "timestamp": 1700000000.5},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestViewersShareOneScreencast(t *testing.T) {
	r := newRig(t, Options{FPS: 30})
	a := r.dial("s=S")
	st := a.next(isT("status"))
	if st["tab"] != "T1" || st["control"] != "" || st["paused"] != nil {
		t.Fatalf("status %v", st)
	}
	tabs := a.next(isT("tabs"))
	if b, _ := json.Marshal(tabs); strings.Contains(string(b), "SECRET") {
		t.Fatalf("an unmasked tab address: %s", b)
	}
	still := a.next(isT("frame"))
	if m := still["meta"].(Meta); !m.Still || m.DeviceWidth != 800 || still["jpeg"] != "\xff\xd8STILL" {
		t.Fatalf("initial still %v", still)
	}

	b := r.dial("s=S&tab=T1")
	b.next(isT("status"))
	emitFrame(t, r.fake, 41, "/9gx") // "\xff\xd81"
	for _, c := range []*client{a, b} {
		f := c.next(func(m map[string]any) bool { return m["t"] == "frame" && m["jpeg"] == "\xff\xd81" })
		if m := f["meta"].(Meta); m.DeviceWidth != 1000 || m.TS != 1700000000500 || m.Still {
			t.Fatalf("frame meta %+v", m)
		}
	}
	if n := r.fake.Count("Page.startScreencast"); n != 1 {
		t.Fatalf("%d screencasts for two viewers", n)
	}
	req, err := r.fake.WaitFor(waitCtx(t), "Page.screencastFrameAck")
	if err != nil {
		t.Fatal(err)
	}
	var ack struct {
		SessionID int `json:"sessionId"`
	}
	if req.Decode(&ack); ack.SessionID != 41 {
		t.Fatalf("ack %+v", ack)
	}
	if r.hub.Viewers("S") != 2 {
		t.Fatalf("viewers %d", r.hub.Viewers("S"))
	}
	if jpeg, ok := r.hub.LatestFrame("S", "T1", time.Minute); !ok || string(jpeg) != "\xff\xd81" {
		t.Fatalf("latest frame %q %v", jpeg, ok)
	}

	a.c.Close()
	b.c.Close()
	if _, err := r.fake.WaitFor(waitCtx(t), "Page.stopScreencast"); err != nil {
		t.Fatal("the screencast did not stop after its last viewer left")
	}
}

func TestAcksArePaced(t *testing.T) {
	r := newRig(t, Options{FPS: 5}) // one ack per 200ms
	a := r.dial("s=S")
	a.next(isT("status"))
	start := time.Now()
	for i := 1; i <= 3; i++ {
		emitFrame(t, r.fake, i, "/9gx")
	}
	if err := r.fake.WaitCount(waitCtx(t), "Page.screencastFrameAck", 3); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 350*time.Millisecond {
		t.Fatalf("three acks in %v at 5 fps", d)
	}
}

func TestInputNeedsControlOfAPausedSession(t *testing.T) {
	r := newRig(t, Options{})
	a := r.dial("s=S")
	b := r.dial("s=S")
	a.next(isT("frame"))
	b.next(isT("frame"))

	// Not paused: refused, nothing reaches the page.
	a.send(map[string]any{"t": "mouse", "e": "down", "button": "left", "nx": 0.5, "ny": 0.5})
	a.next(isErr(CodeNotPaused))
	a.send(map[string]any{"t": "text", "text": "hello"})
	a.next(isErr(CodeNotPaused))

	// Take: the session is paused for the person, and the viewer holds control.
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" && m["paused"] != nil })
	b.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "other" })
	if r.src.takeoverCount() != 1 {
		t.Fatalf("takeovers %d", r.src.takeoverCount())
	}

	// The other viewer is refused.
	b.send(map[string]any{"t": "key", "e": "down", "key": "x", "code": "KeyX", "text": "x"})
	b.next(isErr(CodeNotController))

	// The controller's input reaches the page, mapped to CSS pixels.
	a.send(map[string]any{"t": "mouse", "e": "down", "button": "left", "clicks": 1, "nx": 0.5, "ny": 0.5})
	req, err := r.fake.WaitFor(waitCtx(t), "Input.dispatchMouseEvent")
	if err != nil {
		t.Fatal(err)
	}
	var mp cdpinput.DispatchMouseEventParams
	_ = req.Decode(&mp)
	if mp.Type != cdpinput.DispatchMouseEventTypeMousePressed || mp.X != 400 || mp.Y != 300 || mp.Buttons != 1 {
		t.Fatalf("mouse %+v", mp)
	}
	a.send(map[string]any{"t": "key", "e": "down", "key": "Shift", "code": "ShiftLeft", "kc": 16})
	a.send(map[string]any{"t": "text", "text": "pasted"})
	if _, err := r.fake.WaitFor(waitCtx(t), "Input.insertText"); err != nil {
		t.Fatal(err)
	}
	if n := r.fake.Count("Input.dispatchKeyEvent"); n != 1 {
		t.Fatalf("%d key events, want the controller's one", n)
	}

	// A resume by anyone ends control, and what was held is released.
	r.src.setPaused(nil)
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "" && m["paused"] == nil })
	if _, err := r.fake.WaitRequest(waitCtx(t), func(q cdptest.Request) bool {
		var k cdpinput.DispatchKeyEventParams
		return q.Method == "Input.dispatchKeyEvent" && q.Decode(&k) == nil && k.Type == cdpinput.DispatchKeyEventTypeKeyUp && k.Code == "ShiftLeft"
	}); err != nil {
		t.Fatal("the held key was not released")
	}
	if _, err := r.fake.WaitRequest(waitCtx(t), func(q cdptest.Request) bool {
		var m cdpinput.DispatchMouseEventParams
		return q.Method == "Input.dispatchMouseEvent" && q.Decode(&m) == nil && m.Type == cdpinput.DispatchMouseEventTypeMouseReleased
	}); err != nil {
		t.Fatal("the held button was not released")
	}
	a.send(map[string]any{"t": "key", "e": "down", "key": "y", "code": "KeyY", "text": "y"})
	a.next(isErr(CodeNotPaused))

	// Paused by someone else: taking control does not change that pause.
	agentPause := session.PauseInfo{ID: "p2", By: session.PauseByAgent, Kind: session.PauseLogin, Owner: "agent"}
	r.src.setPaused(&agentPause)
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	if r.src.takeoverCount() != 1 {
		t.Fatal("a pause that existed was taken over")
	}
	a.send(map[string]any{"t": "nav", "action": "back"})
	req, err = r.fake.WaitFor(waitCtx(t), "Page.navigateToHistoryEntry")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(req.Params), "10") {
		t.Fatalf("back went to %s", req.Params)
	}

	// Hand back resumes the session.
	a.send(map[string]any{"t": "control", "action": "handback"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "" && m["paused"] == nil })
	// An earlier status (from the resume above) can match first, so give the hand-back time.
	for end := time.Now().Add(5 * time.Second); r.src.handbackCount() != 1 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if r.src.handbackCount() != 1 {
		t.Fatalf("handbacks %d", r.src.handbackCount())
	}
}

func TestControlMovesAndEndsWithTheViewer(t *testing.T) {
	r := newRig(t, Options{})
	a := r.dial("s=S")
	b := r.dial("s=S")
	a.next(isT("frame"))
	b.next(isT("frame"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	a.send(map[string]any{"t": "key", "e": "down", "key": "a", "code": "KeyA", "kc": 65, "text": "a"})
	if _, err := r.fake.WaitFor(waitCtx(t), "Input.dispatchKeyEvent"); err != nil {
		t.Fatal(err)
	}
	// b takes control: a's held key is released, a is told.
	b.send(map[string]any{"t": "control", "action": "take"})
	b.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "other" })
	if err := r.fake.WaitCount(waitCtx(t), "Input.dispatchKeyEvent", 2); err != nil {
		t.Fatal("the previous controller's key was not released")
	}
	a.send(map[string]any{"t": "text", "text": "x"})
	a.next(isErr(CodeNotController))
	// b leaves: nobody has control; the session stays paused.
	b.send(map[string]any{"t": "key", "e": "down", "key": "b", "code": "KeyB", "kc": 66, "text": "b"})
	if err := r.fake.WaitCount(waitCtx(t), "Input.dispatchKeyEvent", 3); err != nil {
		t.Fatal(err)
	}
	b.c.Close()
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "" && m["paused"] != nil })
	if err := r.fake.WaitCount(waitCtx(t), "Input.dispatchKeyEvent", 4); err != nil {
		t.Fatal("the leaving controller's key was not released")
	}
}

func TestRefusals(t *testing.T) {
	r := newRig(t, Options{MaxViewers: 1})
	a := r.dial("s=S")
	a.next(isT("status"))
	b := r.dial("s=S")
	b.next(isErr(CodeTooMany))
	c := r.dial("s=nope")
	c.next(isErr(CodeUnavailable))
	a.send(map[string]any{"t": "bogus"})
	a.next(isErr(CodeBadMessage))
	_ = a.c.WriteMessage(wsock.Text, []byte("not json"))
	a.next(isErr(CodeBadMessage))
}

func TestSessionEndClosesViewers(t *testing.T) {
	r := newRig(t, Options{})
	a := r.dial("s=S")
	a.next(isT("status"))
	close(r.src.done)
	a.next(isErr(CodeUnavailable))
	_ = a.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := a.c.ReadMessage(); err != nil {
			break
		}
	}
}

// Letting go of control without handing back leaves the pause held for the person; leaving
// does the same.
func TestReleaseAndLeaveKeepThePauseHeld(t *testing.T) {
	r := newRig(t, Options{})
	a := r.dial("s=S")
	a.next(isT("frame"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	if got := r.src.heldState("p1"); got != session.PersonInControl {
		t.Fatalf("after take: %q", got)
	}
	a.send(map[string]any{"t": "control", "action": "release"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "" && m["paused"] != nil })
	if got := r.src.heldState("p1"); got != session.PersonAway {
		t.Fatalf("after release: %q", got)
	}
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	a.c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for r.src.heldState("p1") != session.PersonAway {
		if time.Now().After(deadline) {
			t.Fatal("leaving did not let go of the pause")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, paused := r.src.Paused("S"); !paused {
		t.Fatal("leaving ended the pause")
	}
}

// When the dashboard loses focus, what the controller held down is released.
func TestBlurReleasesHeldInput(t *testing.T) {
	r := newRig(t, Options{})
	a := r.dial("s=S")
	a.next(isT("frame"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	a.send(map[string]any{"t": "key", "e": "down", "key": "Shift", "code": "ShiftLeft", "kc": 16})
	a.send(map[string]any{"t": "mouse", "e": "down", "button": "left", "nx": 0.1, "ny": 0.1})
	if err := r.fake.WaitCount(waitCtx(t), "Input.dispatchMouseEvent", 1); err != nil {
		t.Fatal(err)
	}
	a.send(map[string]any{"t": "blur"})
	if _, err := r.fake.WaitRequest(waitCtx(t), func(q cdptest.Request) bool {
		var k cdpinput.DispatchKeyEventParams
		return q.Method == "Input.dispatchKeyEvent" && q.Decode(&k) == nil && k.Type == cdpinput.DispatchKeyEventTypeKeyUp
	}); err != nil {
		t.Fatal("the held key was not released on blur")
	}
	if _, err := r.fake.WaitRequest(waitCtx(t), func(q cdptest.Request) bool {
		var m cdpinput.DispatchMouseEventParams
		return q.Method == "Input.dispatchMouseEvent" && q.Decode(&m) == nil && m.Type == cdpinput.DispatchMouseEventTypeMouseReleased
	}); err != nil {
		t.Fatal("the held button was not released on blur")
	}
	// Control goes on.
	a.send(map[string]any{"t": "text", "text": "x"})
	if _, err := r.fake.WaitFor(waitCtx(t), "Input.insertText"); err != nil {
		t.Fatal(err)
	}
}

// A viewer that stops answering is dropped: its slot, its control and the screencast are freed.
func TestSilentViewerIsDropped(t *testing.T) {
	oldPing, oldIdle := pingEvery, idleTimeout
	pingEvery, idleTimeout = 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { pingEvery, idleTimeout = oldPing, oldIdle })
	r := newRig(t, Options{})
	a := r.dial("s=S")
	a.next(isT("status"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	// a reads nothing from now on, so it answers no ping.
	if _, err := r.fake.WaitFor(waitCtx(t), "Page.stopScreencast"); err != nil {
		t.Fatal("the screencast of a silent viewer was not stopped")
	}
	if n := r.hub.Viewers("S"); n != 0 {
		t.Fatalf("viewers %d", n)
	}
	if got := r.src.heldState("p1"); got != session.PersonAway {
		t.Fatalf("control of a silent viewer: %q", got)
	}
}

// A paste of the largest size, sent as JSON with every character escaped, is delivered.
func TestLargestPasteFitsTheReadLimit(t *testing.T) {
	r := newRig(t, Options{})
	a := r.dial("s=S")
	a.next(isT("frame"))
	a.send(map[string]any{"t": "control", "action": "take"})
	a.next(func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	text := strings.Repeat("\x01", MaxInsertBytes)
	b, _ := json.Marshal(map[string]any{"t": "text", "text": text})
	if len(b) < 6*MaxInsertBytes {
		t.Fatalf("the message is only %d bytes", len(b))
	}
	if err := a.c.WriteMessage(wsock.Text, b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.fake.WaitFor(waitCtx(t), "Input.insertText"); err != nil {
		t.Fatal("the largest paste was not delivered")
	}
}
