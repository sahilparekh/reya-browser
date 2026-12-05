package cft

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// ManifestName is the file written beside a complete build. A build without it
// is incomplete and is never used.
const ManifestName = "manifest.json"

// Manifest records what was installed and how it was verified.
type Manifest struct {
	Version  string   `json:"version"`
	Platform Platform `json:"platform"`
	// Channel is the channel the build was resolved from, if any.
	Channel string `json:"channel,omitempty"`
	URL     string `json:"url"`
	// Size and SHA256 describe the archive as downloaded (sha256 computed by us).
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Pinned is true when SHA256 was checked against Pins.
	Pinned bool `json:"pinned,omitempty"`
	// Executable is the browser executable relative to the build directory.
	Executable string `json:"executable"`
	// VersionOutput is what `--version` printed during verification.
	VersionOutput string    `json:"version_output"`
	InstalledAt   time.Time `json:"installed_at"`
}

// Install is a complete build in the cache.
type Install struct {
	Manifest
	// Dir is the build directory: <cache>/<version>/<platform>.
	Dir string `json:"dir"`
	// Path is the absolute browser executable.
	Path string `json:"path"`
	// Downloaded is true when this call downloaded it (false: already cached).
	Downloaded bool `json:"downloaded"`
}

func (m *Manager) buildDir(version string, p Platform) string {
	return filepath.Join(m.dir, version, string(p))
}

// readInstall loads a build's manifest and checks the executable is there.
func (m *Manager) readInstall(version string, p Platform) (Install, bool) {
	dir := m.buildDir(version, p)
	// The version and build directories must be ours, private and real
	// directories; anything else may have been planted.
	if ensureSafeDir(filepath.Dir(dir), false) != nil || ensureSafeDir(dir, false) != nil {
		return Install{}, false
	}
	mfPath := filepath.Join(dir, ManifestName)
	if fi, err := os.Lstat(mfPath); err != nil || !fi.Mode().IsRegular() || ownedByOther(mfPath, fi) || fi.Size() > 1<<20 {
		return Install{}, false
	}
	b, err := os.ReadFile(mfPath)
	if err != nil {
		return Install{}, false
	}
	var mf Manifest
	if json.Unmarshal(b, &mf) != nil || mf.Version != version || mf.Platform != p || mf.Executable != p.ExecutableRel() {
		return Install{}, false
	}
	exe := p.executable(dir)
	fi, err := os.Lstat(exe)
	if err != nil || !fi.Mode().IsRegular() || !executableFile(exe, fi) || osperm.TooOpen(exe, fi, 0o022) || ownedByOther(exe, fi) {
		return Install{}, false
	}
	return Install{Manifest: mf, Dir: dir, Path: exe}, true
}

