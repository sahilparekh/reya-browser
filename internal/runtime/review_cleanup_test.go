package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/stealth"
)

// Tests of the stored scripted-site marks and of the persona's browser version.

// cleanupProfile creates a kept profile and returns its store and the path of its marks file.
func cleanupProfile(t *testing.T) (*profile.Store, string) {
	t.Helper()
	store, err := profile.Open(profile.Options{Root: filepath.Join(t.TempDir(), "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("p1", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return store, filepath.Join(store.Root(), "p1", scriptedFile)
}

// A marks file that is not a JSON object, or holds the wrong types, fails closed: it is an
// error (the session does not start), never read as "nothing marked".
func TestReviewCorruptMarksFailClosed(t *testing.T) {
	for _, raw := range []string{`{not json`, `[]`, `"x"`, `{"version":1,"sites":{"app.test":{"origins":"x"}}}`, `{"version":1,"sites":[]}`, `{"all":"yes"}`} {
		if _, err := parseMarks([]byte(raw)); err == nil {
			t.Errorf("parseMarks(%s) read a corrupt file as valid", raw)
		}
	}
	// Written and read back, the keys are the same sites (normalised alike).
	var ts taintSet
	ts.addOrigins(nil, []string{"https://Login.App.Test", "https://www.idp.test:8443"})
	raw, err := ts.doc().encode()
	if err != nil {
		t.Fatal(err)
	}
	d, err := parseMarks(raw)
	if err != nil {
		t.Fatal(err)
	}
	var back taintSet
	back.load(d)
	for _, typed := range []string{"APP.test", "https://www.app.test/login", "login.app.test.", "idp.test:8443"} {
		if back.hit(map[string]bool{normalizeSite(typed): true}) == "" {
			t.Errorf("the site typed as %q is not the stored key (%v)", typed, d.Sites)
		}
	}
}

// The JSON value null (or an empty file) is not a marks document: it is an error, never read as
// "nothing marked".
func TestReviewMarksFileNullFailsClosed(t *testing.T) {
	for _, raw := range []string{"null", "", " ", "{}", `{"version":1}`, `{"version":1,"sites":{"not a site":{}}}`} {
		d, err := parseMarks([]byte(raw))
		if err == nil && !d.All && len(d.Sites) == 0 {
			t.Errorf("a marks file holding %q reads as \"no site marked\" (fail open)", raw)
		}
	}
}

// A corrupt marks file stops every session of the profile, and the error's hint says to clear
// the marks with `reya-browser profile unmark`: unmark * replaces the file (a named site does
// not).
func TestReviewUnmarkClearsCorruptMarks(t *testing.T) {
	store, file := cleanupProfile(t)
	if err := os.WriteFile(file, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarkScriptedSites(store, "p1", "app.test"); err == nil {
		t.Fatal("profile unmark of a named site replaced a corrupt marks file")
	}
	r, err := UnmarkScriptedSitesReport(store, "p1", "*")
	if err != nil || r.Replaced == "" {
		t.Fatalf("profile unmark * on a corrupt marks file: %+v %v", r, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the corrupt file is left: %v", err)
	}
}

// The operator's edit of the marks keeps the file private and atomic: 0600, no temporary file
// left beside it; an unknown profile is an error and writes nothing.
func TestReviewUnmarkKeepsFilePrivate(t *testing.T) {
	store, file := cleanupProfile(t)
	if err := os.WriteFile(file, []byte(`{"version":1,"all":true,"sites":{"app.test":{},"idp.test":{}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	left, err := UnmarkScriptedSites(store, "p1", "app.test")
	if err != nil || !slices.Equal(left, []string{"*", "idp.test"}) {
		t.Fatalf("unmark app.test = %v %v", left, err)
	}
	if m := permtest.Perm(t, file); m != 0o600 {
		t.Fatalf("marks file after the edit: mode %v", m)
	}
	ents, _ := os.ReadDir(filepath.Dir(file))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "."+scriptedFile+".tmp") {
			t.Errorf("a temporary file is left beside the profile: %s", e.Name())
		}
	}
	if _, err := UnmarkScriptedSites(store, "nope", "*"); err == nil {
		t.Error("unmark of an unknown profile succeeded")
	}
	if _, err := os.Stat(filepath.Join(store.Root(), "nope")); !os.IsNotExist(err) {
		t.Errorf("unmark created the unknown profile: %v", err)
	}
}

// Microsoft Edge without a window: discovery and the binary report only Edge's own version,
// never the Chromium build it is built on. The persona is applied anyway (the reduced user agent
// of its version, its own client hints); the same holds for a browser whose version cannot be
// read at all.
func TestReviewEdgeHeadlessStartsWithPersona(t *testing.T) {
	host := stealth.DetectHost()
	persona, err := stealth.Derive(host, stealth.DeriveOptions{Engine: browser.EngineChrome, ChromeMajor: 131, Seed: 7})
	if err != nil {
		t.Skipf("no persona for this host: %v", err)
	}
	for _, bin := range []browser.Binary{
		{Engine: browser.EngineChrome, Path: "/nonexistent/msedge", Version: "131.0.2903.70", Channel: browser.ChannelEdge},
		{Engine: browser.EngineChrome, Path: filepath.Join(t.TempDir(), "no-version-browser")},
	} {
		info, _ := browserInfo(context.Background(), bin)
		if _, err := stealth.NewIdentity(persona, stealth.Runtime{Host: host, Browser: info, Headless: true}); err != nil {
			t.Errorf("%s %q (channel %q): the persona cannot be applied without a window: %v", filepath.Base(bin.Path), bin.Version, bin.Channel, err)
		}
	}
}
