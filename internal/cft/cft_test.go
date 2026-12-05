package cft

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func TestPlatformFor(t *testing.T) {
	cases := []struct {
		goos, goarch string
		want         Platform
	}{
		{"darwin", "arm64", PlatformMacARM64},
		{"darwin", "amd64", PlatformMacX64},
		{"linux", "amd64", PlatformLinux64},
		{"linux", "arm64", PlatformLinuxARM64},
		{"linux", "386", ""},
		{"linux", "riscv64", ""},
		{"freebsd", "amd64", ""},
		{"windows", "amd64", PlatformWin64},
		{"windows", "arm64", PlatformWinARM64},
	}
	for _, c := range cases {
		got, err := PlatformFor(c.goos, c.goarch)
		if got != c.want {
			t.Errorf("%s/%s = %q, want %q", c.goos, c.goarch, got, c.want)
		}
		if c.want == "" {
			var ue *UnsupportedPlatformError
			if action.CodeOf(err) != CodePlatformUnsupported || !errors.As(err, &ue) || ue.GOOS != c.goos {
				t.Errorf("%s/%s: want a typed unsupported-platform error, got %v", c.goos, c.goarch, err)
			}
			var ae *action.Error
			if errors.As(err, &ae) && !strings.Contains(ae.Hint, "distribution") {
				t.Errorf("hint should point at the distribution's Chromium: %q", ae.Hint)
			}
		} else if err != nil {
			t.Errorf("%s/%s: %v", c.goos, c.goarch, err)
		}
	}
}

func TestExecutableRel(t *testing.T) {
	if got := PlatformLinux64.ExecutableRel(); got != "chrome-linux64/chrome" {
		t.Error(got)
	}
	if got := PlatformMacARM64.ExecutableRel(); got != "chrome-mac-arm64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing" {
		t.Error(got)
	}
}