// List returns every complete build for this manager's platform, newest
// first. It never touches the network.
func (m *Manager) List() ([]Install, error) {
	if err := m.checkRoot(); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(m.dir)
	if err != nil {
		return nil, err
	}
	var out []Install
	for _, e := range ents {
		if _, ok := parseVersion(e.Name()); !ok || !e.IsDir() {
			continue
		}
		if in, ok := m.readInstall(e.Name(), m.platform); ok {
			out = append(out, in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return compareVersions(out[i].Version, out[j].Version) > 0 })
	return out, nil
}

// Installed returns the cached builds that satisfy spec, best (newest) first,
// without touching the network. A channel matches builds installed from that
// channel; "pinned" matches the pinned version, or the stable channel when no
// pins are configured.
func (m *Manager) Installed(spec string) ([]Install, error) {
	s, err := ParseSpec(spec)
	if err != nil {
		return nil, err
	}
	all, err := m.List()
	if err != nil {
		return nil, err
	}
	var out []Install
	for _, in := range all {
		if m.matches(s, in) {
			out = append(out, in)
		}
	}
	return out, nil
}

func (m *Manager) matches(s Spec, in Install) bool {
	switch s.Kind {
	case SpecPinned:
		if m.opts.Pins != nil {
			return in.Version == m.opts.Pins.Version && in.Pinned
		}
		return in.Channel == "stable"
	case SpecChannel:
		return in.Channel == s.Channel
	case SpecMilestone:
		return majorOf(in.Version) == s.Milestone
	case SpecExact:
		return in.Version == s.Version
	}
	return false
}

// Newest returns the newest complete build of any version, or false.
func (m *Manager) Newest() (Install, bool) {
	all, err := m.List()
	if err != nil || len(all) == 0 {
		return Install{}, false
	}
	return all[0], true
}

// Install returns a complete build satisfying spec, downloading, verifying
// and unpacking it when it is not cached. With NeverDownload, or when the
// index cannot be reached, a cached build that satisfies spec is returned
// instead. Progress goes to Options.Progress.
func (m *Manager) Install(ctx context.Context, spec string) (Install, error) {
	s, err := ParseSpec(spec)
	if err != nil {
		return Install{}, err
	}
	if err := m.checkRoot(); err != nil {
		return Install{}, err
	}
	if s.Kind == SpecExact || (s.Kind == SpecPinned && m.opts.Pins != nil) {
		if in, ok := m.cachedMatch(s); ok {
			return in, nil // an exact version needs no index lookup
		}
	}
	rel, rerr := m.resolve(ctx, s)
	if rerr != nil {
		if in, ok := m.cachedMatch(s); ok && action.CodeOf(rerr) != CodePlatformUnsupported {
			return in, nil
		}
		if m.opts.NeverDownload && action.CodeOf(rerr) == CodeDownloadDisabled {
			return Install{}, action.Wrap(ErrDownloadDisabled, CodeDownloadDisabled,
				fmt.Sprintf("no cached Chrome for Testing matches %q and downloading is off", s.String()),
				"Install Google Chrome, set REYA_BROWSER_CHROME_PATH to a Chrome or Chromium binary, or run `reya-browser browser install` to download Chrome for Testing.")
		}
		return Install{}, rerr
	}
	return m.InstallRelease(ctx, rel)
}

func (m *Manager) cachedMatch(s Spec) (Install, bool) {
	ins, err := m.Installed(s.String())
	if err != nil || len(ins) == 0 {
		return Install{}, false
	}
	return ins[0], true
}

// InstallRelease installs a resolved release (see Resolve).
func (m *Manager) InstallRelease(ctx context.Context, r Release) (Install, error) {
	if _, ok := parseVersion(r.Version); !ok || r.Platform != m.platform {
		return Install{}, action.New(action.CodeInvalidArgs, "cft: release is not for this platform or has a bad version", "Use Resolve.")
	}
	if err := m.checkRoot(); err != nil {
		return Install{}, err
	}
	if in, ok := m.readInstall(r.Version, r.Platform); ok && (r.SHA256 == "" || strings.EqualFold(in.SHA256, r.SHA256)) {
		return in, nil
	}
	if m.opts.NeverDownload {
		if _, metaOK := readMeta(m.metaPath(r)); !metaOK {
			return Install{}, downloadDisabled(r.Version)
		}
	}
	unlock, err := m.lock(ctx, r.Version, r.Platform)
	if err != nil {
		return Install{}, err
	}
	defer unlock()
	// Another process may have finished while we waited.
	if in, ok := m.readInstall(r.Version, r.Platform); ok && (r.SHA256 == "" || strings.EqualFold(in.SHA256, r.SHA256)) {
		return in, nil
	}
	got, err := m.fetch(ctx, r)
	if err != nil {
		return Install{}, err
	}
	in, err := m.unpack(ctx, r, got)
	if err != nil {
		// Whatever went wrong after a complete download (refused archive,
		// missing executable, wrong version, the file system refusing a
		// name) will happen again with the same bytes, so drop them and let
		// the retry download afresh. Two exceptions keep the archive:
		// missing system libraries (the archive is fine; the host is not)
		// and an interrupted install.
		if action.CodeOf(err) != CodeLibrariesMissing && ctx.Err() == nil {
			part, meta := m.downloadPaths(r)
			os.Remove(part)
			os.Remove(meta)
		}
		return Install{}, err
	}
	part, meta := m.downloadPaths(r)
	os.Remove(part)
	os.Remove(meta)
	in.Downloaded = true
	m.report(r, "done", got.size, got.size, true)
	return in, nil
}

func (m *Manager) metaPath(r Release) string {
	_, meta := m.downloadPaths(r)
	return meta
}

// unpack extracts into a private staging directory, verifies the browser,
// writes the manifest and renames the staging directory into place.
func (m *Manager) unpack(ctx context.Context, r Release, got fetched) (Install, error) {
	vdir := filepath.Join(m.dir, r.Version)
	if err := mkdirPrivate(vdir); err != nil {
		return Install{}, err
	}
	m.removeStale(vdir, r.Platform)
	staging, err := os.MkdirTemp(vdir, ".staging-"+string(r.Platform)+"-")
	if err != nil {
		return Install{}, err
	}
	committed := false
	defer func() {
		if !committed {
			os.RemoveAll(staging)
		}
	}()
	if err := m.extract(ctx, r, got.path, staging); err != nil {
		if ctx.Err() != nil {
			return Install{}, downloadFailed(ctx.Err(), "install of Chrome for Testing %s interrupted", r.Version)
		}
		var ae *archiveError
		if errors.As(err, &ae) {
			return Install{}, installInvalid(err, "Chrome for Testing %s was refused", r.Version)
		}
		return Install{}, installInvalid(err, "unpacking Chrome for Testing %s failed", r.Version)
	}
	exe := r.Platform.executable(staging)
	fi, err := os.Lstat(exe)
	if err != nil || !fi.Mode().IsRegular() || !executableFile(exe, fi) {
		return Install{}, installInvalid(err, "the archive has no executable %s", r.Platform.ExecutableRel())
	}
	if !m.opts.SkipLibraryCheck && (r.Platform == hostLinuxPlatform() || m.opts.forceLibCheck) {
		lctx, cancel := context.WithTimeout(ctx, libScanTimeout)
		missing, err := MissingLibrariesContext(lctx, exe, m.opts.libDirs...)
		cancel()
		if err == nil && len(missing) > 0 {
			// The archive stays in downloads/ so a retry after installing the
			// libraries does not download it again.
			return Install{}, missingLibraries(&MissingLibrariesError{Binary: r.Platform.ExecutableRel(), Libraries: missing})
		}
	}
	out, err := m.probeVersionIn(ctx, exe, staging)
	if err != nil {
		if ctx.Err() != nil {
			return Install{}, downloadFailed(ctx.Err(), "install of Chrome for Testing %s interrupted", r.Version)
		}
		return Install{}, installInvalid(err, "Chrome for Testing %s did not answer --version", r.Version)
	}
	if v := versionRE.FindString(out); v != r.Version {
		return Install{}, installInvalid(nil, "the unpacked browser reports %q, expected %s", strings.TrimSpace(out), r.Version)
	}
	mf := Manifest{Version: r.Version, Platform: r.Platform, Channel: r.Channel, URL: r.URL, Size: got.size, SHA256: got.sha256,
		Pinned: r.SHA256 != "", Executable: r.Platform.ExecutableRel(), VersionOutput: strings.TrimSpace(out), InstalledAt: m.now().UTC()}
	b, _ := json.MarshalIndent(mf, "", "  ")
	if err := writeFileAtomic(filepath.Join(staging, ManifestName), b); err != nil {
		return Install{}, err
	}
	if err := os.Chmod(staging, 0o700); err != nil {
		return Install{}, err
	}
	final := m.buildDir(r.Version, r.Platform)
	if _, err := os.Lstat(final); err == nil {
		// An incomplete or superseded build: move it aside, then delete it.
		trash := filepath.Join(vdir, ".trash-"+randSuffix())
		if err := os.Rename(final, trash); err != nil {
			return Install{}, err
		}
		defer os.RemoveAll(trash)
	}
	if err := os.Rename(staging, final); err != nil {
		return Install{}, err
	}
	committed = true
	return Install{Manifest: mf, Dir: final, Path: r.Platform.executable(final)}, nil
}

func hostLinuxPlatform() Platform {
	if runtime.GOOS != "linux" {
		return ""
	}
	p, _ := HostPlatform()
	return p
}

// removeStale deletes staging and trash directories left by a crashed
// install. The caller holds the lock for this version and platform.
func (m *Manager) removeStale(vdir string, p Platform) {
	ents, _ := os.ReadDir(vdir)
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".staging-"+string(p)+"-") || strings.HasPrefix(n, ".trash-") {
			os.RemoveAll(filepath.Join(vdir, n))
		}
	}
}

