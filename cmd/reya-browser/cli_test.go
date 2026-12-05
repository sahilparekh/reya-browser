package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cli"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

const storedValue = "St0red-From-Terminal-62"

func testDirs(t *testing.T) config.Dirs {
	t.Helper()
	root := t.TempDir()
	d := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	return d
}

func testKey() []vault.KeySource {
	return []vault.KeySource{vault.NewStaticKeySource("test", bytes.Repeat([]byte{9}, 32))}
}

func stdinFile(t *testing.T, content string) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestVaultCommands(t *testing.T) {
	dirs := testDirs(t)
	env := func(in string) vaultEnv {
		return vaultEnv{Dirs: dirs, Sources: testKey(), Scratch: true, Stdin: stdinFile(t, in),
			Log: slog.New(slog.DiscardHandler)}
	}
	runV := func(in string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runVault(args, env(in), &out, &errb)
		all := out.String() + errb.String()
		if strings.Contains(all, storedValue) {
			t.Fatalf("%v printed the value", args)
		}
		return code, all
	}

	if !isVaultCommand([]string{"secret", "add", "X"}) || isVaultCommand([]string{"secret", "list"}) {
		t.Fatal("isVaultCommand")
	}
	if code, out := runV(storedValue+"\n", "secret", "add", "APP_PASS", "--domains", "app.test", "--stdin"); code != 0 ||
		!strings.Contains(out, "added APP_PASS (password) for app.test") || !strings.Contains(out, "<secret>APP_PASS</secret>") {
		t.Fatalf("add: %d %s", code, out)
	}
	if code, out := runV("new-"+storedValue, "secret", "add", "--stdin", "--domains=app.test", "APP_PASS"); code != 0 ||
		!strings.Contains(out, "updated APP_PASS") {
		t.Fatalf("update with the name after the flags: %d %s", code, out)
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"secret", "add", "NO_SCOPE", "--stdin"}, 2, "--domains"},
		{[]string{"secret", "add", "--stdin", "--domains", "app.test"}, 2, "NAME"},
		{[]string{"secret", "add", "PROMPTED", "--domains", "app.test"}, 1, "not a terminal"},
		{[]string{"secret", "add", "BAD_KIND", "--domains", "app.test", "--kind", "pin", "--stdin"}, 1, ""},
		{[]string{"secret", "rm", "MISSING"}, 1, "SECRET"},
	} {
		code, out := runV(storedValue, c.args...)
		if code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%v: %d %s", c.args, code, out)
		}
	}
	if code, out := runV("", "secret", "add", "EMPTY", "--domains", "app.test", "--stdin"); code != 2 || !strings.Contains(out, "empty") {
		t.Errorf("empty value: %d %s", code, out)
	}

	v, err := vault.Open(runtime.VaultDir(dirs), vault.Options{Sources: testKey(), Scratch: true, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	m, err := v.Describe("APP_PASS")
	if err != nil || len(m.Domains) != 1 || m.Domains[0] != "app.test" || m.Version < 2 {
		t.Errorf("stored meta = %+v, %v", m, err)
	}
	if _, n := v.List(0, 100); n != 1 {
		t.Errorf("%d secrets stored, want 1", n)
	}
	_ = v.Close()

	if code, out := runV("", "secret", "remove", "APP_PASS"); code != 0 || !strings.Contains(out, "removed APP_PASS") {
		t.Fatalf("remove: %d %s", code, out)
	}
}

// A batch of open, fill (several fields), click, wait and snapshot runs from the command line as
// one call with one result per step.
func TestToolCommandBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	var mu sync.Mutex
	var posted []string
	site.HandleFunc("app.test", "GET /cli/form", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Order</title><form method="post" action="/cli/done">
<label>Name <input name="name"></label><label><input type="checkbox" name="gift" value="yes"> Gift</label>
<button type="submit">Send</button></form>`)
	})
	site.HandleFunc("app.test", "POST /cli/done", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		posted = append(posted, r.PostForm.Get("name")+"|"+r.PostForm.Get("gift"))
		mu.Unlock()
		fmt.Fprint(w, `<!doctype html><title>Thanks</title><h1>Thanks</h1>`)
	})

	dirs := testDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	cfg.Browser.Headless = "true"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	lo := chrometest.Options(t, site)
	headless := true
	setup := mcpSetup{Config: cfg, Dirs: dirs, Log: slog.New(slog.DiscardHandler), Runtime: func(o *runtime.Options) {
		o.Launch, o.Headless, o.NoVault = lo, &headless, true
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: lo.Path}, nil
		}
	}}
	spec, _ := cli.Lookup(tools.Default(), "batch")
	steps := `[{"tool":"open","args":{"url":"https://app.test/cli/form"}},
{"tool":"fill","args":{"fields":{"input[name=name]":"Ada","input[name=gift]":true}}},
{"tool":"click","args":{"target":"button[type=submit]"}},
{"tool":"wait","args":{"for":"text","value":"Thanks"}},
{"tool":"snapshot","args":{}}]`
	args, o, err := cli.Parse(spec, []string{"--steps", steps, "--json"}, nil)
	if err != nil || !o.JSON {
		t.Fatalf("parse: %v", err)
	}
	if err := spec.Validate(args); err != nil {
		t.Fatal(err)
	}
	deadline := 60 * time.Second
	if os.Getenv("CI") != "" {
		deadline *= 3
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	var out, errb bytes.Buffer
	code := callTool(ctx, setup, spec, args, true, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errb.String())
	}
	var res struct {
		OK   bool   `json:"ok"`
		URL  string `json:"url"`
		Data struct {
			Steps []struct {
				Step int    `json:"step"`
				Tool string `json:"tool"`
				OK   bool   `json:"ok"`
			} `json:"steps"`
		} `json:"data"`
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if err := json.NewDecoder(io.LimitReader(&out, 1<<20)).Decode(&res); err != nil {
		t.Fatalf("output is not one JSON result: %v", err)
	}
	if !res.OK || len(res.Data.Steps) != 5 || res.Data.Steps[4].Tool != "snapshot" || !strings.Contains(res.URL, "/cli/done") {
		t.Fatalf("result = %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 1 || posted[0] != "Ada|yes" {
		t.Fatalf("posted = %v", posted)
	}
}
