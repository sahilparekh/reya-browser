package apikey

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	if err := permtest.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return Open(filepath.Join(dir, FileName)), dir
}

// grepDir reports whether any file under dir holds s.
func grepDir(t *testing.T, dir, s string) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		if bytes.Contains(b, []byte(s)) {
			found = true
		}
		return nil
	})
	return found
}

func TestKeyShape(t *testing.T) {
	id, k, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if len(k) != KeyLen || !strings.HasPrefix(k, Prefix+id+"_") || IDOf(k) != id {
		t.Fatalf("key %d chars, id %q", len(k), id)
	}
	_, k2, _ := Generate()
	if k == k2 {
		t.Fatal("two keys are equal")
	}
	for _, bad := range []string{"", k[:len(k)-1], k + "x", "rbk_" + strings.Repeat("G", 16) + k[20:],
		strings.Replace(k, "_", "-", 2), strings.ToUpper(k[:20]) + k[20:]} {
		if _, ok := parse(bad); ok {
			t.Errorf("parsed %q", bad)
		}
	}
}

// The whole lifecycle: create (shown once, stored as a digest only), authenticate, list, rotate
// (same id, old secret dead), revoke (record kept, digest gone), expiry.
func TestLifecycle(t *testing.T) {
	st, dir := newStore(t)
	k, whole, err := st.Create(Spec{Name: "CI-Runner", Restrict: Restrictions{Tools: []string{"open", "snapshot"}}})
	if err != nil {
		t.Fatal(err)
	}
	if k.Name != "ci-runner" || k.Role != RoleAgent || k.Generation != 1 || IDOf(whole) != k.ID {
		t.Fatalf("created %+v", k)
	}
	// Hash only: the key is in no file, the digest is.
	if grepDir(t, dir, whole) || grepDir(t, dir, whole[len(Prefix)+idLen+1:]) {
		t.Fatal("the key or its secret is stored")
	}
	if !grepDir(t, dir, k.Hash) {
		t.Fatal("the digest is not stored")
	}
	fi, err := os.Stat(st.Path())
	if err != nil || permtest.Perm(t, st.Path()) != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	got, why := st.Authenticate(whole)
	if why != "" || got.ID != k.ID {
		t.Fatalf("authenticate: %v %q", got, why)
	}
	// The record a list shows has no digest.
	b, _ := json.Marshal(got.Info(time.Now()))
	if strings.Contains(string(b), k.Hash) || strings.Contains(string(b), "hash") {
		t.Fatalf("info carries the digest: %s", b)
	}
	// Same name twice is refused while the first is active.
	if _, _, err := st.Create(Spec{Name: "ci-runner"}); err == nil {
		t.Fatal("a second active key with the same name")
	}

	r, whole2, err := st.Rotate("ci-runner")
	if err != nil {
		t.Fatal(err)
	}
	if r.ID != k.ID || r.Generation != 2 || whole2 == whole || IDOf(whole2) != k.ID {
		t.Fatalf("rotated %+v", r)
	}
	if _, why := st.Authenticate(whole); why != FailMismatch {
		t.Fatalf("old secret after rotation: %q", why)
	}
	if _, why := st.Authenticate(whole2); why != "" {
		t.Fatalf("new secret: %q", why)
	}
	if !st.Valid(k.ID, 2) || st.Valid(k.ID, 1) {
		t.Fatal("generation check")
	}

	rv, err := st.Revoke(k.ID)
	if err != nil || rv.Revoked == nil || rv.Hash != "" {
		t.Fatalf("revoke: %+v %v", rv, err)
	}
	if _, why := st.Authenticate(whole2); why != FailRevoked {
		t.Fatalf("revoked key: %q", why)
	}
	if grepDir(t, dir, r.Hash) {
		t.Fatal("a revoked key's digest is kept")
	}
	if _, err := st.Revoke(k.ID); err == nil {
		t.Fatal("revoked twice")
	}
	if _, _, err := st.Rotate(k.ID); err == nil {
		t.Fatal("rotated a revoked key")
	}
	all, err := st.All()
	if err != nil || len(all) != 1 || all[0].Status(time.Now()) != StatusRevoked {
		t.Fatalf("all: %+v %v", all, err)
	}
	// The name is free again.
	if _, _, err := st.Create(Spec{Name: "ci-runner"}); err != nil {
		t.Fatal(err)
	}

	// Expiry, with the store's clock.
	now := time.Now()
	exp := now.Add(time.Hour)
	e, ew, err := st.Create(Spec{Name: "short", Expires: &exp})
	if err != nil {
		t.Fatal(err)
	}
	if _, why := st.Authenticate(ew); why != "" {
		t.Fatal(why)
	}
	st.SetClock(func() time.Time { return now.Add(2 * time.Hour) })
	if _, why := st.Authenticate(ew); why != FailExpired {
		t.Fatalf("expired key: %q", why)
	}
	if st.Valid(e.ID, -1) {
		t.Fatal("an expired key is valid")
	}
	past := now.Add(-time.Minute)
	st.SetClock(time.Now)
	if _, _, err := st.Create(Spec{Name: "past", Expires: &past}); err == nil {
		t.Fatal("a key that expired already")
	}
}

