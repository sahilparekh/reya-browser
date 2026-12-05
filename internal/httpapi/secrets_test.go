package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// fakeSessions lists fixed sessions and records closes.
type fakeSessions struct {
	mu     sync.Mutex
	list   []session.Info
	closes []string
}

func (f *fakeSessions) List(session.Caller) session.ListResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	return session.ListResult{Sessions: append([]session.Info(nil), f.list...)}
}

func (f *fakeSessions) CloseSession(_ context.Context, c session.Caller, ref string, force bool) (session.CloseResult, []session.Notice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, i := range f.list {
		if i.ID == ref || i.Name == ref {
			f.closes = append(f.closes, fmt.Sprintf("%s/force=%v/human=%v", i.Name, force, c.Human))
			return session.CloseResult{Closed: i.ID, Name: i.Name, Reason: "requested"}, nil, nil
		}
	}
	return session.CloseResult{}, nil, action.New(session.CodeNotFound, "there is no session "+ref, "")
}

// CanRead finds a session by id or name and applies the private-reads rule as a manager with
// private reads on does: a session leased to another live owner is refused. Tests that set a
// lease on the fake turn private reads on in the server too.
func (f *fakeSessions) CanRead(c session.Caller, ref string) (session.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, i := range f.list {
		if i.ID == ref || strings.EqualFold(i.Name, ref) {
			if l := i.Lease; l != nil && l.OwnerAlive && l.Owner != c.Owner {
				return session.Info{}, action.New(session.CodeLeased, "session "+i.Name+" is leased", "")
			}
			return i, nil
		}
	}
	return session.Info{}, action.New(session.CodeNotFound, "there is no session "+ref, "")
}

func (f *fakeSessions) closed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.closes...)
}

func (f *fakeSessions) set(list ...session.Info) {
	f.mu.Lock()
	f.list = list
	f.mu.Unlock()
}

// hostService starts an engine whose secrets come from the host. No browser is started.
func hostService(t *testing.T, source string, log *slog.Logger) *runtime.Service {
	t.Helper()
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	cfg.Secrets.Source = source
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	svc, err := runtime.New(context.Background(), runtime.Options{Config: cfg, Dirs: dirs, Version: "test", NoVault: true, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(ctx)
	})
	return svc
}

const (
	handedValue  = "Handed-Over-Value-9931"
	handedValue2 = "Second-Handed-Value-4417"
)

func TestSecretsHandOver(t *testing.T) {
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := hostService(t, runtime.SourceHost, log)
	// The runtime registers a session with the store when it starts; the fake list stands in
	// for the manager.
	svc.HostSecrets().Open("s_aaa", "work")
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) {
		o.Sessions = fs
		o.Secrets = svc.HostSecrets()
		o.Logger = log
		o.Mask = svc.Mask
	})
	var all strings.Builder
	put := func(path, body string) resp {
		r := f.do(req{method: "PUT", path: path, body: body, token: opTok})
		all.WriteString(r.body)
		return r
	}
	body := `[{"name":"host_pass","value":"` + handedValue + `","domains":["app.test"]},
		{"name":"API_KEY","kind":"api_key","value":"` + handedValue2 + `","any_domain":true}]`
	r := put("/v1/sessions/work/secrets", body)
	if r.status != 200 || !r.env.OK || r.env.Session != "work" {
		t.Fatalf("hand-over: %d %s", r.status, r.body)
	}
	var d struct {
		Secrets []string `json:"secrets"`
		Count   int      `json:"count"`
	}
	if err := json.Unmarshal(r.env.Data, &d); err != nil || d.Count != 2 || strings.Join(d.Secrets, ",") != "API_KEY,HOST_PASS" {
		t.Fatalf("answer: %s", r.body)
	}
	h := svc.HostSecrets()
	if !h.Knows("work", "HOST_PASS") || !h.Knows("work", "API_KEY") || h.Knows("other", "HOST_PASS") {
		t.Fatal("the secrets did not reach the session")
	}
	if got := svc.Mask("typed " + handedValue); strings.Contains(got, handedValue) {
		t.Errorf("a handed-over value is not masked: %q", got)
	}
	// By id, replacing the set.
	if r := put("/v1/sessions/s_aaa/secrets", `[{"name":"HOST_PASS","value":"`+handedValue2+`x","domains":["app.test"]}]`); r.status != 200 {
		t.Fatalf("replace by id: %d %s", r.status, r.body)
	}
	if h.Knows("work", "API_KEY") || !h.Knows("work", "HOST_PASS") {
		t.Error("a hand-over did not replace the set")
	}
	// Refusals name entries, never values.
	for _, c := range []struct{ body, ctype, code string }{
		{`[{"name":"X1","value":"` + handedValue + `"}]`, "", "INVALID_PARAMS"},                                        // no domains
		{`[{"name":"X1","value":"` + handedValue + `","domains":["*"]}]`, "", "INVALID_PARAMS"},                        // * without any_domain
		{`[{"name":"X1","value":"` + handedValue + `","domains":["a.test"],"extra":1}]`, "", "INVALID_PARAMS"},         // unknown field
		{`{"name":"X1","value":"` + handedValue + `"}`, "", "INVALID_PARAMS"},                                          // not a list
		{`[{"name":"X1","value":"abc","domains":["a.test"]}]`, "", "INVALID_PARAMS"},                                   // too short to mask
		{`[{"name":"X1","value":"` + handedValue + `","domains":["a.test"]}]`, "text/plain", "UNSUPPORTED_MEDIA_TYPE"}, // not JSON
	} {
		r := f.do(req{method: "PUT", path: "/v1/sessions/work/secrets", body: c.body, ctype: c.ctype, token: opTok})
		all.WriteString(r.body)
		if r.code() != c.code {
			t.Errorf("%s: %d %s", c.body, r.status, r.body)
		}
	}
	if r := put("/v1/sessions/nope/secrets", body); r.status != 404 || r.code() != "SESSION_NOT_FOUND" {
		t.Errorf("unknown session: %d %s", r.status, r.body)
	}
	big := `[{"name":"X1","value":"` + strings.Repeat("v", 300<<10) + `","domains":["a.test"]}]`
	if r := put("/v1/sessions/work/secrets", big); r.status != 413 {
		t.Errorf("oversized hand-over: %d", r.status)
	}
	// The agent token cannot hand over or clear.
	if r := f.do(req{method: "PUT", path: "/v1/sessions/work/secrets", body: body, token: agentTok}); r.status != 403 {
		t.Errorf("agent hand-over: %d", r.status)
	}
	if !h.Knows("work", "HOST_PASS") {
		t.Error("a refused hand-over changed the set")
	}
	// Clearing.
	r = f.do(req{method: "DELETE", path: "/v1/sessions/work/secrets", token: opTok})
	if r.status != 200 || h.Knows("work", "HOST_PASS") {
		t.Errorf("clear: %d %s", r.status, r.body)
	}
	all.WriteString(r.body)
	for _, v := range []string{handedValue, handedValue2} {
		if strings.Contains(all.String(), v) {
			t.Errorf("a secret value reached a response")
		}
		if strings.Contains(logs.String(), v) {
			t.Errorf("a secret value reached the log:\n%s", logs.String())
		}
	}
	if !strings.Contains(logs.String(), "host secrets handed over") {
		t.Error("the hand-over is not in the log")
	}
}

