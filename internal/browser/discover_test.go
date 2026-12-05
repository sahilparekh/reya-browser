package browser

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

// fakeHost is an in-memory file system and PATH for discovery tables.
type fakeHost struct {
	goos    string
	files   map[string]string // executable path → its --version output
	onPath  map[string]string // command name → path
	links   map[string]string // path → resolved path
	snaps   []string          // paths that are snap-packaged
	env     map[string]string
	probed  []string
	noProbe bool
}

func (f *fakeHost) host() hostEnv {
	return hostEnv{
		goos:   f.goos,
		home:   "/Users/u",
		getenv: func(k string) string { return f.env[k] },
		lookPath: func(name string) (string, error) {
			if p, ok := f.onPath[name]; ok {
				return p, nil
			}
			return "", errors.New("not found")
		},
		isExec: func(p string) bool {
			if r, ok := f.links[p]; ok {
				p = r
			}
			_, ok := f.files[p]
			return ok
		},
		realpath: func(p string) string {
			if r, ok := f.links[p]; ok {
				return r
			}
			return p
		},
		isSnap: func(p string) bool { return slices.Contains(f.snaps, p) },
		probe: func(_ context.Context, p string) (string, error) {
			f.probed = append(f.probed, p)
			if r, ok := f.links[p]; ok {
				p = r
			}
			return f.files[p], nil
		},
	}
}

type fakeCfT struct {
	installedErr error
	installed    []Binary
	install      Binary
	installErr   error
	installs     int
}

func (c *fakeCfT) Installed(context.Context, string) ([]Binary, error) {
	return c.installed, c.installedErr
}
func (c *fakeCfT) Install(context.Context, string) (Binary, error) {
	c.installs++
	return c.install, c.installErr
}

const (
	macChrome    = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	macChromeHom = "/Users/u/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	macBeta      = "/Applications/Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta"
	macChromium  = "/Applications/Chromium.app/Contents/MacOS/Chromium"
	macEdge      = "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge"
	cftPath      = "/cache/engines/cft/140.0.7339.80/mac-arm64/chrome"
	v140         = "Google Chrome 140.0.7339.80"
	v120         = "Google Chrome 120.0.6099.109"
)

var (
	cachedCfT = Binary{Engine: EngineChrome, Channel: ChannelCfT, Path: cftPath, Version: "140.0.7339.80", Major: 140, Source: SourceCfTCache}
	dlCfT     = Binary{Engine: EngineChrome, Channel: ChannelCfT, Path: cftPath, Version: "140.0.7339.80", Major: 140, Source: SourceCfTDownload}
)

type discCase struct {
	name     string
	host     fakeHost
	opts     DiscoverOpts
	cft      *fakeCfT
	wantPath string
	wantSrc  Source
	wantCode action.Code
	wantList []string // Discover order, when checked
	wantWarn string
}

func runDiscCases(t *testing.T, cases []discCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := c.host
			o := c.opts
			if c.cft != nil {
				o.CfT = c.cft
			}
			if c.wantList != nil {
				cands, err := discover(context.Background(), h.host(), o)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, cd := range cands.Candidates {
					got = append(got, cd.Path)
				}
				if !slices.Equal(got, c.wantList) {
					t.Fatalf("Discover order:\n got %q\nwant %q", got, c.wantList)
				}
			}
			b, err := resolve(context.Background(), h.host(), o)
			if c.wantCode != "" {
				if got := action.CodeOf(err); got != c.wantCode {
					t.Fatalf("code = %q (err %v, bin %+v), want %q", got, err, b, c.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if b.Path != c.wantPath || b.Source != c.wantSrc {
				t.Fatalf("resolved %s (%s), want %s (%s)", b.Path, b.Source, c.wantPath, c.wantSrc)
			}
			if c.wantWarn != "" && !strings.Contains(b.Warning, c.wantWarn) {
				t.Fatalf("warning = %q, want it to mention %q", b.Warning, c.wantWarn)
			}
			if b.Engine != EngineChrome || b.Major == 0 {
				t.Fatalf("incomplete binary %+v", b)
			}
		})
	}
}

