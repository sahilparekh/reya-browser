package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// replayPage is how many events one catch-up read returns.
const replayPage = 500

// queryEvents serves GET /v1/events?session=…: the event stream of one session.
func (s *Server) queryEvents(w http.ResponseWriter, r *http.Request, c *apiClient) {
	s.stream(w, r, c, r.URL.Query().Get("session"))
}

// sessionEvents serves GET /v1/sessions/{id}/events.
func (s *Server) sessionEvents(w http.ResponseWriter, r *http.Request, c *apiClient) {
	s.stream(w, r, c, r.PathValue("id"))
}

// stream sends a session's events as Server-Sent Events: each event's envelope as data, its seq
// as the event id. A client that reconnects with Last-Event-ID (or since=) gets what it missed
// that is still kept, then live events. Without a cursor the stream starts with the next event.
// Lost events are reported by a "gap" event; the stream ends with an "end" event when the
// session closes or the service stops.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, c *apiClient, ref string) {
	if s.o.Events == nil || s.o.Sessions == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "event streams are not available in this service", "Use the events tool."))
		return
	}
	// The stream carries what the events tool reads: a caller the tool is turned off for (the
	// service's tool filter, or an API key's tool list) does not get it this way either.
	if d := s.dispatcher(principalOf(r)); d != nil && !d.Enabled("events") {
		s.write(w, r, d.Disabled("events"))
		return
	}
	if ref == "" {
		s.write(w, r, fail(tools.CodeInvalidParams, "name the session", "Pass ?session=<name or id>."))
		return
	}
	q := r.URL.Query()
	cursor, live := uint64(0), true
	for _, v := range []string{q.Get("since"), r.Header.Get("Last-Event-ID")} {
		if v == "" {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			s.write(w, r, fail(tools.CodeInvalidParams, "since and Last-Event-ID must be event numbers", ""))
			return
		}
		cursor, live = n, false
	}
	var types []string
	for _, t := range strings.Split(q.Get("types"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			types = append(types, t)
		}
	}
	info, ok := s.findSession(c.caller, ref)
	if !ok && s.o.Cluster != nil && s.o.Cluster.Remote(c.caller, ref) {
		s.remoteStream(w, r, c, ref, types)
		return
	}
	if !ok {
		s.write(w, r, fail(session.CodeNotFound, "there is no session "+quote(ref), "List the sessions with GET /v1/sessions."))
		return
	}
	if reason := s.unreadable(c, info.ID); reason == endLeased {
		s.write(w, r, fail(session.CodeLeased, "session "+quote(info.Name)+" is leased to another agent", "Stream only your own sessions."))
		return
	}
	if !s.openStream() {
		s.write(w, r, fail(CodeBusy, "too many event streams are open", "Close a stream you no longer read."))
		return
	}
	defer s.closeStream()

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	st := &sseStream{s: s, r: r, c: c, info: info, w: w, rc: rc,
		// The operator also gets what was captured under a private pause.
		f: events.Filter{Session: info.ID, Tab: q.Get("tab"), Types: types, Private: c.caller.Human},
		// Events from before the service learned a value are read too, so that a lease change
		// among them is still acted on; sendEvent keeps them from an agent.
		all: events.Filter{Session: info.ID, Private: c.caller.Human, Stale: true}}
	if p := principalOf(r); p.kind == credKey && s.o.Keys != nil {
		// The stream lasts only as long as the key it was opened with: revoked, expired or
		// rotated, it ends (the watch is taken before the check, so no change slips between).
		st.keyID, st.keyGen, st.keyGone = p.key.ID, p.key.Generation, s.keyWatch(p.key.ID)
		if !s.o.Keys.Valid(st.keyID, st.keyGen) {
			s.write(w, r, unauthorized())
			return
		}
		// A key has its share of the streams; keys together leave some for this machine.
		per := p.key.Restrict.MaxStreams
		if per <= 0 {
			per = keyShare(s.o.MaxStreams)
		}
		if ok, why := s.auth.quota.takeStream(p, per, s.o.MaxStreams); !ok {
			s.write(w, r, fail(CodeBusy, why, "Close a stream you no longer read."))
			return
		}
		defer s.auth.quota.releaseStream(p)
	}
	// The first subscription is taken before the stream opens: a client that has seen the
	// stream open gets every event published after that, from the first.
	sub := s.o.Events.Subscribe(st.all, 0)
	w.WriteHeader(http.StatusOK)
	if !st.send(": events of session " + info.ID + "\n\n") {
		sub.Close()
		return
	}
	ping := time.NewTicker(s.o.PingInterval)
	defer ping.Stop()
	for {
		if sub == nil {
			sub = s.o.Events.Subscribe(st.all, 0)
		}
		if live {
			cursor, live = sub.Start(), false
		}
		if !st.catchUp(sub, &cursor) {
			sub.Close()
			return
		}
		cursor = max(cursor, sub.Start())
		resume := st.follow(sub, &cursor, ping)
		sub.Close()
		sub = nil
		if !resume {
			return
		}
	}
}