func TestParseSpec(t *testing.T) {
	ok := map[string]Spec{
		"":               {Kind: SpecPinned},
		"pinned":         {Kind: SpecPinned},
		"stable":         {Kind: SpecChannel, Channel: "stable"},
		"latest-stable":  {Kind: SpecChannel, Channel: "stable"},
		"Beta":           {Kind: SpecChannel, Channel: "beta"},
		"canary":         {Kind: SpecChannel, Channel: "canary"},
		"158":            {Kind: SpecMilestone, Milestone: 158},
		"158.0.8127.107": {Kind: SpecExact, Version: "158.0.8127.107"},
	}
	for in, want := range ok {
		got, err := ParseSpec(in)
		if err != nil || got != want {
			t.Errorf("ParseSpec(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"latest", "158.0", "1.2.3.4.5", "../1.2.3.4", "01.2.3.4", "-1", "nightly", "158.0.8127.107/../x"} {
		if _, err := ParseSpec(bad); action.CodeOf(err) != action.CodeInvalidArgs {
			t.Errorf("ParseSpec(%q) should fail with INVALID_ARGS, got %v", bad, err)
		}
	}
}

func TestResolve(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64, PlatformMacARM64)
	c.addRelease("", "140.0.1.1", PlatformLinux64, PlatformMacARM64)
	c.addRelease("Beta", "141.0.5.0", PlatformLinux64, PlatformMacARM64, PlatformLinuxARM64)
	c.addRelease("", "139.0.0.9", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64)
	ctx := context.Background()
	for spec, want := range map[string]string{"stable": "140.0.1.2", "pinned": "140.0.1.2", "beta": "141.0.5.0",
		"140": "140.0.1.2", "139": "139.0.0.9", "140.0.1.1": "140.0.1.1"} {
		r, err := m.Resolve(ctx, spec)
		if err != nil || r.Version != want {
			t.Errorf("Resolve(%q) = %+v, %v; want %s", spec, r, err, want)
			continue
		}
		if r.URL != c.srv.URL+dlPath(want, PlatformLinux64) || r.Platform != PlatformLinux64 || r.Major != majorOf(want) {
			t.Errorf("Resolve(%q) = %+v", spec, r)
		}
	}
	if _, err := m.Resolve(ctx, "dev"); action.CodeOf(err) != CodeVersionUnknown {
		t.Errorf("missing channel: %v", err)
	}
	if _, err := m.Resolve(ctx, "9.9.9.9"); action.CodeOf(err) != CodeVersionUnknown {
		t.Errorf("unknown version: %v", err)
	}
	// Each index document is fetched once and then reused within the TTL.
	if n := c.hitCount("/cft/" + indexLastKnownGood); n != 1 {
		t.Errorf("index fetched %d times, want 1 (cached)", n)
	}
	// linux-arm64 exists only for the beta here: stable reports the platform as
	// unsupported for that version, with the distribution hint.
	ma := newManager(t, c, PlatformLinuxARM64)
	if r, err := ma.Resolve(ctx, "beta"); err != nil || r.Platform != PlatformLinuxARM64 {
		t.Errorf("beta linux-arm64: %+v %v", r, err)
	}
	_, err := ma.Resolve(ctx, "stable")
	var ue *UnsupportedPlatformError
	if action.CodeOf(err) != CodePlatformUnsupported || !errors.As(err, &ue) || ue.Version != "140.0.1.2" || ue.Platform != PlatformLinuxARM64 {
		t.Errorf("stable linux-arm64: %v", err)
	}
}

func TestResolveIndexRevalidatesWithETag(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.Now = func() time.Time { return now }
		o.IndexTTL = time.Minute
	})
	if _, err := m.Resolve(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := m.Resolve(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
	if n := c.hitCount("/cft/" + indexLastKnownGood); n != 2 {
		t.Errorf("want a revalidation after the TTL, got %d fetches", n)
	}
	// A server that went away: the stale copy is used.
	c.srv.Close()
	now = now.Add(time.Hour)
	if r, err := m.Resolve(context.Background(), "stable"); err != nil || r.Version != "140.0.1.2" {
		t.Errorf("stale index fallback: %+v %v", r, err)
	}
}

func TestIndexPointingElsewhereIsRefused(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	// Only the /dl/ prefix of the fake host is allowed; the index points there,
	// so restrict further to a prefix it does not use.
	m := newManager(t, c, PlatformLinux64, func(o *Options) { o.AllowedOrigins = []string{c.srv.URL + "/elsewhere/"} })
	_, err := m.Resolve(context.Background(), "stable")
	if action.CodeOf(err) != CodeDownloadFailed || !strings.Contains(err.Error(), "not an allowed download origin") {
		t.Errorf("want refusal, got %v", err)
	}
}

func TestOriginAllowed(t *testing.T) {
	m, err := New(Options{Dir: t.TempDir() + "/c", Platform: PlatformLinux64})
	if err != nil {
		t.Fatal(err)
	}
	for u, want := range map[string]bool{
		"https://storage.googleapis.com/chrome-for-testing-public/1.2.3.4/linux64/chrome-linux64.zip": true,
		"http://storage.googleapis.com/chrome-for-testing-public/1.2.3.4/linux64/chrome-linux64.zip":  false,
		"https://storage.googleapis.com/other-bucket/x.zip":                                           false,
		"https://storage.googleapis.com.evil.test/chrome-for-testing-public/x.zip":                    false,
		"https://user@storage.googleapis.com/chrome-for-testing-public/x.zip":                         false,
		"https://storage.googleapis.com/chrome-for-testing-public/../other/x.zip":                     false,
	} {
		pu, _ := url.Parse(u)
		if got := originAllowed(pu, m.allowed); got != want {
			t.Errorf("%s: %v, want %v", u, got, want)
		}
	}
	if m.base.String() != DefaultIndexBaseURL {
		t.Errorf("default index base %s", m.base)
	}
}

func TestInstallLinuxAndManifest(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	var mu sync.Mutex
	var phases []string
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.Progress = func(p Progress) { mu.Lock(); phases = append(phases, p.Phase); mu.Unlock() }
		o.Now = func() time.Time { return now }
	})
	in, err := m.Install(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	if !in.Downloaded || in.Version != "140.0.1.2" || in.Channel != "stable" {
		t.Errorf("install = %+v", in)
	}
	if in.Path != filepath.Join(m.Dir(), "140.0.1.2", "linux64", "chrome-linux64", "chrome") {
		t.Errorf("path %s", in.Path)
	}
	body := c.files[dlPath("140.0.1.2", PlatformLinux64)]
	sum := sha256.Sum256(body)
	b, err := os.ReadFile(filepath.Join(in.Dir, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	var mf Manifest
	if err := json.Unmarshal(b, &mf); err != nil {
		t.Fatal(err)
	}
	want := Manifest{Version: "140.0.1.2", Platform: PlatformLinux64, Channel: "stable", URL: c.srv.URL + dlPath("140.0.1.2", PlatformLinux64),
		Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Executable: "chrome-linux64/chrome",
		VersionOutput: "Google Chrome for Testing 140.0.1.2", InstalledAt: now}
	if mf != want {
		t.Errorf("manifest\n got %+v\nwant %+v", mf, want)
	}
	// Modes: executable bits kept, no group/other write; build dir private.
	if fi, _ := os.Stat(in.Path); fi.Mode().Perm() != 0o755 {
		t.Errorf("executable mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(filepath.Join(in.Dir, "chrome-linux64", "resources.pak")); fi.Mode().Perm() != 0o644 {
		t.Errorf("data file mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(in.Dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("build dir mode %v", fi.Mode())
	}
	// Partial download files are gone; no staging left behind.
	if ents, _ := os.ReadDir(filepath.Join(m.Dir(), "downloads")); len(ents) != 0 {
		t.Errorf("downloads left: %v", ents)
	}
	if ents, _ := os.ReadDir(filepath.Join(m.Dir(), "140.0.1.2")); len(ents) != 1 {
		t.Errorf("version dir: %v", ents)
	}
	mu.Lock()
	joined := strings.Join(phases, ",")
	mu.Unlock()
	for _, p := range []string{"download", "verify", "extract", "done"} {
		if !strings.Contains(joined, p) {
			t.Errorf("progress phases %s lack %s", joined, p)
		}
	}
	// Second install: cached, no download.
	in2, err := m.Install(context.Background(), "140.0.1.2")
	if err != nil || in2.Downloaded || in2.Path != in.Path {
		t.Errorf("cached install = %+v %v", in2, err)
	}
	if n := c.hitCount(dlPath("140.0.1.2", PlatformLinux64)); n != 1 {
		t.Errorf("archive fetched %d times", n)
	}
	// The discovery adapter.
	bins, err := m.Source().Installed(context.Background(), "stable")
	if err != nil || len(bins) != 1 || bins[0].Path != in.Path || bins[0].Source != browser.SourceCfTCache ||
		bins[0].Channel != browser.ChannelCfT || bins[0].Major != 140 {
		t.Errorf("source installed = %+v %v", bins, err)
	}
}

func TestInstallMacBundleKeepsSymlinks(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, true)
	c.addRelease("Stable", "140.0.1.2", PlatformMacARM64)
	m := newManager(t, c, PlatformMacARM64)
	in, err := m.Install(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	fw := filepath.Join(in.Dir, "chrome-mac-arm64", "Google Chrome for Testing.app", "Contents", "Frameworks", "Google Chrome for Testing Framework.framework")
	for link, target := range map[string]string{
		"Versions/Current": "140.0.1.2",
		"Resources":        "Versions/Current/Resources",
	} {
		got, err := os.Readlink(filepath.Join(fw, filepath.FromSlash(link)))
		if err != nil || got != target {
			t.Errorf("symlink %s = %q, %v; want %q", link, got, err, target)
		}
	}
	if _, err := os.Stat(filepath.Join(fw, "Resources", "en.lproj", "x.strings")); err != nil {
		t.Errorf("resolving through the bundle symlinks: %v", err)
	}
	bin, err := m.Source().Install(context.Background(), "stable")
	if err != nil || bin.Source != browser.SourceCfTCache || bin.Path != in.Path {
		t.Errorf("source install = %+v %v", bin, err)
	}
}

func TestTLSRequiresVerifiedChain(t *testing.T) {
	c := newCDN(t, true)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	insecure := c.srv.Client()
	tr := insecure.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.InsecureSkipVerify = true
	tr.TLSClientConfig.RootCAs = nil
	m := newManager(t, c, PlatformLinux64, func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	_, err := m.Resolve(context.Background(), "stable")
	if err == nil || !strings.Contains(err.Error(), "not verified") {
		t.Errorf("want unverified-chain refusal, got %v", err)
	}
	// With the server's CA trusted, it works.
	m2 := newManager(t, c, PlatformLinux64)
	if _, err := m2.Resolve(context.Background(), "stable"); err != nil {
		t.Error(err)
	}
}

func TestRedirectToOtherOriginRefused(t *testing.T) {
	other := newCDN(t, false)
	other.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	cross := newCDN(t, false)
	cross.srv.Config.Handler = http.RedirectHandler(other.srv.URL+dlPath("140.0.1.2", PlatformLinux64), http.StatusFound)
	m := newManager(t, cross, PlatformLinux64)
	_, err := m.InstallRelease(context.Background(), Release{Version: "140.0.1.2", Platform: PlatformLinux64, URL: cross.srv.URL + "/dl/a.zip"})
	if err == nil || !strings.Contains(err.Error(), "not an allowed origin") {
		t.Errorf("want cross-origin redirect refusal, got %v", err)
	}
	if other.hitCount(dlPath("140.0.1.2", PlatformLinux64)) != 0 {
		t.Error("the other origin was contacted")
	}
}

func TestResumeAfterTruncatedDownload(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	p := dlPath("140.0.1.2", PlatformLinux64)
	body := c.files[p]
	c.mu.Lock()
	c.cut[p] = maxAttempts // every attempt of the first call breaks off
	c.cutAt[p] = len(body) / 5
	c.mu.Unlock()
	m := newManager(t, c, PlatformLinux64)
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeDownloadFailed {
		t.Fatalf("first call: want download failure, got %v", err)
	}
	part, _ := m.downloadPaths(Release{Version: "140.0.1.2", Platform: PlatformLinux64})
	have := fileSize(part)
	if have <= 0 || have >= int64(len(body)) {
		t.Fatalf("partial file has %d of %d bytes", have, len(body))
	}
	in, err := m.Install(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if in.SHA256 != hex.EncodeToString(sum[:]) {
		t.Error("resumed archive hash differs")
	}
	c.mu.Lock()
	ranges := strings.Join(c.ranges, " ")
	c.mu.Unlock()
	if !strings.Contains(ranges, "bytes=") {
		t.Errorf("no Range request was made: %q", ranges)
	}
}

func TestResumeRestartsWhenObjectChanged(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	p := dlPath("140.0.1.2", PlatformLinux64)
	c.mu.Lock()
	c.cut[p] = maxAttempts
	c.cutAt[p] = 100
	c.mu.Unlock()
	m := newManager(t, c, PlatformLinux64)
	if _, err := m.Install(context.Background(), "stable"); err == nil {
		t.Fatal("want failure")
	}
	// The object is replaced (new ETag): If-Range makes the server send all of it.
	c.setFile(p, browserZip(t, PlatformLinux64, "140.0.1.2"))
	if _, err := m.Install(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
}

func TestMD5MismatchDiscardsArchive(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	c.badMD5 = true
	m := newManager(t, c, PlatformLinux64)
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeDownloadFailed || !strings.Contains(err.Error(), "MD5") {
		t.Fatalf("want MD5 failure, got %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(m.Dir(), "downloads")); len(ents) != 0 {
		t.Errorf("corrupt download kept: %v", ents)
	}
}

func TestPinnedChecksum(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "141.0.0.1", PlatformLinux64)
	c.addRelease("", "140.0.1.2", PlatformLinux64)
	body := c.files[dlPath("140.0.1.2", PlatformLinux64)]
	sum := sha256.Sum256(body)
	good := hex.EncodeToString(sum[:])

	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.Pins = &Pins{Version: "140.0.1.2", SHA256: map[Platform]string{PlatformLinux64: strings.Repeat("0", 64)}}
	})
	_, err := m.Install(context.Background(), "pinned")
	if action.CodeOf(err) != CodeChecksumMismatch {
		t.Fatalf("want checksum mismatch, got %v", err)
	}
	if ins, _ := m.List(); len(ins) != 0 {
		t.Error("a mismatching archive was installed")
	}
	m2 := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.Pins = &Pins{Version: "140.0.1.2", SHA256: map[Platform]string{PlatformLinux64: good}}
	})
	in, err := m2.Install(context.Background(), "")
	if err != nil || in.Version != "140.0.1.2" || !in.Pinned {
		t.Fatalf("pinned install = %+v %v", in, err)
	}
	if ins, _ := m2.Installed("pinned"); len(ins) != 1 {
		t.Errorf("Installed(pinned) = %v", ins)
	}
	// A pin without a digest for this platform is refused before any download.
	m3 := newManager(t, c, PlatformLinux64, func(o *Options) { o.Pins = &Pins{Version: "140.0.1.2"} })
	if _, err := m3.Install(context.Background(), "pinned"); action.CodeOf(err) != CodeChecksumMismatch {
		t.Errorf("pin without digest: %v", err)
	}
}

func TestVersionProbeMismatchRefused(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 139.0.0.1\n", nil }
	})
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeInstallInvalid || !strings.Contains(err.Error(), "expected 140.0.1.2") {
		t.Fatalf("want version mismatch, got %v", err)
	}
	if ins, _ := m.List(); len(ins) != 0 {
		t.Error("installed despite the version mismatch")
	}
	m2 := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "", errors.New("exec format error") }
	})
	if _, err := m2.Install(context.Background(), "stable"); action.CodeOf(err) != CodeInstallInvalid {
		t.Errorf("want probe failure, got %v", err)
	}
}