// TestDiscoverDarwinTables: on a fake macOS file system the resolver follows the
// documented order (explicit path, Chrome stable, beta, Chromium, Edge only if allowed, cached
// Chrome for Testing, download), checks ~/Applications, and skips binaries that are too old.
func TestDiscoverDarwinTables(t *testing.T) {
	all := map[string]string{macChrome: v140, macBeta: "Google Chrome 141.0.7390.7 beta", macChromium: "Chromium 139.0.7258.5", macEdge: "Microsoft Edge 140.0.3485.54"}
	runDiscCases(t, []discCase{
		{name: "all installed", host: fakeHost{goos: "darwin", files: all},
			wantPath: macChrome, wantSrc: SourceSystem, wantList: []string{macChrome, macBeta, macChromium}},
		{name: "only in ~/Applications", host: fakeHost{goos: "darwin", files: map[string]string{macChromeHom: v140}},
			wantPath: macChromeHom, wantSrc: SourceSystem},
		{name: "stable in ~/Applications beats beta in /Applications",
			host:     fakeHost{goos: "darwin", files: map[string]string{macBeta: "Google Chrome 141.0.7390.7 beta", macChromeHom: v140}},
			wantPath: macChromeHom, wantSrc: SourceSystem, wantList: []string{macChromeHom, macBeta}},
		{name: "chromium only", host: fakeHost{goos: "darwin", files: map[string]string{macChromium: "Chromium 139.0.7258.5"}},
			wantPath: macChromium, wantSrc: SourceSystem},
		{name: "edge only, not allowed", host: fakeHost{goos: "darwin", files: map[string]string{macEdge: "Microsoft Edge 140.0.3485.54"}},
			wantCode: CodeNotFound, wantList: []string{}},
		{name: "edge only, allowed", host: fakeHost{goos: "darwin", files: map[string]string{macEdge: "Microsoft Edge 140.0.3485.54"}},
			opts: DiscoverOpts{AllowEdge: true}, wantPath: macEdge, wantSrc: SourceSystem},
		{name: "edge channel implies allowed", host: fakeHost{goos: "darwin", files: all},
			opts: DiscoverOpts{Channel: ChannelEdge}, wantPath: macEdge, wantSrc: SourceSystem},
		{name: "old stable skipped for beta", host: fakeHost{goos: "darwin", files: map[string]string{macChrome: v120, macBeta: "Google Chrome 141.0.7390.7 beta"}},
			wantPath: macBeta, wantSrc: SourceSystem},
		{name: "nothing installed, cached CfT", host: fakeHost{goos: "darwin"}, cft: &fakeCfT{installed: []Binary{cachedCfT}},
			wantPath: cftPath, wantSrc: SourceCfTCache},
		{name: "system Chrome preferred to cached CfT", host: fakeHost{goos: "darwin", files: map[string]string{macChrome: v140}},
			cft: &fakeCfT{installed: []Binary{cachedCfT}}, wantPath: macChrome, wantSrc: SourceSystem, wantList: []string{macChrome, cftPath}},
		{name: "nothing installed, download", host: fakeHost{goos: "darwin"}, cft: &fakeCfT{install: dlCfT},
			opts: DiscoverOpts{AutoDownload: true}, wantPath: cftPath, wantSrc: SourceCfTDownload},
		{name: "nothing installed, download off", host: fakeHost{goos: "darwin"}, cft: &fakeCfT{install: dlCfT},
			wantCode: CodeNotFound},
		{name: "explicit path wins", host: fakeHost{goos: "darwin", files: map[string]string{macChrome: v140, "/opt/my/chrome": "Chromium 140.0.7339.0"}},
			opts: DiscoverOpts{BrowserPath: "/opt/my/chrome"}, wantPath: "/opt/my/chrome", wantSrc: SourceUser},
		{name: "config path before env", host: fakeHost{goos: "darwin", files: map[string]string{"/cfg/chrome": v140, "/env/chrome": v140},
			env: map[string]string{EnvChromePath: "/env/chrome"}},
			opts: DiscoverOpts{ConfigPath: "/cfg/chrome"}, wantPath: "/cfg/chrome", wantSrc: SourceUser},
		{name: "env path", host: fakeHost{goos: "darwin", files: map[string]string{macChrome: v140, "/env/chrome": v140},
			env: map[string]string{EnvChromePath: "/env/chrome"}}, wantPath: "/env/chrome", wantSrc: SourceUser},
		{name: "explicit path missing", host: fakeHost{goos: "darwin", files: map[string]string{macChrome: v140}},
			opts: DiscoverOpts{BrowserPath: "/nope/chrome"}, wantCode: CodeNotFound},
		{name: "channel beta", host: fakeHost{goos: "darwin", files: all}, opts: DiscoverOpts{Channel: ChannelBeta},
			wantPath: macBeta, wantSrc: SourceSystem},
		{name: "channel stable, only beta installed", host: fakeHost{goos: "darwin", files: map[string]string{macBeta: "Google Chrome 141.0.7390.7 beta"}},
			opts: DiscoverOpts{Channel: ChannelStable, AutoDownload: true}, cft: &fakeCfT{install: dlCfT}, wantCode: CodeNotFound},
		{name: "channel cft ignores system Chrome", host: fakeHost{goos: "darwin", files: all}, opts: DiscoverOpts{Channel: ChannelCfT},
			cft: &fakeCfT{install: dlCfT}, wantPath: cftPath, wantSrc: SourceCfTDownload},
	})
}

