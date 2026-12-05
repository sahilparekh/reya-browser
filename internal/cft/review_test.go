package cft

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// --- Origin and transport ---------------------------------------------------

func TestReviewOriginVariants(t *testing.T) {
	m, err := New(Options{Dir: t.TempDir() + "/c", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	const good = "/chrome-for-testing-public/1.2.3.4/linux64/chrome-linux64.zip"
	for u, want := range map[string]bool{
		"https://storage.googleapis.com" + good:                               true,
		"https://STORAGE.googleapis.COM" + good:                               true, // host case is not significant
		"HTTPS://storage.googleapis.com" + good:                               true,
		"https://storage.googleapis.com." + good:                              false, // trailing dot
		"https://storage.googleapis.com:443" + good:                           false,
		"https://storage.googleapis.com:8443" + good:                          false,
		"https://storage.googleapis.com@evil.test" + good:                     false,
		"https://storage.googleapis.com:x@evil.test" + good:                   false,
		"https://evil.test@storage.googleapis.com" + good:                     false,
		"https://142.250.1.1" + good:                                          false,
		"https://[2607:f8b0::1]" + good:                                       false,
		"http://storage.googleapis.com" + good:                                false,
		"ftp://storage.googleapis.com" + good:                                 false,
		"https:storage.googleapis.com" + good:                                 false, // opaque
		"//storage.googleapis.com" + good:                                     false, // scheme-relative
		"https://storage.googleapis.com/chrome-for-testing-public-evil/x.zip": false,
		"https://storage.googleapis.com/chrome-for-testing-public":            false, // not under the prefix
		"https://storage.googleapis.com/Chrome-For-Testing-Public/x.zip":      false,
		"https://storage.googleapis.com/chrome-for-testing-public/..":         false,
		"https://storage.googleapis.com/x/chrome-for-testing-public/y.zip":    false,
	} {
		pu, err := url.Parse(u)
		if err != nil {
			continue // unparsable never reaches originAllowed
		}
		if got := originAllowed(pu, m.allowed); got != want {
			t.Errorf("%s: allowed=%v, want %v", u, got, want)
		}
	}
	// The index is fetched from its own origin only.
	for u, want := range map[string]bool{
		DefaultIndexBaseURL + "/" + indexKnownGood:                                   true,
		"https://googlechromelabs.github.io/chrome-for-testing-evil/x.json":          false,
		"https://googlechromelabs.github.io/other/x.json":                            false,
		"http://googlechromelabs.github.io/chrome-for-testing/" + indexKnownGood:     false,
		"https://storage.googleapis.com/chrome-for-testing-public/" + indexKnownGood: false,
	} {
		pu, _ := url.Parse(u)
		if got := originAllowed(pu, m.indexOrigins()); got != want {
			t.Errorf("index %s: allowed=%v, want %v", u, got, want)
		}
	}
}

// The default transport ignores proxy environment variables and keeps
// certificate verification on.
func TestReviewDefaultTransport(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	m, err := New(Options{Dir: t.TempDir() + "/c", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := m.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport %T", m.client.Transport)
	}
	if tr.Proxy != nil {
		t.Error("default transport consults the proxy environment")
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Error("certificate verification is off")
	}
}

// Overrides must still be parseable origins; credentials, queries and odd
// schemes are refused.
func TestReviewOverrideValidation(t *testing.T) {
	dir := t.TempDir() + "/c"
	for _, bad := range []string{"ftp://x.test/", "https://u:p@x.test/", "https://x.test/?a=1", "https://x.test/#f", "file:///etc", "https://"} {
		if _, err := New(Options{Dir: dir, Platform: PlatformLinux64, IndexBaseURL: bad}); err == nil {
			t.Errorf("index base %q accepted", bad)
		}
		if _, err := New(Options{Dir: dir, Platform: PlatformLinux64, AllowedOrigins: []string{bad}}); err == nil {
			t.Errorf("allowed origin %q accepted", bad)
		}
	}
}

// Percent-encoded dot segments ("%2e%2e") pass the "/../" check because it
// looks at the escaped path, so an index entry or redirect can name a path
// outside the allowed prefix whenever the server (or an intermediary)
// normalises dot segments after decoding.
func TestReviewOriginEncodedDotSegments(t *testing.T) {
	m, err := New(Options{Dir: t.TempDir() + "/c", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{
		"https://storage.googleapis.com/chrome-for-testing-public/%2e%2e/other-bucket/x.zip",
		"https://storage.googleapis.com/chrome-for-testing-public/%2E%2E/other-bucket/x.zip",
		"https://storage.googleapis.com/chrome-for-testing-public/.%2e/other-bucket/x.zip",
	} {
		pu, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		if originAllowed(pu, m.allowed) {
			t.Errorf("%s is allowed; decoded path %q leaves the prefix", u, pu.Path)
		}
	}
}

// --- Resume ------------------------------------------------------------------

// A server that ignores Range and answers 200 with the whole body must not
// have it appended to the partial file.
func TestReviewResumeServerIgnoresRange(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	pth := dlPath("140.0.1.2", PlatformLinux64)
	var strip atomic.Bool
	inner := c.srv.Config.Handler
	c.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strip.Load() {
			req.Header.Del("Range")
			req.Header.Del("If-Range")
		}
		inner.ServeHTTP(w, req)
	})
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 140.0.1.2", nil }
	})
	r, err := m.Resolve(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	// Seed a partial download with a matching validator.
	if err := mkdirPrivate(filepath.Join(m.dir, "downloads")); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	body, etag := c.files[pth], c.etags[pth]
	c.mu.Unlock()
	part, meta := m.downloadPaths(r)
	if err := os.WriteFile(part, body[:len(body)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(meta, partialMeta{URL: r.URL, ETag: etag, Total: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	strip.Store(true)
	in, err := m.InstallRelease(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if in.Size != int64(len(body)) {
		t.Errorf("archive size %d, want %d", in.Size, len(body))
	}
}

// An archive larger than the cap is refused even when the server sends no
// Content-Length.
func TestReviewSizeCapWithoutContentLength(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	pth := dlPath("140.0.1.2", PlatformLinux64)
	c.srv.Config.Handler = func(inner http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != pth {
				inner.ServeHTTP(w, req)
				return
			}
			w.Header().Set("ETag", `"x"`)
			w.WriteHeader(http.StatusOK)
			chunk := bytes.Repeat([]byte("z"), 1024)
			for i := 0; i < 64; i++ {
				w.Write(chunk)
				w.(http.Flusher).Flush()
			}
		})
	}(c.srv.Config.Handler)
	m := newManager(t, c, PlatformLinux64, func(o *Options) { o.Limits.MaxDownload = 4096 })
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeDownloadFailed {
		t.Fatalf("want download failure, got %v", err)
	}
	part, _ := m.downloadPaths(Release{Version: "140.0.1.2", Platform: PlatformLinux64})
	if fileSize(part) > 4096+1 {
		t.Errorf("kept %d bytes past the cap", fileSize(part))
	}
}

// A malformed or missing x-goog-hash: missing skips the check, malformed is
// treated as a mismatch and the archive discarded.
func TestReviewGoogHash(t *testing.T) {
	h := http.Header{}
	if googMD5(h) != "" {
		t.Error("missing header gave a digest")
	}
	h.Add("X-Goog-Hash", "crc32c=AAAA==, md5=Zm9v")
	if googMD5(h) != "Zm9v" {
		t.Errorf("combined header: %q", googMD5(h))
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	c.md5 = false
	inner := c.srv.Config.Handler
	c.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/dl/") {
			w.Header().Set("X-Goog-Hash", "md5=!!!not-base64")
		}
		inner.ServeHTTP(w, req)
	})
	m := newManager(t, c, PlatformLinux64)
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeDownloadFailed || !strings.Contains(err.Error(), "MD5") {
		t.Fatalf("malformed md5: %v", err)
	}
	part, meta := m.downloadPaths(Release{Version: "140.0.1.2", Platform: PlatformLinux64})
	if fileSize(part) >= 0 || fileSize(meta) >= 0 {
		t.Error("corrupt archive kept")
	}
}

// Server errors are retried a bounded number of times.
func TestReviewRetriesBounded(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	pth := dlPath("140.0.1.2", PlatformLinux64)
	inner := c.srv.Config.Handler
	c.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == pth {
			c.mu.Lock()
			c.hits[pth]++
			c.mu.Unlock()
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		inner.ServeHTTP(w, req)
	})
	m := newManager(t, c, PlatformLinux64)
	if _, err := m.Install(context.Background(), "stable"); action.CodeOf(err) != CodeDownloadFailed {
		t.Fatalf("got %v", err)
	}
	if n := c.hitCount(pth); n != maxAttempts {
		t.Errorf("%d requests, want %d", n, maxAttempts)
	}
}

// --- Archive handling ----------------------------------------------------------

func TestReviewHostileNames(t *testing.T) {
	for _, name := range []string{
		"../x", "a/../../x", "/abs", "//abs", "a\\..\\x", "C:/x", "c:x", "a\x00b",
		"./a", "a/./b", "a//b", ".", "..", "a/..", "",
	} {
		if _, err := entryName(name); err == nil {
			t.Errorf("entry name %q accepted", name)
		}
	}
	for _, name := range []string{"a", "a/b", "a/", "a b/c d", "…/x", "a./b", "a /b", "-rf"} {
		if _, err := entryName(name); err != nil {
			t.Errorf("entry name %q refused: %v", name, err)
		}
	}
}

// Special modes never survive extraction, and lying sizes are caught on the
// bytes actually read.
func TestReviewModesAndLyingSizes(t *testing.T) {
	z := buildZip(t, []zent{
		{name: "suid", body: "x", mode: 0o4755 | os.ModeSetuid},
		{name: "sgid", body: "x", mode: 0o2755 | os.ModeSetgid},
		{name: "sticky", body: "x", mode: 0o1777 | os.ModeSticky},
		{name: "world", body: "x", mode: 0o666},
	})
	dest, err := extractInto(t, z)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"suid", "sgid", "sticky", "world"} {
		fi, err := os.Lstat(filepath.Join(dest, n))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || fi.Mode().Perm()&0o022 != 0 {
			t.Errorf("%s extracted with %v", n, fi.Mode())
		}
	}
	for _, mode := range []os.FileMode{os.ModeDevice | 0o644, os.ModeCharDevice | os.ModeDevice | 0o644, os.ModeNamedPipe | 0o644, os.ModeSocket | 0o644} {
		if _, err := extractInto(t, buildZip(t, []zent{{name: "dev", body: "", mode: mode}})); err == nil {
			t.Errorf("special mode %v accepted", mode)
		}
	}
	// Declares fewer bytes than the stream holds (stored and deflated).
	big := bytes.Repeat([]byte("A"), 4096)
	if _, err := extractInto(t, rawZip(t, "f", zip.Deflate, deflate(big), 0, 10)); err == nil {
		t.Error("deflate entry longer than declared accepted")
	}
	if _, err := extractInto(t, rawZip(t, "f", zip.Store, big, 0, 10)); err == nil {
		t.Error("stored entry with wrong declared size accepted")
	}
	// A bomb whose declared size is within limits but whose stream inflates
	// further never writes more than declared.
	dest, err = extractInto(t, rawZip(t, "f", zip.Deflate, deflate(bytes.Repeat([]byte{0}, 1<<20)), 0, 100), func(l *Limits) { l.MaxEntry = 200 })
	if err == nil {
		t.Error("bomb accepted")
	}
	if fi, err := os.Stat(filepath.Join(dest, "f")); err == nil && fi.Size() > 101 {
		t.Errorf("wrote %d bytes of a 100-byte entry", fi.Size())
	}
	// Bad CRC.
	data := []byte("hello")
	if _, err := extractInto(t, rawZip(t, "f", zip.Store, data, 12345, uint64(len(data)))); err == nil {
		t.Error("bad CRC accepted")
	}
	// Empty and directory-only archives.
	var empty bytes.Buffer
	zw := zip.NewWriter(&empty)
	zw.Close()
	if _, err := extractInto(t, empty.Bytes()); err == nil {
		t.Error("empty archive accepted")
	}
	if _, err := extractInto(t, buildZip(t, []zent{{name: "d/"}, {name: "d/e/"}})); err != nil {
		t.Errorf("directory-only archive: %v", err)
	}
}

// Symlink tricks that the planner must refuse on any file system.
func TestReviewSymlinkTricks(t *testing.T) {
	for name, ents := range map[string][]zent{
		"chain up":          {{name: "a", target: "b/.."}, {name: "b", target: "c/.."}, {name: "c", target: ".."}},
		"file under link":   {{name: "l", target: "d"}, {name: "d/"}, {name: "l/x", body: "x"}},
		"dir then link":     {{name: "d/"}, {name: "D", target: ".."}},
		"case alias parent": {{name: "L", target: "."}, {name: "x", target: "l/../.."}},
		"loop":              {{name: "a", target: "b"}, {name: "b", target: "a/x"}},
		"deep dotdot":       {{name: "a/b/l", target: "../../../x"}},
		"absolute":          {{name: "l", target: "/etc/passwd"}},
	} {
		if _, err := extractInto(t, buildZip(t, ents)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// normInsensitive reports whether dir's file system treats NFC and NFD forms
// of a name as the same file (APFS and HFS+ do).
func normInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "x\u00e9"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(filepath.Join(dir, "x\u00e9"))
	_, err := os.Lstat(filepath.Join(dir, "xe\u0301"))
	return err == nil
}

// The on-disk check catches a normalisation alias whose target exists.
func TestReviewNormalizationAliasCaughtOnDisk(t *testing.T) {
	if !normInsensitive(t, t.TempDir()) {
		t.Skip("file system distinguishes NFC and NFD names")
	}
	z := buildZip(t, []zent{
		{name: "xe\u0301", target: "."},           // NFD name, points at the root
		{name: "y", target: "x\u00e9/../sibling"}, // NFC spelling of it, then up
	})
	base := t.TempDir()
	src := filepath.Join(base, "a.zip")
	os.WriteFile(src, z, 0o600)
	dest := filepath.Join(base, "root", "dest")
	os.MkdirAll(dest, 0o700)
	os.WriteFile(filepath.Join(base, "root", "sibling"), []byte("outside"), 0o600)
	m := &Manager{limits: Limits{}.withDefaults(), platform: PlatformLinux64}
	if err := m.extract(context.Background(), Release{Version: "1.2.3.4"}, src, dest); err == nil {
		t.Error("symlink resolving outside the destination accepted")
	}
}

// On a normalisation-insensitive file system (macOS) a symlink can name
// another symlink by a different Unicode normalisation. linkStaysInside only
// folds case, so it sees a plain directory and accepts "..", and the on-disk
// backstop skips dangling links, so a link that leaves the destination is
// installed. It becomes live as soon as its target appears.
func TestReviewNormalizationAliasDanglingEscape(t *testing.T) {
	if !normInsensitive(t, t.TempDir()) {
		t.Skip("file system distinguishes NFC and NFD names")
	}
	z := buildZip(t, []zent{
		{name: "xe\u0301", target: "."},
		{name: "y", target: "x\u00e9/../sibling"},
	})
	dest, err := extractInto(t, z)
	if err != nil {
		return // refused: fixed
	}
	outside := filepath.Join(filepath.Dir(dest), "sibling")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "y")); err == nil {
		t.Errorf("extracted symlink y reads %q from %s, outside the destination", b, outside)
	}
}

// --- Install pipeline -------------------------------------------------------------

// A deterministic install failure (no executable, wrong --version, an entry
// the file system refuses) is reported with the hint "The archive was
// discarded", but only archiveError failures discard it: the next attempt
// reuses the same bad archive without downloading, so a retry can never
// succeed until something prunes downloads/.
func TestReviewFailedArchiveNotDiscarded(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	pth := dlPath("140.0.1.2", PlatformLinux64)
	c.setFile(pth, buildZip(t, []zent{{name: "chrome-linux64/other", body: "x", mode: 0o755}}))
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 140.0.1.2", nil }
	})
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeInstallInvalid {
		t.Fatalf("got %v", err)
	}
	var ae *action.Error
	if errors.As(err, &ae) && strings.Contains(ae.Hint, "discarded") {
		part, _ := m.downloadPaths(Release{Version: "140.0.1.2", Platform: PlatformLinux64})
		if fileSize(part) >= 0 {
			t.Error("hint says the archive was discarded but it is still in downloads/")
		}
	}
	// The server now has a good archive; a retry should fetch it.
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	if _, err := m.Install(context.Background(), "stable"); err != nil {
		t.Errorf("retry after the server was fixed: %v (archive requests: %d)", err, c.hitCount(pth))
	}
}

