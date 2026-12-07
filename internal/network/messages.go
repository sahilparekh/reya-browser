package network

import (
	"encoding/base64"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// msgRing holds one socket's messages, oldest first, within the per-socket
// cap.
type msgRing struct {
	q       []Message
	head    int
	bytes   int64
	nextSeq uint64
	// sampling of network.ws / network.sse events: at most wsEventsPerSecond
	window time.Time
	inWin  int
}

const wsEventsPerSecond = 50

func (m *msgRing) len() int { return len(m.q) - m.head }

func (m *msgRing) popOldest() int64 {
	if m.len() == 0 {
		return 0
	}
	sz := int64(len(m.q[m.head].Data))
	m.q[m.head] = Message{}
	m.head++
	m.bytes -= sz
	if m.head > 256 && m.head*2 > len(m.q) {
		m.q = append([]Message(nil), m.q[m.head:]...)
		m.head = 0
	}
	return sz
}

// appendMessageLocked stores msg for entry e, evicting old messages past the
// caps. It reports whether an event should be published (sampling).
func (r *Recorder) appendMessageLocked(e *Entry, msg Message) bool {
	m := r.msgs[e.ID]
	if m == nil {
		m = &msgRing{}
		r.msgs[e.ID] = m
	}
	m.nextSeq++
	msg.Seq = m.nextSeq
	m.q = append(m.q, msg)
	sz := int64(len(msg.Data))
	m.bytes += sz
	r.msgBytes += sz
	dropped := 0
	for m.len() > r.lim.WSFrames {
		r.msgBytes -= m.popOldest()
		dropped++
	}
	for r.msgBytes > r.lim.WSTotalBytes {
		victim := m
		if m.len() <= 1 {
			victim = nil
			for _, o := range r.msgs {
				if o.len() > 0 && o != m {
					victim = o
					break
				}
			}
			if victim == nil {
				break
			}
		}
		r.msgBytes -= victim.popOldest()
		dropped++
		if victim != m {
			for _, x := range r.entries[r.head:] {
				if r.msgs[x.ID] == victim && x.WS != nil {
					x.WS.Dropped++
					break
				}
			}
		}
	}
	if dropped > 0 {
		if e.WS != nil {
			e.WS.Dropped += dropped
		}
		r.st.messagesDropped += uint64(dropped)
		r.drops.messages += uint64(dropped)
		r.flushDropsLocked(false)
	}
	now := msg.TS
	if now.Sub(m.window) >= time.Second {
		m.window, m.inWin = now, 0
	}
	m.inWin++
	return m.inWin <= wsEventsPerSecond
}

type wsCreated struct {
	RequestID string       `json:"requestId"`
	URL       string       `json:"url"`
	Initiator cdpInitiator `json:"initiator"`
}

func (r *Recorder) onWSCreated(ts *targetState, ev cdp.Event) {
	var p wsCreated
	if !decode(ev, &p) || p.RequestID == "" {
		return
	}
	here := ts.here() // asked before the lock is taken
	if f := r.cfg.OnRequest; f != nil {
		defer f(RequestSeen{Tab: ts.tab, From: here, URL: p.URL}) // runs after the unlock below
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.flights[p.RequestID] != nil {
		return
	}
	e := r.newEntryLocked(ts.st.Load())
	e.CDPRequestID = p.RequestID
	e.Tab, e.Target = ts.tab, ts.typ
	e.Method, e.Type = "GET", "websocket"
	e.Start = r.now()
	var n int
	e.URL, n = r.redURL(p.URL, &e.Clipped)
	e.Redactions += n
	e.Initiator = r.initiatorLocked(p.Initiator)
	e.WS = &WSInfo{}
	e.RespBody = &BodyRef{State: BodyEmpty}
	// A WebSocket ends with the document that opened it: all that is sent over it is that
	// document's, whenever it is told.
	fl := &flight{id: p.RequestID, hops: []*Entry{e}, targets: map[target.SessionID]bool{ts.t.ID(): true}, dest: destOf(p.URL), author: here}
	r.flights[p.RequestID] = fl
	r.touchLocked(e)
	r.st.byType[e.Type]++
	r.st.sockets++
	r.publishLocked("network.request", ts, e.Tab, map[string]any{"id": e.ID, "method": e.Method, "url": e.URL, "type": e.Type, "tab": e.Tab})
}

func (r *Recorder) wsEntryLocked(id string) *Entry {
	fl := r.flights[id]
	if r.closed || fl == nil {
		return nil
	}
	return fl.last()
}

func (r *Recorder) onWSHandshakeRequest(ts *targetState, ev cdp.Event) {
	var p struct {
		RequestID string  `json:"requestId"`
		Timestamp float64 `json:"timestamp"`
		WallTime  float64 `json:"wallTime"`
		Request   struct {
			Headers jsonv2.Value `json:"headers"`
		} `json:"request"`
	}
	if !decode(ev, &p) {
		return
	}
	rawHs := parseHeaders(p.Request.Headers)
	var seen *RequestSeen
	var here []string
	if f := r.cfg.OnRequest; f != nil {
		here = ts.here() // asked before the lock is taken
		defer func() {   // runs after the unlock below
			if seen != nil {
				f(*seen)
			}
		}()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.wsEntryLocked(p.RequestID)
	if e == nil || e.Type != "websocket" {
		return
	}
	if r.cfg.OnRequest != nil {
		fl := r.flights[p.RequestID]
		seen = &RequestSeen{Tab: ts.tab, From: fl.sender(here), URL: fl.dest, Headers: rawHs}
	}
	e.T0 = p.Timestamp
	e.Start = wallTime(p.WallTime, e.Start)
	hs, n := r.redactHeaders(rawHs, &e.Clipped)
	e.ReqHeaders = hs
	e.Redactions += n
	r.touchLocked(e)
}

func (r *Recorder) onWSHandshakeResponse(ts *targetState, ev cdp.Event) {
	var p struct {
		RequestID string  `json:"requestId"`
		Timestamp float64 `json:"timestamp"`
		Response  struct {
			Status     float64      `json:"status"`
			StatusText string       `json:"statusText"`
			Headers    jsonv2.Value `json:"headers"`
		} `json:"response"`
	}
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.wsEntryLocked(p.RequestID)
	if e == nil || e.Type != "websocket" {
		return
	}
	e.Status = int(p.Response.Status)
	e.StatusText = r.redText(p.Response.StatusText, 256)
	hs, n := r.redactHeaders(parseHeaders(p.Response.Headers), &e.Clipped)
	e.RespHeaders = hs
	e.Redactions += n
	e.WS.Open = e.Status == 101
	r.touchLocked(e)
	r.publishLocked("network.response", ts, e.Tab, map[string]any{"id": e.ID, "status": e.Status, "mime": ""})
}

func (r *Recorder) onWSFrame(ts *targetState, ev cdp.Event, dir string) {
	var p struct {
		RequestID string  `json:"requestId"`
		Timestamp float64 `json:"timestamp"`
		Response  struct {
			Opcode      float64 `json:"opcode"`
			PayloadData string  `json:"payloadData"`
		} `json:"response"`
	}
	if !decode(ev, &p) {
		return
	}
	msg := Message{TS: r.now(), Dir: dir, Op: int(p.Response.Opcode)}
	data := p.Response.PayloadData
	n := 0
	var sent []byte // what a message sent carried, for OnRequest
	if dir == "send" && msg.Op != 2 {
		sent = []byte(data)
	}
	if msg.Op == 2 {
		msg.Len = base64.StdEncoding.DecodedLen(len(data))
		if raw, err := base64.StdEncoding.DecodeString(data); err == nil {
			if dir == "send" {
				sent = raw
			}
			msg.Len = len(raw)
			var masked []byte
			masked, n = r.red.Body("application/octet-stream", "", raw)
			if n > 0 {
				data = base64.StdEncoding.EncodeToString(masked)
			}
		}
	} else {
		msg.Len = len(data)
	}
	if msg.Op == 1 {
		if looksJSON([]byte(data)) {
			b, k := r.red.Body("application/json", "", []byte(data))
			data, n = string(b), k
		} else {
			data, n = r.red.Text(data)
		}
	}
	if len(data) > r.lim.WSFrameBytes {
		data, msg.Truncated = truncateUTF8(data, r.lim.WSFrameBytes), true
	}
	msg.Data = data
	var seen *RequestSeen
	var here []string
	if f := r.cfg.OnRequest; f != nil && dir == "send" {
		here = ts.here() // asked before the lock is taken
		defer func() {   // runs after the unlock below
			if seen != nil {
				f(*seen)
			}
		}()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.wsEntryLocked(p.RequestID)
	if e == nil || e.WS == nil {
		return
	}
	if r.cfg.OnRequest != nil && dir == "send" {
		fl := r.flights[p.RequestID]
		seen = &RequestSeen{Tab: ts.tab, From: fl.sender(here), URL: fl.dest, Body: sent}
	}
	if dir == "send" {
		e.WS.Sent++
		r.st.framesSent++
	} else {
		e.WS.Received++
		r.st.framesRecv++
	}
	e.Redactions += n
	publish := r.appendMessageLocked(e, msg)
	// The counters are part of the entry: followers see the change.
	r.touchLocked(e)
	if publish {
		r.publishLocked("network.ws", ts, e.Tab, map[string]any{"id": e.ID, "dir": dir, "opcode": msg.Op, "len": msg.Len})
	}
}

func (r *Recorder) onWSFrameError(ts *targetState, ev cdp.Event) {
	var p struct {
		RequestID    string `json:"requestId"`
		ErrorMessage string `json:"errorMessage"`
	}
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.wsEntryLocked(p.RequestID); e != nil && e.WS != nil {
		e.WS.Error, _ = r.red.Text(p.ErrorMessage)
		r.touchLocked(e)
	}
}

func (r *Recorder) onWSClosed(ts *targetState, ev cdp.Event) {
	var p struct {
		RequestID string  `json:"requestId"`
		Timestamp float64 `json:"timestamp"`
	}
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fl := r.flights[p.RequestID]
	if r.closed || fl == nil {
		return
	}
	e := fl.last()
	if e.WS == nil {
		return
	}
	e.WS.Open = false
	e.State = StateDone
	if p.Timestamp > 0 && e.T0 > 0 {
		e.End = p.Timestamp
	}
	r.touchLocked(e)
	r.finishFlightLocked(fl)
	r.publishLocked("network.finished", ts, e.Tab, map[string]any{"id": e.ID, "size": 0, "ms": int64(e.DurationMS())})
}

func (r *Recorder) onEventSource(ts *targetState, ev cdp.Event) {
	var p struct {
		RequestID string `json:"requestId"`
		EventName string `json:"eventName"`
		EventID   string `json:"eventId"`
		Data      string `json:"data"`
	}
	if !decode(ev, &p) {
		return
	}
	data, n := r.red.Text(p.Data)
	if looksJSON([]byte(p.Data)) {
		b, k := r.red.Body("application/json", "", []byte(p.Data))
		data, n = string(b), k
	}
	ev1, k1 := r.red.Text(p.EventName)
	ev2, k2 := r.red.Text(p.EventID)
	n += k1 + k2
	msg := Message{TS: r.now(), Dir: "recv", Len: len(p.Data), Event: truncateUTF8(ev1, 256), EventID: truncateUTF8(ev2, 256)}
	if len(data) > r.lim.WSFrameBytes {
		data, msg.Truncated = truncateUTF8(data, r.lim.WSFrameBytes), true
	}
	msg.Data = data
	r.mu.Lock()
	defer r.mu.Unlock()
	fl := r.flightLocked(p.RequestID)
	if r.closed || fl == nil {
		return
	}
	e := fl.last()
	if e.WS == nil {
		e.WS = &WSInfo{Open: e.State == StatePending}
		r.touchLocked(e)
	}
	e.WS.Received++
	e.Redactions += n
	publish := r.appendMessageLocked(e, msg)
	r.touchLocked(e)
	if publish {
		r.publishLocked("network.sse", ts, e.Tab, map[string]any{"id": e.ID, "event": msg.Event})
	}
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// Messages returns up to limit WebSocket frames or EventSource messages of
// entry id with Seq > after, oldest first, the cursor for the next call,
// and how many messages of this socket were dropped from retention.
func (r *Recorder) Messages(id string, after uint64, limit int) ([]Message, uint64, int, error) {
	if limit <= 0 {
		limit = 200
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.byID[id]
	if e == nil || r.hiddenLocked(e) {
		return nil, after, 0, r.missingLocked(id, e)
	}
	dropped := 0
	if e.WS != nil {
		dropped = e.WS.Dropped
	}
	m := r.msgs[id]
	if m == nil {
		return []Message{}, after, dropped, nil
	}
	out := make([]Message, 0, min(limit, m.len()))
	next := after
	for _, msg := range m.q[m.head:] {
		if msg.Seq <= after {
			continue
		}
		if len(out) == limit {
			break
		}
		msg.Data = renderMask(r.masker, msg.Data)
		msg.Event = renderMask(r.masker, msg.Event)
		msg.EventID = renderMask(r.masker, msg.EventID)
		out = append(out, msg)
		next = msg.Seq
	}
	return out, next, dropped, nil
}