// Reasons a stream ends, sent in its "end" event.
const (
	endClosed   = "session closed"
	endLeased   = "session leased to another agent"
	endStopping = "service stopping"
	endClient   = "client ended"
	endBus      = "closed"
	endKey      = "key no longer valid"
)

// unreadable reports why the client may no longer read a session ("" when it may): the session
// closed, or, with private reads on, another live agent leased it. The check has no side effects,
// so it can run before every event.
func (s *Server) unreadable(c *apiClient, id string) string {
	_, err := s.o.Sessions.CanRead(c.caller, id)
	switch action.CodeOf(err) {
	case "":
		return ""
	case session.CodePaused:
		// A private pause: the stream stays open but carries nothing of the session until the
		// pause ends (its own events aside).
		return privatePause
	case session.CodeLeased:
		if !s.o.PrivateReads {
			return ""
		}
		return endLeased
	}
	if !s.o.PrivateReads {
		return ""
	}
	return endClosed
}

// privatePause is unreadable's answer while a private pause hides the session: not a reason to
// end the stream.
const privatePause = "private pause"

// pauseEvent reports the events that announce a pause and its end, which a stream delivers
// even while a private pause hides everything else.
func pauseEvent(typ string) bool {
	return typ == session.EventPaused || typ == session.EventResumed || typ == session.EventPauseExpired
}

// sseStream is one open event stream.
//
// It reads every event of the session (all), in order, and delivers those the client asked
// for (f). Seeing them all is what makes the private-reads rule hold: the session manager
// publishes a lease event after every lease change and before anything the new holder does, so
// a stream that checks again at each lease event, whatever the client's filter, never delivers
// an event produced after another agent took the lease, and ends as soon as it did.
type sseStream struct {
	s    *Server
	r    *http.Request
	c    *apiClient
	info session.Info
	f    events.Filter // what the client asked for
	all  events.Filter // every event of the session
	w    http.ResponseWriter
	rc   *http.ResponseController
	// readable is when a check last found the session readable; zero means check at the next
	// event.
	readable time.Time
	// hidden is set while a private pause hides the session's events from the client.
	hidden bool
	// keyID and keyGen are the API key the stream was opened with; keyGone is closed when that
	// key changes. Nil for the agent token.
	keyID   string
	keyGen  int
	keyGone <-chan struct{}
}

// keyValid reports whether the stream's key (if any) is still the one it was opened with.
func (st *sseStream) keyValid() bool {
	return st.keyID == "" || st.s.o.Keys.Valid(st.keyID, st.keyGen)
}

// readRecheck is how long a passed private-reads check holds for the events that follow: the
// check looks up the lease owner's liveness (the process table, for a pid), too much to do for
// every event of a busy stream. A lease change cannot hide in that time: lease events, gaps
// (which may have lost one) and pings always check again.
const readRecheck = 250 * time.Millisecond

func (st *sseStream) send(chunk string) bool {
	_ = st.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := st.w.Write([]byte(chunk)); err != nil {
		return false
	}
	return st.rc.Flush() == nil
}

func (st *sseStream) sendNamed(name string, v any) bool {
	b, _ := json.Marshal(v)
	return st.send("event: " + name + "\ndata: " + string(b) + "\n\n")
}

// unlessStopping is reason, or the stopping reason when the service is stopping. Shutdown ends
// the streams before it ends clients and requests, so a stream that sees both has been stopped
// by the service; which signal its select picks first must not change what the client reads.
func (st *sseStream) unlessStopping(reason string) string {
	if st.s.streams.Err() != nil {
		return endStopping
	}
	return reason
}

func (st *sseStream) end(reason string) {
	st.sendNamed("end", map[string]string{"reason": reason})
}

// sendEvent handles one event of the session: it checks the client may still read the session,
// then delivers the event if the client asked for it. It reports false when the stream must
// stop (the end event is already sent when that is why).
func (st *sseStream) sendEvent(e events.Event) bool {
	lease := strings.HasPrefix(e.Type, "lease.")
	if lease || pauseEvent(e.Type) || time.Since(st.readable) > readRecheck {
		reason := st.s.unreadable(st.c, st.info.ID)
		if reason == endLeased {
			st.end(reason)
			return false
		}
		st.hidden = reason == privatePause
		st.readable = time.Now()
	}
	if pauseEvent(e.Type) {
		st.readable = time.Time{} // what follows a pause or its end is checked again
	} else if st.hidden || (e.Private && !st.c.caller.Human) {
		return true
	}
	if (st.f.Tab != "" || len(st.f.Types) > 0) && !st.f.Match(e) {
		return true
	}
	body := maskedEvent(e, st.s.o.Mask)
	// An event captured before the service learned a value it hides is not sent to an agent,
	// whatever it holds: masked now, it would show where the value stood in text that was
	// judged without it. The stamp is looked at after the event was masked, so an event that
	// a change overtook on its way out is dropped too. The operator gets every event.
	if !st.c.caller.Human && !st.s.o.Known.Fresh(e.Stamp) {
		return true
	}
	return st.send(fmt.Sprintf("id: %d\ndata: %s\n\n", e.Seq, body))
}

