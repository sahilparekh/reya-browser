// Package live shows a session's tab to a person, live, and lets them work in it.
//
// A viewer is one WebSocket of the dashboard. Every viewer of a tab shares one screencast of
// that tab (Page.startScreencast), paced by when frames are acknowledged; each viewer is sent
// only the latest frame when its socket is free, so a slow viewer skips frames instead of
// queuing them. Frames go to viewers and nowhere else: they are never published as events,
// stored, or returned by a tool.
//
// Input (mouse, wheel, keys, text, back/forward/reload) is relayed only from the viewer that
// holds control, and only while the pause it took control under lasts, so agents are refused
// for as long as the person works. A viewer takes control with a "take" message, which pauses
// the session first when nobody paused it and holds the pause for the person (Source.Take).
// Control ends on release, on hand-back (which resumes the session), when that pause ends
// (even if another one follows at once), or when the viewer leaves or stops answering; whatever
// keys and buttons it still held are released then. A pause the person let go of without
// handing it back stays, held for them (Source.Release), until someone resumes it.
//
// Nothing here changes how the page is rendered: no device metrics override, no focus or
// bring-to-front, no script in the page. The screencast only asks the browser for the frames it
// draws anyway.
package live

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/wsock"
)

// Source is what the live view needs from the browser service.
type Source interface {
	// Tab returns the protocol session of a tab of a session ("" means the active tab) and the
	// tab's id.
	Tab(sessionID, tab string) (*cdp.Session, string, error)
	// Tabs lists the session's tabs.
	Tabs(sessionID string) ([]TabInfo, error)
	// Paused returns the session's pause, when it is paused.
	Paused(sessionID string) (session.PauseInfo, bool)
	// Changed returns a channel closed at the session's next pause or resume, and one closed
	// when the session ends. ok is false when there is no such session.
	Changed(sessionID string) (pause, done <-chan struct{}, ok bool)
	// Take gives the session to the person at the dashboard: it pauses the session when it is
	// not paused, and holds the pause for the person (agents can no longer end it). It returns
	// the pause the person now controls.
	Take(ctx context.Context, sessionID string) (session.PauseInfo, error)
	// Release says the person let go of pause pauseID without ending it.
	Release(sessionID, pauseID string)
	// Handback ends the session's pause, whoever started it.
	Handback(ctx context.Context, sessionID string) (session.PauseInfo, error)
}

// Defaults of Options.
const (
	DefaultFPS        = 10
	DefaultQuality    = 60
	DefaultMaxWidth   = 1280
	DefaultMaxHeight  = 800
	DefaultMaxViewers = 5
)

// Options configure a Hub.
type Options struct {
	// FPS caps the frames per second of a screencast (1..30).
	FPS int
	// Quality is the JPEG quality of frames (10..95).
	Quality int
	// MaxWidth and MaxHeight bound the size of frames, in pixels.
	MaxWidth, MaxHeight int
	// MaxViewers bounds the viewers of one session.
	MaxViewers int
	// Mask hides secret values in tab titles and addresses. Nil leaves them.
	Mask func(string) string
	// Logger receives diagnostics; never frames or typed text.
	Logger *slog.Logger
}

// Hub runs the screencasts and viewers of every session.
type Hub struct {
	o   Options
	src Source
	log *slog.Logger
	wg  sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	streams  map[streamKey]*stream
	sessions map[string]*sessState
}

// sessState is what the hub keeps per watched session.
type sessState struct {
	viewers map[*viewer]struct{}
	ctl     *viewer // the viewer that holds control, or nil
	pauseID string  // the pause ctl took control under
	held    *held   // what ctl holds down
	stop    context.CancelFunc
	tabs    []TabInfo
	// inMu serialises the input sent for the session with the release of what it held.
	inMu sync.Mutex
}

