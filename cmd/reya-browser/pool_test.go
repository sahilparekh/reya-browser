package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/session"
)

func TestDoctorPool(t *testing.T) {
	dirs := config.Dirs{Run: t.TempDir()}
	cfg := config.Default(dirs)
	var running *health
	env := doctorEnv{
		running: func(config.Config, config.Dirs) (bool, *health) { return running != nil, running },
		display: func(config.Config) displayProbe { return displayProbe{goos: "linux"} },
	}
	if c := doctorPool(env, cfg, dirs); c.Status != checkOK || !strings.Contains(c.Summary, "off") {
		t.Fatalf("off: %+v", c)
	}
	cfg.Pool.Size = 2
	cfg.Browser.Headless = "false"
	if c := doctorPool(env, cfg, dirs); c.Status != checkWarn || !strings.Contains(c.Summary, "browser.headless = true") {
		t.Fatalf("headed: %+v", c)
	}
	cfg.Browser.Headless = "true"
	cfg.Proxy.Default = "http://proxy.test:8080"
	if c := doctorPool(env, cfg, dirs); c.Status != checkWarn || !strings.Contains(c.Summary, "proxy.default") {
		t.Fatalf("proxied: %+v", c)
	}
	cfg.Proxy.Default = ""
	if c := doctorPool(env, cfg, dirs); c.Status != checkOK || strings.Contains(c.Summary, "now") {
		t.Fatalf("headless: %+v", c)
	}

	// A running service's pool is shown, but only its own (the pid matches).
	st := session.PoolStatus{Size: 2, Target: 1, Ready: 1, Limited: session.PoolLimitSessions, Hits: 3,
		Misses: map[string]uint64{session.PoolMissProfile: 2}, PID: 4242}
	data, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dirs.Run, session.PoolStatusFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	running = &health{PID: 4243}
	if c := doctorPool(env, cfg, dirs); strings.Contains(c.Summary, "now") {
		t.Fatalf("another process's status shown: %+v", c)
	}
	running.PID = 4242
	c := doctorPool(env, cfg, dirs)
	want := "now 1 ready of 1, size 2 held down by limit; 3 hit(s), 2 miss(es) (profile 2)"
	if !strings.Contains(c.Summary, want) {
		t.Fatalf("summary %q, want it to contain %q", c.Summary, want)
	}
}