// Every refused key costs the same and says nothing to the caller; the operator learns why.
func TestRefusals(t *testing.T) {
	st, _ := newStore(t)
	k, whole, err := st.Create(Spec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	_, other, _ := Generate()
	wrongSecret := Prefix + k.ID + other[len(Prefix)+idLen:]
	for tok, want := range map[string]Failure{
		"":          FailMalformed,
		"rbk_short": FailMalformed,
		"not-a-key": FailMalformed,
		other:       FailUnknown,
		wrongSecret: FailMismatch,
		whole + " ": FailMalformed,
	} {
		if got, why := st.Authenticate(tok); why != want || got.ID != "" {
			t.Errorf("%q: %q, want %q", tok, why, want)
		}
	}
}

func TestOperatorRoleRefused(t *testing.T) {
	st, _ := newStore(t)
	if _, _, err := st.Create(Spec{Name: "x", Role: "operator"}); err == nil || !strings.Contains(err.Error(), "operator token") {
		t.Fatalf("operator role: %v", err)
	}
	for _, n := range []string{"", "-x", "a b", strings.Repeat("a", 64), "naïve"} {
		if _, _, err := st.Create(Spec{Name: n}); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}

func TestRestrictions(t *testing.T) {
	st, _ := newStore(t)
	known := func(n string) bool { return n == "open" || n == "snapshot" }
	k, _, err := st.Create(Spec{Name: "r", KnownTool: known, Restrict: Restrictions{
		CIDRs: []string{"10.1.2.3", "192.168.0.0/16", "2001:db8::/32", "::ffff:10.9.9.9"}, Tools: []string{"Open", "open", "snapshot"},
		MaxSessions: 2, Profiles: []string{"Work", "work"}, Rate: 60}})
	if err != nil {
		t.Fatal(err)
	}
	r := k.Restrict
	if strings.Join(r.CIDRs, " ") != "10.1.2.3/32 192.168.0.0/16 2001:db8::/32 10.9.9.9/32" ||
		strings.Join(r.Tools, ",") != "open,snapshot" || strings.Join(r.Profiles, ",") != "work" {
		t.Fatalf("normalized %+v", r)
	}
	for addr, want := range map[string]bool{"10.1.2.3": true, "10.1.2.4": false, "192.168.44.1": true, "2001:db8::1": true,
		"::ffff:192.168.1.1": true, "8.8.8.8": false} {
		if got := r.AllowsAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: %v", addr, got)
		}
	}
	if r.AllowsAddr(netip.Addr{}) {
		t.Error("an unknown address passed a network list")
	}
	if !(Restrictions{}).AllowsAddr(netip.Addr{}) {
		t.Error("no list refuses")
	}
	if !r.AllowsProfile("WORK") || r.AllowsProfile("home") || (Restrictions{}).AllowsProfile("work") {
		t.Error("profiles")
	}
	if !(Restrictions{Profiles: []string{"*"}}).AllowsProfile("anything") {
		t.Error("*")
	}
	for _, bad := range []Restrictions{{CIDRs: []string{"10.0.0.0/33"}}, {CIDRs: []string{"host.example"}}, {Tools: []string{"nope"}},
		{MaxSessions: -1}, {Rate: MaxRate + 1}, {Profiles: []string{"../x"}}} {
		if _, _, err := st.Create(Spec{Name: "bad", KnownTool: known, Restrict: bad}); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// A file other users could read, a link, or a damaged file: every key is refused.
func TestUnsafeFileRefused(t *testing.T) {
	st, dir := newStore(t)
	_, whole, err := st.Create(Spec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(st.Path(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, why := st.Authenticate(whole); why == "" {
		t.Fatal("a world-readable store was used")
	}
	if st.Err() == nil {
		t.Fatal("no error for the open store")
	}
	if _, _, err := st.Create(Spec{Name: "b"}); err == nil {
		t.Fatal("changed an open store")
	}
	if err := permtest.Chmod(st.Path(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, why := st.Authenticate(whole); why != "" {
		t.Fatalf("after fixing the mode: %q", why)
	}
	// A symbolic link in place of the file.
	real := filepath.Join(dir, "real.json")
	if err := os.Rename(st.Path(), real); err != nil {
		t.Fatal(err)
	}
	permtest.Symlink(t, real, st.Path())
	if _, why := st.Authenticate(whole); why == "" {
		t.Fatal("followed a link")
	}
	_ = os.Remove(st.Path())
	if err := os.WriteFile(st.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, why := st.Authenticate(whole); why == "" {
		t.Fatal("a damaged store was used")
	}
}

// A change made by another process (a command) is seen at the next check.
func TestChangeSeenByAnotherStore(t *testing.T) {
	st, _ := newStore(t)
	other := Open(st.Path())
	k, whole, err := st.Create(Spec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, why := other.Authenticate(whole); why != "" {
		t.Fatal(why)
	}
	v := other.Version()
	if _, err := st.Revoke(k.ID); err != nil {
		t.Fatal(err)
	}
	if _, why := other.Authenticate(whole); why != FailRevoked {
		t.Fatalf("revocation by another store: %q", why)
	}
	if other.Version() == v {
		t.Fatal("version did not change")
	}
}

func TestPrune(t *testing.T) {
	now := time.Now()
	ff := &fileFormat{}
	r := now
	for i := 0; i < maxRecords+5; i++ {
		k := &Key{ID: strings.Repeat("0", 12) + string(rune('a'+i%6)) + "000", Created: now.Add(time.Duration(i) * time.Second)}
		if i < 10 {
			k.Revoked = &r
		}
		ff.Keys = append(ff.Keys, k)
	}
	prune(ff, now)
	if len(ff.Keys) != maxRecords {
		t.Fatalf("%d records", len(ff.Keys))
	}
	for i, k := range ff.Keys[:5] {
		if k.Revoked == nil || !k.Created.Equal(now.Add(time.Duration(i+5)*time.Second)) {
			t.Fatalf("pruned the wrong records: %d %+v", i, k)
		}
	}
}

// Secret names are kept canonical; client and stream bounds are checked.
func TestSecretAndShareRestrictions(t *testing.T) {
	st, _ := newStore(t)
	k, _, err := st.Create(Spec{Name: "s", Restrict: Restrictions{Secrets: []string{"acme password", "ACME_PASSWORD", "github-token"},
		MaxClients: 3, MaxStreams: 2}})
	if err != nil {
		t.Fatal(err)
	}
	r := k.Restrict
	if strings.Join(r.Secrets, ",") != "ACME_PASSWORD,GITHUB_TOKEN" || r.MaxClients != 3 || r.MaxStreams != 2 {
		t.Fatalf("normalized %+v", r)
	}
	if !r.AllowsSecret("GITHUB_TOKEN") || r.AllowsSecret("OTHER") || !(Restrictions{}).AllowsSecret("OTHER") {
		t.Fatal("AllowsSecret")
	}
	for _, bad := range []Restrictions{{Secrets: []string{"bad name!"}}, {MaxClients: -1}, {MaxStreams: 1001}} {
		if _, _, err := st.Create(Spec{Name: "bad", Restrict: bad}); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