func TestRealProbeTimeout(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "slow")
	os.WriteFile(exe, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755)
	m, err := New(Options{Dir: dir + "/c", Platform: PlatformLinux64, ProbeTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = m.probeVersion(context.Background(), exe)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("probe of a hanging binary: %v after %s", err, time.Since(start))
	}
}

func TestMissingExecutableRefused(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	c.setFile(dlPath("140.0.1.2", PlatformLinux64), buildZip(t, []zent{{name: "chrome-linux64/other", body: "x", mode: 0o755}}))
	m := newManager(t, c, PlatformLinux64)
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeInstallInvalid || !strings.Contains(err.Error(), "no executable") {
		t.Fatalf("got %v", err)
	}
	// Not executable is refused too.
	c.setFile(dlPath("140.0.1.2", PlatformLinux64), buildZip(t, []zent{{name: "chrome-linux64/chrome", body: "x", mode: 0o644}}))
	if _, err := m.Install(context.Background(), "stable"); action.CodeOf(err) != CodeInstallInvalid {
		t.Fatalf("got %v", err)
	}
}

func TestSizeCaps(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64, func(o *Options) { o.Limits.MaxDownload = 100 })
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeDownloadFailed || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("want size cap, got %v", err)
	}
	if n := c.hitCount(dlPath("140.0.1.2", PlatformLinux64)); n != 1 {
		t.Errorf("an oversize archive must not be retried (%d requests)", n)
	}
	m2 := newManager(t, c, PlatformLinux64, func(o *Options) { o.Limits.MaxIndex = 10 })
	if _, err := m2.Resolve(context.Background(), "stable"); action.CodeOf(err) != CodeDownloadFailed {
		t.Errorf("want index cap, got %v", err)
	}
}