const (
	snapWrapper = "/usr/bin/chromium-browser"
	optChrome   = "/opt/google/chrome/chrome"
)

// TestDiscoverLinuxTables: the Linux table is followed in order, symlinked
// duplicates are probed once, and snap Chromium is ranked below Chrome for Testing with a warning.
func TestDiscoverLinuxTables(t *testing.T) {
	runDiscCases(t, []discCase{
		{name: "stable before chromium",
			host: fakeHost{goos: "linux", files: map[string]string{"/usr/bin/google-chrome-stable": v140, "/usr/bin/chromium": "Chromium 139.0.7258.5 built on Debian"},
				onPath: map[string]string{"google-chrome-stable": "/usr/bin/google-chrome-stable", "chromium": "/usr/bin/chromium"}},
			wantPath: "/usr/bin/google-chrome-stable", wantSrc: SourceSystem,
			wantList: []string{"/usr/bin/google-chrome-stable", "/usr/bin/chromium"}},
		{name: "symlinks to one binary are deduplicated",
			host: fakeHost{goos: "linux", files: map[string]string{optChrome: v140},
				onPath: map[string]string{"google-chrome-stable": "/usr/bin/google-chrome-stable", "google-chrome": "/usr/bin/google-chrome"},
				links:  map[string]string{"/usr/bin/google-chrome-stable": optChrome, "/usr/bin/google-chrome": optChrome}},
			wantPath: "/usr/bin/google-chrome-stable", wantSrc: SourceSystem, wantList: []string{"/usr/bin/google-chrome-stable"}},
		{name: "opt path without PATH entry", host: fakeHost{goos: "linux", files: map[string]string{optChrome: v140}},
			wantPath: optChrome, wantSrc: SourceSystem},
		{name: "snap ranked below cached CfT",
			host: fakeHost{goos: "linux", files: map[string]string{snapWrapper: "Chromium 140.0.7339.80 snap"},
				onPath: map[string]string{"chromium-browser": snapWrapper}, snaps: []string{snapWrapper}},
			cft:      &fakeCfT{installed: []Binary{cachedCfT}},
			wantPath: cftPath, wantSrc: SourceCfTCache, wantList: []string{cftPath, snapWrapper}},
		{name: "snap ranked below CfT download",
			host: fakeHost{goos: "linux", files: map[string]string{"/snap/bin/chromium": "Chromium 140.0.7339.80 snap"},
				snaps: []string{"/snap/bin/chromium"}},
			opts: DiscoverOpts{AutoDownload: true}, cft: &fakeCfT{install: dlCfT},
			wantPath: cftPath, wantSrc: SourceCfTDownload},
		{name: "snap as last resort, with warning",
			host: fakeHost{goos: "linux", files: map[string]string{"/snap/bin/chromium": "Chromium 140.0.7339.80 snap"},
				snaps: []string{"/snap/bin/chromium"}},
			wantPath: "/snap/bin/chromium", wantSrc: SourceSystem, wantWarn: "snap"},
		{name: "snap when the download fails",
			host: fakeHost{goos: "linux", files: map[string]string{"/snap/bin/chromium": "Chromium 140.0.7339.80 snap"},
				snaps: []string{"/snap/bin/chromium"}},
			opts: DiscoverOpts{AutoDownload: true}, cft: &fakeCfT{installErr: action.New(CodeDownloadFailed, "offline", "")},
			wantPath: "/snap/bin/chromium", wantSrc: SourceSystem, wantWarn: "download failed"},
		{name: "download failure surfaces without fallback", host: fakeHost{goos: "linux"},
			opts: DiscoverOpts{AutoDownload: true}, cft: &fakeCfT{installErr: action.New(CodeDownloadFailed, "offline", "")},
			wantCode: CodeDownloadFailed},
		{name: "edge needs opt-in",
			host: fakeHost{goos: "linux", files: map[string]string{"/usr/bin/microsoft-edge-stable": "Microsoft Edge 140.0.3485.54"},
				onPath: map[string]string{"microsoft-edge-stable": "/usr/bin/microsoft-edge-stable"}},
			wantCode: CodeNotFound},
		{name: "edge allowed",
			host: fakeHost{goos: "linux", files: map[string]string{"/usr/bin/microsoft-edge-stable": "Microsoft Edge 140.0.3485.54"},
				onPath: map[string]string{"microsoft-edge-stable": "/usr/bin/microsoft-edge-stable"}},
			opts: DiscoverOpts{AllowEdge: true}, wantPath: "/usr/bin/microsoft-edge-stable", wantSrc: SourceSystem},
		{name: "relative explicit path via PATH",
			host: fakeHost{goos: "linux", files: map[string]string{"/usr/local/bin/mychrome": v140},
				onPath: map[string]string{"mychrome": "/usr/local/bin/mychrome"}},
			opts: DiscoverOpts{BrowserPath: "mychrome"}, wantPath: "/usr/local/bin/mychrome", wantSrc: SourceUser},
		{name: "unsupported OS finds nothing", host: fakeHost{goos: "plan9"}, wantCode: CodeNotFound},
	})
}

