// Package browser finds Chromium-family browser binaries and builds the command line they are
// launched with.
//
// Discovery prefers the browser a real user runs (system Google Chrome), because a downloaded
// Chrome for Testing build differs in branding and bundled components. Launch flags are kept to a
// minimum: every flag must justify itself, and flags that pages or bot detectors can observe are
// refused unless the operator explicitly accepts the risk.
package browser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// MinChromeMajor is the oldest Chrome major version Reya Browser drives.
const MinChromeMajor = 128

// EnvChromePath names a browser binary to use, after the per-session option and the config file.
const EnvChromePath = "REYA_BROWSER_CHROME_PATH"

// EngineChrome is the engine name of every binary this discovery returns.
const EngineChrome = "chrome"

// ProbeTimeout bounds one `<binary> --version` call.
const ProbeTimeout = 5 * time.Second

// Channel selects which group of browsers discovery considers.
type Channel string

// Channels.
const (
	ChannelAuto     Channel = "auto"     // everything, best first (Edge only if allowed)
	ChannelStable   Channel = "stable"   // Google Chrome
	ChannelBeta     Channel = "beta"     // Google Chrome Beta
	ChannelChromium Channel = "chromium" // Chromium (distro or snap)
	ChannelEdge     Channel = "edge"     // Microsoft Edge
	ChannelCfT      Channel = "cft"      // Chrome for Testing (cache or download)
)

// Source says where a binary came from.
type Source string

// Sources.
const (
	SourceUser        Source = "user"         // browser_path option, config or environment
	SourceSystem      Source = "system"       // installed on the host
	SourceCfTCache    Source = "cft-cache"    // Chrome for Testing already in our cache
	SourceCfTDownload Source = "cft-download" // Chrome for Testing downloaded for this request
)

// Binary is a browser executable that can be launched.
type Binary struct {
	Engine  string  `json:"engine"`
	Channel Channel `json:"channel"`
	Path    string  `json:"path"`
	Version string  `json:"version"` // e.g. "140.0.7339.80"
	Major   int     `json:"major"`
	Source  Source  `json:"source"`
	// Warning explains a known limitation of this binary (e.g. snap confinement).
	Warning string `json:"warning,omitempty"`
}

// Candidate is a binary seen during discovery, usable or not.
type Candidate struct {
	Binary
	Usable bool `json:"usable"`
	// Reason says why an unusable candidate was skipped (version too old, probe failed, ...).
	Reason string `json:"reason,omitempty"`
}

// CfTSource gives discovery access to Chrome for Testing builds. The Chrome for Testing
// downloader implements it; discovery only calls it after every installed browser was rejected.
type CfTSource interface {
	// Installed returns complete builds in the local cache that satisfy version ("pinned",
	// "latest-stable", "<major>" or "<exact>"), best first, with Source SourceCfTCache. It must
	// never download.
	Installed(ctx context.Context, version string) ([]Binary, error)
	// Install downloads, verifies and unpacks the build for version, or reuses a complete cached
	// copy, and returns it (Source SourceCfTDownload or SourceCfTCache).
	Install(ctx context.Context, version string) (Binary, error)
}

// DiscoverOpts configures discovery.
type DiscoverOpts struct {
	// Channel restricts discovery to one group. Empty means ChannelAuto.
	Channel Channel
	// BrowserPath is the per-session browser_path option. It wins over everything else.
	BrowserPath string
	// ConfigPath is the browser.path config value, used when BrowserPath is empty.
	ConfigPath string
	// AllowEdge lets ChannelAuto consider Microsoft Edge. Nothing sets it yet: there is no
	// configuration key for it.
	AllowEdge bool
	// BrowserVersion selects the Chrome for Testing build. Empty means "pinned".
	BrowserVersion string
	// AutoDownload allows downloading Chrome for Testing when nothing usable is installed
	// (config browser.auto_install).
	AutoDownload bool
	// CfT is the Chrome for Testing source. nil disables the fallback.
	CfT CfTSource
	// MinMajor overrides MinChromeMajor (tests only). 0 means MinChromeMajor.
	MinMajor int
}

func (o DiscoverOpts) minMajor() int {
	if o.MinMajor > 0 {
		return o.MinMajor
	}
	return MinChromeMajor
}

func (o DiscoverOpts) channel() Channel {
	if o.Channel == "" {
		return ChannelAuto
	}
	return o.Channel
}

func (o DiscoverOpts) cftVersion() string {
	if o.BrowserVersion == "" {
		return "pinned"
	}
	return o.BrowserVersion
}

// explicitPath returns the first configured path: option, then config, then environment.
func (o DiscoverOpts) explicitPath(getenv func(string) string) (path, origin string) {
	switch {
	case o.BrowserPath != "":
		return o.BrowserPath, "browser_path"
	case o.ConfigPath != "":
		return o.ConfigPath, "the configured browser path"
	case getenv(EnvChromePath) != "":
		return getenv(EnvChromePath), EnvChromePath
	}
	return "", ""
}

// hostEnv is everything discovery reads from the host. Tests replace it with a fake file system.
type hostEnv struct {
	goos     string
	home     string
	getenv   func(string) string
	lookPath func(string) (string, error)
	isExec   func(path string) bool
	realpath func(path string) string // symlink-resolved path, or the input on error
	isSnap   func(path string) bool
	probe    func(ctx context.Context, path string) (string, error) // `path --version` output
}

func realHost() hostEnv {
	home, _ := os.UserHomeDir()
	return hostEnv{
		goos:     runtime.GOOS,
		home:     home,
		getenv:   os.Getenv,
		lookPath: exec.LookPath,
		isExec:   isExecutable,
		realpath: func(p string) string {
			if r, err := filepath.EvalSymlinks(p); err == nil {
				return r
			}
			return p
		},
		isSnap: isSnapBinary,
		probe:  cachedProbe,
	}
}

// isAbs is filepath.IsAbs for the host's OS, so tests can resolve any OS's paths anywhere.
func (h hostEnv) isAbs(p string) bool {
	if h.goos == "windows" {
		return isWindowsAbs(p)
	}
	return strings.HasPrefix(p, "/")
}

// candidateSpec is one row of a discovery table: an absolute path or a PATH lookup.
type candidateSpec struct {
	channel Channel
	path    string // absolute path
	name    string // command name looked up on PATH
}

// macApps lists the macOS application bundles per channel, in preference order.
var macApps = []struct {
	channel Channel
	rel     string
}{
	{ChannelStable, "Google Chrome.app/Contents/MacOS/Google Chrome"},
	{ChannelBeta, "Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta"},
	{ChannelChromium, "Chromium.app/Contents/MacOS/Chromium"},
	{ChannelEdge, "Microsoft Edge.app/Contents/MacOS/Microsoft Edge"},
}

// linuxCandidates lists the Linux commands and paths, in preference order.
var linuxCandidates = []candidateSpec{
	{channel: ChannelStable, name: "google-chrome-stable"},
	{channel: ChannelStable, name: "google-chrome"},
	{channel: ChannelStable, path: "/opt/google/chrome/chrome"},
	{channel: ChannelBeta, name: "google-chrome-beta"},
	{channel: ChannelBeta, path: "/opt/google/chrome-beta/chrome"},
	{channel: ChannelChromium, name: "chromium"},
	{channel: ChannelChromium, name: "chromium-browser"},
	{channel: ChannelChromium, path: "/snap/bin/chromium"},
	{channel: ChannelEdge, name: "microsoft-edge-stable"},
	{channel: ChannelEdge, name: "microsoft-edge"},
	{channel: ChannelEdge, path: "/opt/microsoft/msedge/msedge"},
}

// windowsApps lists the Windows executables per channel, in preference order, relative to an
// install root (Program Files, Program Files (x86), or the user's LocalAppData for per-user
// installs).
var windowsApps = []struct {
	channel Channel
	rel     string
}{
	{ChannelStable, `Google\Chrome\Application\chrome.exe`},
	{ChannelBeta, `Google\Chrome Beta\Application\chrome.exe`},
	{ChannelChromium, `Chromium\Application\chrome.exe`},
	{ChannelEdge, `Microsoft\Edge\Application\msedge.exe`},
	{ChannelEdge, `Microsoft\Edge Beta\Application\msedge.exe`},
}

// windowsRoots are the install roots, from the environment: the 64-bit Program Files, the
// 32-bit one, then LocalAppData. Relative or empty values are skipped.
func windowsRoots(getenv func(string) string) []string {
	var roots []string
	for _, name := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)", "LOCALAPPDATA"} {
		v := strings.TrimRight(getenv(name), `\/`)
		if !isWindowsAbs(v) || slices.ContainsFunc(roots, func(r string) bool { return strings.EqualFold(r, v) }) {
			continue
		}
		roots = append(roots, v)
	}
	return roots
}

// isWindowsAbs reports whether p is a drive-absolute (C:\...) or UNC (\\server\...) path,
// whatever system the code runs on (tests resolve the Windows table everywhere).
func isWindowsAbs(p string) bool {
	if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		c := p[0] | 0x20
		return c >= 'a' && c <= 'z'
	}
	return strings.HasPrefix(p, `\\`)
}