func TestNeverDownload(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	dir := t.TempDir() + "/cache"
	off, err := New(Options{Dir: dir, IndexBaseURL: c.base(), Platform: PlatformLinux64, NeverDownload: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = off.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeDownloadDisabled || !errors.Is(err, ErrDownloadDisabled) {
		t.Fatalf("want download disabled, got %v", err)
	}
	if _, err := off.Install(context.Background(), "140.0.1.2"); action.CodeOf(err) != CodeDownloadDisabled {
		t.Fatalf("exact: want download disabled, got %v", err)
	}
	total := 0
	for _, n := range c.hits {
		total += n
	}
	if total != 0 {
		t.Errorf("never-download mode made %d requests", total)
	}
	on, _ := New(Options{Dir: dir, IndexBaseURL: c.base(), Platform: PlatformLinux64})
	if _, err := on.Install(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
	// Now cached: the offline manager finds it by channel and by version.
	for _, spec := range []string{"stable", "140", "140.0.1.2"} {
		in, err := off.Install(context.Background(), spec)
		if err != nil || in.Version != "140.0.1.2" || in.Downloaded {
			t.Errorf("offline Install(%q) = %+v %v", spec, in, err)
		}
	}
}

func TestOfflineFallbackToCache(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64, func(o *Options) { o.IndexTTL = time.Nanosecond })
	if _, err := m.Install(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(m.Dir(), "index"))
	c.srv.Close()
	in, err := m.Install(context.Background(), "stable")
	if err != nil || in.Version != "140.0.1.2" {
		t.Errorf("network down: want the cached build, got %+v %v", in, err)
	}
}

func TestLockContentionDownloadsOnce(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	c.delay = 50 * time.Millisecond
	dir := t.TempDir() + "/cache"
	var wg sync.WaitGroup
	var fresh atomic.Int32
	errs := make(chan error, 4)
	for range 4 {
		m, err := New(Options{Dir: dir, IndexBaseURL: c.base(), Platform: PlatformLinux64})
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			in, err := m.Install(context.Background(), "stable")
			if err != nil {
				errs <- err
				return
			}
			if in.Downloaded {
				fresh.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := c.hitCount(dlPath("140.0.1.2", PlatformLinux64)); n != 1 || fresh.Load() != 1 {
		t.Errorf("archive downloaded %d times, %d fresh installs; want 1 and 1", n, fresh.Load())
	}
}

func TestLockHeldByAnotherProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no flock")
	}
	defer func(d time.Duration) { lockPoll = d }(lockPoll)
	lockPoll = 10 * time.Millisecond
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 140.0.1.2", nil }
	})
	path, err := m.lockPath("140.0.1.2", PlatformLinux64)
	if err != nil {
		t.Fatal(err)
	}
	// A separate open file description behaves like another process.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := tryFileLock(f); !ok || err != nil {
		t.Fatal("could not take the lock", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	_, err = m.Install(ctx, "stable")
	cancel()
	if err == nil || !strings.Contains(err.Error(), "another process") {
		t.Fatalf("want a wait that gives up, got %v", err)
	}
	if n := c.hitCount(dlPath("140.0.1.2", PlatformLinux64)); n != 0 {
		t.Error("downloaded while another process held the lock")
	}
	// Prune skips a locked build rather than waiting.
	if _, ok := m.tryLock("140.0.1.2", PlatformLinux64); ok {
		t.Error("tryLock succeeded while locked")
	}
	go func() { time.Sleep(50 * time.Millisecond); unlockFile(f); f.Close() }()
	if _, err := m.Install(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
}

func TestPrune(t *testing.T) {
	c := newCDN(t, false)
	vs := []string{"138.0.0.1", "139.0.0.1", "140.0.0.1", "141.0.0.1"}
	for _, v := range vs {
		c.addRelease("", v, PlatformLinux64)
	}
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(_ context.Context, exe string) (string, error) {
			// The version is the directory name four levels up.
			return "Google Chrome for Testing " + filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(exe)))), nil
		}
	})
	for _, v := range vs {
		if _, err := m.Install(context.Background(), v); err != nil {
			t.Fatal(v, err)
		}
	}
	if n, ok := m.Newest(); !ok || n.Version != "141.0.0.1" {
		t.Errorf("newest = %+v", n)
	}
	// A leftover partial download of an abandoned version.
	os.WriteFile(filepath.Join(m.Dir(), "downloads", "137.0.0.1-linux64.zip.part"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(m.Dir(), "downloads", "137.0.0.1-linux64.zip.part.json"), []byte("{}"), 0o600)
	removed, err := m.Prune(2, "138.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(removed, ",") != "139.0.0.1" {
		t.Errorf("removed %v, want [139.0.0.1]", removed)
	}
	var left []string
	ins, _ := m.List()
	for _, in := range ins {
		left = append(left, in.Version)
	}
	if strings.Join(left, ",") != "141.0.0.1,140.0.0.1,138.0.0.1" {
		t.Errorf("left %v", left)
	}
	if _, err := os.Stat(filepath.Join(m.Dir(), "139.0.0.1")); !errors.Is(err, os.ErrNotExist) {
		t.Error("version directory kept")
	}
	if ents, _ := os.ReadDir(filepath.Join(m.Dir(), "downloads")); len(ents) != 0 {
		t.Errorf("partial downloads kept: %v", ents)
	}
}

