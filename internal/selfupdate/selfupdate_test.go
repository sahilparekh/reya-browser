package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// entry is one file of a test archive.
type entry struct {
	name, link string
	body       string
	typ        byte
}

func makeArchive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Linkname: e.link, Typeflag: typ, Mode: 0o755}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// script is a stand-in for a reya-browser binary: a shell script answering `version`.
func script(version string, code int) string {
	return fmt.Sprintf("#!/bin/sh\necho \"reya-browser %s (commit test, built today)\"\nexit %d\n", version, code)
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// fakeRelease is a local stand-in for GitHub Releases.
type fakeRelease struct {
	srv     *httptest.Server
	mu      *sync.Mutex
	latest  string // tag the latest redirect names; "" answers 404
	archive []byte
	sums    string // checksums.txt; "" means a correct one
	// truncate sends a Content-Length larger than the body.
	truncate bool
	// chunked sends the archive without a Content-Length.
	chunked  bool
	status   int // for /releases/latest when not a redirect
	requests []*http.Request
}

func newFake(t *testing.T, latest string, archive []byte) *fakeRelease {
	f := &fakeRelease{mu: new(sync.Mutex), latest: latest, archive: archive}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// with changes the fake's settings while no request reads them.
func (f *fakeRelease) with(change func(*fakeRelease)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeRelease) seen() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeRelease) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	f2 := *f
	f.mu.Unlock()
	f = &f2
	switch {
	case r.URL.Path == "/o/r/releases/latest":
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		if f.latest == "" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/o/r/releases/tag/"+f.latest, http.StatusFound)
	case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
		s := f.sums
		if s == "" {
			v, _ := ParseVersion(strings.Split(r.URL.Path, "/")[5])
			s = sum(f.archive) + "  " + ArchiveName(v, runtime.GOOS, runtime.GOARCH) + "\n" + strings.Repeat("0", 64) + "  other.tar.gz\n"
		}
		fmt.Fprint(w, s)
	case strings.HasSuffix(r.URL.Path, ".tar.gz"), strings.HasSuffix(r.URL.Path, ".zip"):
		switch {
		case f.truncate:
			w.Header().Set("Content-Length", fmt.Sprint(len(f.archive)+1000))
			_, _ = w.Write(f.archive)
		case f.chunked:
			_, _ = w.Write(f.archive[:1])
			w.(http.Flusher).Flush()
			_, _ = w.Write(f.archive[1:])
		default:
			_, _ = w.Write(f.archive)
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeRelease) client() *Client {
	return &Client{Repo: "o/r", Base: f.srv.URL, API: f.srv.URL + "/api", Version: "0.1.0", Transport: f.srv.Client().Transport}
}

func TestParseAndCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"v1.0.0", "1.0.0", 0},
		{"1.0.0+build.5", "1.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.2.0", "1.10.0", -1},
		{"2.0.0", "1.99.99", 1},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1},
		{"1.0.0-alpha.beta", "1.0.0-beta", -1},
		{"1.0.0-beta.2", "1.0.0-beta.11", -1},
		{"1.0.0-beta.11", "1.0.0-rc.1", -1},
		{"0.2.0-rc.1", "0.1.9", 1},
		{"1.0.0-alpha.1", "1.0.0-alpha.-1", -1},
		{"1.0.0-rc.9", "1.0.0-rc.10", -1},
		{"1.0.0-rc.99999999999999999999", "1.0.0-rc.100000000000000000000", -1},
	} {
		a, ok1 := ParseVersion(c.a)
		b, ok2 := ParseVersion(c.b)
		if !ok1 || !ok2 {
			t.Fatalf("parse %q %q", c.a, c.b)
		}
		if got := a.Compare(b); got != c.want {
			t.Errorf("%s vs %s = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := b.Compare(a); got != -c.want {
			t.Errorf("%s vs %s = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
	for _, bad := range []string{"", "dev", "1", "1.2", "1.2.3.4", "01.2.3", "1.2.3-", "1.2.x", "v", "1.2.3-a..b", "1.2.3-a/b", "-1.2.3", "1.0.0-rc.01", "1.0.0-00"} {
		if _, ok := ParseVersion(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	if v, _ := ParseVersion("v0.2.0-rc.1+x"); v.String() != "0.2.0-rc.1" || v.Tag() != "v0.2.0-rc.1" {
		t.Errorf("render %v", v)
	}
}

func TestDetectInstallMethod(t *testing.T) {
	home := "/home/ada"
	for _, c := range []struct {
		name    string
		p       Probe
		want    Method
		command string
	}{
		{"release in ~/.local/bin", Probe{Path: home + "/.local/bin/reya-browser", Version: "0.1.0"}, MethodRelease, ""},
		{"release in /usr/local/bin", Probe{Path: "/usr/local/bin/reya-browser", Version: "0.1.0"}, MethodRelease, ""},
		{"homebrew cellar", Probe{Path: "/opt/homebrew/Cellar/reya-browser/0.1.0/bin/reya-browser", Version: "0.1.0"}, MethodHomebrew, "brew upgrade"},
		{"linuxbrew", Probe{Path: "/home/linuxbrew/.linuxbrew/Cellar/reya-browser/0.1.0/bin/reya-browser", Version: "0.1.0"}, MethodHomebrew, "brew upgrade"},
		{"intel homebrew prefix is not a brew install", Probe{Path: "/usr/local/bin/reya-browser", Version: "0.1.0",
			Getenv: envOf(map[string]string{"HOMEBREW_PREFIX": "/usr/local"})}, MethodRelease, ""},
		{"snap", Probe{Path: "/snap/reya-browser/12/bin/reya-browser", Version: "0.1.0"}, MethodSnap, "snap refresh"},
		{"npm", Probe{Path: "/usr/lib/node_modules/reya-browser/bin/reya-browser", Version: "0.1.0"}, MethodNPM, "npm install -g"},
		{"pipx", Probe{Path: home + "/.local/pipx/venvs/reya-browser/bin/reya-browser", Version: "0.1.0"}, MethodPipx, "pipx upgrade"},
		{"pip", Probe{Path: "/usr/lib/python3/site-packages/reya_browser/bin/reya-browser", Version: "0.1.0"}, MethodPip, "pip install --upgrade"},
		{"go install with a module version", Probe{Path: "/somewhere/reya-browser", Version: "dev", ModuleVersion: "v0.1.0"}, MethodGo, "go install"},
		{"go install into GOBIN", Probe{Path: "/gobin/reya-browser", Version: "0.1.0", Getenv: envOf(map[string]string{"GOBIN": "/gobin"})}, MethodGo, "go install"},
		{"go install into ~/go/bin", Probe{Path: home + "/go/bin/reya-browser", Version: "0.1.0", Home: home}, MethodGo, "go install"},
		{"build in a clone", Probe{Path: "/src/reya-browser", Version: "dev", ModuleVersion: "v0.0.0-20261206-abcdef+dirty", VCS: true}, MethodDev, ""},
		{"dev build", Probe{Path: "/src/reya-browser", Version: "dev", ModuleVersion: "(devel)"}, MethodDev, ""},
		{"docker", Probe{Path: "/usr/local/bin/reya-browser", Version: "0.1.0", Exists: func(n string) bool { return n == "/.dockerenv" }}, MethodContainer, ""},
		{"podman", Probe{Path: "/usr/local/bin/reya-browser", Version: "0.1.0", Getenv: envOf(map[string]string{"container": "podman"})}, MethodContainer, ""},
	} {
		if runtime.GOOS == "windows" && strings.HasPrefix(c.name, "go install into") {
			continue // Unix paths are not absolute on Windows, so they are not under GOBIN
		}
		in := Detect(c.p)
		if in.Method != c.want || !strings.Contains(in.Command, c.command) || (c.command == "" && in.Command != "") {
			t.Errorf("%s: %+v, want %s %q", c.name, in, c.want, c.command)
		}
		if in.Managed() != (c.want != MethodRelease) {
			t.Errorf("%s: managed = %v", c.name, in.Managed())
		}
		if (c.want == MethodContainer || c.want == MethodDev) && in.Reason == "" {
			t.Errorf("%s: no reason", c.name)
		}
	}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestRepoFrom(t *testing.T) {
	if r, err := RepoFrom(envOf(nil)); r != DefaultRepo || err != nil {
		t.Errorf("default: %q %v", r, err)
	}
	if r, err := RepoFrom(envOf(map[string]string{RepoEnv: "me/fork"})); r != "me/fork" || err != nil {
		t.Errorf("fork: %q %v", r, err)
	}
	for _, bad := range []string{"evil.com/x/y", "https://evil.com", "a/../b", "a", "a/b?x", "../x", ".x/y", "x/-y", "_x/y", "x/.git"} {
		if _, err := RepoFrom(envOf(map[string]string{RepoEnv: bad})); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestLatestFromRedirect(t *testing.T) {
	f := newFake(t, "v0.2.0", nil)
	v, err := f.client().Latest(context.Background(), "stable")
	if err != nil || v.String() != "0.2.0" {
		t.Fatalf("latest = %v, %v", v, err)
	}
	f.with(func(f *fakeRelease) { f.latest = "" })
	if _, err := f.client().Latest(context.Background(), "stable"); err == nil || !strings.Contains(err.Error(), "no published release") {
		t.Errorf("no release: %v", err)
	}
	f.with(func(f *fakeRelease) { f.latest = "nightly" })
	if _, err := f.client().Latest(context.Background(), "stable"); err == nil {
		t.Error("a tag that is not a version was accepted")
	}
}

func TestLatestBetaChannel(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/repos/o/r/releases" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"tag_name":"v0.2.0"},{"tag_name":"v0.3.0-rc.1","prerelease":true},{"tag_name":"v9.0.0","draft":true},{"tag_name":"junk"}]`)
	}))
	defer srv.Close()
	c := &Client{Repo: "o/r", Base: srv.URL, API: srv.URL + "/api", Transport: srv.Client().Transport}
	v, err := c.Latest(context.Background(), "beta")
	if err != nil || v.String() != "0.3.0-rc.1" {
		t.Fatalf("beta latest = %v, %v", v, err)
	}
}

// Only https is fetched; a plain http base is refused before any request.
func TestHTTPSOnly(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	c := &Client{Repo: "o/r", Base: srv.URL}
	if _, err := c.Latest(context.Background(), "stable"); err == nil || !strings.Contains(err.Error(), "https only") {
		t.Errorf("http base: %v", err)
	}
}

func TestChecksumFor(t *testing.T) {
	good := strings.Repeat("ab", 32)
	for _, c := range []struct {
		sums, want string
		ok         bool
	}{
		{good + "  a.tar.gz\n", good, true},
		{good + " *a.tar.gz\n", good, true},
		{strings.ToUpper(good) + "  a.tar.gz\n", good, true},
		{good + "  b.tar.gz\n", "", false},
		{"xyz  a.tar.gz\n", "", false},
		{good + "  a.tar.gz\n" + strings.Repeat("cd", 32) + "  a.tar.gz\n", "", false},
		{good + "  xa.tar.gz\n", "", false},
	} {
		got, err := checksumFor([]byte(c.sums), "a.tar.gz")
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%q: %q %v", c.sums, got, err)
		}
	}
}

func TestDownloadVerifies(t *testing.T) {
	v, _ := ParseVersion("0.2.0")
	archive := makeArchive(t, entry{name: "reya-browser", body: script("0.2.0", 0)}, entry{name: "LICENSE", body: "x"})
	ctx := context.Background()

	t.Run("good", func(t *testing.T) {
		f := newFake(t, "v0.2.0", archive)
		p, err := f.client().Download(ctx, v, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); !bytes.Equal(b, archive) {
			t.Error("archive differs")
		}
	})
	t.Run("chunked", func(t *testing.T) {
		f := newFake(t, "v0.2.0", archive)
		f.with(func(f *fakeRelease) { f.chunked = true })
		if _, err := f.client().Download(ctx, v, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	})
	for _, c := range []struct {
		name string
		set  func(*fakeRelease, *Client)
		want string
	}{
		{"bad checksum", func(f *fakeRelease, _ *Client) {
			f.sums = strings.Repeat("0", 64) + "  " + ArchiveName(v, runtime.GOOS, runtime.GOARCH) + "\n"
		}, "checksum mismatch"},
		{"not in checksums.txt", func(f *fakeRelease, _ *Client) { f.sums = sum(archive) + "  something-else.tar.gz\n" }, "not listed in checksums.txt"},
		{"truncated", func(f *fakeRelease, _ *Client) { f.truncate = true }, "unexpected EOF"},
		{"oversize by header", func(_ *fakeRelease, c *Client) { c.MaxArchive = 64 }, "more than the 64"},
		{"oversize without a length", func(f *fakeRelease, c *Client) { f.chunked, c.MaxArchive = true, 64 }, "more than the 64"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t, "v0.2.0", archive)
			cl := f.client()
			f.with(func(f *fakeRelease) { c.set(f, cl) })
			dir := t.TempDir()
			_, err := cl.Download(ctx, v, dir)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("left %v behind", left)
			}
		})
	}
}

// writeBinary makes a fake installed binary and returns its path.
func writeBinary(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "reya-browser")
	if err := os.WriteFile(p, []byte(body), 0o750); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeArchive(t *testing.T, entries ...entry) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(p, makeArchive(t, entries...), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func noTemps(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			t.Errorf("temporary file %s left behind", e.Name())
		}
	}
}

func TestReplaceKeepsOldAndMode(t *testing.T) {
	dir := t.TempDir()
	bin := writeBinary(t, dir, script("0.1.0", 0))
	// A file an interrupted run left behind is cleaned up.
	if err := os.WriteFile(filepath.Join(dir, tempPrefix+"new-123"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := writeArchive(t, entry{name: "./reya-browser", body: script("0.2.0", 0)})
	res, err := Replace(context.Background(), archive, bin, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); string(b) != script("0.2.0", 0) {
		t.Errorf("binary = %q", b)
	}
	if b, _ := os.ReadFile(res.Old); res.Old != bin+".old" || string(b) != script("0.1.0", 0) {
		t.Errorf("old %s = %q", res.Old, b)
	}
	if fi, _ := os.Stat(bin); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o750 {
		t.Errorf("mode %v", fi.Mode())
	}
	if !strings.Contains(res.Output, "reya-browser 0.2.0") {
		t.Errorf("output %q", res.Output)
	}
	noTemps(t, dir)
}

func TestReplaceRollsBackWhenNewBinaryFails(t *testing.T) {
	dir := t.TempDir()
	bin := writeBinary(t, dir, script("0.1.0", 0))
	archive := writeArchive(t, entry{name: "reya-browser", body: script("0.2.0", 1)})
	_, err := Replace(context.Background(), archive, bin, Options{})
	var rb *RolledBackError
	if !errors.As(err, &rb) || rb.RestoreErr != nil {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(bin); string(b) != script("0.1.0", 0) {
		t.Errorf("not rolled back: %q", b)
	}
	if _, err := os.Stat(bin + ".old"); err != nil {
		t.Error("the .old copy is gone")
	}
	noTemps(t, dir)
}

func TestReplaceRefusesUnsafeArchives(t *testing.T) {
	for _, c := range []struct {
		name    string
		entries []entry
		want    string
	}{
		{"parent path", []entry{{name: "../evil", body: "x"}, {name: "reya-browser", body: "x"}}, "unsafe path"},
		{"nested parent path", []entry{{name: "a/../../evil", body: "x"}, {name: "reya-browser", body: "x"}}, "unsafe path"},
		{"absolute", []entry{{name: "/tmp/evil", body: "x"}, {name: "reya-browser", body: "x"}}, "unsafe path"},
		{"backslash", []entry{{name: `..\evil`, body: "x"}, {name: "reya-browser", body: "x"}}, "unsafe path"},
		{"symlink out", []entry{{name: "link", link: "/etc/passwd", typ: tar.TypeSymlink}, {name: "reya-browser", body: "x"}}, "unsafe path"},
		{"binary is a symlink", []entry{{name: "reya-browser", link: "other", typ: tar.TypeSymlink}}, "not a single regular file"},
		{"binary twice", []entry{{name: "reya-browser", body: "x"}, {name: "./reya-browser", body: "y"}}, "not a single regular file"},
		{"no binary", []entry{{name: "bin/reya-browser", body: "x"}}, "holds no reya-browser"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeBinary(t, dir, script("0.1.0", 0))
			archive := writeArchive(t, c.entries...)
			_, err := Replace(context.Background(), archive, bin, Options{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if b, _ := os.ReadFile(bin); string(b) != script("0.1.0", 0) {
				t.Error("binary changed")
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "evil")); err == nil {
				t.Error("an entry was written outside")
			}
			if _, err := os.Stat(bin + ".old"); err == nil {
				t.Error("nothing should have been moved")
			}
			noTemps(t, dir)
		})
	}
}

func TestReplaceSizeLimit(t *testing.T) {
	dir := t.TempDir()
	bin := writeBinary(t, dir, "old")
	archive := writeArchive(t, entry{name: "reya-browser", body: strings.Repeat("x", 1000)})
	if _, err := Replace(context.Background(), archive, bin, Options{MaxBinary: 100}); err == nil || !strings.Contains(err.Error(), "more than the 100") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "old" {
		t.Error("binary changed")
	}
	noTemps(t, dir)
}

func TestResolveTargetFollowsLinks(t *testing.T) {
	dir := t.TempDir()
	bin := writeBinary(t, dir, "x")
	link := filepath.Join(t.TempDir(), "rb")
	if err := os.Symlink(bin, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symbolic link needs Developer Mode or an elevated token on Windows")
		}
		t.Fatal(err)
	}
	got, err := ResolveTarget(link)
	want, _ := filepath.EvalSymlinks(bin)
	if err != nil || got != want {
		t.Errorf("resolve = %q %v, want %q", got, err, want)
	}
	if _, err := ResolveTarget(dir); err == nil {
		t.Error("a directory was accepted")
	}
}

func TestLockIsExclusive(t *testing.T) {
	bin := writeBinary(t, t.TempDir(), "x")
	unlock, err := Lock(bin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(bin); !errors.Is(err, ErrBusy) {
		t.Fatalf("second lock: %v", err)
	}
	unlock()
	unlock2, err := Lock(bin)
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	unlock2()
}

func TestCheckWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod cannot make a directory unwritable on Windows")
	}
	dir := t.TempDir()
	bin := writeBinary(t, dir, "x")
	if err := CheckWritable(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	err := CheckWritable(bin)
	if err == nil || !strings.Contains(err.Error(), "not writable") || strings.Contains(err.Error(), "sudo") {
		t.Errorf("err = %v", err)
	}
}

// ---- the daily check ----

func TestNextDelayBounds(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	lo := func(int64) int64 { return 0 }
	hi := func(n int64) int64 { return n - 1 }
	for _, c := range []struct {
		name     string
		last     time.Time
		min, max time.Duration
	}{
		{"never checked", time.Time{}, MinJitter, MaxJitter},
		{"checked a day ago", now.Add(-25 * time.Hour), MinJitter, MaxJitter},
		{"checked an hour ago", now.Add(-time.Hour), 23*time.Hour + MinJitter, 23*time.Hour + MaxJitter},
		{"checked in the future", now.Add(time.Hour), CheckInterval + MinJitter, CheckInterval + MaxJitter},
	} {
		a, b := NextDelay(c.last, now, lo), NextDelay(c.last, now, hi)
		if a != c.min || b >= c.max || b < c.max-time.Nanosecond {
			t.Errorf("%s: delays %v..%v, want [%v, %v)", c.name, a, b, c.min, c.max)
		}
	}
	for range 1000 {
		if d := NextDelay(time.Time{}, now, nil); d < MinJitter || d >= MaxJitter {
			t.Fatalf("random jitter %v out of bounds", d)
		}
	}
}

func TestDailyCheckCachesAndIsSilent(t *testing.T) {
	f := newFake(t, "v0.3.0", nil)
	data := t.TempDir()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ch := &Checker{Client: f.client(), Channel: "stable", DataDir: data, Now: func() time.Time { return now }}
	ch.Once(context.Background())
	st, ok := ReadCheck(data)
	if !ok || st.Latest != "0.3.0" || !st.CheckedAt.Equal(now) {
		t.Fatalf("state %+v %v", st, ok)
	}
	if n := Notice(data, "0.2.0", "stable"); n != "a newer version 0.3.0 is available: run reya-browser update" {
		t.Errorf("notice %q", n)
	}
	if n := Notice(data, "0.3.0", "stable"); n != "" {
		t.Errorf("notice when current: %q", n)
	}
	if n := Notice(data, "dev", "stable"); n != "" {
		t.Errorf("notice for dev: %q", n)
	}

	// Only a User-Agent goes out: no ids, no host names, no cookies, no encoding header.
	r := f.seen()[0]
	var names []string
	for k := range r.Header {
		names = append(names, k)
	}
	if !slices.Equal(names, []string{"User-Agent"}) || r.Header.Get("User-Agent") != "reya-browser/0.1.0" || r.Method != http.MethodGet || r.URL.RawQuery != "" {
		t.Errorf("request %s %s headers %v", r.Method, r.URL, r.Header)
	}

	// A failure changes only the time: the last answer stays, nothing is printed or logged
	// (the checker has no output at all), and the next try waits a day.
	f.with(func(f *fakeRelease) { f.status = http.StatusInternalServerError })
	later := now.Add(25 * time.Hour)
	ch.Now = func() time.Time { return later }
	ch.Once(context.Background())
	st, _ = ReadCheck(data)
	if st.Latest != "0.3.0" || !st.CheckedAt.Equal(later) {
		t.Errorf("after a failure: %+v", st)
	}
	if d := NextDelay(st.CheckedAt, later, nil); d < CheckInterval {
		t.Errorf("a failed check is retried after %v", d)
	}
	// An unreachable server is just as silent.
	ch.Client = &Client{Repo: "o/r", Base: "https://127.0.0.1:1", Version: "0.1.0", Timeout: time.Second}
	ch.Once(context.Background())
}

// Run waits for the delay before it asks, and stops with its context.
func TestDailyCheckRunWaits(t *testing.T) {
	f := newFake(t, "v0.3.0", nil)
	data := t.TempDir()
	now := time.Now()
	if err := writeCheck(data, CheckState{CheckedAt: now.Add(-time.Hour), Latest: "0.2.0"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&Checker{Client: f.client(), DataDir: data}).Run(ctx)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if n := len(f.seen()); n != 0 {
		t.Errorf("checked %d times within a day of the last check", n)
	}
}

func TestCheckEnabled(t *testing.T) {
	if CheckEnabled(true, "0.1.0") {
		t.Error("the check is on inside a test binary")
	}
	for _, c := range []struct {
		on      bool
		version string
		inTest  bool
		want    bool
	}{
		{true, "0.1.0", false, true},
		{false, "0.1.0", false, false},
		{true, "dev", false, false},
		{true, "garbage", false, false},
		{true, "0.1.0", true, false},
	} {
		if got := checkEnabled(c.on, c.version, c.inTest); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// The notice follows the channel: a pre-release only on beta, and never an answer that was
// found on the other channel.
func TestNoticeFollowsChannel(t *testing.T) {
	data := t.TempDir()
	if err := writeCheck(data, CheckState{CheckedAt: time.Now(), Latest: "0.3.0-rc.1", Channel: "beta"}); err != nil {
		t.Fatal(err)
	}
	if n := Notice(data, "0.2.0", "beta"); !strings.Contains(n, "0.3.0-rc.1") {
		t.Errorf("beta: %q", n)
	}
	if n := Notice(data, "0.2.0", "stable"); n != "" {
		t.Errorf("stable sees a beta answer: %q", n)
	}
	if err := writeCheck(data, CheckState{CheckedAt: time.Now(), Latest: "0.3.0-rc.1", Channel: "stable"}); err != nil {
		t.Fatal(err)
	}
	if n := Notice(data, "0.2.0", ""); n != "" {
		t.Errorf("stable offers a pre-release: %q", n)
	}
	// A check on another channel than the file's starts afresh: a failure leaves no stale answer.
	f := newFake(t, "", nil)
	f.with(func(f *fakeRelease) { f.status = http.StatusInternalServerError })
	(&Checker{Client: f.client(), Channel: "beta", DataDir: data}).Once(context.Background())
	if st, _ := ReadCheck(data); st.Channel != "beta" || st.Latest != "" {
		t.Errorf("after switching channel: %+v", st)
	}
}

// Only a small regular file is read as the check's state.
func TestReadCheckRefusesOddFiles(t *testing.T) {
	data := t.TempDir()
	target := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(target, []byte(`{"latest":"9.0.0","channel":"stable"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	switch err := os.Symlink(target, filepath.Join(data, CheckFile)); {
	case err != nil && runtime.GOOS == "windows":
		t.Log("symbolic links need Developer Mode or an elevated token on Windows; the link case is not checked")
	case err != nil:
		t.Fatal(err)
	default:
		if _, ok := ReadCheck(data); ok {
			t.Error("a symlink was followed")
		}
	}
	_ = os.Remove(filepath.Join(data, CheckFile))
	if err := os.WriteFile(filepath.Join(data, CheckFile), bytes.Repeat([]byte(" "), maxCheckFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadCheck(data); ok {
		t.Error("an oversized file was read")
	}
}
