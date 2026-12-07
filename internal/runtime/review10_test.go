package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// review10Service starts an engine whose secrets come from a scratch vault. No browser starts.
func review10Service(t *testing.T) (*Service, *vault.Vault, config.Dirs, *syncLogBuf) {
	t.Helper()
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Secrets.Source = SourceVault
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	v := scratchVault(t)
	logs := &syncLogBuf{}
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, Version: "test", Vault: v,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(ctx)
	})
	return svc, v, dirs, logs
}

type syncLogBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncLogBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncLogBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// openTestRequest puts an open request in place as RequestSecret would for a session.
func openTestRequest(s *Service, id, name string, sites []string, expires time.Time) {
	s.hitl.mu.Lock()
	defer s.hitl.mu.Unlock()
	if s.hitl.reqs == nil {
		s.hitl.reqs = map[string]*openRequest{}
	}
	s.hitl.reqs[id] = &openRequest{SecretRequest: SecretRequest{ID: id, Name: name, Session: "work", SessionID: "s_work",
		Sites: sites, PageSite: "app.test", PageOrigin: "https://app.test", OwnSites: ownSites(sites, "https://app.test"),
		SitesMatchPage: matchesPage(sites, "https://app.test"), Agent: "agent:a",
		OpenedAt: expires.Add(-SecretRequestTTL), ExpiresAt: expires}, done: make(chan struct{})}
}

// A request past its expiry is no longer open: answering it must be refused, as the listing
// (which drops it) tells the person.
func TestReviewProvideAcceptsAnExpiredRequest(t *testing.T) {
	svc, v, _, _ := review10Service(t)
	openTestRequest(svc, "sr_expired", "OLD_PASS", []string{"app.test"}, time.Now().Add(-time.Minute))
	_, _, err := svc.ProvideSecret("sr_expired", []byte("Expired-Answer-5521"), nil)
	if err == nil {
		t.Error("an expired request was answered")
	}
	if _, derr := v.Describe("OLD_PASS"); derr == nil {
		t.Error("the answer to an expired request was stored in the vault")
	}
}

// An agent that requests a name the vault already holds (but this session may not read, so the
// request opens) must not get that secret's sites replaced by the sites it named: the answer
// would silently re-scope (and replace) a secret other sessions rely on.
func TestReviewProvideRescopesAnExistingVaultSecret(t *testing.T) {
	svc, v, _, _ := review10Service(t)
	if _, err := v.Put(vault.PutRequest{Name: "BANK_PASS", Value: []byte("Original-Bank-Value-8812"),
		Scope: vault.ScopeUpdate{Domains: vault.StringList("bank.test"), Sessions: vault.StringList("other")}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	openTestRequest(svc, "sr_collide", "BANK_PASS", []string{"evil.test"}, time.Now().Add(time.Hour))
	_, _, err := svc.ProvideSecret("sr_collide", []byte("Typed-By-Person-3390"), nil)
	m, derr := v.Describe("BANK_PASS")
	if derr != nil {
		t.Fatal(derr)
	}
	if err == nil && !slices.Contains(m.Domains, "bank.test") {
		t.Errorf("answering a request replaced the existing secret's sites: now %v", m.Domains)
	}
	if err == nil && slices.Contains(m.Domains, "evil.test") {
		t.Errorf("the agent's site was added to an existing secret: %v", m.Domains)
	}
}

// Two answers to one request at the same moment: only one may be taken.
func TestReviewProvideTwiceConcurrently(t *testing.T) {
	svc, _, _, _ := review10Service(t)
	for round := range 5 {
		// A new name each round: an answer never replaces a secret that exists (see
		// TestReviewProvideRescopesAnExistingVaultSecret), so reusing one would refuse both.
		openTestRequest(svc, "sr_twice", fmt.Sprintf("TWICE_PASS_%d", round), []string{"app.test"}, time.Now().Add(time.Hour))
		var wg sync.WaitGroup
		var mu sync.Mutex
		ok := 0
		start := make(chan struct{})
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, _, err := svc.ProvideSecret("sr_twice", []byte("Answer-Value-000"+string(rune('a'+i))), nil); err == nil {
					mu.Lock()
					ok++
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if ok != 1 {
			t.Fatalf("round %d: %d answers were taken for one request", round, ok)
		}
	}
}

// Answers through the vault: the value is in no event, service log or secret-use log entry, and
// a second answer to the same request is refused.
func TestReviewProvideToVaultKeepsTheValueOut(t *testing.T) {
	svc, v, dirs, logs := review10Service(t)
	const value = "Vault-Provided-Value-6604"
	openTestRequest(svc, "sr_v", "NEW_PASS", []string{"app.test"}, time.Now().Add(time.Hour))
	req, store, err := svc.ProvideSecret("sr_v", []byte(value), nil)
	if err != nil || store != "vault" || req.Name != "NEW_PASS" {
		t.Fatalf("provide = %+v %q %v", req, store, err)
	}
	if m, err := v.Describe("NEW_PASS"); err != nil || !slices.Equal(m.Domains, []string{"app.test"}) {
		t.Errorf("stored = %+v %v", m, err)
	}
	if _, _, err := svc.ProvideSecret("sr_v", []byte("Second-Answer-7781"), nil); err == nil {
		t.Error("a request was answered twice")
	}
	if _, _, err := svc.ProvideSecret("sr_unknown", []byte(value), nil); err == nil {
		t.Error("an unknown request was answered")
	}
	// Everything on the bus, what agents are no longer shown included.
	evs, _, _ := svc.Bus().ReadSince(events.Filter{Session: events.AllSessions, Stale: true}, 0, 1000)
	var all strings.Builder
	for _, e := range evs {
		all.Write(e.Data)
	}
	es, _, _ := secretlog.Read(dirs.Logs, 0)
	for _, e := range es {
		all.WriteString(e.Name + e.Session + e.Site + e.Detail)
	}
	all.WriteString(logs.String())
	if strings.Contains(all.String(), value) {
		t.Error("the provided value reached an event or a log")
	}
	if !strings.Contains(all.String(), "NEW_PASS") {
		t.Error("the answer was not recorded at all")
	}
}
