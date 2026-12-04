package config

import (
	"os"
	"path/filepath"
	"testing"
)

func envOf(goos, home string, vars map[string]string) env {
	return env{goos: goos, home: home, getenv: func(k string) string { return vars[k] }}
}

func TestResolveDarwin(t *testing.T) {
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
	if _, err := resolve(envOf("windows", `C:\u`, nil)); err == nil {
		t.Fatal("windows must be rejected until supported")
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
	if err := os.Chmod(d.Cache, 0o755); err != nil {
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
		t.Fatal(err)
	}
	if err := d.Ensure(); err == nil {
		t.Fatal("Ensure must refuse a symlinked run dir")
	}
}
