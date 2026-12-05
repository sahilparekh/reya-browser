package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// sse reads Server-Sent Events from a response.
type sse struct {
	t   *testing.T
	sc  *bufio.Scanner
	res *http.Response
}

type sseEvent struct {
	id, name, data string
}

func openStream(t *testing.T, f *fixture, ctx context.Context, path, client string, hdr map[string]string) *sse {
	t.Helper()
	hr, _ := http.NewRequestWithContext(ctx, "GET", f.ts.URL+path, nil)
	hr.Header.Set("Authorization", "Bearer "+agentTok)
	hr.Header.Set(ClientHeader, client)
	hr.Header.Set("Accept", "text/event-stream")
	for k, v := range hdr {
		hr.Header.Set(k, v)
	}
	res, err := f.ts.Client().Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	t.Cleanup(func() { res.Body.Close() })
	return &sse{t: t, sc: bufio.NewScanner(res.Body), res: res}
}

// next returns the next event, skipping comments.
func (s *sse) next() (sseEvent, bool) {
	var e sseEvent
	for s.sc.Scan() {
		line := s.sc.Text()
		switch {
		case line == "":
			if e.data != "" || e.name != "" {
				return e, true
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "id: "):
			e.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			e.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			e.data = strings.TrimPrefix(line, "data: ")
		}
	}
	return e, false
}

func publish(b *events.Broker, sess, typ, data string) uint64 {
	return b.Publish(events.Event{Session: sess, Type: typ, Data: json.RawMessage(data)})
}

func TestEventStream(t *testing.T) {
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}, {ID: "s_bbb", Name: "other"}}}
	f := newFixture(t, func(o *Options) {
		o.Events = bus
		o.Sessions = fs
		o.PingInterval = 50 * time.Millisecond
	})
	c := f.client("")
	first := publish(bus, "s_aaa", "tab.opened", `{"url":"https://a.test/?k=TOPSECRET"}`)
	publish(bus, "s_bbb", "tab.opened", `{}`)
	publish(bus, "s_aaa", "network.response", `{}`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := openStream(t, f, ctx, "/v1/sessions/work/events?since=0&types=tab.*,nav,session.*", c, nil)
	e, ok := s.next()
	if !ok || e.id == "" || !strings.Contains(e.data, `"type":"tab.opened"`) || !strings.Contains(e.data, `"session":"s_aaa"`) {
		t.Fatalf("replayed event: %+v", e)
	}
	if strings.Contains(e.data, "TOPSECRET") || !strings.Contains(e.data, "[secret:X]") {
		t.Errorf("event data not masked: %s", e.data)
	}
	// Live events of this session and these types only.
	publish(bus, "s_bbb", "nav", `{}`)
	publish(bus, "s_aaa", "console.error", `{}`)
	live := publish(bus, "s_aaa", "nav", `{"to":"b"}`)
	e, _ = s.next()
	if !strings.Contains(e.data, `"type":"nav"`) || !strings.Contains(e.data, `"session":"s_aaa"`) || e.id != itoa(live) {
		t.Fatalf("live event: %+v", e)
	}
	// The client stays alive while it streams.
	if r := f.do(req{method: "POST", path: "/v1/clients/" + c + "/ping", token: agentTok}); r.status != 200 {
		t.Error("ping during a stream")
	}
	publish(bus, "s_aaa", session.EventClosed, `{"reason":"requested"}`)
	e, _ = s.next()
	if !strings.Contains(e.data, session.EventClosed) {
		t.Fatalf("closed event: %+v", e)
	}
	e, _ = s.next()
	if e.name != "end" {
		t.Errorf("no end after the session closed: %+v", e)
	}

	// Resuming with Last-Event-ID replays what came after it.
	s2 := openStream(t, f, ctx, "/v1/events?session=s_aaa", c, map[string]string{"Last-Event-ID": itoa(first)})
	e, _ = s2.next()
	if !strings.Contains(e.data, "network.response") {
		t.Errorf("resume: %+v", e)
	}
}

func TestEventStreamEndsOnShutdownAndRefusals(t *testing.T) {
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"},
		{ID: "s_ccc", Name: "theirs", Lease: &session.LeaseInfo{Owner: "another owner", OwnerAlive: true}}}}
	f := newFixture(t, func(o *Options) {
		o.Events = bus
		o.Sessions = fs
		o.PrivateReads = true
		o.MaxStreams = 1
	})
	c := f.client("")
	for _, q := range []struct {
		path, code string
		status     int
	}{
		{"/v1/events", "INVALID_PARAMS", 400},
		{"/v1/events?session=nope", "SESSION_NOT_FOUND", 404},
		{"/v1/sessions/theirs/events", "SESSION_LEASED", 409},
		{"/v1/sessions/work/events?since=x", "INVALID_PARAMS", 400},
	} {
		if r := f.do(req{method: "GET", path: q.path, token: agentTok, client: c}); r.status != q.status || r.code() != q.code {
			t.Errorf("%s: %d %s", q.path, r.status, r.body)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := openStream(t, f, ctx, "/v1/sessions/work/events", c, nil)
	if r := f.do(req{method: "GET", path: "/v1/sessions/work/events", token: agentTok, client: c}); r.status != 429 {
		t.Errorf("second stream over the limit: %d", r.status)
	}
	done := make(chan error, 1)
	go func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		done <- f.srv.Shutdown(sctx)
	}()
	e, _ := s.next()
	if e.name != "end" || !strings.Contains(e.data, "stopping") {
		t.Errorf("stream at shutdown: %+v", e)
	}
	if err := <-done; err != nil {
		t.Errorf("shutdown with an open stream: %v", err)
	}
}

func TestEventStreamWithoutBus(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client("")
	if r := f.do(req{method: "GET", path: "/v1/events?session=a", token: agentTok, client: c}); r.status != 501 || r.code() != "NOT_IMPLEMENTED" {
		t.Errorf("no bus: %d %s", r.status, r.body)
	}
	// POST /v1/events is the events tool, which this registry does not have.
	if r := f.do(req{method: "POST", path: "/v1/events", body: `{}`, token: agentTok, client: c}); r.code() != "UNKNOWN_TOOL" {
		t.Errorf("POST /v1/events: %d %s", r.status, r.body)
	}
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }
