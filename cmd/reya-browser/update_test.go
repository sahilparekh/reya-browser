package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/selfupdate"
)

// fakeBinary is a shell script standing in for a reya-browser binary: it answers `version`
// with the given version and exits with code.
func fakeBinary(version string, code int) string {
	return fmt.Sprintf("#!/bin/sh\necho \"reya-browser %s (commit test, built today)\"\nexit %d\n", version, code)
}

// releaseArchive is a release archive holding body as the binary, in this system's release
// format: a zip with reya-browser.exe on Windows, a tar.gz with reya-browser elsewhere.
func releaseArchive(t *testing.T, body string) []byte {
	t.Helper()
	if runtime.GOOS != "windows" {
		return tarGz(t, "reya-browser", body)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{{"LICENSE", "license"}, {"reya-browser.exe", body}} {
		w, err := zw.Create(f.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(f.body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// scriptCheck stands in for running a fake binary where shell scripts cannot run (Windows): it
// reads what the script would print and how it would exit.
func scriptCheck(_ context.Context, path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	out, code := "", 0
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "echo "); ok {
			out = strings.Trim(v, `"`)
		}
		if v, ok := strings.CutPrefix(line, "exit "); ok {
			fmt.Sscan(v, &code)
		}
	}
	if code != 0 {
		return out, fmt.Errorf("exit status %d", code)
	}
	return out, nil
}

func tarGz(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{{"LICENSE", "license"}, {name, body}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(f.body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// releaseServer is a local stand-in for GitHub Releases with one release per tag.
type releaseServer struct {
	srv       *httptest.Server
	latest    string
	archives  map[string][]byte // by version
	badSum    bool
	downloads atomic.Int32
	requests  atomic.Int32
	// gate, when set, holds archive downloads until it is closed; started reports each one.
	gate    chan struct{}
	started chan struct{}
}

func newReleaseServer(t *testing.T, latest string, archives map[string][]byte) *releaseServer {
	rs := &releaseServer{latest: latest, archives: archives}
	rs.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.requests.Add(1)
		parts := strings.Split(r.URL.Path, "/")
		switch {
		case r.URL.Path == "/o/r/releases/latest":
			http.Redirect(w, r, "/o/r/releases/tag/"+rs.latest, http.StatusFound)
		case len(parts) == 7 && parts[4] == "download":
			v := strings.TrimPrefix(parts[5], "v")
			a, ok := rs.archives[v]
			if !ok {
				http.NotFound(w, r)
				return
			}
			ver, _ := selfupdate.ParseVersion(v)
			name := selfupdate.ArchiveName(ver, runtime.GOOS, runtime.GOARCH)
			switch parts[6] {
			case "checksums.txt":
				h := sha256.Sum256(a)
				s := hex.EncodeToString(h[:])
				if rs.badSum {
					s = strings.Repeat("0", 64)
				}
				fmt.Fprintf(w, "%s  %s\n", s, name)
			case name:
				rs.downloads.Add(1)
				if rs.started != nil {
					rs.started <- struct{}{}
				}
				if rs.gate != nil {
					<-rs.gate
				}
				_, _ = w.Write(a)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(rs.srv.Close)
	return rs
}

type updateFixture struct {
	env      updateEnv
	bin      string
	rs       *releaseServer
	restarts []string
	mu       sync.Mutex
}

// newUpdateFixture installs a fake binary of version current in a temporary directory and
// points update at a fake release server whose latest release is latest.
func newUpdateFixture(t *testing.T, current, latest string, newCode int) *updateFixture {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "reya-browser")
	if err := os.WriteFile(bin, []byte(fakeBinary(current, 0)), 0o755); err != nil {
		t.Fatal(err)
	}
	archives := map[string][]byte{}
	for _, v := range []string{"0.1.0", "0.2.0", "0.3.0"} {
		code := 0
		if v == strings.TrimPrefix(latest, "v") {
			code = newCode
		}
		archives[v] = releaseArchive(t, fakeBinary(v, code))
	}
	rs := newReleaseServer(t, latest, archives)
	f := &updateFixture{bin: bin, rs: rs}
	f.env = updateEnv{
		version: current,
		probe:   selfupdate.Probe{Path: bin, Version: current},
		client:  &selfupdate.Client{Repo: "o/r", Base: rs.srv.URL, Version: current, Transport: rs.srv.Client().Transport},
		channel: func() (string, error) { return "stable", nil },
		afterUpdate: func(v, binary string, _, _ io.Writer) serviceOutcome {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.restarts = append(f.restarts, v+" "+binary)
			return serviceOutcome{State: "not-running"}
		},
	}
	if runtime.GOOS == "windows" {
		f.env.check = scriptCheck
	}
	return f
}

func (f *updateFixture) run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runUpdate(args, f.env, &out, &errb)
	return code, out.String(), errb.String()
}

func (f *updateFixture) content(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.bin)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateReplacesBinary(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	code, out, errs := f.run("--yes")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errs)
	}
	if f.content(t) != fakeBinary("0.2.0", 0) {
		t.Error("binary not replaced")
	}
	if b, _ := os.ReadFile(f.bin + ".old"); string(b) != fakeBinary("0.1.0", 0) {
		t.Errorf(".old = %q", b)
	}
	if !strings.Contains(out, "checksum verified") || !strings.Contains(out, "0.1.0 → 0.2.0") {
		t.Errorf("output %q", out)
	}
	if strings.Contains(out+errs, "signature") {
		t.Errorf("claims a signature: %q", out+errs)
	}
	if len(f.restarts) != 1 || !strings.HasPrefix(f.restarts[0], "0.2.0 ") {
		t.Errorf("service step: %v", f.restarts)
	}
	// Running it again finds nothing to do.
	f.env.version, f.env.probe.Version = "0.2.0", "0.2.0"
	if code, out, _ := f.run("--yes"); code != 0 || !strings.Contains(out, "up to date") {
		t.Errorf("second run: %d %q", code, out)
	}
}

func TestUpdateBadChecksumLeavesBinary(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	f.rs.badSum = true
	before := f.content(t)
	code, _, errs := f.run("--yes")
	if code != 1 || !strings.Contains(errs, "checksum mismatch") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if f.content(t) != before {
		t.Error("binary changed")
	}
	if _, err := os.Stat(f.bin + ".old"); err == nil {
		t.Error(".old written")
	}
	if len(f.restarts) != 0 {
		t.Error("service step ran")
	}
}

func TestUpdateRollsBackWhenNewBinaryFails(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 1)
	code, _, errs := f.run("--yes")
	if code != 1 || !strings.Contains(errs, "previous binary was put back") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if f.content(t) != fakeBinary("0.1.0", 0) {
		t.Error("not rolled back")
	}
	if len(f.restarts) != 0 {
		t.Error("service step ran after a rollback")
	}
}

func TestUpdatePackageManagersChangeNothing(t *testing.T) {
	for _, c := range []struct {
		path, version, module, want string
		exists                      bool
	}{
		{"/opt/homebrew/Cellar/reya-browser/0.1.0/bin/reya-browser", "0.1.0", "", "brew upgrade reya-browser", false},
		{"/usr/lib/node_modules/reya-browser/bin/reya-browser", "0.1.0", "", "npm install -g", false},
		{"/home/a/.local/pipx/venvs/reya-browser/bin/reya-browser", "0.1.0", "", "pipx upgrade", false},
		{"/usr/lib/python3/site-packages/reya_browser/reya-browser", "0.1.0", "", "pip install --upgrade", false},
		{"/x/reya-browser", "dev", "v0.1.0", "go install github.com/sahilparekh/reya-browser/cmd/reya-browser@latest", false},
		{"/usr/local/bin/reya-browser", "0.1.0", "", "container", true},
		{"/src/reya-browser", "dev", "(devel)", "development build", false},
	} {
		f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
		f.env.version = c.version
		f.env.probe = selfupdate.Probe{Path: c.path, Version: c.version, ModuleVersion: c.module,
			Exists: func(n string) bool { return c.exists && n == "/.dockerenv" }}
		code, out, errs := f.run("--yes")
		if code != 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s: exit %d, %q %q", c.path, code, out, errs)
		}
		if n := f.rs.requests.Load(); n != 0 {
			t.Errorf("%s: %d requests", c.path, n)
		}
		if f.content(t) != fakeBinary("0.1.0", 0) || len(f.restarts) != 0 {
			t.Errorf("%s: something changed", c.path)
		}
	}
}

func TestUpdateCheckReportsAndExitCode(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	code, out, _ := f.run("--check")
	if code != updateExitAvailable || !strings.Contains(out, "current   0.1.0") || !strings.Contains(out, "latest    0.2.0") ||
		!strings.Contains(out, "install   release") || !strings.Contains(out, "would replace") {
		t.Errorf("available: exit %d, %q", code, out)
	}
	code, out, _ = f.run("--check", "--json")
	var rep updateReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil || code != 3 || !rep.UpdateAvailable || rep.Latest != "0.2.0" || rep.Action != "update" || rep.Updated {
		t.Errorf("json: exit %d, %+v %v", code, rep, err)
	}
	if f.rs.downloads.Load() != 0 || f.content(t) != fakeBinary("0.1.0", 0) {
		t.Error("--check downloaded or changed something")
	}

	f.env.version, f.env.probe.Version = "0.2.0", "0.2.0"
	if code, out, _ := f.run("--check"); code != 0 || !strings.Contains(out, "up to date") {
		t.Errorf("up to date: exit %d, %q", code, out)
	}
	// A package-manager install reports the release and the command.
	f.env.version, f.env.probe = "0.1.0", selfupdate.Probe{Path: "/opt/homebrew/Cellar/reya-browser/0.1.0/bin/reya-browser", Version: "0.1.0"}
	if code, out, _ := f.run("--check"); code != 3 || !strings.Contains(out, "brew upgrade") {
		t.Errorf("homebrew --check: exit %d, %q", code, out)
	}
}

func TestUpdateRefusesDowngrade(t *testing.T) {
	f := newUpdateFixture(t, "0.3.0", "v0.2.0", 0)
	code, out, _ := f.run("--yes")
	if code != 0 || !strings.Contains(out, "newer than the latest release 0.2.0") {
		t.Fatalf("exit %d, %q", code, out)
	}
	if f.content(t) != fakeBinary("0.3.0", 0) || f.rs.downloads.Load() != 0 {
		t.Error("downgraded without --version")
	}
	if code, _, _ := f.run("--check"); code != 0 {
		t.Errorf("--check on a newer version: exit %d", code)
	}
	code, out, errs := f.run("--yes", "--version", "v0.2.0")
	if code != 0 || f.content(t) != fakeBinary("0.2.0", 0) {
		t.Errorf("explicit downgrade: exit %d, %q %q", code, out, errs)
	}
}

func TestUpdateKeepsSymlink(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	link := filepath.Join(t.TempDir(), "reya-browser")
	if err := os.Symlink(f.bin, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symbolic link needs Developer Mode or an elevated token on Windows")
		}
		t.Fatal(err)
	}
	f.env.probe.Path = link
	if code, out, errs := f.run("--yes"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errs)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced")
	}
	if b, _ := os.ReadFile(link); string(b) != fakeBinary("0.2.0", 0) {
		t.Error("the link's target was not replaced")
	}
	if _, err := os.Stat(link + ".old"); err == nil {
		t.Error(".old was put beside the link instead of the binary")
	}
}

func TestUpdateUnwritableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod cannot make a directory unwritable on Windows")
	}
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	dir := filepath.Dir(f.bin)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	code, _, errs := f.run("--yes")
	if code != 1 || !strings.Contains(errs, "not writable") || strings.Contains(errs, "sudo") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if f.rs.downloads.Load() != 0 || f.content(t) != fakeBinary("0.1.0", 0) {
		t.Error("downloaded or changed something")
	}
}

// A binary in a directory other accounts can write is not replaced: the new one would be just as
// exposed, and the service runs it at every login.
func TestUpdateRefusesDirectoryOthersCanWrite(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	dir := filepath.Dir(f.bin)
	if err := permtest.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = permtest.Chmod(dir, 0o700) })
	code, _, errs := f.run("--yes")
	if code != 1 || !strings.Contains(errs, "another account could replace") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if f.rs.downloads.Load() != 0 || f.content(t) != fakeBinary("0.1.0", 0) {
		t.Error("downloaded or changed something")
	}
}

func TestUpdateConcurrentRunsAreRefused(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	f.rs.gate, f.rs.started = make(chan struct{}), make(chan struct{}, 2)
	first := make(chan int, 1)
	go func() {
		code, _, _ := f.run("--yes")
		first <- code
	}()
	select {
	case <-f.rs.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first update did not start downloading")
	}
	code, _, errs := f.run("--yes")
	close(f.rs.gate)
	if code != 1 || !strings.Contains(errs, "another `reya-browser update` is running") {
		t.Errorf("second update: exit %d, %s", code, errs)
	}
	if code := <-first; code != 0 {
		t.Errorf("first update: exit %d", code)
	}
	if f.content(t) != fakeBinary("0.2.0", 0) || f.rs.downloads.Load() != 1 {
		t.Errorf("downloads %d", f.rs.downloads.Load())
	}
}

func TestUpdateAsksFirst(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	if code, _, errs := f.run(); code != 1 || !strings.Contains(errs, "--yes") {
		t.Errorf("no terminal: exit %d, %s", code, errs)
	}
	var asked string
	f.env.confirm = func(q string) bool { asked = q; return false }
	if code, out, _ := f.run(); code != 0 || !strings.Contains(out, "nothing was changed") || !strings.Contains(asked, "from 0.1.0 to 0.2.0") {
		t.Errorf("declined: exit %d, %q, asked %q", code, out, asked)
	}
	if f.content(t) != fakeBinary("0.1.0", 0) || f.rs.downloads.Load() != 0 {
		t.Error("changed after the user declined")
	}
	f.env.confirm = func(string) bool { return true }
	if code, _, _ := f.run(); code != 0 || f.content(t) != fakeBinary("0.2.0", 0) {
		t.Errorf("accepted: exit %d", code)
	}
}

func TestUpdateUsage(t *testing.T) {
	f := newUpdateFixture(t, "0.1.0", "v0.2.0", 0)
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"-h"}, 0, "Exit codes: 0 done"},
		{[]string{"--version", "latest-ish"}, 2, "not a version"},
		{[]string{"now"}, 2, "unexpected argument"},
		{[]string{"--bogus"}, 2, "Usage: reya-browser update"},
	} {
		code, out, errs := f.run(c.args...)
		if code != c.code || !strings.Contains(out+errs, c.want) {
			t.Errorf("%v: exit %d, %q", c.args, code, out+errs)
		}
	}
	if f.rs.requests.Load() != 0 {
		t.Error("usage errors made requests")
	}
	f.env.setupErr = fmt.Errorf("%s: bad", selfupdate.RepoEnv)
	if code, _, errs := f.run("--check"); code != 1 || !strings.Contains(errs, selfupdate.RepoEnv) {
		t.Errorf("bad repo: exit %d, %s", code, errs)
	}
}

