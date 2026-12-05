package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func envOf(goos, home string, vars map[string]string) env {
	return env{goos: goos, home: home, getenv: func(k string) string { return vars[k] }}
}

// unixPaths skips a test whose expected layout is written with Unix absolute paths, which are
// not absolute on Windows. TestResolveWindows covers the Windows layout there.
func unixPaths(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the expected paths are Unix absolute paths, which are not absolute on Windows")
	}
}

func TestResolveWindows(t *testing.T) {
	home, local, roaming := "/Users/u", "/l", "/r"
	if runtime.GOOS == "windows" {
		home, local, roaming = `C:\Users\u`, `D:\l`, `D:\r`
	}
	d, err := resolve(envOf("windows", home, nil))
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(home, "AppData", "Local", "reya-browser")
	want := Dirs{
		Data:   data,
		Config: filepath.Join(home, "AppData", "Roaming", "reya-browser"),
		Cache:  filepath.Join(data, "cache"),
		Run:    filepath.Join(data, "run"),
		Logs:   filepath.Join(data, "logs"),
	}
	if d != want {
		t.Fatalf("defaults: got %+v want %+v", d, want)
	}
	d, err = resolve(envOf("windows", home, map[string]string{"LOCALAPPDATA": local, "APPDATA": roaming}))
	if err != nil {
		t.Fatal(err)
	}
	data = filepath.Join(local, "reya-browser")
	want = Dirs{
		Data:   data,
		Config: filepath.Join(roaming, "reya-browser"),
		Cache:  filepath.Join(data, "cache"),
		Run:    filepath.Join(data, "run"),
		Logs:   filepath.Join(data, "logs"),
	}
	if d != want {
		t.Fatalf("APPDATA/LOCALAPPDATA: got %+v want %+v", d, want)
	}
	// A relative value is ignored, like a relative XDG variable.
	if d, _ := resolve(envOf("windows", home, map[string]string{"LOCALAPPDATA": "rel"})); d.Data != filepath.Join(home, "AppData", "Local", "reya-browser") {
		t.Fatalf("relative LOCALAPPDATA used: %+v", d)
	}
	h := local
	d, err = resolve(envOf("windows", home, map[string]string{HomeEnv: h, "LOCALAPPDATA": roaming}))
	if err != nil || d.Data != h || d.Config != h {
		t.Fatalf("REYA_BROWSER_HOME must win: %+v %v", d, err)
	}
}

func TestResolveDarwin(t *testing.T) {
	unixPaths(t)
	d, err := resolve(envOf("darwin", "/Users/u", nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Dirs{
		Data:   "/Users/u/Library/Application Support/reya-browser",
		Config: "/Users/u/Library/Application Support/reya-browser",
		Cache:  "/Users/u/Library/Caches/reya-browser",
		Run:    "/Users/u/Library/Application Support/reya-browser/run",
		Logs:   "/Users/u/Library/Logs/reya-browser",
	}
	if d != want {
		t.Fatalf("got %+v\nwant %+v", d, want)
	}
	if got := d.ConfigFile(); got != "/Users/u/Library/Application Support/reya-browser/config.toml" {
		t.Fatalf("ConfigFile = %s", got)
	}
}

func TestResolveLinuxDefaults(t *testing.T) {
	unixPaths(t)
	d, err := resolve(envOf("linux", "/home/u", nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Dirs{
		Data:   "/home/u/.local/share/reya-browser",
		Config: "/home/u/.config/reya-browser",
		Cache:  "/home/u/.cache/reya-browser",
		Run:    "/home/u/.local/share/reya-browser/run",
		Logs:   "/home/u/.local/share/reya-browser/logs",
	}
	if d != want {
		t.Fatalf("got %+v\nwant %+v", d, want)
	}
}

func TestResolveLinuxXDG(t *testing.T) {
	unixPaths(t)
	d, err := resolve(envOf("linux", "/home/u", map[string]string{
		"XDG_DATA_HOME":   "/x/data",
		"XDG_CONFIG_HOME": "/x/config",
		"XDG_CACHE_HOME":  "relative/ignored", // relative XDG values must be ignored
		"XDG_RUNTIME_DIR": "/run/user/1000",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := Dirs{
		Data:   "/x/data/reya-browser",
		Config: "/x/config/reya-browser",
		Cache:  "/home/u/.cache/reya-browser",
		Run:    "/run/user/1000/reya-browser",
		Logs:   "/x/data/reya-browser/logs",
	}
	if d != want {
		t.Fatalf("got %+v\nwant %+v", d, want)
	}
}

func TestResolveHomeOverride(t *testing.T) {
	unixPaths(t)
	for _, goos := range []string{"darwin", "linux", "plan9"} {
		d, err := resolve(envOf(goos, "/home/u", map[string]string{HomeEnv: "/srv/rb/"}))
		if err != nil {
			t.Fatalf("%s: %v", goos, err)
		}
		want := Dirs{Data: "/srv/rb", Config: "/srv/rb", Cache: "/srv/rb/cache", Run: "/srv/rb/run", Logs: "/srv/rb/logs"}
		if d != want {
			t.Fatalf("%s: got %+v want %+v", goos, d, want)
		}
	}
	if _, err := resolve(envOf("linux", "/home/u", map[string]string{HomeEnv: "rel"})); err == nil {
		t.Fatal("relative REYA_BROWSER_HOME must be rejected")
	}
}

func TestResolveUnsupportedOS(t *testing.T) {
	if _, err := resolve(envOf("plan9", "/usr/u", nil)); err == nil {
		t.Fatal("an unsupported OS must be rejected")
	}
}

func TestEnsureCreatesPrivateDirs(t *testing.T) {
	root := t.TempDir()
	d, err := resolve(envOf("linux", "/unused", map[string]string{HomeEnv: root}))
	if err != nil {
		t.Fatal(err)
	}
	// Pre-create one dir with loose permissions; Ensure must tighten it.
	if err := os.MkdirAll(d.Cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(d.Cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{d.Data, d.Cache, d.Run, d.Logs} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			if osperm.TooOpen(p, fi, 0o077) {
				t.Errorf("%s: other users can reach it", p)
			}
			continue
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Errorf("%s perm = %o, want 700", p, perm)
		}
	}
}

func TestEnsureRefusesSymlink(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	d := Dirs{Data: root, Config: root, Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := os.Symlink(target, d.Run); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs a privilege this account lacks:", err)
		}
		t.Fatal(err)
	}
	if err := d.Ensure(); err == nil {
		t.Fatal("Ensure must refuse a symlinked run dir")
	}
}
