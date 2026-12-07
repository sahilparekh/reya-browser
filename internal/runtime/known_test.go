package runtime

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// The host's secrets move the clock when the mask comes to know a value it did not know, and
// only then: the same values handed over again, handed to another session, or taken away move
// nothing.
func TestHostSecretsMoveTheClockForANewValueOnly(t *testing.T) {
	h, _ := newHost(t)
	h.clock = epoch.New()
	moved := func(what string, want bool, do func() error) {
		t.Helper()
		at := h.clock.Now()
		if err := do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := !h.clock.Fresh(at); got != want {
			t.Errorf("%s: the clock moved = %v, want %v", what, got, want)
		}
		if !h.clock.Fresh(h.clock.Now()) {
			t.Errorf("%s: the clock is not at rest", what)
		}
	}
	pass := HostSecret{Name: "APP_PASS", Value: hostValue, Domains: []string{"app.test"}}
	other := HostSecret{Name: "OTHER", Value: "0ther-Host-Value-55", Domains: []string{"app.test"}}
	moved("a first value handed to a session", true, func() error { return h.Set(sid("work"), []HostSecret{pass}) })
	moved("the same value handed over again", false, func() error { return h.Set(sid("work"), []HostSecret{pass}) })
	moved("the same value granted to a connection", false, func() error { return h.Grant("owner:a", []HostSecret{pass}) })
	moved("a grant reaching another session", false, func() error { h.Attach("owner:a", sid("play")); return nil })
	moved("the same value under another name", false, func() error {
		return h.Set(sid("other"), []HostSecret{{Name: "SAME", Value: hostValue, Domains: []string{"app.test"}}})
	})
	moved("a second value added to a session", true, func() error { return h.Add(sid("work"), other) })
	moved("a new value granted to a connection", true, func() error {
		return h.Grant("owner:b", []HostSecret{{Name: "THIRD", Value: "Th1rd-Host-Value-77", Domains: []string{"app.test"}}})
	})
	moved("a session forgotten", false, func() error { h.Forget(sid("play")); return nil })
	moved("a grant taken back", false, func() error { h.Revoke("owner:b"); return nil })
	moved("a session's secrets taken away", false, func() error { return h.Set(sid("work"), nil) })
}

// The service has one clock, moved by every way it learns a value: a secret added to the
// vault, and a secret handed over by the program that runs it. Its event log shares the clock,
// so an event from before either is not read back by an agent afterwards.
func TestServiceCountsEveryNewValue(t *testing.T) {
	dirs := telemetryDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Secrets.Source = SourceVaultHost
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	v := scratchVault(t)
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, Version: "test", Vault: v})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close(context.Background()) })

	known := svc.Known()
	agent := events.Filter{Session: "s_x"}
	seen := func() (int, int) {
		p := svc.Bus().Read(agent, 0, 0)
		return len(p.Events), p.Hidden
	}
	pub := func(text string) {
		raw, _ := json.Marshal(map[string]any{"text": text})
		svc.Bus().Publish(events.Event{Session: "s_x", Type: "test.note", Data: raw})
	}
	pub("58213376 58213377 58213378")
	if n, hidden := seen(); n != 1 || hidden != 0 {
		t.Fatalf("before any change: %d events, %d hidden", n, hidden)
	}

	at := known.Now()
	domains := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "LATE_PIN", Value: []byte("58213377"), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	if known.Fresh(at) {
		t.Fatal("a secret added to the vault did not move the service's clock")
	}
	if n, hidden := seen(); n != 0 || hidden != 1 {
		t.Fatalf("after a secret was added: %d events, %d hidden; want 0, 1", n, hidden)
	}
	pub("after the first")
	if n, hidden := seen(); n != 1 || hidden != 1 {
		t.Fatalf("an event after the change: %d events, %d hidden; want 1, 1", n, hidden)
	}

	at = known.Now()
	if err := svc.HostSecrets().Grant("owner:a", []HostSecret{{Name: "HOST_PASS", Value: hostValue, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	if known.Fresh(at) {
		t.Fatal("a secret handed over by the host did not move the service's clock")
	}
	if n, hidden := seen(); n != 0 || hidden != 2 {
		t.Fatalf("after a secret was granted: %d events, %d hidden; want 0, 2", n, hidden)
	}
	// The operator's readers keep all of it.
	if p := svc.Bus().Read(events.Filter{Session: "s_x", Stale: true}, 0, 0); len(p.Events) != 2 {
		t.Fatalf("the operator's read: %d events, want 2", len(p.Events))
	}
}