func TestIncompleteBuildIgnoredAndReplaced(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(context.Context, string) (string, error) { return "Google Chrome for Testing 140.0.1.2", nil }
	})
	// A crash left the build directory without a manifest, plus staging junk.
	bd := m.buildDir("140.0.1.2", PlatformLinux64)
	os.MkdirAll(filepath.Join(bd, "chrome-linux64"), 0o700)
	os.WriteFile(filepath.Join(bd, "chrome-linux64", "chrome"), []byte("old"), 0o755)
	os.MkdirAll(filepath.Join(m.Dir(), "140.0.1.2", ".staging-linux64-abc"), 0o700)
	if ins, _ := m.List(); len(ins) != 0 {
		t.Fatalf("incomplete build listed: %v", ins)
	}
	in, err := m.Install(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(in.Path); string(b) == "old" {
		t.Error("old executable kept")
	}
	ents, _ := os.ReadDir(filepath.Join(m.Dir(), "140.0.1.2"))
	if len(ents) != 1 || ents[0].Name() != "linux64" {
		t.Errorf("version dir has %v", ents)
	}
}

func TestCacheDirSafety(t *testing.T) {
	base := t.TempDir()
	// Created with 0700 when missing.
	d := filepath.Join(base, "new", "cache")
	if _, err := New(Options{Dir: d, Platform: PlatformLinux64}); err != nil {
		t.Fatal(err)
	}
	if p := permtest.Perm(t, d); p != 0o700 {
		t.Errorf("created with %v", p)
	}
	world := filepath.Join(base, "world")
	os.Mkdir(world, 0o700)
	permtest.Chmod(world, 0o777)
	group := filepath.Join(base, "group")
	os.Mkdir(group, 0o700)
	permtest.Chmod(group, 0o770)
	file := filepath.Join(base, "file")
	os.WriteFile(file, nil, 0o600)
	bads := []string{world, group, file}
	// Windows accounts without the symlink privilege cannot set up this case.
	if link := filepath.Join(base, "link"); os.Symlink(d, link) == nil {
		bads = append(bads, link)
	}
	for _, bad := range bads {
		_, err := New(Options{Dir: bad, Platform: PlatformLinux64})
		var ue *UnsafeCacheError
		if action.CodeOf(err) != CodeCacheUnsafe || !errors.As(err, &ue) {
			t.Errorf("%s: want unsafe cache, got %v", filepath.Base(bad), err)
		}
	}
	// A subdirectory loosened after the fact is refused when used.
	m, _ := New(Options{Dir: d, Platform: PlatformLinux64})
	os.Mkdir(filepath.Join(d, "locks"), 0o700)
	permtest.Chmod(filepath.Join(d, "locks"), 0o777)
	if _, err := m.lock(context.Background(), "1.2.3.4", PlatformLinux64); action.CodeOf(err) != CodeCacheUnsafe {
		t.Errorf("loose locks dir: %v", err)
	}
	if _, err := New(Options{Dir: d, Platform: "win32"}); action.CodeOf(err) != CodePlatformUnsupported {
		t.Errorf("bad platform: %v", err)
	}
	if _, err := New(Options{Dir: d, Platform: PlatformLinux64, IndexBaseURL: "ftp://x"}); err == nil {
		t.Error("ftp base accepted")
	}
	if _, err := New(Options{Dir: d, Platform: PlatformLinux64, IndexBaseURL: "http://mirror.example.test/cft"}); err == nil {
		t.Error("plain http to a non-loopback host accepted")
	}
	if _, err := New(Options{Dir: d, Platform: PlatformLinux64, IndexBaseURL: "http://localhost:8080/cft"}); err != nil {
		t.Errorf("loopback http refused: %v", err)
	}
}

