package httpapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// HEAD on health answers like GET, without a body, and still needs a token.
func TestHealthHead(t *testing.T) {
	f := newFixture(t, nil)
	for _, path := range []string{"/health", "/v1/health"} {
		r := f.do(req{method: "HEAD", path: path, token: agentTok})
		if r.status != 200 || r.body != "" || r.header.Get("Content-Type") != "application/json" {
			t.Errorf("HEAD %s: %d %q %q", path, r.status, r.header.Get("Content-Type"), r.body)
		}
		if r := f.do(req{method: "HEAD", path: path}); r.status != 401 {
			t.Errorf("HEAD %s without a token: %d", path, r.status)
		}
	}
}

// unixClient sends requests over a Unix socket, whatever the URL's host.
func unixClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
}

// On a Unix socket the Host header is not checked (the socket's mode guards it); Origin and
// fetch metadata still are, and TCP still checks the Host.
func TestUnixSocketSkipsTheHostCheckOnly(t *testing.T) {
	path := filepath.Join(shortDir(t), "rb.sock")
	f := newFixture(t, nil)
	l, err := ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.srv.Serve(l) }()
	hc := unixClient(path)
	defer hc.CloseIdleConnections()
	send := func(hdr map[string]string) int {
		hr, _ := http.NewRequest("GET", "http://rb.invalid/v1/health", nil)
		hr.Header.Set("Authorization", "Bearer "+agentTok)
		for k, v := range hdr {
			hr.Header.Set(k, v)
		}
		res, err := hc.Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if st := send(nil); st != 200 {
		t.Errorf("any Host over the socket: %d", st)
	}
	if st := send(map[string]string{"Origin": "https://evil.test"}); st != 403 {
		t.Errorf("a foreign Origin over the socket: %d", st)
	}
	if st := send(map[string]string{"Sec-Fetch-Site": "cross-site"}); st != 403 {
		t.Errorf("a cross-site fetch over the socket: %d", st)
	}
	if r := f.do(req{method: "GET", path: "/v1/health", token: agentTok, host: "rb.invalid"}); r.status != 403 {
		t.Errorf("a foreign Host over TCP: %d", r.status)
	}
}

// A socket this package did not make (no lock file) is never taken for a stale one, here one
// that cannot even be connected to: it is left in place and the listen fails.
func TestUnixSocketKeptUnlessRefused(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root connects whatever the mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("needs a socket its owner cannot connect to; mode 0 has no such effect on Windows")
	}
	path := filepath.Join(shortDir(t), "rb.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if l2, err := ListenUnix(path); err == nil {
		l2.Close()
		t.Fatal("a socket that could not be checked was replaced")
	} else if !strings.Contains(err.Error(), "could not be checked") {
		t.Errorf("error: %v", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Error("the socket was removed")
	}
}

// Two servers that start on the same stale socket at once: exactly one gets it.
func TestUnixSocketRace(t *testing.T) {
	path := filepath.Join(shortDir(t), "rb.sock")
	deadServerSocket(t, path)
	for round := range 20 {
		var wg sync.WaitGroup
		var won atomic.Int32
		ls := make(chan net.Listener, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				l, err := ListenUnix(path)
				if err == nil {
					won.Add(1)
					// Serve, so the loser's check finds a live socket.
					go func() {
						for {
							c, err := l.Accept()
							if err != nil {
								return
							}
							c.Close()
						}
					}()
					ls <- l
				}
			}()
		}
		wg.Wait()
		close(ls)
		if won.Load() != 1 {
			t.Fatalf("round %d: %d servers got the socket", round, won.Load())
		}
		for l := range ls {
			l.(*lockedListener).Listener.(*net.UnixListener).SetUnlinkOnClose(false)
			l.Close() // stale again for the next round
		}
	}
}

// Shutdown waits for the clean-up of a client that expired just before it: the service must
// not stop while that client's sessions are being closed.
func TestShutdownWaitsForExpiredClients(t *testing.T) {
	var cleaned atomic.Bool
	started := make(chan struct{})
	f := newFixture(t, func(o *Options) {
		o.ClientIdle = 30 * time.Millisecond
		o.OnDisconnect = func(context.Context, session.Caller) {
			close(started)
			time.Sleep(300 * time.Millisecond)
			cleaned.Store(true)
		}
	})
	f.client("")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not expire")
	}
	f.srv.Close()
	if !cleaned.Load() {
		t.Error("shutdown returned before the expired client was cleaned up")
	}
}