// New returns a hub.
func New(src Source, o Options) *Hub {
	if o.FPS <= 0 {
		o.FPS = DefaultFPS
	}
	o.FPS = min(o.FPS, 30)
	if o.Quality <= 0 {
		o.Quality = DefaultQuality
	}
	if o.MaxWidth <= 0 {
		o.MaxWidth = DefaultMaxWidth
	}
	if o.MaxHeight <= 0 {
		o.MaxHeight = DefaultMaxHeight
	}
	if o.MaxViewers <= 0 {
		o.MaxViewers = DefaultMaxViewers
	}
	if o.Mask == nil {
		o.Mask = func(s string) string { return s }
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Hub{o: o, src: src, log: o.Logger, streams: map[streamKey]*stream{}, sessions: map[string]*sessState{}}
}

// Error codes sent to viewers.
const (
	CodeNotController = "NOT_CONTROLLER"
	CodeNotPaused     = "NOT_PAUSED"
	CodeUnavailable   = "LIVE_UNAVAILABLE"
	CodeTooMany       = "LIVE_TOO_MANY_VIEWERS"
	CodeBadMessage    = "BAD_MESSAGE"
	CodeInputFailed   = "INPUT_FAILED"
)

// Liveness of viewers: the hub pings every viewer every pingEvery, and drops one from which
// nothing (not even a pong or a heartbeat) arrived for idleTimeout, freeing its slot, its
// control and its screencast.
var (
	pingEvery   = 15 * time.Second
	idleTimeout = 45 * time.Second
)

// maxMessage bounds one message from a viewer: a paste of MaxInsertBytes as JSON, where a
// control character takes six bytes (\u0001), plus room for the rest of the message.
const maxMessage = 6*MaxInsertBytes + 64<<10

// viewer is one WebSocket watching one tab.
type viewer struct {
	id      string
	conn    *wsock.Conn
	session string
	st      *stream // set by join, under the hub lock
	notify  chan struct{}
	ctrl    chan []byte
	done    chan struct{}
	ctx     context.Context // ends with the viewer
	cancel  context.CancelFunc
	endOnce sync.Once
}

func newViewerID() string {
	var b [5]byte
	_, _ = rand.Read(b[:])
	return "v_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
}

// wake tells the viewer's writer a new frame is there.
func (v *viewer) wake() {
	select {
	case v.notify <- struct{}{}:
	default:
	}
}

// send queues a text message. A viewer whose queue is full does not read and is dropped.
func (v *viewer) send(m any) {
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	select {
	case <-v.done:
	case v.ctrl <- b:
	default:
		v.end()
	}
}

func (v *viewer) end() {
	v.endOnce.Do(func() {
		close(v.done)
		v.cancel()
		v.conn.Close()
	})
}

// track runs fn in a goroutine the hub waits for on Close; once the hub is closing it does not
// run fn and reports false.
func (h *Hub) track(fn func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		fn()
	}()
	return true
}

// writeLoop sends the viewer its text messages, then the latest frame whenever there is a new
// one. Text messages go first and are never dropped for frames.
func (v *viewer) writeLoop() {
	var sent uint32
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		select {
		case <-v.done:
			return
		case <-ping.C:
			if v.conn.WritePing(nil) != nil {
				v.end()
				return
			}
			continue
		case b := <-v.ctrl:
			if v.conn.WriteMessage(wsock.Text, b) != nil {
				v.end()
				return
			}
			continue
		default:
		}
		select {
		case <-v.done:
			return
		case <-ping.C:
			if v.conn.WritePing(nil) != nil {
				v.end()
				return
			}
		case b := <-v.ctrl:
			if v.conn.WriteMessage(wsock.Text, b) != nil {
				v.end()
				return
			}
		case <-v.notify:
			v.st.mu.Lock()
			f := v.st.latest
			v.st.mu.Unlock()
			if f == nil || f.seq == sent {
				continue
			}
			if v.conn.WriteMessage(wsock.Binary, f.msg) != nil {
				v.end()
				return
			}
			sent = f.seq
		}
	}
}

