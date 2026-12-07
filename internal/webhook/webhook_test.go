package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// ---- signatures ----

func TestSignVerify(t *testing.T) {
	secret := []byte("whsec_test")
	body := []byte(`{"type":"session.ready"}`)
	now := time.Unix(1_800_000_000, 0)
	h := Sign(secret, now, body)
	if !strings.HasPrefix(h, "t=1800000000,v1=") {
		t.Fatalf("header = %q", h)
	}
	if err := Verify(secret, h, body, now.Add(time.Minute), 0); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := Verify(secret, h, append(body, ' '), now, 0); !errors.Is(err, ErrSignatureMismatch) {
		t.Errorf("tampered body: %v", err)
	}
	if err := Verify([]byte("other"), h, body, now, 0); !errors.Is(err, ErrSignatureMismatch) {
		t.Errorf("wrong secret: %v", err)
	}
	if err := Verify(secret, h, body, now.Add(6*time.Minute), 0); !errors.Is(err, ErrSignatureExpired) {
		t.Errorf("old signature: %v", err)
	}
	for _, bad := range []string{"", "v1=00", "t=1,v1=zz", "garbage"} {
		if err := Verify(secret, bad, body, now, 0); !errors.Is(err, ErrBadSignatureHeader) {
			t.Errorf("Verify(%q) = %v", bad, err)
		}
	}
	// Several v1 values: any one may match (key rotation on the sender's side).
	other := Sign([]byte("old"), now, body)
	multi := h + "," + other[strings.Index(other, "v1="):]
	if err := Verify([]byte("old"), multi, body, now, 0); err != nil {
		t.Errorf("multi: %v", err)
	}
}

// ---- rules ----