// catchUp sends the stored events from the cursor up to where the subscription starts, without
// gaps or repeats. A cursor ahead of the bus is from before a restart of the service: the bus
// starts over from the oldest event it keeps and reports a gap, and so does the stream, rather
// than skip every event until the numbers pass the stale cursor.
func (st *sseStream) catchUp(sub events.Subscription, cursor *uint64) bool {
	reset := *cursor > sub.Start()
	for reset || *cursor < sub.Start() {
		evs, next, gap := st.s.o.Events.ReadSince(st.all, *cursor, replayPage)
		if reset && gap == nil {
			gap = &events.Gap{Oldest: 1}
		}
		if gap != nil {
			st.readable = time.Time{} // the lost events may have held a lease change
			if !st.sendNamed("gap", gap) {
				return false
			}
		}
		for _, e := range evs {
			if e.Seq > sub.Start() {
				break
			}
			if !st.sendEvent(e) {
				return false
			}
		}
		if !reset && next <= *cursor {
			break
		}
		reset = false
		*cursor = min(next, sub.Start())
	}
	return true
}

// follow sends live events until the stream should end (false) or the subscription fell behind
// and must be caught up from the cursor (true).
func (st *sseStream) follow(sub events.Subscription, cursor *uint64, ping *time.Ticker) (resume bool) {
	s, c := st.s, st.c
	for {
		select {
		case e, open := <-sub.C():
			if !open {
				var lag *events.LaggedError
				if errors.As(sub.Err(), &lag) {
					*cursor = lag.Next
					st.readable = time.Time{} // events were skipped: check again
					return true
				}
				st.end(endBus)
				return false
			}
			if e.Seq <= *cursor {
				continue
			}
			*cursor = e.Seq
			if !st.sendEvent(e) {
				return false
			}
			if e.Type == session.EventClosed {
				st.end(endClosed)
				return false
			}
		case <-st.keyGone:
			if !st.keyValid() {
				st.end(endKey)
				return false
			}
			st.keyGone = s.keyWatch(st.keyID)
		case <-ping.C:
			if !st.keyValid() {
				st.end(endKey)
				return false
			}
			if _, ok := s.findSession(c.caller, st.info.ID); !ok {
				st.end(endClosed)
				return false
			}
			if reason := s.unreadable(c, st.info.ID); reason != "" && reason != privatePause {
				st.end(reason)
				return false
			}
			if !st.send(": ping\n\n") {
				return false
			}
		case <-s.streams.Done():
			st.end(endStopping)
			return false
		case <-c.ctx.Done():
			if !st.keyValid() {
				st.end(st.unlessStopping(endKey))
				return false
			}
			st.end(st.unlessStopping(endClient))
			return false
		case <-st.r.Context().Done():
			if s.streams.Err() != nil {
				st.end(endStopping)
			}
			return false
		}
	}
}

// maskedEvent encodes an event for the stream with every string in it masked, field by field
// before encoding: masking the encoded text would miss a secret whose JSON form differs from the
// value (escaped quotes, backslashes, \u sequences). Data that does not decode is left out.
func maskedEvent(e events.Event, mask func(string) string) []byte {
	out := struct {
		Seq     uint64    `json:"seq"`
		Session string    `json:"session"`
		Tab     string    `json:"tab,omitempty"`
		Type    string    `json:"type"`
		TS      time.Time `json:"ts"`
		Data    any       `json:"data"`
	}{Seq: e.Seq, Session: mask(e.Session), Tab: mask(e.Tab), Type: mask(e.Type), TS: e.TS}
	if len(e.Data) > 0 {
		dec := json.NewDecoder(bytes.NewReader(e.Data))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil {
			out.Data = maskValue(v, mask)
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

// maskValue masks every string, key and number in a decoded JSON value.
func maskValue(v any, mask func(string) string) any {
	switch x := v.(type) {
	case string:
		return mask(x)
	case json.Number:
		// A secret made of digits is a number in the payload; once masked it is a string.
		if m := mask(x.String()); m != x.String() {
			return m
		}
		return x
	case []any:
		for i := range x {
			x[i] = maskValue(x[i], mask)
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[mask(k)] = maskValue(val, mask)
		}
		return out
	}
	return v
}

func (s *Server) openStream() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining || s.nstreams >= s.o.MaxStreams {
		return false
	}
	s.nstreams++
	return true
}

func (s *Server) closeStream() {
	s.mu.Lock()
	s.nstreams--
	s.mu.Unlock()
}
