package cft

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func TestPlatformForWindows(t *testing.T) {
	for _, c := range []struct {
		arch string
		want Platform
		rel  string
	}{
		{"amd64", PlatformWin64, "chrome-win64/chrome.exe"},
		{"arm64", PlatformWinARM64, "chrome-win-arm64/chrome.exe"},
	} {
		p, err := PlatformFor("windows", c.arch)
		if err != nil || p != c.want || !p.valid() || p.ExecutableRel() != c.rel {
			t.Errorf("windows/%s: %q %v %q", c.arch, p, err, p.ExecutableRel())
		}
	}
	if _, err := PlatformFor("windows", "386"); action.CodeOf(err) != CodePlatformUnsupported || !strings.Contains(err.Error(), "windows/386") {
		t.Errorf("windows/386: %v", err)
	}
}

func TestWindowsEntryNames(t *testing.T) {
	bad := []string{"a:b", "chrome-win64/chrome.exe:stream", "x/CON", "x/nul.txt", "COM1", "lpt9.log", "COM¹",
		"dir./f", "f ", `a<b`, "q?", "s*", "p|q", "t\"", "c\x01"}
	for _, n := range bad {
		refused := false
		for _, c := range strings.Split(n, "/") {
			refused = refused || windowsNameProblem(c) != ""
		}
		if !refused {
			t.Errorf("%q accepted", n)
		}
	}
	for _, n := range []string{"chrome.exe", "141.0.7390.1.manifest", "COM10", "console.dll", "Locales", "en-US.pak", "nul-ish"} {
		if why := windowsNameProblem(n); why != "" {
			t.Errorf("%q refused: %s", n, why)
		}
	}
	defer func(old bool) { windowsNames = old }(windowsNames)
	windowsNames = true
	for _, n := range []string{"chrome-win64/aux.dll", "chrome-win64/a:b", "chrome-win64./x"} {
		if _, err := entryName(n); err == nil {
			t.Errorf("entryName accepted %q with Windows rules", n)
		}
	}
	if _, err := entryName("chrome-win64/chrome.exe"); err != nil {
		t.Error(err)
	}
}

// TestInstallWindowsBuild installs a win64 archive. On Windows the version comes from the
// <version>.manifest beside chrome.exe (the fake has no version resource) and nothing is run;
// elsewhere the probe is replaced, since a Windows build cannot run there.
func TestInstallWindowsBuild(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformWin64)
	m := newManager(t, c, PlatformWin64, func(o *Options) {
		if runtime.GOOS != "windows" {
			o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 140.0.1.2", nil }
		}
	})
	in, err := m.Install(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	if in.Path != filepath.Join(m.Dir(), "140.0.1.2", "win64", "chrome-win64", "chrome.exe") {
		t.Errorf("path %s", in.Path)
	}
	if !strings.Contains(in.VersionOutput, "140.0.1.2") {
		t.Errorf("version output %q", in.VersionOutput)
	}
	ins, err := m.Installed("140")
	if err != nil || len(ins) != 1 || ins[0].Path != in.Path {
		t.Fatalf("installed %+v %v", ins, err)
	}
}

// A version the index publishes no win-arm64 build of is reported as unsupported for that
// version, with Windows advice.
func TestWinARM64MissingFromIndex(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformWin64)
	m := newManager(t, c, PlatformWinARM64)
	_, err := m.Install(context.Background(), "stable")
	var ue *UnsupportedPlatformError
	if action.CodeOf(err) != CodePlatformUnsupported || !errors.As(err, &ue) || ue.Platform != PlatformWinARM64 {
		t.Fatalf("err = %v", err)
	}
	var ae *action.Error
	if !errors.As(err, &ae) || !strings.Contains(ae.Hint, "Google Chrome") {
		t.Errorf("hint: %v", err)
	}
}