var versionRE = regexp.MustCompile(`\b\d+\.\d+\.\d+\.\d+\b`)

// libScanTimeout bounds the shared-library scan.
const libScanTimeout = 10 * time.Second

func (m *Manager) probeVersion(ctx context.Context, exe string) (string, error) {
	return m.probeVersionIn(ctx, exe, filepath.Dir(exe))
}

// probeEnv is the whole environment the probed browser gets: nothing from
// ours (no proxies, tokens or library paths).
var probeEnv = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}

// probeVersionIn runs `exe --version` in dir with a minimal environment. On
// timeout the whole process group is killed, so helpers it started do not
// outlive it.
func (m *Manager) probeVersionIn(ctx context.Context, exe, dir string) (string, error) {
	if m.opts.probe != nil {
		return m.opts.probe(ctx, exe)
	}
	if runtime.GOOS == "windows" {
		// chrome.exe --version prints nothing on Windows: read the file's version instead.
		return browser.FileVersionOutput(exe)
	}
	timeout := m.opts.ProbeTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	cmd.Dir = dir
	cmd.Env = probeEnv
	var out capped
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second
	ownProcessGroup(cmd)
	err := cmd.Run()
	killProcessGroup(cmd)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("no answer within %s", timeout)
		}
		return "", err
	}
	return string(out.b), nil
}

type capped struct{ b []byte }