// Stream events are masked value by value: a secret whose JSON form differs from its text
// (quotes, backslashes, escaped characters, digits sent as a number) is still hidden.
func TestStreamMasksValuesNotEncodedText(t *testing.T) {
	secrets := []string{`pa"ss\word`, "tab\tsecret", "<&>secret", "4242424242"}
	mask := func(s string) string {
		for _, v := range secrets {
			s = strings.ReplaceAll(s, v, "[secret:X]")
		}
		return s
	}
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) { o.Events = bus; o.Sessions = fs; o.Mask = mask })
	c := f.client("")
	data, _ := json.Marshal(map[string]any{"a": secrets[0], "b": []any{secrets[1]}, "c": map[string]any{secrets[2]: true}})
	data = []byte(strings.TrimSuffix(string(data), "}") + `,"n":4242424242}`)
	publish(bus, "s_aaa", "nav", string(data))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := openStream(t, f, ctx, "/v1/sessions/work/events?since=0", c, nil)
	e, ok := s.next()
	if !ok {
		t.Fatal("no event")
	}
	var got struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(e.data), &got); err != nil {
		t.Fatalf("not JSON: %s", e.data)
	}
	flat, _ := json.Marshal(got.Data)
	for _, v := range secrets {
		if strings.Contains(e.data, v) || strings.Contains(string(flat), v) {
			t.Errorf("%q reached the stream: %s", v, e.data)
		}
	}
	if strings.Count(e.data, "[secret:X]") != 4 {
		t.Errorf("not every value was masked: %s", e.data)
	}
}

// Busy counts clients, running calls and open streams.
func TestBusy(t *testing.T) {
	f := newFixture(t, nil)
	if f.srv.Busy() {
		t.Error("a fresh server is busy")
	}
	c := f.client("")
	if !f.srv.Busy() {
		t.Error("a known client does not keep the server busy")
	}
	if r := f.do(req{method: "DELETE", path: "/v1/clients/" + c, token: agentTok}); r.status != 200 {
		t.Fatalf("end: %d", r.status)
	}
	if f.srv.Busy() {
		t.Error("busy after the last client ended")
	}
}

// An event published right after the stream opened is delivered: the stream subscribes before
// it answers.
func TestStreamGetsTheFirstEvent(t *testing.T) {
	for i := 0; i < 20; i++ {
		bus := events.New(events.Config{})
		fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
		f := newFixture(t, func(o *Options) {
			o.Events = bus
			o.Sessions = fs
			o.PingInterval = time.Hour
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s := openStream(t, f, ctx, "/v1/sessions/work/events", f.client(""), nil)
		publish(bus, "s_aaa", "nav", `{"to":"https://first.test/"}`)
		if e, ok := s.next(); !ok || !strings.Contains(e.data, "first.test") {
			t.Fatalf("the first event after the stream opened was lost: %+v", e)
		}
		cancel()
		bus.Close()
	}
}

// With private reads, a lease change ends the stream at once, even when the client filtered
// lease events out and even within the time a passed check is trusted: the new holder's next
// event is never delivered.
func TestStreamEndsAtTheLeaseChange(t *testing.T) {
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) {
		o.Events = bus
		o.Sessions = fs
		o.PrivateReads = true
		o.PingInterval = time.Hour
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := openStream(t, f, ctx, "/v1/sessions/work/events?types=nav", f.client(""), nil)
	publish(bus, "s_aaa", "nav", `{"to":"https://mine.test/"}`)
	if e, ok := s.next(); !ok || !strings.Contains(e.data, "mine.test") {
		t.Fatalf("own event: %+v", e)
	}
	// Another agent takes the lease (the manager publishes the lease event after the change),
	// then navigates at once, well within readRecheck of the last check.
	fs.set(session.Info{ID: "s_aaa", Name: "work", Lease: &session.LeaseInfo{Owner: "another agent", OwnerAlive: true}})
	publish(bus, "s_aaa", session.EventLeaseAcquire, `{"owner":"another agent"}`)
	publish(bus, "s_aaa", "nav", `{"to":"https://private.test/"}`)
	e, ok := s.next()
	if ok && strings.Contains(e.data, "private.test") {
		t.Fatalf("an event of the new lease holder reached the stream: %s", e.data)
	}
	if !ok || e.name != "end" || !strings.Contains(e.data, "leased to another agent") {
		t.Errorf("the stream did not end at the lease change: %+v", e)
	}
}