// Serve runs one viewer of a session's tab ("" means the active tab) on an accepted WebSocket,
// until the viewer leaves, the tab or session ends, or the hub closes. The caller has checked
// that the request comes from the person at the dashboard.
func (h *Hub) Serve(ctx context.Context, conn *wsock.Conn, sessionID, tab string) {
	conn.SetReadLimit(maxMessage)
	conn.SetIdleTimeout(idleTimeout)
	v := &viewer{id: newViewerID(), conn: conn, session: sessionID, notify: make(chan struct{}, 1),
		ctrl: make(chan []byte, 64), done: make(chan struct{})}
	v.ctx, v.cancel = context.WithCancel(context.Background())
	refuse := func(code, msg string) {
		b, _ := json.Marshal(errorMsg{T: "error", Code: code, Message: msg})
		_ = conn.WriteMessage(wsock.Text, b)
		_ = conn.WriteClose(wsock.ClosePolicy, code)
		conn.Close()
		v.cancel()
	}
	cs, tabID, err := h.src.Tab(sessionID, tab)
	if err != nil {
		refuse(CodeUnavailable, err.Error())
		return
	}
	st, err := h.join(ctx, v, cs, tabID)
	if err != nil {
		code := CodeUnavailable
		if errors.Is(err, errTooMany) {
			code = CodeTooMany
		}
		refuse(code, err.Error())
		return
	}
	defer h.leave(v)
	defer v.end()
	if !h.track(v.writeLoop) {
		return
	}
	stop := context.AfterFunc(ctx, v.end)
	defer stop()
	h.sendStatus(v)
	h.mu.Lock()
	tabs := h.sessions[sessionID].tabs
	h.mu.Unlock()
	if tabs != nil {
		v.send(tabsMsg{T: "tabs", Tabs: tabs})
	}
	v.wake()
	h.track(func() { st.capture(true) })
	h.readLoop(v)
}

var errTooMany = errors.New("too many viewers")

// join adds v to its session and to the stream of its tab, starting both as needed.
func (h *Hub) join(ctx context.Context, v *viewer, cs *cdp.Session, tab string) (*stream, error) {
	pauseCh, done, ok := h.src.Changed(v.session)
	if !ok {
		return nil, action.New(session.CodeNotFound, "there is no session "+v.session, "")
	}
	key := streamKey{v.session, tab}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, errors.New("the live view is stopping")
	}
	ss := h.sessions[v.session]
	if ss != nil && len(ss.viewers) >= h.o.MaxViewers {
		h.mu.Unlock()
		return nil, fmt.Errorf("%w: session %s already has %d viewers", errTooMany, v.session, h.o.MaxViewers)
	}
	if ss == nil {
		wctx, cancel := context.WithCancel(context.Background())
		ss = &sessState{viewers: map[*viewer]struct{}{}, stop: cancel}
		h.sessions[v.session] = ss
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.watchSession(wctx, v.session, pauseCh, done)
		}()
	}
	ss.viewers[v] = struct{}{}
	st := h.streams[key]
	if st != nil && st.cs != cs {
		// The tab was attached anew (a crash or a swap): the old stream is dead.
		delete(h.streams, key)
		go h.endStreamViewers(st, "the tab changed")
		st = nil
	}
	fresh := st == nil
	if fresh {
		st = newStream(h, key, cs)
		h.streams[key] = st
	}
	v.st = st
	st.mu.Lock()
	st.viewers[v] = struct{}{}
	if st.stopping != nil {
		st.stopping.Stop()
		st.stopping = nil
	}
	st.mu.Unlock()
	h.mu.Unlock()
	if fresh {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := st.start(sctx)
		cancel()
		if err != nil {
			h.mu.Lock()
			if h.streams[key] == st {
				delete(h.streams, key)
			}
			delete(ss.viewers, v)
			h.mu.Unlock()
			h.dropSessionIfIdle(v.session)
			st.stop()
			return nil, fmt.Errorf("the browser refused the screencast: %v", err)
		}
	}
	h.log.Debug("live viewer joined", "session", v.session, "tab", tab, "viewer", v.id)
	h.broadcastStatus(v.session)
	return st, nil
}

// stopDelay is how long a screencast outlives its last viewer (a reload of the page reuses it).
const stopDelay = time.Second

// leave removes v: its control ends (releasing what it held), and its stream stops a moment
// later when nobody else watches.
func (h *Hub) leave(v *viewer) {
	h.releaseControl(v, "the viewer left", true)
	h.mu.Lock()
	if ss := h.sessions[v.session]; ss != nil {
		delete(ss.viewers, v)
	}
	st := v.st
	if st != nil {
		st.mu.Lock()
		delete(st.viewers, v)
		if len(st.viewers) == 0 && st.stopping == nil {
			st.stopping = time.AfterFunc(stopDelay, func() { h.stopIfIdle(st) })
		}
		st.mu.Unlock()
	}
	h.mu.Unlock()
	h.dropSessionIfIdle(v.session)
	h.broadcastStatus(v.session)
	h.log.Debug("live viewer left", "session", v.session, "viewer", v.id)
}