// A name longer than the file system allows fails cleanly, leaves no staging
// directory and nothing installed.
func TestReviewLongNameFailsCleanly(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	pth := dlPath("140.0.1.2", PlatformLinux64)
	c.setFile(pth, buildZip(t, []zent{
		{name: "chrome-linux64/chrome", body: fakeBrowserScript("140.0.1.2"), mode: 0o755},
		{name: "chrome-linux64/" + strings.Repeat("n", 300), body: "x"},
	}))
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 140.0.1.2", nil }
	})
	if _, err := m.Install(context.Background(), "stable"); action.CodeOf(err) != CodeInstallInvalid {
		t.Fatalf("got %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(m.dir, "140.0.1.2"))
	for _, e := range ents {
		t.Errorf("left behind %s", e.Name())
	}
	if ins, _ := m.List(); len(ins) != 0 {
		t.Error("installed")
	}
}

// An existing build is replaced atomically and the trash is removed.
func TestReviewReplaceExistingBuild(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 140.0.1.2", nil }
	})
	// An incomplete build (no manifest) and a stale staging directory.
	final := m.buildDir("140.0.1.2", PlatformLinux64)
	os.MkdirAll(filepath.Join(final, "chrome-linux64"), 0o700)
	os.MkdirAll(filepath.Join(m.dir, "140.0.1.2", ".staging-linux64-old"), 0o700)
	in, err := m.Install(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	if in.Dir != final {
		t.Errorf("dir %s", in.Dir)
	}
	ents, _ := os.ReadDir(filepath.Join(m.dir, "140.0.1.2"))
	if len(ents) != 1 || ents[0].Name() != string(PlatformLinux64) {
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Errorf("version dir holds %v", names)
	}
}