// A session can close while its hand-over runs, and a new session can take its name. Whichever
// comes first, the secrets never reach the new session.
func TestSecretsSessionClosedMeanwhile(t *testing.T) {
	for _, closeFirst := range []bool{true, false} {
		svc := hostService(t, runtime.SourceHost, nil)
		h := svc.HostSecrets()
		h.Open("s_aaa", "work")
		fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
		// The runtime's part of a close and a new start: forget the old id, register the new one.
		replace := func() {
			h.Forget("s_aaa")
			h.Open("s_bbb", "work")
			fs.set(session.Info{ID: "s_bbb", Name: "work"})
		}
		store := &closingStore{HostSecrets: h, before: closeFirst, hook: replace}
		f := newFixture(t, func(o *Options) {
			o.Sessions = fs
			o.Secrets = store
		})
		r := f.do(req{method: "PUT", path: "/v1/sessions/work/secrets", token: opTok,
			body: `[{"name":"HOST_PASS","value":"` + handedValue + `","domains":["app.test"]}]`})
		if closeFirst && (r.status != 404 || r.code() != "SESSION_NOT_FOUND") {
			t.Errorf("a hand-over to a session that closed first: %d %s", r.status, r.body)
		}
		if strings.Contains(r.body, handedValue) {
			t.Error("the answer shows the value")
		}
		if h.Knows("work", "HOST_PASS") || h.Knows("s_bbb", "HOST_PASS") || h.Knows("s_aaa", "HOST_PASS") {
			t.Errorf("close first %v: the secrets outlived their session", closeFirst)
		}
	}
}

// closingStore runs hook once, before or after the first Set, as if the session closed and
// another of the same name opened while the hand-over ran.
type closingStore struct {
	*runtime.HostSecrets
	before bool
	hook   func()
	once   sync.Once
}

func (c *closingStore) Set(id string, list []runtime.HostSecret) error {
	if c.before {
		c.once.Do(c.hook)
	}
	err := c.HostSecrets.Set(id, list)
	c.once.Do(c.hook)
	return err
}

func TestSecretsOffWithoutHostSource(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Sessions = &fakeSessions{list: []session.Info{{ID: "s_a", Name: "a"}}} })
	r := f.do(req{method: "PUT", path: "/v1/sessions/a/secrets", body: `[]`, token: opTok})
	if r.status != 409 || r.code() != "HOST_SECRETS_OFF" {
		t.Errorf("host secrets off: %d %s", r.status, r.body)
	}
}