func (h *Hub) stopIfIdle(st *stream) {
	h.mu.Lock()
	st.mu.Lock()
	idle := len(st.viewers) == 0
	st.mu.Unlock()
	if idle && h.streams[st.key] == st {
		delete(h.streams, st.key)
	}
	h.mu.Unlock()
	if idle {
		st.stop()
	}
}

func (h *Hub) dropSessionIfIdle(id string) {
	h.mu.Lock()
	ss := h.sessions[id]
	if ss != nil && len(ss.viewers) == 0 {
		delete(h.sessions, id)
		ss.stop()
	}
	h.mu.Unlock()
}

// endStream ends a stream whose tab went away; its viewers are closed (they reconnect to the
// session's active tab).
func (h *Hub) endStream(st *stream, why string) {
	h.mu.Lock()
	if h.streams[st.key] == st {
		delete(h.streams, st.key)
	}
	h.mu.Unlock()
	h.endStreamViewers(st, why)
}

func (h *Hub) endStreamViewers(st *stream, why string) {
	st.mu.Lock()
	vs := make([]*viewer, 0, len(st.viewers))
	for v := range st.viewers {
		vs = append(vs, v)
	}
	st.mu.Unlock()
	for _, v := range vs {
		v.send(errorMsg{T: "error", Code: CodeUnavailable, Message: why})
		closeSoon(v, wsock.CloseGoingAway, why)
	}
	st.stop()
}

// closeSoon lets the viewer's writer send what is queued, then closes the socket.
func closeSoon(v *viewer, code int, why string) {
	go func() {
		select {
		case <-v.done:
			return
		case <-time.After(200 * time.Millisecond):
		}
		_ = v.conn.WriteClose(code, why)
		v.end()
	}()
}

// watchSession follows a session's pauses while it has viewers: control ends when the session
// is resumed, every viewer hears of each change, and the tab list is kept current.
func (h *Hub) watchSession(ctx context.Context, id string, pauseCh, done <-chan struct{}) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	h.refreshTabs(id)
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			h.mu.Lock()
			var vs []*viewer
			if ss := h.sessions[id]; ss != nil {
				for v := range ss.viewers {
					vs = append(vs, v)
				}
			}
			h.mu.Unlock()
			for _, v := range vs {
				v.send(errorMsg{T: "error", Code: CodeUnavailable, Message: "the session ended"})
				closeSoon(v, wsock.CloseNormal, "session ended")
			}
			return
		case <-pauseCh:
			var ok bool
			if pauseCh, _, ok = h.src.Changed(id); !ok {
				pauseCh = nil
			}
			h.checkControl(id)
			h.broadcastStatus(id)
		case <-tick.C:
			h.refreshTabs(id)
		}
	}
}

// checkControl ends control of a session whose controller's pause ended (resumed, or replaced
// by another pause).
func (h *Hub) checkControl(id string) {
	p, paused := h.src.Paused(id)
	h.mu.Lock()
	var ctl *viewer
	if ss := h.sessions[id]; ss != nil && ss.ctl != nil && (!paused || p.ID != ss.pauseID) {
		ctl = ss.ctl
	}
	h.mu.Unlock()
	if ctl != nil {
		h.releaseControl(ctl, "the pause it was taken under ended", false)
	}
}

func (h *Hub) refreshTabs(id string) {
	list, err := h.src.Tabs(id)
	if err != nil {
		return
	}
	for i := range list {
		list[i].URL = h.o.Mask(list[i].URL)
		list[i].Title = h.o.Mask(list[i].Title)
	}
	h.mu.Lock()
	ss := h.sessions[id]
	if ss == nil || tabsEqual(ss.tabs, list) {
		h.mu.Unlock()
		return
	}
	ss.tabs = list
	vs := make([]*viewer, 0, len(ss.viewers))
	for v := range ss.viewers {
		vs = append(vs, v)
	}
	h.mu.Unlock()
	for _, v := range vs {
		v.send(tabsMsg{T: "tabs", Tabs: list})
	}
}