func TestExpandEvents(t *testing.T) {
	got, err := ExpandEvents([]string{"session.*", "download.done"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"session.ready", "session.closed", "session.paused", "download.done"} {
		if !contains(got, want) {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	if contains(got, "download.failed") {
		t.Errorf("download.failed not asked for: %v", got)
	}
	all, err := ExpandEvents([]string{"*"})
	if err != nil || len(all) != len(AllowedEvents) {
		t.Errorf("* = %v, %v", all, err)
	}
	for _, bad := range []string{"network.*", "action.done", "console.message", "lease.acquired", "sesion.ready", ""} {
		if _, err := ExpandEvents([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ExpandEvents(DefaultEvents); err != nil {
		t.Errorf("defaults: %v", err)
	}
}

func TestValidateURL(t *testing.T) {
	ok := []struct {
		u    string
		http bool
	}{
		{"https://hooks.example.com/x?token=abc", false},
		{"http://127.0.0.1:8080/hook", false},
		{"http://localhost/hook", false},
		{"http://[::1]:9/hook", false},
		{"http://hooks.example.com/hook", true},
	}
	for _, c := range ok {
		if err := ValidateURL(c.u, c.http); err != nil {
			t.Errorf("%s: %v", c.u, err)
		}
	}
	bad := []string{
		"http://hooks.example.com/hook?token=SECRETVALUE",
		"ftp://hooks.example.com/SECRETVALUE",
		"file:///etc/SECRETVALUE",
		"https:///SECRETVALUE",
		"https://hooks.example.com/SECRETVALUE#frag",
		"javascript:alert(1)",
		"/relative/SECRETVALUE",
		"https://hooks.example.com:99999/SECRETVALUE",
	}
	for _, u := range bad {
		err := ValidateURL(u, false)
		if err == nil {
			t.Errorf("%s accepted", u)
			continue
		}
		if strings.Contains(err.Error(), "SECRETVALUE") {
			t.Errorf("error repeats the URL's path or query: %v", err)
		}
	}
	if m := MaskURL("https://u:p@hooks.example.com/a/b?token=x"); m != "https://hooks.example.com/…" {
		t.Errorf("MaskURL = %q", m)
	}
	if _, err := Specs([]string{"http://example.com/TOKEN"}, nil, false); err == nil || strings.Contains(err.Error(), "TOKEN") ||
		!strings.Contains(err.Error(), "webhooks.urls[0]") {
		t.Errorf("Specs error = %v", err)
	}
}

func TestEndpointIDStable(t *testing.T) {
	a, b := EndpointID("https://a.test/x"), EndpointID(" https://a.test/x ")
	if a != b || !strings.HasPrefix(a, "wh_") || len(a) != 13 {
		t.Errorf("ids %q %q", a, b)
	}
	if EndpointID("https://a.test/y") == a {
		t.Error("different URLs share an id")
	}
}

// ---- keys ----

func TestKeys(t *testing.T) {
	dir := t.TempDir()
	k := NewKeys(filepath.Join(dir, KeyFile))
	if _, err := k.Secret("wh_1"); err == nil {
		t.Fatal("secret without a key file")
	}
	if err := k.Ensure(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(k.Path())
	if err != nil {
		t.Fatal(err)
	}
	if permtest.Perm(t, k.Path()) != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	s1, _ := k.Secret("wh_1")
	s2, _ := k.Secret("wh_2")
	if bytes.Equal(s1, s2) || !bytes.HasPrefix(s1, []byte(SecretPrefix)) {
		t.Errorf("secrets %q %q", s1, s2)
	}
	// A second store over the same file (another process) derives the same secrets.
	k2 := NewKeys(k.Path())
	if err := k2.Ensure(); err != nil {
		t.Fatal(err)
	}
	if s, _ := k2.Secret("wh_1"); !bytes.Equal(s, s1) {
		t.Error("Ensure replaced an existing key")
	}
	if err := k2.Rotate(); err != nil {
		t.Fatal(err)
	}
	if s, _ := k2.Secret("wh_1"); bytes.Equal(s, s1) {
		t.Error("rotate kept the secret")
	}
	// The first store sees the rotation on its next use.
	if s, _ := k.Secret("wh_1"); bytes.Equal(s, s1) {
		t.Error("a running store kept the old key after rotation")
	}
	if err := permtest.Chmod(k.Path(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewKeys(k.Path()).Secret("wh_1"); err == nil || !strings.Contains(err.Error(), "other users") {
		t.Errorf("readable key file: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(k.Path(), link); err == nil {
		if _, err := NewKeys(link).Secret("wh_1"); err == nil {
			t.Error("symlinked key file accepted")
		}
	}
}

// ---- delivery ----

type hit struct {
	header http.Header
	body   []byte
}

// receiver is an endpoint that records requests and answers with scripted statuses.
type receiver struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	hits   []hit
	script []int // statuses for the next requests; 200 once it runs out
	extra  func(w http.ResponseWriter, r *http.Request) bool
	got    chan struct{}
}

func newReceiver(t *testing.T) *receiver {
	rc := &receiver{t: t, got: make(chan struct{}, 1000)}
	rc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.hits = append(rc.hits, hit{header: r.Header.Clone(), body: body})
		status := 200
		if len(rc.script) > 0 {
			status, rc.script = rc.script[0], rc.script[1:]
		}
		extra := rc.extra
		rc.mu.Unlock()
		rc.got <- struct{}{}
		if extra != nil && extra(w, r) {
			return
		}
		if status == 429 {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(rc.srv.Close)
	return rc
}

func (rc *receiver) all() []hit {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]hit(nil), rc.hits...)
}

func (rc *receiver) wait(n int) {
	rc.t.Helper()
	deadline := time.After(5 * time.Second)
	for len(rc.all()) < n {
		select {
		case <-rc.got:
		case <-deadline:
			rc.t.Fatalf("got %d requests, want %d", len(rc.all()), n)
		}
	}
}

// fakeClock records retry waits and fires them at once.
type fakeClock struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.waits = append(c.waits, d)
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

func (c *fakeClock) all() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

type harness struct {
	bus  *events.Broker
	s    *Sender
	keys *Keys
	logs *bytes.Buffer
	lmu  *sync.Mutex
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func newHarness(t *testing.T, urls []string, mut func(*Options)) *harness {
	t.Helper()
	h := &harness{bus: events.New(events.Config{}), logs: &bytes.Buffer{}, lmu: &sync.Mutex{}}
	h.keys = NewKeys(filepath.Join(t.TempDir(), KeyFile))
	if err := h.keys.Ensure(); err != nil {
		t.Fatal(err)
	}
	specs, err := Specs(urls, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	o := Options{Endpoints: specs, Secret: h.keys.Secret, Bus: h.bus, Version: "test",
		Jitter: func() float64 { return 0.5 }, // no spread: waits are exact
		Logger: slog.New(slog.NewTextHandler(lockedWriter{h.lmu, h.logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	if mut != nil {
		mut(&o)
	}
	h.s, err = New(o)
	if err != nil {
		t.Fatal(err)
	}
	h.s.Start()
	t.Cleanup(func() {
		h.s.Close(context.Background())
		h.bus.Close()
	})
	return h
}

func (h *harness) publish(session, typ string, data any) {
	raw, _ := json.Marshal(data)
	h.bus.Publish(events.Event{Session: session, Type: typ, Data: raw})
}

func (h *harness) logText() string {
	h.lmu.Lock()
	defer h.lmu.Unlock()
	return h.logs.String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestDeliverySignedEnvelope(t *testing.T) {
	rc := newReceiver(t)
	h := newHarness(t, []string{rc.srv.URL + "/hook"}, func(o *Options) {
		o.Mask = func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("hunter2-value"), []byte("[secret:PW]")) }
	})
	h.publish("s1", "session.ready", map[string]any{"name": "alpha", "note": "hunter2-value"})
	h.publish("s1", "network.response", map[string]any{"url": "https://x.test"}) // not deliverable
	h.publish("s1", "lease.acquired", map[string]any{})                          // not subscribed
	h.publish("s1", "session.closed", map[string]any{"name": "alpha", "reason": "requested"})
	rc.wait(2)
	time.Sleep(50 * time.Millisecond)
	hits := rc.all()
	if len(hits) != 2 {
		t.Fatalf("got %d deliveries, want 2", len(hits))
	}
	id := EndpointID(rc.srv.URL + "/hook")
	secret, _ := h.keys.Secret(id)
	ids := map[string]bool{}
	for i, want := range []string{"session.ready", "session.closed"} {
		hd := hits[i].header
		if err := Verify(secret, hd.Get(HeaderSignature), hits[i].body, time.Now(), 0); err != nil {
			t.Errorf("delivery %d does not verify: %v", i, err)
		}
		if hd.Get(HeaderEventType) != want || hd.Get(HeaderEndpoint) != id || hd.Get(HeaderAttempt) != "1" ||
			hd.Get("Content-Type") != "application/json" || hd.Get("User-Agent") != "reya-browser/test" {
			t.Errorf("delivery %d headers: %v", i, hd)
		}
		ids[hd.Get(HeaderDelivery)] = true
		ids[hd.Get(HeaderEventID)] = true
		var ev events.Event
		if err := json.Unmarshal(hits[i].body, &ev); err != nil || ev.Type != want || ev.Session != "s1" || ev.Seq == 0 {
			t.Errorf("delivery %d body %s (%v)", i, hits[i].body, err)
		}
	}
	if len(ids) != 4 {
		t.Errorf("delivery and event ids are not unique: %v", ids)
	}
	if bytes.Contains(hits[0].body, []byte("hunter2-value")) || !bytes.Contains(hits[0].body, []byte("[secret:PW]")) {
		t.Errorf("body not masked: %s", hits[0].body)
	}
	if st := h.s.Stats(); st.Delivered != 2 || st.Failed != 0 {
		t.Errorf("stats %+v", st)
	}
}

func TestPrivateEventsNeverDelivered(t *testing.T) {
	rc := newReceiver(t)
	h := newHarness(t, []string{rc.srv.URL}, nil)
	// A transformer marks events of session s-private, as the service does under a private pause.
	h.bus.AddTransformer(func(e events.Event) (events.Event, bool) {
		if e.Session == "s-private" {
			e.Private = true
		}
		return e, true
	})
	h.publish("s-private", "download.done", map[string]any{"file": "statement.pdf"})
	h.publish("s-public", "download.done", map[string]any{"file": "ok.pdf"})
	rc.wait(1)
	time.Sleep(50 * time.Millisecond)
	hits := rc.all()
	if len(hits) != 1 || bytes.Contains(hits[0].body, []byte("statement")) {
		t.Fatalf("deliveries: %d, first %s", len(hits), hits[0].body)
	}
}

func TestRetryBackoff(t *testing.T) {
	rc := newReceiver(t)
	rc.script = []int{500, 503, 200}
	clk := &fakeClock{}
	h := newHarness(t, []string{rc.srv.URL}, func(o *Options) {
		o.After = clk.After
		o.BaseBackoff = time.Second
		o.MaxBackoff = time.Minute
	})
	h.publish("s1", "session.crashed", map[string]any{})
	rc.wait(3)
	waitFor(t, "delivered", func() bool { return h.s.Stats().Delivered == 1 })
	hits := rc.all()
	for i, hh := range hits {
		if got := hh.header.Get(HeaderAttempt); got != strconv.Itoa(i+1) {
			t.Errorf("attempt header %d = %s", i, got)
		}
		if hh.header.Get(HeaderDelivery) != hits[0].header.Get(HeaderDelivery) {
			t.Error("a retry changed the delivery id")
		}
	}
	if w := clk.all(); len(w) != 2 || w[0] != time.Second || w[1] != 2*time.Second {
		t.Errorf("waits %v, want [1s 2s]", w)
	}
	if st := h.s.Stats(); st.Retries != 2 || st.Delivered != 1 {
		t.Errorf("stats %+v", st)
	}
}

func TestBackoffCapAndJitter(t *testing.T) {
	s := &Sender{o: Options{BaseBackoff: time.Second, MaxBackoff: 10 * time.Second}}
	for _, j := range []float64{0, 0.5, 0.999} {
		s.o.Jitter = func() float64 { return j }
		for n := 1; n <= 12; n++ {
			want := min(time.Duration(1<<(n-1))*time.Second, 10*time.Second)
			got := s.backoff(n)
			lo, hi := time.Duration(float64(want)*0.8), time.Duration(float64(want)*1.2)
			if got < lo || got > hi {
				t.Errorf("jitter %v attempt %d: %v outside [%v, %v]", j, n, got, lo, hi)
			}
		}
	}
}

func TestRetryAfterAndGiveUp(t *testing.T) {
	rc := newReceiver(t)
	rc.script = []int{429, 500, 500, 500, 500}
	clk := &fakeClock{}
	h := newHarness(t, []string{rc.srv.URL}, func(o *Options) {
		o.After = clk.After
		o.MaxAttempts = 3
		o.MaxBackoff = 5 * time.Second
	})
	h.publish("s1", "session.crashed", map[string]any{})
	waitFor(t, "given up", func() bool { return h.s.Stats().Failed == 1 })
	if n := len(rc.all()); n != 3 {
		t.Errorf("%d attempts, want 3", n)
	}
	// Retry-After: 7 is honoured, capped by MaxBackoff.
	if w := clk.all(); len(w) != 2 || w[0] != 5*time.Second || w[1] != 2*time.Second {
		t.Errorf("waits %v", w)
	}
	// The count is raised before the line is written, so the line gets a moment to arrive.
	waitFor(t, "the log line", func() bool { return strings.Contains(h.logText(), "given up") })
}

func TestPermanentRefusalNotRetried(t *testing.T) {
	rc := newReceiver(t)
	rc.script = []int{400}
	clk := &fakeClock{}
	h := newHarness(t, []string{rc.srv.URL}, func(o *Options) { o.After = clk.After })
	h.publish("s1", "session.crashed", map[string]any{})
	waitFor(t, "failed", func() bool { return h.s.Stats().Failed == 1 })
	time.Sleep(30 * time.Millisecond)
	if n := len(rc.all()); n != 1 || len(clk.all()) != 0 {
		t.Errorf("%d attempts, %d waits", n, len(clk.all()))
	}
	if ep := h.s.Endpoints()[0]; ep.LastStatus != 400 || ep.Failed != 1 {
		t.Errorf("endpoint %+v", ep)
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	rc := newReceiver(t)
	rc.extra = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
		return true
	}
	clk := &fakeClock{}
	h := newHarness(t, []string{rc.srv.URL}, func(o *Options) { o.After = clk.After })
	h.publish("s1", "session.ready", map[string]any{})
	waitFor(t, "failed", func() bool { return h.s.Stats().Failed == 1 })
	time.Sleep(30 * time.Millisecond)
	if elsewhere.Load() != 0 || len(rc.all()) != 1 || len(clk.all()) != 0 {
		t.Errorf("redirect followed (%d) or retried (%d attempts)", elsewhere.Load(), len(rc.all()))
	}
	if ep := h.s.Endpoints()[0]; !strings.Contains(ep.LastError, "redirect") {
		t.Errorf("last error %q", ep.LastError)
	}
}

func TestQueueOverflowDropsAndCounts(t *testing.T) {
	rc := newReceiver(t)
	release := make(chan struct{})
	rc.extra = func(w http.ResponseWriter, r *http.Request) bool {
		<-release
		return false
	}
	h := newHarness(t, []string{rc.srv.URL}, func(o *Options) { o.QueueSize = 2 })
	h.publish("s1", "session.ready", map[string]any{"n": 0})
	rc.wait(1) // the worker holds event 0 in flight
	start := time.Now()
	for i := 1; i <= 9; i++ {
		h.publish("s1", "session.ready", map[string]any{"n": i})
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("publishing blocked for %v", d)
	}
	waitFor(t, "dispatched", func() bool { st := h.s.Stats(); return int(st.Dropped)+st.Queued == 9 })
	if st := h.s.Stats(); st.Dropped != 7 || st.Queued != 2 {
		t.Errorf("stats %+v, want 7 dropped, 2 queued", st)
	}
	close(release)
	waitFor(t, "drained", func() bool { return h.s.Stats().Delivered == 3 })
}

func TestCloseWithDeliveriesInFlight(t *testing.T) {
	rc := newReceiver(t)
	block := make(chan struct{})
	defer close(block)
	rc.extra = func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-block:
		case <-r.Context().Done():
		}
		return true
	}
	bus := events.New(events.Config{})
	defer bus.Close()
	keys := NewKeys(filepath.Join(t.TempDir(), KeyFile))
	_ = keys.Ensure()
	specs, _ := Specs([]string{rc.srv.URL}, nil, false)
	s, err := New(Options{Endpoints: specs, Secret: keys.Secret, Bus: bus, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	for i := range 4 {
		raw, _ := json.Marshal(map[string]int{"n": i})
		bus.Publish(events.Event{Session: "s", Type: "session.ready", Data: raw})
	}
	rc.wait(1)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	s.Close(ctx)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %v", d)
	}
	st := s.Stats()
	if st.Abandoned != 4 || st.Delivered != 0 || st.Queued != 0 {
		t.Errorf("stats after close %+v", st)
	}
	// Events after Close are ignored, and Close again is harmless.
	bus.Publish(events.Event{Session: "s", Type: "session.ready"})
	s.Close(context.Background())
}

func TestCloseDrainsQueue(t *testing.T) {
	rc := newReceiver(t)
	release := make(chan struct{})
	var first sync.Once
	rc.extra = func(w http.ResponseWriter, r *http.Request) bool {
		first.Do(func() { <-release })
		return false
	}
	bus := events.New(events.Config{})
	defer bus.Close()
	keys := NewKeys(filepath.Join(t.TempDir(), KeyFile))
	_ = keys.Ensure()
	specs, _ := Specs([]string{rc.srv.URL}, nil, false)
	s, _ := New(Options{Endpoints: specs, Secret: keys.Secret, Bus: bus})
	s.Start()
	for range 5 {
		bus.Publish(events.Event{Session: "s", Type: "session.ready"})
	}
	rc.wait(1)
	waitFor(t, "queued", func() bool { return s.Stats().Queued == 4 })
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(release)
	}()
	s.Close(context.Background())
	if st := s.Stats(); st.Delivered != 5 || st.Abandoned != 0 {
		t.Errorf("stats %+v", st)
	}
}

func TestBoundedAndSlowResponses(t *testing.T) {
	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		for range 1 << 10 { // 64 MiB if read whole
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer huge.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	clk := &fakeClock{}
	h := newHarness(t, []string{huge.URL, slow.URL}, func(o *Options) {
		o.Timeout = 200 * time.Millisecond
		o.MaxAttempts = 2
		o.After = clk.After
	})
	start := time.Now()
	h.publish("s1", "session.ready", map[string]any{})
	waitFor(t, "both done", func() bool { st := h.s.Stats(); return st.Delivered == 1 && st.Failed == 1 })
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %v", d)
	}
	for _, ep := range h.s.Endpoints() {
		if ep.URL == MaskURL(slow.URL) && !strings.Contains(ep.LastError, "no answer within") {
			t.Errorf("slow endpoint error %q", ep.LastError)
		}
	}
}

func TestErrorsAndLogsHideURLAndSecret(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens there now
	u := "http://" + addr + "/hook/PATHTOKEN?token=QUERYTOKEN"
	clk := &fakeClock{}
	h := newHarness(t, []string{u}, func(o *Options) {
		o.After = clk.After
		o.MaxAttempts = 2
	})
	h.publish("s1", "session.ready", map[string]any{})
	waitFor(t, "failed", func() bool { return h.s.Stats().Failed == 1 })
	secret, _ := h.keys.Secret(EndpointID(u))
	info, _ := json.Marshal(h.s.Endpoints())
	for _, text := range []string{string(info), h.logText()} {
		for _, leak := range []string{"PATHTOKEN", "QUERYTOKEN", string(secret), SecretPrefix} {
			if strings.Contains(text, leak) {
				t.Errorf("%q leaks into %s", leak, text)
			}
		}
	}
	res, err := h.s.Test(context.Background(), EndpointID(u))
	if err != nil || res.OK || strings.Contains(res.Error, "TOKEN") {
		t.Errorf("test result %+v, %v", res, err)
	}
}

func TestTestDelivery(t *testing.T) {
	rc := newReceiver(t)
	h := newHarness(t, []string{rc.srv.URL}, nil)
	id := EndpointID(rc.srv.URL)
	res, err := h.s.Test(context.Background(), id)
	if err != nil || !res.OK || res.Status != 200 {
		t.Fatalf("Test = %+v, %v", res, err)
	}
	hits := rc.all()
	secret, _ := h.keys.Secret(id)
	if len(hits) != 1 || hits[0].header.Get(HeaderEventType) != TestEventType ||
		Verify(secret, hits[0].header.Get(HeaderSignature), hits[0].body, time.Now(), 0) != nil {
		t.Errorf("test delivery %+v", hits)
	}
	if _, err := h.s.Test(context.Background(), "wh_nope"); !errors.Is(err, ErrUnknownEndpoint) {
		t.Errorf("unknown id: %v", err)
	}
}

func TestLaggedSubscriptionCatchesUp(t *testing.T) {
	rc := newReceiver(t)
	bus := events.New(events.Config{})
	defer bus.Close()
	keys := NewKeys(filepath.Join(t.TempDir(), KeyFile))
	_ = keys.Ensure()
	specs, _ := Specs([]string{rc.srv.URL}, nil, false)
	s, _ := New(Options{Endpoints: specs, Secret: keys.Secret, Bus: bus, QueueSize: 10000})
	// Subscribe with a tiny buffer by hand: publish more than it holds before the dispatcher
	// runs, then let it catch up from the bus's history.
	sub := bus.Subscribe(s.filter, 1)
	for range 50 {
		bus.Publish(events.Event{Session: "s", Type: "session.ready"})
	}
	s.started.Store(true)
	s.startOnce.Do(func() {})
	for _, ep := range s.eps {
		s.wg.Add(1)
		go s.work(ep)
	}
	go s.dispatch(sub)
	waitFor(t, "all delivered", func() bool { return s.Stats().Delivered == 50 })
	s.Close(context.Background())
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// The cached key is not used once the file's mode makes it readable by others, and a key file
// replaced by a symbolic link after it was cached is refused.
func TestKeysRecheckedOnEveryUse(t *testing.T) {
	dir := t.TempDir()
	k := NewKeys(filepath.Join(dir, KeyFile))
	if err := k.Ensure(); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Secret("wh_1"); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(k.Path(), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Secret("wh_1"); err == nil {
		t.Error("cached key used after the file became readable by others")
	}
	if err := permtest.Chmod(k.Path(), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "elsewhere")
	if err := os.Rename(k.Path(), target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, k.Path()); err != nil {
		t.Skip(err)
	}
	if _, err := k.Secret("wh_1"); err == nil {
		t.Error("symbolic link accepted")
	}
	if f, err := openNoFollow(k.Path()); err == nil {
		f.Close()
		t.Error("openNoFollow followed a symbolic link")
	}
}
