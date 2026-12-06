package runtime

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// What an operator types is a site, or an error; nothing else is read as one.
func TestParseSite(t *testing.T) {
	for in, want := range map[string]string{
		"app.test": "app.test", "APP.test": "app.test", "https://www.app.test/login": "app.test",
		"login.app.test.": "app.test", "*": "*", " app.test ": "app.test",
	} {
		if got, err := parseSite(in); err != nil || got != want {
			t.Errorf("parseSite(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", " ", "not a site", "https://", "app test", "file:///etc/x", "about:blank"} {
		if got, err := parseSite(in); err == nil {
			t.Errorf("parseSite(%q) = %q, want an error", in, got)
		}
	}
}

// A mark records what made it, for the error of a cleaning that is marked again.
func TestTaintSetCause(t *testing.T) {
	var ts taintSet
	ts.addWhy(map[string]bool{"app.test": true}, nil, "a route answered")
	if got := ts.cause("app.test"); got != "a route answered" {
		t.Errorf("cause = %q", got)
	}
	ts.remove("app.test")
	if got := ts.cause("app.test"); got != "" {
		t.Errorf("cause after remove = %q", got)
	}
}

func TestTaintSetMarks(t *testing.T) {
	var ts taintSet
	changes := 0
	ts.setChanged(func() { changes++ })
	ts.addOrigins(map[string]bool{"app.test": true}, []string{"https://login.app.test", "https://cdn.other.test", "about:blank"})
	if got, _ := ts.list(); !slices.Equal(got, []string{"app.test", "other.test"}) || changes != 1 {
		t.Fatalf("list = %v, changes %d", got, changes)
	}
	ts.addOrigins(map[string]bool{"app.test": true}, nil)
	if changes != 1 {
		t.Error("an unchanged set reported a change")
	}
	if hits := ts.hits(map[string]bool{"app.test": true, "x.test": true}); !slices.Equal(hits, []string{"app.test"}) {
		t.Errorf("hits = %v", hits)
	}
	d := ts.doc()
	var back taintSet
	back.load(d)
	if !slices.Equal(back.originsOf([]string{"app.test"}), []string{"https://login.app.test"}) {
		t.Errorf("origins after a round trip = %v", back.originsOf([]string{"app.test"}))
	}
	ts.remove("app.test")
	if got, _ := ts.list(); !slices.Equal(got, []string{"other.test"}) || changes != 2 {
		t.Errorf("after remove: %v, changes %d", got, changes)
	}
	ts.setAll()
	ts.remove("*")
	if !ts.empty() {
		t.Error("* did not clear everything")
	}
}

// The operator clears a kept profile's marks under its lock; not while a session holds it.
func TestUnmarkScriptedSites(t *testing.T) {
	store, err := profile.Open(profile.Options{Root: filepath.Join(t.TempDir(), "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("p1", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	b, err := store.Acquire("p1", "session s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	var ts taintSet
	ts.addOrigins(map[string]bool{"app.test": true, "idp.test": true}, nil)
	raw, _ := ts.doc().encode()
	if err := b.WriteState(scriptedFile, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarkScriptedSites(store, "p1", "app.test"); err == nil {
		t.Fatal("marks edited while the profile is held")
	}
	b.Release()
	left, err := UnmarkScriptedSites(store, "p1", "https://www.app.test/login")
	if err != nil || !slices.Equal(left, []string{"idp.test"}) {
		t.Fatalf("unmark = %v %v", left, err)
	}
	file := filepath.Join(store.Root(), "p1", scriptedFile)
	if m := permtest.Perm(t, file); m != 0o600 {
		t.Fatalf("marks file: mode %v", m)
	}
	r, err := UnmarkScriptedSitesReport(store, "p1", "app.test")
	if err != nil || !slices.Equal(r.NotMarked, []string{"app.test"}) || len(r.Cleared) != 0 {
		t.Fatalf("unmark of a site not marked = %+v %v", r, err)
	}
	if left, err := UnmarkScriptedSites(store, "p1", "*"); err != nil || len(left) != 0 {
		t.Fatalf("unmark * = %v %v", left, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the empty marks file is left: %v", err)
	}
}

// Storage keys of a marked site (its frames' keys under other top-level sites) are kept with
// its marks, stored, read back, and checked: a key of another site, or one that is not a key,
// makes the file invalid.
func TestMarksStorageKeys(t *testing.T) {
	var ts taintSet
	ts.addOrigins(map[string]bool{"app.test": true}, nil)
	ts.addKeys(map[string][]string{
		"app.test":   {"https://app.test/^0https://evil.test", "https://www.app.test/", "https://evil.test/", "not a key"},
		"other.test": {"https://other.test/^0https://evil.test"}, // not marked: left out
	})
	got := ts.keysOf([]string{"app.test", "other.test"})
	if strings.Join(got, " ") != "https://app.test/^0https://evil.test https://www.app.test/" {
		t.Fatalf("keys = %v", got)
	}
	raw, err := ts.doc().encode()
	if err != nil {
		t.Fatal(err)
	}
	d, err := parseMarks(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	var back taintSet
	back.load(d)
	if strings.Join(back.keysOf([]string{"app.test"}), " ") != strings.Join(got, " ") {
		t.Fatalf("keys after a round trip = %v", back.keysOf([]string{"app.test"}))
	}
	back.remove("app.test")
	if len(back.keysOf([]string{"app.test"})) != 0 {
		t.Error("the keys outlived the mark")
	}
	for _, bad := range []string{
		`{"version":1,"sites":{"app.test":{"keys":["https://evil.test/^0https://app.test"]}}}`,
		`{"version":1,"sites":{"app.test":{"keys":["app.test"]}}}`,
		`{"version":1,"sites":{"app.test":{"keys":["https://app.test/ x"]}}}`,
	} {
		if _, err := parseMarks([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