func tabsEqual(a, b []TabInfo) bool {
	if len(a) != len(b) || a == nil {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sendStatus tells one viewer the state of its session.
func (h *Hub) sendStatus(v *viewer) {
	p, paused := h.src.Paused(v.session)
	h.mu.Lock()
	m := statusMsg{T: "status", You: v.id, Tab: v.st.key.tab}
	if ss := h.sessions[v.session]; ss != nil {
		m.Viewers = len(ss.viewers)
		// Control counts only under the pause it was taken under.
		switch {
		case ss.ctl == nil || !paused || p.ID != ss.pauseID:
		case ss.ctl == v:
			m.Control = "you"
		default:
			m.Control = "other"
		}
	}
	h.mu.Unlock()
	if paused {
		m.Paused = p
	}
	v.st.mu.Lock()
	m.Hidden = v.st.hidden
	v.st.mu.Unlock()
	v.send(m)
}

func (h *Hub) broadcastStatus(id string) {
	h.mu.Lock()
	var vs []*viewer
	if ss := h.sessions[id]; ss != nil {
		for v := range ss.viewers {
			if v.st != nil {
				vs = append(vs, v)
			}
		}
	}
	h.mu.Unlock()
	for _, v := range vs {
		h.sendStatus(v)
	}
}

// inputTimeout bounds one relayed input event.
const inputTimeout = 5 * time.Second

// readLoop handles what the viewer sends until it leaves.
func (h *Hub) readLoop(v *viewer) {
	for {
		typ, b, err := v.conn.ReadMessage()
		if err != nil {
			return
		}
		if typ != wsock.Text {
			continue
		}
		var m inMsg
		if json.Unmarshal(b, &m) != nil {
			v.send(errorMsg{T: "error", Code: CodeBadMessage, Message: "messages are JSON objects"})
			continue
		}
		clear(b)
		h.handle(v, m)
		m.Text = ""
	}
}

func (h *Hub) handle(v *viewer, m inMsg) {
	ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
	defer cancel()
	switch m.T {
	case "control":
		switch m.Action {
		case "take":
			if err := h.takeControl(ctx, v); err != nil {
				v.send(errorMsg{T: "error", Code: string(action.CodeOf(err)), Message: err.Error()})
			}
		case "release":
			h.releaseControl(v, "released", true)
		case "handback":
			pid, had := h.releaseControl(v, "handed back", false)
			if _, err := h.src.Handback(ctx, v.session); err != nil {
				if had {
					h.src.Release(v.session, pid)
				}
				v.send(errorMsg{T: "error", Code: string(action.CodeOf(err)), Message: err.Error()})
			}
		default:
			v.send(errorMsg{T: "error", Code: CodeBadMessage, Message: "control takes take, release or handback"})
		}
	case "mouse":
		h.withControl(v, func(hd *held) error {
			meta, have := v.st.metaFor(m.Seq)
			if !have {
				return nil // nothing drawn yet: there is nowhere to point
			}
			return dispatchMouse(ctx, hd, meta, m)
		})
	case "key":
		h.withControl(v, func(hd *held) error { return dispatchKey(ctx, hd, m) })
	case "text":
		h.withControl(v, func(hd *held) error { return insertText(ctx, hd.cs, m.Text) })
	case "nav":
		h.withControl(v, func(hd *held) error { return navigate(ctx, hd.cs, m.Action) })
	case "blur":
		// The dashboard lost focus: what is held down would never see its release.
		h.withControl(v, func(hd *held) error {
			hd.release(ctx)
			return nil
		})
	case "hb":
	default:
		v.send(errorMsg{T: "error", Code: CodeBadMessage, Message: "unknown message " + fmt.Sprintf("%q", m.T)})
	}
}

// takeControl gives v control of its session (Source.Take pauses it first when nobody has). A
// viewer that held control before loses it (one person, perhaps in another window); what it
// held is released, and the pause stays held for the person.
func (h *Hub) takeControl(ctx context.Context, v *viewer) error {
	p, err := h.src.Take(ctx, v.session)
	if err != nil {
		return err
	}
	h.mu.Lock()
	ss := h.sessions[v.session]
	if ss == nil {
		h.mu.Unlock()
		h.src.Release(v.session, p.ID)
		return action.New(session.CodeNotFound, "the session is no longer watched", "")
	}
	prev, prevHeld := ss.ctl, ss.held
	if prev == v && ss.pauseID == p.ID {
		h.mu.Unlock()
		h.broadcastStatus(v.session)
		return nil
	}
	ss.ctl, ss.pauseID, ss.held = v, p.ID, newHeld(v.st.cs)
	h.mu.Unlock()
	if prev != nil {
		ss.inMu.Lock()
		rctx, cancel := context.WithTimeout(context.Background(), inputTimeout)
		prevHeld.release(rctx)
		cancel()
		ss.inMu.Unlock()
	}
	h.log.Info("a person took control of a session in the live view", "session", v.session, "viewer", v.id, "pause", p.ID)
	// The pause may have ended while control was being set up.
	h.checkControl(v.session)
	h.broadcastStatus(v.session)
	return nil
}

// releaseControl ends v's control, if it has it, releasing every key and button it held. tell
// reports the release to the source (the person let go of a pause that goes on). It returns
// the pause v had control under.
func (h *Hub) releaseControl(v *viewer, why string, tell bool) (pauseID string, had bool) {
	h.mu.Lock()
	ss := h.sessions[v.session]
	if ss == nil || ss.ctl != v {
		h.mu.Unlock()
		return "", false
	}
	hd, pid := ss.held, ss.pauseID
	ss.ctl, ss.held, ss.pauseID = nil, nil, ""
	h.mu.Unlock()
	ss.inMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), inputTimeout)
	hd.release(ctx)
	cancel()
	ss.inMu.Unlock()
	if tell {
		h.src.Release(v.session, pid)
	}
	h.log.Info("control of a session in the live view ended", "session", v.session, "viewer", v.id, "why", why)
	h.broadcastStatus(v.session)
	return pid, true
}

