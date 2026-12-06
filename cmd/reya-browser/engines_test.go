package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cft"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// fakeCfTZip is a Chrome for Testing archive for p whose browser is a script printing version.
func fakeCfTZip(t *testing.T, p cft.Platform, version string) []byte {
	t.Helper()
	script := "#!/bin/sh\necho \"Google Chrome for Testing " + version + "\"\n"
	top := "chrome-" + string(p) + "/"
	type ent struct {
		name, body, target string
		mode               os.FileMode
	}
	ents := []ent{{name: top}}
	if strings.HasPrefix(string(p), "mac-") {
		app := top + "Google Chrome for Testing.app/Contents/"
		fw := app + "Frameworks/Google Chrome for Testing Framework.framework/"
		ents = append(ents,
			ent{name: app + "MacOS/Google Chrome for Testing", body: script, mode: 0o755},
			ent{name: app + "Info.plist", body: "<plist/>"},
			ent{name: fw + "Versions/" + version + "/Google Chrome for Testing Framework", body: "lib", mode: 0o755},
			ent{name: fw + "Versions/Current", target: version},
			ent{name: fw + "Google Chrome for Testing Framework", target: "Versions/Current/Google Chrome for Testing Framework"},
		)
	} else if strings.HasPrefix(string(p), "win") {
		// Windows reads the version from the executable's version resource, or failing that
		// from the <version>.manifest file beside it, as the real archive has.
		ents = append(ents, ent{name: top + "chrome.exe", body: script, mode: 0o755},
			ent{name: top + version + ".manifest", body: "<assembly/>"})
	} else {
		ents = append(ents, ent{name: top + "chrome", body: script, mode: 0o755})
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range ents {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		body := e.body
		switch {
		case e.target != "":
			h.SetMode(os.ModeSymlink | 0o777)
			h.Method, body = zip.Store, e.target
		case strings.HasSuffix(e.name, "/"):
			h.SetMode(os.ModeDir | 0o755)
		case e.mode != 0:
			h.SetMode(e.mode)
		default:
			h.SetMode(0o644)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeCfTIndex serves the Chrome for Testing index for two releases and their archives.
func fakeCfTIndex(t *testing.T, p cft.Platform, stable, older string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var srv *httptest.Server
	rel := func(v string) map[string]any {
		return map[string]any{"version": v, "revision": "1", "downloads": map[string]any{
			"chrome": []map[string]string{{"platform": string(p), "url": srv.URL + "/dl/" + v + "/chrome.zip"}}}}
	}
	mux.HandleFunc("/cft/last-known-good-versions-with-downloads.json", func(w http.ResponseWriter, _ *http.Request) {
		r := rel(stable)
		r["channel"] = "Stable"
		json.NewEncoder(w).Encode(map[string]any{"timestamp": "2026-12-04T00:00:00Z", "channels": map[string]any{"Stable": r}})
	})
	mux.HandleFunc("/cft/known-good-versions-with-downloads.json", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"timestamp": "2026-12-04T00:00:00Z", "versions": []any{rel(older), rel(stable)}})
	})
	for _, v := range []string{stable, older} {
		body := fakeCfTZip(t, p, v)
		mux.HandleFunc("/dl/"+v+"/chrome.zip", func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "chrome.zip", time.Time{}, bytes.NewReader(body))
		})
	}
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// browser install, list and prune work against a local index; sessions configured for the cache
// find the installed build, and nothing is downloaded by discovery itself.
func TestBrowserCommandWithFakeIndex(t *testing.T) {
	p, err := cft.HostPlatform()
	if err != nil {
		t.Skip(err)
	}
	const stable, older = "140.0.7339.80", "139.0.7258.154"
	srv := fakeCfTIndex(t, p, stable, older)
	dirs := testDirs(t)
	env := browserEnv{
		dirs:    func() (config.Dirs, error) { return dirs, nil },
		running: func(config.Dirs) bool { return false },
		cft: func(o *cft.Options) {
			o.IndexBaseURL = srv.URL + "/cft"
			o.SkipLibraryCheck = true
		},
	}
	run := func(want int, args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		if code := runBrowser(args, env, &out, &errb); code != want {
			t.Fatalf("browser %v: exit %d, want %d\nstdout: %s\nstderr: %s", args, code, want, out.String(), errb.String())
		}
		return out.String()
	}

	// Before anything is installed, discovery limited to the cache finds nothing and says how to
	// get a build; it does not download one.
	b := config.Browser{Source: "cft"}
	if _, _, err := runtime.Discover(context.Background(), b, dirs.Cache, env.cft); err == nil ||
		!strings.Contains(err.Error(), "reya-browser browser install") {
		t.Fatalf("discovery with an empty cache: %v", err)
	}
	if out := run(0, "list"); !strings.Contains(out, "no Chrome for Testing build") {
		t.Errorf("list:\n%s", out)
	}
	if out := run(0, "install", "--quiet"); !strings.Contains(out, stable+" installed") {
		t.Errorf("install:\n%s", out)
	}
	if out := run(0, "install", "--quiet", "stable"); !strings.Contains(out, stable) {
		t.Errorf("second install:\n%s", out)
	}
	run(0, "install", "--quiet", older)
	var listed struct {
		Builds []struct{ Version, Path string } `json:"builds"`
	}
	if err := json.Unmarshal([]byte(run(0, "list", "--json")), &listed); err != nil || len(listed.Builds) != 2 {
		t.Fatalf("list --json: %v %+v", err, listed)
	}

	bin, _, err := runtime.Discover(context.Background(), b, dirs.Cache, env.cft)
	if err != nil || bin.Version != stable || bin.Source != browser.SourceCfTCache {
		t.Fatalf("discovery from the cache: %+v %v", bin, err)
	}

	// A build a running browser uses (from any process: the mark is a lock on its directory) is
	// kept, --force or not.
	olderPath := ""
	for _, b := range listed.Builds {
		if b.Version == older {
			olderPath = b.Path
		}
	}
	release, err := cft.Hold(runtime.CfTDir(dirs.Cache), olderPath)
	if err != nil {
		t.Fatal(err)
	}
	if out := run(0, "prune", "--force"); strings.Contains(out, "removed") || !strings.Contains(out, "in use, kept: "+older) {
		t.Errorf("prune with the build in use:\n%s", out)
	}
	release()
	if out := run(0, "prune"); !strings.Contains(out, "removed "+older) {
		t.Errorf("prune:\n%s", out)
	}
	if out := run(0, "list"); strings.Contains(out, older) || !strings.Contains(out, stable) {
		t.Errorf("list after prune:\n%s", out)
	}
	run(2, "install", "not-a-version")
	run(2, "frobnicate")
	env.running = func(config.Dirs) bool { return true }
	run(1, "prune")
}

// list and prune on a host without a cache make no directory at all; install makes them.
func TestBrowserListPruneMakeNoDirectories(t *testing.T) {
	root := t.TempDir()
	dirs := config.Dirs{Config: root + "/config", Data: root + "/data", Cache: root + "/cache", Logs: root + "/logs", Run: root + "/run"}
	ensured := 0
	env := browserEnv{dirs: func() (config.Dirs, error) { return dirs, nil }, running: func(config.Dirs) bool { return false },
		ensure: func(config.Dirs) error { ensured++; return nil }}
	for _, args := range [][]string{{"list"}, {"list", "--json"}, {"prune"}, {"prune", "--force", "--keep", "0"}} {
		var out, errb bytes.Buffer
		if code := runBrowser(args, env, &out, &errb); code != 0 {
			t.Fatalf("%v: %d %s%s", args, code, out.String(), errb.String())
		}
	}
	if ents, _ := os.ReadDir(root); len(ents) != 0 || ensured != 0 {
		t.Errorf("list and prune made %d entries, ensured %d times", len(ents), ensured)
	}
}