// --- Probe ----------------------------------------------------------------------

// The probe's output is capped and only the first version-looking token is
// compared, so a binary that prints the right version is accepted whatever
// it is (by design: trust rests on the origin and archive checks).
func TestReviewProbeOutputCapped(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "loud")
	os.WriteFile(exe, []byte("#!/bin/sh\necho 1.2.3.4\nhead -c 1000000 /dev/zero\n"), 0o755)
	m, err := New(Options{Dir: dir + "/c", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	out, err := m.probeVersion(context.Background(), exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 4096 {
		t.Errorf("kept %d bytes of output", len(out))
	}
	if versionRE.FindString(out) != "1.2.3.4" {
		t.Errorf("version %q", versionRE.FindString(out))
	}
}

// --- Cache safety ---------------------------------------------------------------

// The cache root is checked only in New. If it later becomes writable by
// others, List/Installed/Install trust a version directory planted there and
// hand out its executable.
func TestReviewCacheRootNotRecheckedOnUse(t *testing.T) {
	m, err := New(Options{Dir: t.TempDir() + "/cache", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(m.dir, 0o777); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(m.dir, 0o700)
	plantBuild(t, m, "999.0.0.1")
	if ins, err := m.Installed("999"); err == nil && len(ins) > 0 {
		t.Errorf("Installed trusts %s in a world-writable cache", ins[0].Path)
	}
	if in, ok := m.Newest(); ok {
		t.Errorf("Newest trusts %s in a world-writable cache", in.Path)
	}
}

// plantBuild writes a complete-looking build for version without installing.
func plantBuild(t *testing.T, m *Manager, version string) {
	t.Helper()
	dir := m.buildDir(version, m.platform)
	exe := m.platform.executable(dir)
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755)
	b, _ := json.Marshal(Manifest{Version: version, Platform: m.platform, Executable: m.platform.ExecutableRel()})
	os.WriteFile(filepath.Join(dir, ManifestName), b, 0o600)
}

// Directory names that are not versions, symlinked version directories and
// hostile manifests are ignored, and Prune never deletes outside the cache.
func TestReviewListAndPruneIgnoreHostileEntries(t *testing.T) {
	m, err := New(Options{Dir: t.TempDir() + "/cache", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	plantBuild(t, m, "1.0.0.1")
	plantBuild(t, m, "1.0.0.2")
	// A version directory that is a symlink to a build outside the cache.
	outside := t.TempDir()
	om := &Manager{dir: outside, platform: m.platform}
	plantBuild(t, om, "9.9.9.9")
	os.Symlink(filepath.Join(outside, "9.9.9.9"), filepath.Join(m.dir, "9.9.9.9"))
	// Names that are not plain versions.
	for _, n := range []string{"..", "01.0.0.0", "1.0.0", "1.0.0.0.0", "1.0.0.x"} {
		os.MkdirAll(filepath.Join(m.dir, n, string(m.platform)), 0o700)
	}
	// Manifests that lie about the version or the executable, or are huge.
	plantBuild(t, m, "2.0.0.1")
	b, _ := json.Marshal(Manifest{Version: "2.0.0.2", Platform: m.platform, Executable: m.platform.ExecutableRel()})
	os.WriteFile(filepath.Join(m.buildDir("2.0.0.1", m.platform), ManifestName), b, 0o600)
	plantBuild(t, m, "2.0.0.3")
	b, _ = json.Marshal(Manifest{Version: "2.0.0.3", Platform: m.platform, Executable: "../../../bin/sh"})
	os.WriteFile(filepath.Join(m.buildDir("2.0.0.3", m.platform), ManifestName), b, 0o600)

	ins, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	var vs []string
	for _, in := range ins {
		vs = append(vs, in.Version)
	}
	if strings.Join(vs, ",") != "1.0.0.2,1.0.0.1" {
		t.Errorf("List = %v", vs)
	}
	removed, err := m.Prune(-1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(removed, ",") != "1.0.0.2,1.0.0.1" {
		t.Errorf("Prune removed %v", removed)
	}
	if _, ok := om.readInstall("9.9.9.9", m.platform); !ok {
		t.Error("Prune deleted a build outside the cache")
	}
}

// Context cancellation while waiting for the in-process lock gives up
// promptly and leaves the lock usable.
func TestReviewLockCancelNoLeak(t *testing.T) {
	m, err := New(Options{Dir: t.TempDir() + "/cache", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := m.lock(context.Background(), "1.2.3.4", PlatformLinux64)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	start := time.Now()
	if _, err := m.lock(ctx, "1.2.3.4", PlatformLinux64); err == nil {
		t.Fatal("got a held lock")
	}
	cancel()
	if time.Since(start) > 2*time.Second {
		t.Error("slow to give up")
	}
	unlock()
	for i := 0; i < 3; i++ {
		u, ok := m.tryLock("1.2.3.4", PlatformLinux64)
		if !ok {
			t.Fatal("lock leaked")
		}
		u()
	}
}

// Cache subdirectories that were replaced by symlinks are refused when used.
func TestReviewSubdirSymlinkRefused(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(m.dir, "downloads")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(context.Background(), "stable"); action.CodeOf(err) != CodeCacheUnsafe {
		t.Errorf("symlinked downloads dir: %v", err)
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Error("wrote through the symlink")
	}
}

// --- ELF ---------------------------------------------------------------------------

// A DT_NEEDED entry naming a FIFO (or a terminal, /dev/stdin, ...) blocks
// MissingLibraries forever: elf.Open on a FIFO waits for a writer and there
// is no timeout or context. During Install this hangs while holding the
// install lock.
func TestReviewMissingLibrariesBlocksOnFIFO(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no FIFOs")
	}
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	bin := filepath.Join(dir, "chrome")
	writeELF(t, bin, 62, []string{fifo}, "")
	done := make(chan struct{})
	go func() {
		MissingLibraries(bin, dir)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("MissingLibraries still blocked after 2s on a FIFO named by DT_NEEDED")
		// Unblock the reader so no goroutine is left behind.
		if f, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		<-done
	}
}

// Library search order: RPATH (only without RUNPATH), LD_LIBRARY_PATH,
// RUNPATH, then the system directories; $ORIGIN and ${ORIGIN} expand.
func TestReviewLibrarySearchOrder(t *testing.T) {
	got := expandPaths([]string{"$ORIGIN/a:${ORIGIN}/b::/c"}, "/o")
	if strings.Join(got, ",") != "/o/a,/o/b,/c" {
		t.Errorf("expand = %v", got)
	}
	dir := t.TempDir()
	app := filepath.Join(dir, "app")
	os.MkdirAll(filepath.Join(app, "lib"), 0o755)
	bin := filepath.Join(app, "chrome")
	writeELF(t, bin, 62, []string{"libX.so"}, "$ORIGIN/lib")
	writeELF(t, filepath.Join(app, "lib", "libX.so"), 62, nil, "")
	t.Setenv("LD_LIBRARY_PATH", "")
	got, err := MissingLibraries(bin, filepath.Join(dir, "empty"))
	if err != nil || len(got) != 0 {
		t.Errorf("$ORIGIN runpath: %v %v", got, err)
	}
	// 32-bit and big-endian files are not compatible with a 64-bit LE binary.
	w := &libWalker{class: 2, machine: 62}
	other := filepath.Join(dir, "be")
	writeELF(t, other, 62, nil, "")
	b, _ := os.ReadFile(other)
	b[5] = 2 // big-endian ident; the rest is now garbage, which must not panic
	os.WriteFile(other, b, 0o644)
	if w.compatible(other) {
		t.Error("big-endian file accepted as compatible")
	}
}

// --- Spec and platform ------------------------------------------------------------

func TestReviewParseSpecEdges(t *testing.T) {
	ok := map[string]Spec{
		" Stable ":        {Kind: SpecChannel, Channel: "stable"},
		"LATEST-CANARY":   {Kind: SpecChannel, Channel: "canary"},
		"1":               {Kind: SpecMilestone, Milestone: 1},
		"99999":           {Kind: SpecMilestone, Milestone: 99999},
		"0.0.0.0":         {Kind: SpecExact, Version: "0.0.0.0"},
		"158.0.8127.107":  {Kind: SpecExact, Version: "158.0.8127.107"},
		"PINNED":          {Kind: SpecPinned},
		"\t":              {Kind: SpecPinned},
		"999999999.0.0.0": {Kind: SpecExact, Version: "999999999.0.0.0"},
	}
	for in, want := range ok {
		got, err := ParseSpec(in)
		if err != nil || got != want {
			t.Errorf("ParseSpec(%q) = %+v %v, want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"latest-", "latest", "0", "-1", "+158", "0158", "100000", "1e3", "158.", "158.0.0",
		"158.0.0.0.0", "158.0.0.01", "158.0.0.-1", "158.0.0.+1", "1000000000.0.0.0", "stable2", "latest-latest-stable",
		"158.0.0.0 ", "١٥٨"} {
		if s, err := ParseSpec(in); err == nil && !(in == "158.0.0.0 " && s.Kind == SpecExact) {
			t.Errorf("ParseSpec(%q) accepted as %+v", in, s)
		}
	}
	if compareVersions("10.0.0.0", "9.0.0.0") != 1 || compareVersions("x", "1.0.0.0") != -1 {
		t.Error("compareVersions")
	}
	for _, pair := range [][2]string{{"linux", "386"}, {"linux", "riscv64"}, {"windows", "amd64"}, {"freebsd", "amd64"}, {"darwin", "386"}, {"", ""}} {
		if _, err := PlatformFor(pair[0], pair[1]); action.CodeOf(err) != CodePlatformUnsupported {
			t.Errorf("%v: %v", pair, err)
		}
	}
	if majorOf("140.0.1.2") != 140 || majorOf("bad") != 0 || strconv.Itoa(majorOf("0.1.2.3")) != "0" {
		t.Error("majorOf")
	}
}