// TestDiscoverChannelFromVersion checks that a user binary's channel comes from its version text.
func TestDiscoverChannelFromVersion(t *testing.T) {
	for out, want := range map[string]Channel{
		"Google Chrome 140.0.7339.80":                ChannelStable,
		"Google Chrome 141.0.7390.7 beta":            ChannelBeta,
		"Chromium 139.0.7258.154 built on Debian 13": ChannelChromium,
		"Microsoft Edge 140.0.3485.54":               ChannelEdge,
		"Google Chrome for Testing 140.0.7339.80":    ChannelCfT,
	} {
		if got := channelFromVersion(out); got != want {
			t.Errorf("%q → %q, want %q", out, got, want)
		}
		if _, major, ok := parseVersion(out); !ok || major < 139 {
			t.Errorf("parseVersion(%q) = %d %v", out, major, ok)
		}
	}
	if _, _, ok := parseVersion("Chrome version unknown"); ok {
		t.Error("garbage parsed")
	}
}

// TestDiscoverRejectsOldVersion: a binary whose --version reports Chrome 120 is
// refused with BROWSER_VERSION_UNSUPPORTED, both as an explicit path and as the only installed
// browser. The probe really executes a fake Chrome.
func TestDiscoverRejectsOldVersion(t *testing.T) {
	skipVersionProbeOnWindows(t, "it runs a fake browser with --version, which Windows discovery never does (it reads the version resource)")
	old := fakechrome.Binary(t, "google-chrome", fakechrome.Config{Version: v120})

	_, err := Resolve(context.Background(), DiscoverOpts{BrowserPath: old})
	if got := action.CodeOf(err); got != CodeVersionUnsupported {
		t.Fatalf("explicit path: code %q (%v), want %s", got, err, CodeVersionUnsupported)
	}
	if !strings.Contains(err.Error(), "120.0.6099.109") || !strings.Contains(err.Error(), "128") {
		t.Errorf("message should name the version and the minimum: %v", err)
	}

	// The same binary found through PATH on a Linux-style table.
	h := realHost()
	h.goos = "linux"
	h.lookPath = func(name string) (string, error) {
		if name == "google-chrome" {
			return old, nil
		}
		return "", errors.New("not found")
	}
	h.isExec = func(p string) bool { return p == old }
	_, err = resolve(context.Background(), h, DiscoverOpts{})
	if got := action.CodeOf(err); got != CodeVersionUnsupported {
		t.Fatalf("installed: code %q (%v), want %s", got, err, CodeVersionUnsupported)
	}

	// With a Chrome for Testing fallback the old browser is skipped instead.
	b, err := resolve(context.Background(), h, DiscoverOpts{AutoDownload: true, CfT: &fakeCfT{install: dlCfT}})
	if err != nil || b.Source != SourceCfTDownload {
		t.Fatalf("fallback: %+v %v", b, err)
	}
}