func TestMissingLibraries(t *testing.T) {
	dir := t.TempDir()
	lib1, lib2 := filepath.Join(dir, "lib1"), filepath.Join(dir, "lib2")
	os.Mkdir(lib1, 0o755)
	os.Mkdir(lib2, 0o755)
	const x86, arm = 62, 183
	bin := filepath.Join(dir, "app", "chrome")
	os.MkdirAll(filepath.Join(dir, "app", "bundled"), 0o755)
	writeELF(t, bin, x86, []string{"libA.so.1", "libB.so.2", "libBundled.so", "libWrongArch.so"}, "$ORIGIN/bundled")
	writeELF(t, filepath.Join(lib1, "libA.so.1"), x86, []string{"libC.so", "libD.so"}, "")
	writeELF(t, filepath.Join(lib2, "libD.so"), x86, nil, "")
	writeELF(t, filepath.Join(lib2, "libWrongArch.so"), arm, nil, "")
	writeELF(t, filepath.Join(dir, "app", "bundled", "libBundled.so"), x86, nil, "")
	got, err := MissingLibraries(bin, lib1, lib2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "libB.so.2,libC.so,libWrongArch.so" {
		t.Errorf("missing = %v", got)
	}
	// A script is not ELF: nothing to report.
	sh := filepath.Join(dir, "script")
	os.WriteFile(sh, []byte("#!/bin/sh\n"), 0o755)
	if got, err := MissingLibraries(sh); err != nil || len(got) != 0 {
		t.Errorf("script: %v %v", got, err)
	}
}

func TestInstallReportsMissingLibraries(t *testing.T) {
	dir := t.TempDir()
	elfPath := filepath.Join(dir, "chrome")
	writeELF(t, elfPath, 62, []string{"libnss3.so", "libgbm.so.1"}, "")
	elfBytes, _ := os.ReadFile(elfPath)
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	c.setFile(dlPath("140.0.1.2", PlatformLinux64), buildZip(t, []zent{{name: "chrome-linux64/chrome", body: string(elfBytes), mode: 0o755}}))
	probed := false
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.forceLibCheck = true
		o.libDirs = []string{filepath.Join(dir, "nolibs")}
		o.probe = func(context.Context, string) (string, error) { probed = true; return "", errors.New("unused") }
	})
	_, err := m.Install(context.Background(), "stable")
	var me *MissingLibrariesError
	if action.CodeOf(err) != CodeLibrariesMissing || !errors.As(err, &me) || strings.Join(me.Libraries, ",") != "libgbm.so.1,libnss3.so" {
		t.Fatalf("want missing libraries, got %v", err)
	}
	var ae *action.Error
	errors.As(err, &ae)
	if !strings.Contains(ae.Hint, "apt install libgbm1 libnss3") || !strings.Contains(ae.Hint, "never installs") {
		t.Errorf("hint %q", ae.Hint)
	}
	if probed {
		t.Error("ran a browser whose libraries are missing")
	}
	// The verified archive is kept so the retry does not download again.
	part, _ := m.downloadPaths(Release{Version: "140.0.1.2", Platform: PlatformLinux64})
	if fileSize(part) <= 0 {
		t.Error("archive not kept for the retry")
	}
	_, _ = m.Install(context.Background(), "stable")
	if n := c.hitCount(dlPath("140.0.1.2", PlatformLinux64)); n != 1 {
		t.Errorf("retry downloaded again (%d requests)", n)
	}
}

func TestNetworkResolveRealIndex(t *testing.T) {
	if os.Getenv("REYA_TEST_NETWORK") != "1" {
		t.Skip("set REYA_TEST_NETWORK=1 to resolve against the real index")
	}
	for _, p := range []Platform{PlatformMacARM64, PlatformMacX64, PlatformLinux64, PlatformLinuxARM64} {
		m, err := New(Options{Dir: t.TempDir() + "/c", Platform: p})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		r, err := m.Resolve(ctx, "stable")
		cancel()
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if !strings.HasPrefix(r.URL, DefaultDownloadPrefix) || r.Major < 128 {
			t.Errorf("%s: %+v", p, r)
		}
		t.Logf("%s stable = %s", p, r.Version)
	}
}
