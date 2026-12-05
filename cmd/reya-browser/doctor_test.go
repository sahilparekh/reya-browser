package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/reya-ai/reya-browser/internal/browser"
	"github.com/reya-ai/reya-browser/internal/config"
)

// doctor --json prints one object with ok, version, os and a check per area, each with a name,
// a known status and a summary; a failing check makes ok false and the exit status 1. Doctor
// creates nothing in the cache.
func TestDoctorJSONShape(t *testing.T) {
	dirs := testDirs(t)
	cfg := config.Default(dirs)
	env := doctorEnv{
		load:    func() (*config.Loaded, error) { return &config.Loaded{Config: cfg}, nil },
		dirs:    func() (config.Dirs, error) { return dirs, nil },
		running: func(config.Config, config.Dirs) (bool, *health) { return false, nil },
		discover: func(context.Context, config.Browser, string) (browser.Binary, []string, error) {
			return browser.Binary{Engine: "chrome", Channel: browser.ChannelStable, Path: "/opt/chrome", Version: "140.0.7339.80",
				Major: 140, Source: browser.SourceSystem}, nil, nil
		},
	}
	// A profile folder others can read is reported.
	if err := os.MkdirAll(filepath.Join(dirs.Data, "profiles", "work", "user-data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dirs.Data, "profiles", "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(want int) doctorReport {
		t.Helper()
		var out, errb bytes.Buffer
		if code := runDoctor([]string{"--json"}, env, &out, &errb); code != want {
			t.Fatalf("doctor: exit %d, want %d\n%s%s", code, want, out.String(), errb.String())
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
			t.Fatalf("not JSON: %v\n%s", err, out.String())
		}
		for _, k := range []string{"ok", "version", "os", "checks"} {
			if _, ok := raw[k]; !ok {
				t.Errorf("no %q in %s", k, out.String())
			}
		}
		var rep doctorReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}

	rep := run(0)
	var names []string
	byName := map[string]doctorCheck{}
	for _, c := range rep.Checks {
		names = append(names, c.Name)
		byName[c.Name] = c
		if c.Summary == "" || !slices.Contains([]string{checkOK, checkWarn, checkFail, checkSkip}, c.Status) {
			t.Errorf("check %+v", c)
		}
	}
	want := []string{"config", "browser", "libraries", "cft", "vault", "profiles", "daemon", "geo"}
	if !slices.Equal(names, want) {
		t.Errorf("checks %v, want %v", names, want)
	}
	if !rep.OK || byName["browser"].Details["version"] != "140.0.7339.80" || byName["profiles"].Status != checkWarn {
		t.Errorf("report: %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(dirs.Cache, "engines")); !errors.Is(err, os.ErrNotExist) {
		t.Error("doctor created the Chrome for Testing cache")
	}

	// No browser: the report fails.
	env.discover = func(context.Context, config.Browser, string) (browser.Binary, []string, error) {
		return browser.Binary{}, nil, errors.New("BROWSER_NOT_FOUND: no Chrome or Chromium browser found")
	}
	rep = run(1)
	if rep.OK || rep.Checks[1].Status != checkFail {
		t.Errorf("report without a browser: %+v", rep)
	}

	// The text form names each check.
	var out bytes.Buffer
	runDoctor(nil, env, &out, &out)
	for _, n := range want {
		if !bytes.Contains(out.Bytes(), []byte(n)) {
			t.Errorf("text report lacks %s:\n%s", n, out.String())
		}
	}
}
