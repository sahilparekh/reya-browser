package session

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
)

func TestMain(m *testing.M) {
	fakebrowser.RunIfRequested()
	os.Exit(m.Run())
}

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type harness struct {
	m     *Manager
	store *profile.Store
	bus   *events.Broker
	sub   events.Subscription
	clock *clock
	root  string
	o     Options
	// warns holds the manager's warnings (when the test did not set a logger): a browser close
	// that could not be confirmed is reported there, with its whole error.
	warns *syncBuf
}

// syncBuf is a buffer for a logger that several goroutines write to.
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// closeFailures returns the manager's warnings about browser closes that could not be confirmed
// (BROWSER_CLOSE_INCOMPLETE), each with its whole error and the close's timeline; "" when there
// were none.
func (h *harness) closeFailures() string {
	if h.warns == nil {
		return ""
	}
	var out []string
	for _, l := range strings.Split(h.warns.String(), "\n") {
		if strings.Contains(l, "could not be confirmed gone") || strings.Contains(l, string(launcher.CodeCloseIncomplete)) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// newHarness returns a manager on fake browsers under a fresh temp root. mod adjusts the
// options before the manager is created.
func newHarness(t *testing.T, mod func(*Options)) *harness {
	t.Helper()
	root := t.TempDir()
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	store, err := profile.Open(profile.Options{Root: filepath.Join(root, "profiles"), Bus: bus})
	if err != nil {
		t.Fatal(err)
	}
	ck := newClock()
	headless := true
	path := fakebrowser.Path(t)
	o := Options{
		Profiles:      store,
		EphemeralRoot: filepath.Join(root, "ephemeral"),
		DownloadsRoot: filepath.Join(root, "downloads"),
		RunDir:        filepath.Join(root, "run"),
		Bus:           bus,
		Resolve: func(_ context.Context, engine string) (browser.Binary, error) {
			return browser.Binary{Engine: engine, Path: path, Version: "140.0.7339.80", Major: 140}, nil
		},
		Launch: launcher.Options{
			Env:          fakebrowser.Env(fakebrowser.Config{}),
			StartTimeout: 15 * time.Second,
		},
		Supervise:    func(so *supervisor.Options) { so.HealthInterval = -1 },
		Defaults:     Config{Headless: &headless},
		ReapInterval: -1,
		Now:          ck.Now,
	}
	if mod != nil {
		mod(&o)
	}
	var warns *syncBuf
	if o.Logger == nil {
		warns = &syncBuf{}
		o.Logger = slog.New(slog.NewTextHandler(warns, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	m, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{m: m, store: store, bus: bus, clock: ck, root: root, o: o, warns: warns,
		sub: bus.Subscribe(events.Filter{Session: events.AllSessions}, 4096)}
	t.Cleanup(h.sub.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		m.Shutdown(ctx)
		// A close that could not confirm the browser gone is not a failure of the test by itself,
		// but what fails after it (the temporary directory that cannot be removed) needs its why.
		if f := h.closeFailures(); f != "" {
			t.Logf("browser closes that could not be confirmed:\n%s", f)
		}
	})
	return h
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// caller returns a caller with its own open connection.
func caller(owner string) (Caller, *Conn) {
	c := NewConn()
	return Caller{Owner: owner, Conn: c}, c
}

func (h *harness) create(t *testing.T, c Caller, cfg Config) *Session {
	t.Helper()
	began := time.Now()
	stuck := watchSlow(20 * time.Second)
	s, _, err := h.m.Create(ctxT(t), c, cfg)
	where := stuck()
	if err != nil {
		if where != "" {
			t.Logf("20s into this Create, which took %s, the test's goroutines were:\n%s", time.Since(began).Round(time.Millisecond), where)
		}
		t.Fatalf("Create(%+v) after %s: %v", cfg, time.Since(began).Round(time.Millisecond), err)
	}
	return s
}

// watchSlow records where the calling goroutine, and every goroutine inside the session,
// supervisor or launcher packages, stands if the returned function is not called within d. That
// function stops the watch and returns the record ("" when it was called in time). It is how a
// Create that outlives its deadline says what it was waiting for.
func watchSlow(d time.Duration) (stop func() string) {
	self := goroutineHeader()
	done := make(chan struct{})
	out := make(chan string, 1)
	go func() {
		select {
		case <-done:
			out <- ""
		case <-time.After(d):
			buf := make([]byte, 8<<20)
			buf = buf[:runtime.Stack(buf, true)]
			var keep []string
			size := 0
			for _, g := range strings.Split(string(buf), "\n\n") {
				own := strings.HasPrefix(g, self)
				inside := strings.Contains(g, "/internal/launcher.") || strings.Contains(g, "/internal/supervisor.") ||
					strings.Contains(g, "/internal/session.(*Manager)")
				if !own && !inside {
					continue
				}
				if !own && size > 48<<10 {
					continue
				}
				if own {
					g = "(the caller) " + g
				}
				keep = append(keep, g)
				size += len(g)
			}
			out <- strings.Join(keep, "\n\n")
		}
	}()
	return func() string {
		close(done)
		return <-out
	}
}

// goroutineHeader is the "goroutine N " prefix of the calling goroutine's stack.
func goroutineHeader() string {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	f := strings.Fields(string(buf))
	if len(f) < 2 {
		return "goroutine ? "
	}
	return f[0] + " " + f[1] + " "
}

// drive runs an empty driving call.
func (h *harness) drive(t *testing.T, c Caller, ref string) ([]Notice, error) {
	t.Helper()
	return h.m.Use(ctxT(t), c, ref, Drive, nil)
}

func wantCode(t *testing.T, err error, code action.Code) {
	t.Helper()
	if got := action.CodeOf(err); got != code {
		t.Fatalf("error = %v (code %q), want code %q", err, got, code)
	}
}

func hasNotice(ns []Notice, typ, contains string) bool {
	for _, n := range ns {
		if n.Type == typ && strings.Contains(n.Text, contains) {
			return true
		}
	}
	return false
}

// event waits for the next event of type typ (optionally for one session) and decodes it.
func (h *harness) event(t *testing.T, typ, session string) map[string]any {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case e, ok := <-h.sub.C():
			if !ok {
				t.Fatalf("subscription ended waiting for %s: %v", typ, h.sub.Err())
			}
			if e.Type != typ || (session != "" && e.Session != session) {
				continue
			}
			var d map[string]any
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			return d
		case <-timeout:
			t.Fatalf("no %s event for %q", typ, session)
		}
	}
}

func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func (h *harness) leaseOwner(s *Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease == nil {
		return ""
	}
	return s.lease.Owner
}
