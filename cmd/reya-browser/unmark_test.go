package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// `profile unmark` clears marks of a profile no session holds; the agent's profile tool has no
// such action.
func TestProfileUnmark(t *testing.T) {
	root := t.TempDir()
	d := config.Dirs{Data: filepath.Join(root, "data")}
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("work", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(d.Data, "profiles", "work", "scripted-sites.json")
	if err := os.WriteFile(file, []byte(`{"version":1,"sites":{"app.test":{},"idp.test":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dirs := func() (config.Dirs, error) { return d, nil }
	if !isUnmarkCommand([]string{"profile", "unmark", "work", "app.test"}) || isUnmarkCommand([]string{"profile", "list"}) {
		t.Fatal("command detection")
	}
	var out, errb bytes.Buffer
	if code := runUnmark([]string{"work", "app.test"}, dirs, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "still marked: idp.test") {
		t.Errorf("output: %s", out.String())
	}
	out.Reset()
	if code := runUnmark([]string{"work", "*"}, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "no scripted sites") {
		t.Fatalf("exit %d: %s %s", code, out.String(), errb.String())
	}
	if code := runUnmark([]string{"work"}, dirs, &out, &errb); code != 2 {
		t.Errorf("missing site: exit %d", code)
	}
	out.Reset()
	if code := runUnmark([]string{"work", "other.test"}, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "other.test was not marked") {
		t.Errorf("a site not marked: exit %d: %s", code, out.String())
	}
	// A corrupt marks file: * replaces it and says so; a named site does not.
	if err := os.WriteFile(file, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runUnmark([]string{"work", "app.test"}, dirs, &out, &errb); code != 1 {
		t.Errorf("a named site on a corrupt file: exit %d", code)
	}
	out.Reset()
	if code := runUnmark([]string{"work", "*"}, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "replaced it") {
		t.Errorf("* on a corrupt file: exit %d: %s %s", code, out.String(), errb.String())
	}
	if code := runUnmark([]string{"nope", "app.test"}, dirs, &out, &errb); code != 1 {
		t.Errorf("unknown profile: exit %d", code)
	}
}

// `profile secret-sites` lists and clears the secret sites of a profile no session holds.
func TestProfileSecretSites(t *testing.T) {
	root := t.TempDir()
	d := config.Dirs{Data: filepath.Join(root, "data")}
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("work", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dirs := func() (config.Dirs, error) { return d, nil }
	if !isSecretSitesCommand([]string{"profile", "secret-sites", "work"}) || isSecretSitesCommand([]string{"profile", "unmark"}) {
		t.Fatal("command detection")
	}
	var out, errb bytes.Buffer
	if code := runSecretSites([]string{"work"}, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "no secret sites") {
		t.Fatalf("exit %d: %s %s", code, out.String(), errb.String())
	}
	file := filepath.Join(d.Data, "profiles", "work", "secret-sites.json")
	if err := os.WriteFile(file, []byte(`{"version":1,"sites":{"app.test":{},"idp.test":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := runSecretSites([]string{"work"}, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "secret sites: app.test, idp.test") {
		t.Fatalf("list: exit %d: %s %s", code, out.String(), errb.String())
	}
	out.Reset()
	if code := runSecretSites([]string{"work", "--clear", "app.test"}, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "secret sites: idp.test") {
		t.Fatalf("clear: exit %d: %s %s", code, out.String(), errb.String())
	}
	for _, bad := range [][]string{{}, {"work", "--clear"}, {"work", "app.test"}, {"work", "--clear", "not a site"}} {
		if code := runSecretSites(bad, dirs, &out, &errb); code != 2 {
			t.Errorf("%q: exit %d", bad, code)
		}
	}
	out.Reset()
	if code := runSecretSites([]string{"work", "--clear", "*"}, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "no secret sites") {
		t.Fatalf("clear *: exit %d: %s", code, out.String())
	}
}
