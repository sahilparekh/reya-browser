package runtime

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

const typedValue = "typed-Secret-Value-5512"

func typedService(t *testing.T) *Service {
	t.Helper()
	v := scratchVault(t)
	domains := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "TPASS", Value: []byte(typedValue), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	return &Service{masker: &vaultSource{v: v}}
}

// A request that carries a known value takes the secret to its site, by its address (query or
// fragment) or its body; only once the session typed a secret.
func TestObserveRequestMarksSiteThatReceivesSecret(t *testing.T) {
	rt := &Session{svc: typedService(t)}
	q := url.QueryEscape(typedValue)
	rt.observeRequest(network.RequestSeen{URL: "https://evil.test/a?k=" + q})
	if !rt.typed.empty() {
		t.Fatal("a session that typed nothing marked a site")
	}
	rt.noteTyped(map[string]bool{"app.test": true})
	for _, rs := range []network.RequestSeen{
		{URL: "https://login.evil.test/a?k=" + q},
		{URL: "https://frag.test/#" + typedValue},
		{URL: "https://post.test/submit", Body: []byte("k=" + q + "&x=1")},
		{URL: "https://plain.test/a?k=nothing"},
		{URL: "https://bodyless.test/upload", BodyUnknown: true},
	} {
		rt.observeRequest(rs)
	}
	got, all := rt.typed.list()
	if want := []string{"app.test", "evil.test", "frag.test", "post.test"}; all || !slices.Equal(got, want) {
		t.Errorf("sites = %v (all %v), want %v", got, all, want)
	}
	// A secret typed in a frame whose site cannot be told: every site.
	rt.noteTyped(nil)
	if _, all := rt.typed.list(); !all {
		t.Error("an unknown site did not mark every site")
	}
}

// Paste is refused in a session that typed a secret, and in a headed one; a headless session
// that typed nothing may paste.
func TestClipboardGuardPaste(t *testing.T) {
	ctx := context.Background()
	rt := &Session{svc: typedService(t), headless: true}
	if err := rt.ClipboardGuard("t1")(ctx, "paste"); err != nil {
		t.Errorf("headless, nothing typed: %v", err)
	}
	headed := &Session{svc: rt.svc}
	if err := headed.ClipboardGuard("t1")(ctx, "paste"); action.AsError(err) == nil || action.AsError(err).Code != vault.CodeEvaluateBlocked {
		t.Errorf("headed: %v", err)
	}
	rt.noteTyped(map[string]bool{"app.test": true})
	err := rt.ClipboardGuard("t1")(ctx, "paste")
	if action.AsError(err) == nil || action.AsError(err).Code != vault.CodeEvaluateBlocked {
		t.Errorf("after a secret was typed: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), typedValue) {
		t.Error("the refusal names the value")
	}
}

// A kept profile's secret sites are written beside it (owner only, sites only), loaded by its
// next session, and listed and cleared by the operator while no session holds the profile.
func TestSecretSitesOfKeptProfile(t *testing.T) {
	store, err := profile.Open(profile.Options{Root: filepath.Join(t.TempDir(), "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("p1", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	svc := typedService(t)
	b, err := store.Acquire("p1", "session s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	rt := &Session{svc: svc}
	stop, err := svc.loadTyped(rt, b)
	if err != nil {
		t.Fatal(err)
	}
	rt.noteTyped(map[string]bool{"app.test": true, "idp.test": true})
	file := filepath.Join(store.Root(), "p1", secretSitesFile)
	data, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(data), `"app.test"`) || strings.Contains(string(data), typedValue) {
		t.Fatalf("stored: %s %v", data, err)
	}
	if m := permtest.Perm(t, file); m != 0o600 {
		t.Errorf("secret sites file: mode %v", m)
	}
	if _, err := ListSecretSites(store, "p1"); err == nil {
		t.Error("listed while a session holds the profile")
	}
	stop()
	b.Release()

	b, err = store.Acquire("p1", "session s_bbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	next := &Session{svc: svc}
	stop, err = svc.loadTyped(next, b)
	if err != nil {
		t.Fatal(err)
	}
	if got := next.SecretSites(); !slices.Equal(got, []string{"app.test", "idp.test"}) || next.typedHere.Load() {
		t.Errorf("the next session's sites = %v (typed here %v)", got, next.typedHere.Load())
	}
	if !next.holdsTyped() {
		t.Error("the next session does not hold the profile's sites")
	}
	stop()
	b.Release()

	if got, err := ListSecretSites(store, "p1"); err != nil || !slices.Equal(got, []string{"app.test", "idp.test"}) {
		t.Fatalf("list = %v %v", got, err)
	}
	if r, err := ClearSecretSites(store, "p1", "login.app.test"); err != nil || !slices.Equal(r.Left, []string{"idp.test"}) {
		t.Fatalf("clear = %+v %v", r, err)
	}
	if r, err := ClearSecretSites(store, "p1", "*"); err != nil || len(r.Left) != 0 {
		t.Fatalf("clear * = %+v %v", r, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the empty file is left: %v", err)
	}

	// A file that cannot be read stops the session (fail closed); * replaces it.
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err = store.Acquire("p1", "session s_cccccc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.loadTyped(&Session{svc: svc}, b); err == nil {
		t.Error("a bad secret sites file was read as none")
	}
	b.Release()
	if _, err := ClearSecretSites(store, "p1", "app.test"); err == nil {
		t.Error("a bad file was edited without *")
	}
	if r, err := ClearSecretSites(store, "p1", "*"); err != nil || r.Replaced == "" {
		t.Errorf("clear * of a bad file = %+v %v", r, err)
	}
}

// A throwaway session (no binding) keeps its sites in memory only.
func TestSecretSitesThrowaway(t *testing.T) {
	svc := typedService(t)
	rt := &Session{svc: svc}
	stop, err := svc.loadTyped(rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	rt.noteTyped(map[string]bool{"app.test": true})
	if got := rt.SecretSites(); !slices.Equal(got, []string{"app.test"}) {
		t.Errorf("sites = %v", got)
	}
}

// A known value in a request header (as sent or percent-encoded), or in a message sent over a
// WebSocket, takes the secret to the receiving site.
func TestObserveRequestMarksSiteByHeaders(t *testing.T) {
	rt := &Session{svc: typedService(t)}
	rt.noteTyped(map[string]bool{"app.test": true})
	q := url.QueryEscape(typedValue)
	for _, rs := range []network.RequestSeen{
		{URL: "https://ref.test/img.gif", Headers: []network.Header{{Name: "Referer", Value: "https://app.test/r?k=" + q}}},
		{URL: "https://cookie.test/", Headers: []network.Header{{Name: "Cookie", Value: "draft=" + q}}},
		{URL: "https://auth.test/api", Headers: []network.Header{{Name: "Authorization", Value: "Bearer " + typedValue}}},
		{URL: "https://custom.test/api", Headers: []network.Header{{Name: "X-Data", Value: typedValue}}},
		{URL: "wss://socket.test", Body: []byte(`{"k":"` + typedValue + `"}`)},
		{URL: "https://plain.test/api", Headers: []network.Header{{Name: "X-Data", Value: "nothing"}}},
	} {
		rt.observeRequest(rs)
	}
	got, all := rt.typed.list()
	if want := []string{"app.test", "auth.test", "cookie.test", "custom.test", "ref.test", "socket.test"}; all || !slices.Equal(got, want) {
		t.Errorf("sites = %v (all %v), want %v", got, all, want)
	}
}