func (c *capped) Write(p []byte) (int, error) {
	if room := 4096 - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// Prune removes complete builds for this platform beyond the newest keep,
// never touching versions listed in protect (the pinned version, versions
// live sessions use) or builds whose install lock is held. It also removes
// leftover partial downloads of versions that are not being installed. It
// returns the versions removed.
func (m *Manager) Prune(keep int, protect ...string) ([]string, error) {
	removed, _, err := m.PruneInUse(keep, protect...)
	return removed, err
}

// PruneInUse is Prune that also returns the builds it left because a
// running browser uses them (see Hold).
func (m *Manager) PruneInUse(keep int, protect ...string) (removed, inUse []string, err error) {
	all, err := m.List() // List re-checks the cache root
	if err != nil {
		return nil, nil, err
	}
	keepSet := map[string]bool{}
	for _, v := range protect {
		keepSet[v] = true
	}
	if m.opts.Pins != nil {
		keepSet[m.opts.Pins.Version] = true
	}
	kept := 0
	for _, in := range all {
		if kept < keep || keepSet[in.Version] {
			if !keepSet[in.Version] {
				kept++
			}
			continue
		}
		unlock, ok := m.tryLock(in.Version, m.platform)
		if !ok {
			continue
		}
		unuse, ok := tryRemoveLock(in.Dir)
		if !ok {
			unlock()
			inUse = append(inUse, in.Version)
			continue
		}
		vdir := filepath.Join(m.dir, in.Version)
		trash := filepath.Join(vdir, ".trash-"+randSuffix())
		err := os.Rename(in.Dir, trash)
		unuse()
		if err == nil {
			os.RemoveAll(trash)
			removed = append(removed, in.Version)
			os.Remove(vdir) // only succeeds when no other platform is there
		} else if runtime.GOOS == "windows" {
			// Windows keeps no lock on a build directory (see tryFileLock); a running browser's
			// open files make the rename fail instead.
			inUse = append(inUse, in.Version)
		}
		unlock()
	}
	m.pruneDownloads()
	return removed, inUse, nil
}

func (m *Manager) pruneDownloads() {
	dir := filepath.Join(m.dir, "downloads")
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".zip.part.json")
		if !ok {
			continue
		}
		v, p, ok := strings.Cut(name, "-")
		if !ok {
			continue
		}
		if _, ok := parseVersion(v); !ok || !Platform(p).valid() {
			continue
		}
		unlock, ok := m.tryLock(v, Platform(p))
		if !ok {
			continue
		}
		os.Remove(filepath.Join(dir, name+".zip.part"))
		os.Remove(filepath.Join(dir, e.Name()))
		unlock()
	}
}

// In-process install locks, keyed by lock file path, shared by every Manager
// so two managers on one cache in one process also take turns.
var procLocks = struct {
	sync.Mutex
	m map[string]chan struct{}
}{m: map[string]chan struct{}{}}

func procLock(key string) chan struct{} {
	procLocks.Lock()
	defer procLocks.Unlock()
	ch, ok := procLocks.m[key]
	if !ok {
		ch = make(chan struct{}, 1)
		procLocks.m[key] = ch
	}
	return ch
}

// lockPoll is how often a waiting install retries the file lock.
var lockPoll = 100 * time.Millisecond

func (m *Manager) lockPath(version string, p Platform) (string, error) {
	dir := filepath.Join(m.dir, "locks")
	if err := mkdirPrivate(dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, version+"-"+string(p)+".lock"), nil
}

// lock takes the in-process and the cross-process lock for one build,
// waiting until ctx is done.
func (m *Manager) lock(ctx context.Context, version string, p Platform) (func(), error) {
	path, err := m.lockPath(version, p)
	if err != nil {
		return nil, err
	}
	ch := procLock(path)
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return nil, downloadFailed(ctx.Err(), "waiting for another install of Chrome for Testing %s", version)
	}
	f, err := openNoFollow(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		<-ch
		return nil, err
	}
	for {
		ok, err := tryFileLock(f)
		if err != nil {
			f.Close()
			<-ch
			return nil, err
		}
		if ok {
			return func() { unlockFile(f); f.Close(); <-ch }, nil
		}
		select {
		case <-time.After(lockPoll):
		case <-ctx.Done():
			f.Close()
			<-ch
			return nil, downloadFailed(ctx.Err(), "another process is installing Chrome for Testing %s", version)
		}
	}
}

// tryLock is lock without waiting.
func (m *Manager) tryLock(version string, p Platform) (func(), bool) {
	path, err := m.lockPath(version, p)
	if err != nil {
		return nil, false
	}
	ch := procLock(path)
	select {
	case ch <- struct{}{}:
	default:
		return nil, false
	}
	f, err := openNoFollow(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		<-ch
		return nil, false
	}
	if ok, err := tryFileLock(f); !ok || err != nil {
		f.Close()
		<-ch
		return nil, false
	}
	return func() { unlockFile(f); f.Close(); <-ch }, true
}