// TestVersionProbeCache checks that the real probe runs the binary, parses its answer and caches
// it by path, size and mtime.
func TestVersionProbeCache(t *testing.T) {
	skipVersionProbeOnWindows(t, "it runs a fake browser with --version, which Windows discovery never does (it reads the version resource)")
	bin := fakechrome.Binary(t, "chrome", fakechrome.Config{Version: v140})
	ctx := context.Background()
	b, err := Resolve(ctx, DiscoverOpts{BrowserPath: bin})
	if err != nil {
		t.Fatal(err)
	}
	if b.Version != "140.0.7339.80" || b.Major != 140 || b.Channel != ChannelStable || b.Source != SourceUser {
		t.Fatalf("got %+v", b)
	}
	// Change what the fake would answer: the cached value must be used.
	if err := os.WriteFile(bin+".fakechrome.json", []byte(`{"version":"Google Chrome 1.0.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := cachedProbe(ctx, bin); err != nil || !strings.Contains(out, "140.0.7339.80") {
		t.Fatalf("cache miss: %q %v", out, err)
	}
	if out, err := probeVersion(ctx, bin); err != nil || !strings.Contains(out, "1.0.0.0") {
		t.Fatalf("uncached probe: %q %v", out, err)
	}
}

// TestDiscoverRealHost: on a host with Google Chrome installed, discovery selects
// it with source=system. It runs `<chrome> --version` only (no browser window, no profile).
func TestDiscoverRealHost(t *testing.T) {
	if testing.Short() {
		t.Skip("probes installed browsers; skipped in -short mode")
	}
	d, err := Discover(context.Background(), DiscoverOpts{})
	if err != nil {
		t.Fatal(err)
	}
	cands := d.Candidates
	if len(cands) == 0 {
		t.Skip("no Chrome or Chromium installed on this host")
	}
	for _, c := range cands {
		t.Logf("candidate %s %s %s usable=%v %s", c.Channel, c.Version, c.Path, c.Usable, c.Reason)
	}
	b, err := Resolve(context.Background(), DiscoverOpts{})
	if err != nil {
		if action.CodeOf(err) == CodeVersionUnsupported {
			t.Skipf("installed browser too old: %v", err)
		}
		t.Fatal(err)
	}
	if b.Source != SourceSystem {
		t.Fatalf("selected %+v, want source=system", b)
	}
	if b.Major < MinChromeMajor {
		t.Fatalf("selected %+v below the minimum", b)
	}
}

// TestDiscoverCfTCacheErrorIsWarning: an error reading the Chrome for Testing cache does not
// abort discovery; it becomes a warning and the other candidates (and the download) still work.
func TestDiscoverCfTCacheErrorIsWarning(t *testing.T) {
	h := &fakeHost{goos: "darwin", files: map[string]string{macChrome: v140}}
	cft := &fakeCfT{installedErr: errors.New("index.json: permission denied"), install: dlCfT}
	d, err := discover(context.Background(), h.host(), DiscoverOpts{CfT: cft})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Candidates) != 1 || d.Candidates[0].Path != macChrome || len(d.Warnings) != 1 ||
		!strings.Contains(d.Warnings[0], "permission denied") {
		t.Fatalf("got %+v", d)
	}
	b, err := resolve(context.Background(), h.host(), DiscoverOpts{CfT: cft})
	if err != nil || b.Path != macChrome || !strings.Contains(b.Warning, "permission denied") {
		t.Fatalf("resolve: %+v %v", b, err)
	}
	empty := &fakeHost{goos: "darwin"}
	b, err = resolve(context.Background(), empty.host(), DiscoverOpts{CfT: cft, AutoDownload: true})
	if err != nil || b.Source != SourceCfTDownload {
		t.Fatalf("download after cache error: %+v %v", b, err)
	}
}
