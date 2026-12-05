package display

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// TestDetectWindows: Windows always has the user's desktop, whatever the environment says.
func TestDetectWindows(t *testing.T) {
	n := detect(probeEnv{goos: "windows", getenv: envOf(map[string]string{"DISPLAY": ":9"})})
	if n.Kind != KindWindows || !n.Found() || n.String() != "the Windows desktop" {
		t.Fatalf("got %+v %q", n, n.String())
	}
}

// TestWindowsNeverStartsXvfb: on Windows every mode leaves headed sessions on the desktop; no
// virtual display is started, and display.mode virtual says it has no effect.
func TestWindowsNeverStartsXvfb(t *testing.T) {
	for _, mode := range []string{ModeAuto, ModeNative, ModeVirtual, ModeOff} {
		var logs bytes.Buffer
		m, err := New(Options{Mode: mode, Dir: t.TempDir(), Xvfb: "C:\\nonexistent\\Xvfb.exe",
			probe:  probeEnv{goos: "windows", getenv: envOf(nil)},
			Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		if err != nil {
			t.Fatal(err)
		}
		l, err := m.Acquire(context.Background(), Request{Session: "s"})
		if l != nil || err != nil {
			t.Errorf("%s: lease %v err %v", mode, l, err)
		}
		if !m.Windowed() {
			t.Errorf("%s: not windowed", mode)
		}
		if warned := strings.Contains(logs.String(), "no effect on Windows"); warned != (mode == ModeVirtual) {
			t.Errorf("%s: warning %v: %s", mode, warned, logs.String())
		}
		m.Close()
	}
}
