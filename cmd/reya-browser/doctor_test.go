package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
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
		display: func(config.Config) displayProbe {
			return displayProbe{goos: "darwin", native: display.Native{Kind: display.KindMacOS}}
		},
	}
	// A profile folder others can read is reported.
	if err := os.MkdirAll(filepath.Join(dirs.Data, "profiles", "work", "user-data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(filepath.Join(dirs.Data, "profiles", "work"), 0o755); err != nil {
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
	want := []string{"config", "browser", "libraries", "cft", "vault", "profiles", "daemon", "geo", "display", "pool", "update"}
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

// The display check: what headed sessions would use, Xvfb with its version, or the install hint;
// it fails only when headed sessions are asked for and cannot start.
func TestDoctorDisplay(t *testing.T) {
	cfg := config.Default(testDirs(t))
	x11 := display.Native{Kind: display.KindX11, Name: ":0"}
	none := display.Native{Problems: []string{"DISPLAY=:9: no X server answers on /tmp/.X11-unix/X9"}}
	for _, c := range []struct {
		name     string
		mode     string
		headless string
		probe    displayProbe
		status   string
		want     []string
	}{
		{"macOS", "auto", "auto", displayProbe{goos: "darwin", native: display.Native{Kind: display.KindMacOS}}, checkOK, []string{"macOS display"}},
		{"desktop", "auto", "auto", displayProbe{goos: "linux", native: x11}, checkOK, []string{"X display :0 found"}},
		{"desktop and Xvfb", "auto", "auto", displayProbe{goos: "linux", native: x11, xvfb: "/usr/bin/Xvfb", version: "21.1.4"}, checkOK,
			[]string{"X display :0 found", "Xvfb 21.1.4 at /usr/bin/Xvfb"}},
		{"server with Xvfb", "auto", "auto", displayProbe{goos: "linux", native: none, xvfb: "/usr/bin/Xvfb", version: "21.1.4"}, checkOK,
			[]string{"no X server answers", "virtual display from Xvfb 21.1.4 at /usr/bin/Xvfb"}},
		{"virtual mode", "virtual", "auto", displayProbe{goos: "linux", native: x11, xvfb: "/usr/bin/Xvfb"}, checkOK,
			[]string{"display.mode is virtual"}},
		{"server without Xvfb", "auto", "auto", displayProbe{goos: "linux", native: none}, checkWarn,
			[]string{"Xvfb is not installed", "Install Xvfb", "headless"}},
		{"headed asked, no Xvfb", "auto", "false", displayProbe{goos: "linux", native: none}, checkFail, []string{"Xvfb is not installed"}},
		{"native mode on a server", "native", "auto", displayProbe{goos: "linux", native: none, xvfb: "/usr/bin/Xvfb"}, checkWarn,
			[]string{"display.mode is native"}},
	} {
		cfg.Display.Mode, cfg.Browser.Headless = c.mode, c.headless
		probed := false
		env := doctorEnv{display: func(config.Config) displayProbe { probed = true; return c.probe }}
		got := doctorDisplay(env, cfg)
		if !probed || got.Name != "display" || got.Status != c.status {
			t.Errorf("%s: %+v", c.name, got)
		}
		for _, w := range c.want {
			if !strings.Contains(got.Summary, w) {
				t.Errorf("%s: summary %q lacks %q", c.name, got.Summary, w)
			}
		}
	}
}

// The real probe starts no display: it only reads the environment and asks Xvfb its version.
func TestDoctorDisplayProbeStartsNothing(t *testing.T) {
	p := probeDisplay(config.Default(testDirs(t)))
	if p.goos == "" {
		t.Fatal("no OS")
	}
	if p.goos != "linux" && !p.native.Found() {
		t.Errorf("no native display on %s", p.goos)
	}
}
