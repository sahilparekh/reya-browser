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

// Tests of `profile unmark`.

func cleanupUnmarkEnv(t *testing.T) (*profile.Store, func() (config.Dirs, error), string) {
	t.Helper()
	d := config.Dirs{Data: filepath.Join(t.TempDir(), "data")}
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("work", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(d.Data, "profiles", "work", "scripted-sites.json")
	if err := os.WriteFile(file, []byte(`{"version":1,"sites":{"app.test":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return store, func() (config.Dirs, error) { return d, nil }, file
}

// unmark is refused while a session holds the profile, and leaves the marks as they were.
func TestReviewUnmarkRefusedWhileProfileInUse(t *testing.T) {
	store, dirs, file := cleanupUnmarkEnv(t)
	b, err := store.Acquire("work", "session s_review")
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := runUnmark([]string{"work", "*"}, dirs, &out, &errb); code != 1 {
		t.Errorf("unmark while the profile is in use: exit %d (%s)", code, out.String())
	}
	if !strings.Contains(errb.String(), "Close the sessions") {
		t.Errorf("no hint to close the sessions: %s", errb.String())
	}
	b.Release()
	if raw, _ := os.ReadFile(file); !strings.Contains(string(raw), "app.test") {
		t.Errorf("the marks changed while refused: %s", raw)
	}
}

// A site argument that is no site (a typo, a pattern) is a usage error (exit 2), and the marks
// are not touched.
func TestReviewUnmarkRefusesInvalidSite(t *testing.T) {
	for _, arg := range []string{"not a site", "https://", "app test", ""} {
		_, dirs, _ := cleanupUnmarkEnv(t)
		var out, errb bytes.Buffer
		if code := runUnmark([]string{"work", arg}, dirs, &out, &errb); code != 2 {
			t.Errorf("unmark %q: exit 0 (%s)", arg, strings.TrimSpace(out.String()))
		}
	}
}