func TestUpdateRestartDecision(t *testing.T) {
	n := func(i int) *int { return &i }
	for _, c := range []struct {
		h       health
		restart bool
		state   string
	}{
		{health{Version: "0.1.0", Sessions: n(0)}, true, "left-running"},
		{health{Version: "0.1.0", Sessions: n(2)}, false, "left-running"},
		{health{Version: "0.1.0"}, false, "left-running"},
		{health{Version: "0.2.0", Sessions: n(0)}, false, "current"},
	} {
		o, restart := restartDecision(c.h, "0.2.0")
		if restart != c.restart || o.State != c.state {
			t.Errorf("%+v: %v %+v", c.h, restart, o)
		}
	}
}

func TestDoctorAndStatusShowUpdate(t *testing.T) {
	data := t.TempDir()
	dirs := config.Dirs{Data: data}
	cfg := config.Config{Update: config.Update{Check: true}}
	old := version
	version = "0.1.0"
	t.Cleanup(func() { version = old })

	if c := doctorUpdate(cfg, dirs); c.Status != checkOK || !strings.Contains(c.Summary, "not checked yet") {
		t.Errorf("no check yet: %+v", c)
	}
	b, _ := json.Marshal(selfupdate.CheckState{CheckedAt: time.Now(), Latest: "0.2.0", Channel: "stable"})
	if err := os.WriteFile(filepath.Join(data, selfupdate.CheckFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	want := "a newer version 0.2.0 is available: run reya-browser update"
	if c := doctorUpdate(cfg, dirs); c.Status != checkWarn || c.Summary != want {
		t.Errorf("newer: %+v", c)
	}
	if s := updateStatusLine(cfg, dirs); s != want {
		t.Errorf("status line %q", s)
	}
	cfg.Update.Check = false
	if c := doctorUpdate(cfg, dirs); c.Status != checkSkip || updateStatusLine(cfg, dirs) != "" {
		t.Errorf("check off: %+v", c)
	}
	cfg.Update.Check = true
	version = "0.2.0"
	if c := doctorUpdate(cfg, dirs); c.Status != checkOK || updateStatusLine(cfg, dirs) != "" {
		t.Errorf("current: %+v", c)
	}
	version = "dev"
	if c := doctorUpdate(cfg, dirs); c.Status != checkSkip {
		t.Errorf("dev: %+v", c)
	}
}

// The opt-outs reach the daily check: update.check = false in the file, and
// REYA_BROWSER_NO_UPDATE_CHECK=1 in the environment.
func TestUpdateCheckOptOuts(t *testing.T) {
	root := t.TempDir()
	dirs := config.Dirs{Data: root, Config: root, Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	load := func(file string, env map[string]string) config.Config {
		t.Helper()
		if err := os.WriteFile(dirs.ConfigFile(), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := config.Load(config.Options{Dirs: dirs, Getenv: func(k string) string { return env[k] }})
		if err != nil {
			t.Fatal(err)
		}
		return l.Config
	}
	if !load("", nil).Update.Check {
		t.Fatal("the check should be on by default")
	}
	if load("[update]\ncheck = false\n", nil).Update.Check {
		t.Error("update.check = false ignored")
	}
	if load("", map[string]string{config.NoUpdateCheckEnv: "1"}).Update.Check {
		t.Error(config.NoUpdateCheckEnv + " ignored")
	}
	// And the check never runs inside tests, whatever the configuration says.
	if selfupdate.CheckEnabled(true, "0.1.0") {
		t.Error("the daily check would run in a test")
	}
}
