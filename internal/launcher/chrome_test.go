package launcher_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// browserPIDs returns the browser's pid and its live helpers.
func browserPIDs(t *testing.T, b *launcher.Browser) []int {
	t.Helper()
	procs, err := proc.List()
	if err != nil {
		t.Fatal(err)
	}
	pids := []int{b.PID()}
	for _, p := range proc.Descendants(procs, b.PID()) {
		if !p.Zombie {
			pids = append(pids, p.PID)
		}
	}
	return pids
}

func TestChromeLaunchUsesOnlyThePipe(t *testing.T) {
	o := chrometest.Options(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	b, err := launcher.Launch(ctx, o)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_, _ = b.Close(context.Background(), launcher.CloseOptions{Kill: true})
		}
	})
	if !strings.Contains(b.Version().Product, "Chrome") || b.Transport() != launcher.TransportPipe {
		t.Errorf("version %+v transport %s", b.Version(), b.Transport())
	}
	for _, a := range b.Args() {
		if strings.HasPrefix(a, "--remote-debugging-port") || strings.HasPrefix(a, "--enable-automation") {
			t.Errorf("launched with %s", a)
		}
	}

	reg, err := worlds.New(b.Conn(), worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	m := targets.New(b.Conn(), targets.Options{})
	defer m.Close()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	tg, err := m.Open(ctx, "", targets.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var webdriver any
	if err := reg.CallValue(ctx, tg.Session(), "", `function () { return navigator.webdriver }`, nil, &webdriver); err != nil {
		t.Fatal(err)
	}
	if webdriver != false {
		t.Errorf("navigator.webdriver = %v", webdriver)
	}

	if _, err := os.Stat(filepath.Join(b.UserDataDir(), "DevToolsActivePort")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("DevToolsActivePort exists: %v", err)
	}
	if lsof, err := exec.LookPath("lsof"); err == nil {
		var ps []string
		for _, p := range browserPIDs(t, b) {
			ps = append(ps, strconv.Itoa(p))
		}
		out, _ := exec.Command(lsof, "-nP", "-a", "-p", strings.Join(ps, ","), "-iTCP", "-sTCP:LISTEN").Output()
		if strings.TrimSpace(string(out)) != "" {
			t.Errorf("the browser listens on TCP:\n%s", out)
		}
	} else {
		t.Log("lsof not found; skipping the listening-socket check")
	}

	pids := browserPIDs(t, b)
	rep, err := b.Close(context.Background(), launcher.CloseOptions{})
	closed = true
	if err != nil || !rep.ConfirmedGone || !rep.RemovedUserDataDir {
		t.Fatalf("Close = %+v, %v", rep, err)
	}
	for _, pid := range pids {
		if p, err := proc.Info(pid); err == nil && !p.Zombie {
			t.Errorf("process %d still runs after Close", pid)
		}
	}
	if _, err := os.Stat(b.UserDataDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the profile is still there: %v", err)
	}
}

func TestChromeKeptProfileRelaunches(t *testing.T) {
	o := chrometest.Options(t, nil)
	o.EphemeralRoot = ""
	o.UserDataDir = filepath.Join(o.ManagedRoots[0], "profiles", "kept")
	b := chrometest.Launch(t, o)
	rep, err := b.Close(context.Background(), launcher.CloseOptions{KeepUserDataDir: true})
	if err != nil || !rep.ConfirmedGone {
		t.Fatalf("Close = %+v, %v", rep, err)
	}
	if _, err := os.Stat(filepath.Join(o.UserDataDir, "Local State")); err != nil {
		t.Fatalf("the profile was not kept: %v", err)
	}
	// No stale lock blocks the next launch into the same profile.
	b2 := chrometest.Launch(t, b.Options())
	if b2.UserDataDir() != o.UserDataDir {
		t.Errorf("relaunched into %s", b2.UserDataDir())
	}
}