// withControl runs fn with what v holds, when v may send input now: it holds control, and the
// pause it took control under is the session's pause. It refuses (telling v) otherwise. fn
// runs under the session's input lock, so control cannot end, and no resume can be acted on,
// while the input is sent; the lock is released however fn returns.
func (h *Hub) withControl(v *viewer, fn func(hd *held) error) {
	h.mu.Lock()
	ss := h.sessions[v.session]
	h.mu.Unlock()
	if ss == nil {
		return
	}
	err := func() error {
		ss.inMu.Lock()
		defer ss.inMu.Unlock()
		p, paused := h.src.Paused(v.session)
		h.mu.Lock()
		hd, pid := ss.held, ss.pauseID
		mine := ss.ctl == v && hd != nil
		h.mu.Unlock()
		switch {
		case !paused:
			v.send(errorMsg{T: "error", Code: CodeNotPaused, Message: "the session is not paused for you: take over first"})
			return nil
		case !mine:
			v.send(errorMsg{T: "error", Code: CodeNotController, Message: "take control first; input is accepted only from the viewer in control"})
			return nil
		case p.ID != pid:
			v.send(errorMsg{T: "error", Code: CodeNotPaused, Message: "the pause you took control under ended: take control again"})
			return nil
		}
		return fn(hd)
	}()
	if err != nil {
		code := CodeInputFailed
		if errors.Is(err, errBadInput) {
			code = CodeBadMessage
		}
		v.send(errorMsg{T: "error", Code: code, Message: "the input was not delivered"})
	}
}

// Viewers returns the number of viewers of a session.
func (h *Hub) Viewers(sessionID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ss := h.sessions[sessionID]; ss != nil {
		return len(ss.viewers)
	}
	return 0
}

// LatestFrame returns the JPEG of the latest frame of a session's tab when one is being
// streamed and is at most maxAge old (for the dashboard's session list).
func (h *Hub) LatestFrame(sessionID, tab string, maxAge time.Duration) ([]byte, bool) {
	h.mu.Lock()
	st := h.streams[streamKey{sessionID, tab}]
	h.mu.Unlock()
	if st == nil {
		return nil, false
	}
	st.mu.Lock()
	f := st.latest
	st.mu.Unlock()
	if f == nil || time.Since(f.at) > maxAge {
		return nil, false
	}
	_, _, jpeg, ok := DecodeFrame(f.msg)
	return jpeg, ok
}

// Close ends every viewer and screencast, and waits for the hub's goroutines.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	var vs []*viewer
	var sts []*stream
	for _, ss := range h.sessions {
		for v := range ss.viewers {
			vs = append(vs, v)
		}
	}
	for _, st := range h.streams {
		sts = append(sts, st)
	}
	h.mu.Unlock()
	for _, v := range vs {
		_ = v.conn.WriteClose(wsock.CloseGoingAway, "the service is stopping")
		v.end()
	}
	for _, st := range sts {
		st.stop()
	}
	h.wg.Wait()
}