// systemTable returns the candidate rows for goos. On macOS each channel is looked up in
// /Applications first, then ~/Applications, so a stable Chrome anywhere beats a beta. On
// Windows each channel is looked up in every install root before the next channel.
func systemTable(goos, home string, getenv func(string) string) []candidateSpec {
	switch goos {
	case "windows":
		roots := windowsRoots(getenv)
		var out []candidateSpec
		for _, app := range windowsApps {
			for _, r := range roots {
				out = append(out, candidateSpec{channel: app.channel, path: r + `\` + app.rel})
			}
		}
		return out
	case "darwin":
		roots := []string{"/Applications"}
		if home != "" {
			roots = append(roots, path.Join(home, "Applications")) // slash paths: the darwin table resolves on any host
		}
		var out []candidateSpec
		for _, app := range macApps {
			for _, r := range roots {
				out = append(out, candidateSpec{channel: app.channel, path: path.Join(r, app.rel)})
			}
		}
		return out
	case "linux":
		return linuxCandidates
	}
	return nil
}

// SnapWarning is attached to snap-packaged Chromium.
const SnapWarning = "snap-packaged Chromium cannot use profile directories outside ~/snap; install Google Chrome or let Reya Browser download Chrome for Testing"

// Discovery is the result of Discover.
type Discovery struct {
	// Candidates are every binary found, best first.
	Candidates []Candidate `json:"candidates"`
	// Warnings are problems that did not stop discovery (e.g. an unreadable Chrome for Testing
	// cache).
	Warnings []string `json:"warnings,omitempty"`
}

// Discover lists every browser it can find, best first, without downloading anything:
// the explicit path (if any), installed browsers, cached Chrome for Testing builds, then snap
// Chromium. Each candidate is probed with --version and marked usable or not.
//
// Security: discovery executes every candidate with --version, including the file named by
// BrowserPath, ConfigPath or REYA_BROWSER_CHROME_PATH. Those must only ever come from the
// operator (CLI flags, config file, environment), never from a value chosen by an agent.
func Discover(ctx context.Context, o DiscoverOpts) (Discovery, error) {
	return discover(ctx, realHost(), o)
}

// Resolve returns the browser to launch: the first usable candidate from Discover, else a Chrome
// for Testing download (when allowed), else snap Chromium with a warning. It fails with
// BROWSER_NOT_FOUND or BROWSER_VERSION_UNSUPPORTED. Discovery warnings are appended to the
// returned Binary's Warning.
//
// Security: like Discover, Resolve executes the file named by BrowserPath (and the other
// configured paths) with --version. Pass only operator-supplied paths, never one chosen by an
// agent.
func Resolve(ctx context.Context, o DiscoverOpts) (Binary, error) {
	return resolve(ctx, realHost(), o)
}

func discover(ctx context.Context, h hostEnv, o DiscoverOpts) (Discovery, error) {
	if path, origin := o.explicitPath(h.getenv); path != "" {
		c, err := explicitCandidate(ctx, h, o, path, origin)
		if err != nil {
			return Discovery{}, err
		}
		return Discovery{Candidates: []Candidate{c}}, nil
	}
	var warnings []string
	ch := o.channel()
	var main, snaps []Candidate
	seen := map[string]bool{}
	if ch != ChannelCfT {
		for _, spec := range systemTable(h.goos, h.home, h.getenv) {
			if !channelAllowed(ch, spec.channel, o.AllowEdge) {
				continue
			}
			path := spec.path
			if spec.name != "" {
				p, err := h.lookPath(spec.name)
				if err != nil {
					continue
				}
				path = p
			}
			if path == "" || !h.isExec(path) {
				continue
			}
			real := h.realpath(path)
			if seen[real] {
				continue
			}
			seen[real] = true
			c := probeCandidate(ctx, h, o, Binary{Engine: EngineChrome, Channel: spec.channel, Path: path, Source: SourceSystem})
			if h.isSnap(path) {
				c.Warning = SnapWarning
				snaps = append(snaps, c)
				continue
			}
			main = append(main, c)
		}
	}
	if (ch == ChannelAuto || ch == ChannelCfT) && o.CfT != nil {
		bins, err := o.CfT.Installed(ctx, o.cftVersion())
		if err != nil {
			// A broken cache must not hide installed browsers or the download fallback.
			warnings = append(warnings, "Chrome for Testing cache could not be read: "+err.Error())
			bins = nil
		}
		for _, b := range bins {
			c := Candidate{Binary: b, Usable: true}
			if c.Source == "" {
				c.Source = SourceCfTCache
			}
			if c.Major > 0 && c.Major < o.minMajor() {
				c.Usable, c.Reason = false, fmt.Sprintf("version %s is below the minimum major %d", c.Version, o.minMajor())
			}
			main = append(main, c)
		}
	}
	return Discovery{Candidates: append(main, snaps...), Warnings: warnings}, nil
}

func channelAllowed(want, have Channel, allowEdge bool) bool {
	switch want {
	case ChannelAuto:
		return have != ChannelEdge || allowEdge
	default:
		return want == have
	}
}

func explicitCandidate(ctx context.Context, h hostEnv, o DiscoverOpts, path, origin string) (Candidate, error) {
	if !h.isAbs(path) {
		p, err := h.lookPath(path)
		if err != nil {
			return Candidate{}, action.Wrap(err, CodeNotFound,
				fmt.Sprintf("%s %q is not an absolute path and was not found on PATH", origin, path),
				"Set it to the absolute path of the browser executable.")
		}
		path = p
	}
	if !h.isExec(path) {
		return Candidate{}, action.New(CodeNotFound,
			fmt.Sprintf("%s %q does not exist or is not executable", origin, path),
			"Fix the path, or unset it to use the installed Google Chrome.")
	}
	c := probeCandidate(ctx, h, o, Binary{Engine: EngineChrome, Path: path, Source: SourceUser})
	if h.isSnap(path) {
		c.Warning = SnapWarning
	}
	return c, nil
}

// probeCandidate runs the version probe and fills Version, Major, Channel (for user binaries)
// and usability.
func probeCandidate(ctx context.Context, h hostEnv, o DiscoverOpts, b Binary) Candidate {
	c := Candidate{Binary: b}
	out, err := h.probe(ctx, b.Path)
	if err != nil {
		c.Reason = "version probe failed: " + err.Error()
		return c
	}
	v, major, ok := parseVersion(out)
	if !ok {
		c.Reason = fmt.Sprintf("unrecognised --version output %q", strings.TrimSpace(out))
		return c
	}
	c.Version, c.Major = v, major
	if c.Channel == "" {
		c.Channel = channelFromVersion(out)
	}
	if major < o.minMajor() {
		c.Reason = fmt.Sprintf("version %s is below the minimum major %d", v, o.minMajor())
		return c
	}
	c.Usable = true
	return c
}

func resolve(ctx context.Context, h hostEnv, o DiscoverOpts) (Binary, error) {
	d, err := discover(ctx, h, o)
	if err != nil {
		return Binary{}, err
	}
	b, err := pick(ctx, d.Candidates, o)
	if err == nil {
		for _, w := range d.Warnings {
			if b.Warning != "" {
				b.Warning += "; "
			}
			b.Warning += w
		}
	}
	return b, err
}

// pick chooses from discovered candidates, falling back to a download and then to snap.
func pick(ctx context.Context, cands []Candidate, o DiscoverOpts) (Binary, error) {
	var snap *Candidate
	var tooOld *Candidate
	for i := range cands {
		c := &cands[i]
		if !c.Usable {
			if tooOld == nil && c.Major > 0 && c.Major < o.minMajor() {
				tooOld = c
			}
			continue
		}
		if c.Warning == SnapWarning && c.Source == SourceSystem {
			if snap == nil {
				snap = c
			}
			continue
		}
		return c.Binary, nil
	}
	if len(cands) == 1 && cands[0].Source == SourceUser {
		return Binary{}, unusableError(cands[0], o.minMajor())
	}
	ch := o.channel()
	if o.CfT != nil && (ch == ChannelCfT || (ch == ChannelAuto && o.AutoDownload)) {
		b, err := o.CfT.Install(ctx, o.cftVersion())
		if err == nil {
			return b, nil
		}
		if snap == nil {
			return Binary{}, err
		}
		snap.Warning += fmt.Sprintf(" (Chrome for Testing download failed: %v)", err)
	}
	if snap != nil {
		return snap.Binary, nil
	}
	if tooOld != nil {
		return Binary{}, unusableError(*tooOld, o.minMajor())
	}
	return Binary{}, action.New(CodeNotFound, notFoundMessage(ch),
		"Install Google Chrome, set REYA_BROWSER_CHROME_PATH to a Chrome or Chromium binary, or run `reya-browser browser install` to download Chrome for Testing.")
}

func notFoundMessage(ch Channel) string {
	if ch == ChannelAuto {
		return "no Chrome or Chromium browser found and automatic download is off"
	}
	return fmt.Sprintf("no browser found for channel %q", ch)
}

func unusableError(c Candidate, minMajor int) error {
	if c.Major > 0 && c.Major < minMajor {
		return action.New(CodeVersionUnsupported,
			fmt.Sprintf("%s is version %s; Reya Browser needs major %d or newer", c.Path, c.Version, minMajor),
			"Update the browser, or point REYA_BROWSER_CHROME_PATH at a newer one.")
	}
	return action.New(CodeNotFound, fmt.Sprintf("%s cannot be used: %s", c.Path, c.Reason),
		"Check that the path is a Chrome or Chromium executable.")
}

var versionRE = regexp.MustCompile(`\b(\d+)\.\d+\.\d+\.\d+\b`)

// parseVersion extracts the four-part version from `--version` output such as
// "Google Chrome 140.0.7339.80" or "Chromium 139.0.7258.154 built on Debian".
func parseVersion(out string) (version string, major int, ok bool) {
	m := versionRE.FindStringSubmatch(out)
	if m == nil {
		return "", 0, false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return "", 0, false
	}
	return m[0], major, true
}

func channelFromVersion(out string) Channel {
	switch s := strings.ToLower(out); {
	case strings.Contains(s, "edge"):
		return ChannelEdge
	case strings.Contains(s, "for testing"):
		return ChannelCfT
	case strings.Contains(s, "chromium"):
		return ChannelChromium
	case strings.Contains(s, "beta"):
		return ChannelBeta
	}
	return ChannelStable
}

func isExecutable(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		// Windows runs files by extension; mode bits mean nothing there.
		return strings.EqualFold(filepath.Ext(path), ".exe")
	}
	return fi.Mode().Perm()&0o111 != 0
}

// isSnapBinary reports whether path is snap-packaged: it lives under /snap, resolves there, or
// is a small wrapper script that hands off to /snap/bin (Ubuntu's chromium-browser package).
func isSnapBinary(path string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	if strings.HasPrefix(path, "/snap/") {
		return true
	}
	if r, err := filepath.EvalSymlinks(path); err == nil && strings.HasPrefix(r, "/snap/") {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 8192)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	return bytes.HasPrefix(head, []byte("#!")) && bytes.Contains(head, []byte("/snap/bin/"))
}

// versionKey identifies one build of a binary: path plus the file's size and modification time,
// so an in-place browser update invalidates the cached version.
type versionKey struct {
	path  string
	size  int64
	mtime time.Time
}

var versionCache = struct {
	sync.Mutex
	m map[versionKey]string
}{m: map[versionKey]string{}}

// cachedProbe returns `path --version` output, cached by (path, size, mtime).
func cachedProbe(ctx context.Context, path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	key := versionKey{path: path, size: fi.Size(), mtime: fi.ModTime()}
	versionCache.Lock()
	out, ok := versionCache.m[key]
	versionCache.Unlock()
	if ok {
		return out, nil
	}
	out, err = probeVersion(ctx, path)
	if err != nil {
		return "", err
	}
	versionCache.Lock()
	versionCache.m[key] = out
	versionCache.Unlock()
	return out, nil
}

// probeVersion runs `path --version` with a timeout. Chrome prints its version and exits
// without opening a window. On Windows, where it prints nothing, the version is read from the
// file instead (FileVersionOutput) and nothing is run.
func probeVersion(ctx context.Context, path string) (string, error) {
	if runtime.GOOS == "windows" {
		return FileVersionOutput(path)
	}
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	var out limitedBuffer
	out.max = 4096
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second // do not hang on a helper process that keeps stdout open
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("no answer within %s", ProbeTimeout)
		}
		return "", err
	}
	s := out.buf.String()
	if strings.TrimSpace(s) == "" {
		return "", errors.New("empty --version output")
	}
	return s, nil
}

// limitedBuffer keeps the first max bytes written and discards the rest. The buffer is a named
// field, not embedded, so no promoted ReadFrom can bypass the limit.
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// ProbeVersion runs path --version (cached per binary file, like discovery) and returns the
// four-part version, its major and the channel the output names. It is for callers handed a
// binary without a version.
func ProbeVersion(ctx context.Context, path string) (version string, major int, channel Channel, err error) {
	out, err := cachedProbe(ctx, path)
	if err != nil {
		return "", 0, "", err
	}
	v, m, ok := parseVersion(out)
	if !ok {
		return "", 0, "", fmt.Errorf("%s --version printed no version", path)
	}
	return v, m, channelFromVersion(out), nil
}
