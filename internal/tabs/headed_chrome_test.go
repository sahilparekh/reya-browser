package tabs_test

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/tabs"
)

// headedEnv opts in to tests that open a visible browser window.
const headedEnv = "REYA_TEST_STEALTH_HEADED"

// frontApp names the application that has the focus (macOS; "" elsewhere).
func frontApp() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	out, err := exec.Command("sh", "-c", `lsappinfo info -only name "$(lsappinfo front)"`).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// TestChromeHeadedActiveTabsAreShown: in a visible browser every tab the session makes its
// active tab is shown (visible, with a real outer size from its first script), not only the
// first; a background tab stays hidden like a person's; and opening them takes the focus from
// no other application (checked on macOS).
func TestChromeHeadedActiveTabsAreShown(t *testing.T) {
	if os.Getenv(headedEnv) != "1" {
		t.Skip("set " + headedEnv + "=1 to run the headed checks (opens a browser window)")
	}
	if runtime.GOOS != "darwin" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("no display")
	}
	env := startBrowserMode(t, true, outerSetup, func(o *tabs.Options) { o.OwnWindow = true })
	url := "https://app.test/outer/probe.html"
	state := func(tab string) string {
		t.Helper()
		tg, err := env.tr.Target(tab)
		if err != nil {
			t.Fatal(err)
		}
		var s string
		if err := env.reg.CallValue(env.ctx(20*time.Second), tg.Session(), "", `function(){return document.visibilityState}`, nil, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := frontApp()
	var shown []string
	for i := range 4 {
		info, err := env.tr.Open(env.ctx(60*time.Second), url, false)
		if err != nil {
			t.Fatalf("tab %d: %v", i, err)
		}
		if env.tr.ActiveTab() != info.ID {
			t.Errorf("tab %d (%s) is not the active tab (%s)", i, info.ID, env.tr.ActiveTab())
		}
		if v := env.outerOf(info.ID); zeroOuter(v) {
			t.Errorf("tab %d saw outer size %s at its first script", i, v)
		}
		if s := state(info.ID); s != "visible" {
			t.Errorf("tab %d, the active tab, is %s", i, s)
		}
		shown = append(shown, info.ID)
	}
	bg, err := env.tr.Open(env.ctx(60*time.Second), url, true)
	if err != nil {
		t.Fatal(err)
	}
	if s := state(bg.ID); s != "hidden" {
		t.Errorf("a background tab is %s", s)
	}
	if env.tr.ActiveTab() != shown[len(shown)-1] {
		t.Errorf("the background tab took over: active %s", env.tr.ActiveTab())
	}
	if after := frontApp(); before != "" && after != before {
		t.Errorf("opening tabs moved the focus from %s to %s", before, after)
	}
	t.Logf("front application %q throughout", before)
}
