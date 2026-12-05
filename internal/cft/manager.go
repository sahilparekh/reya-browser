package cft

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// Official endpoints.
const (
	// DefaultIndexBaseURL is where Google publishes the JSON index.
	DefaultIndexBaseURL = "https://googlechromelabs.github.io/chrome-for-testing"
	// DefaultDownloadPrefix is the only place official archives are served from.
	DefaultDownloadPrefix = "https://storage.googleapis.com/chrome-for-testing-public/"
	// DefaultUserAgent is deliberately generic: no version, OS or user detail.
	DefaultUserAgent = "reya-browser"
)

// Index documents.
const (
	indexLastKnownGood = "last-known-good-versions-with-downloads.json"
	indexKnownGood     = "known-good-versions-with-downloads.json"
	indexMilestones    = "latest-versions-per-milestone-with-downloads.json"
)

// Limits bound what a download and its archive may cost.
type Limits struct {
	// MaxDownload caps the archive size in bytes (default 1 GiB; official
	// archives are about 200 MB).
	MaxDownload int64
	// MaxEntries caps the number of archive entries (default 20000; official
	// archives have under 1000).
	MaxEntries int
	// MaxTotal caps the sum of uncompressed sizes (default 3 GiB; official
	// archives unpack to about 430 MB).
	MaxTotal int64
	// MaxEntry caps one entry's uncompressed size (default 1 GiB).
	MaxEntry int64
	// MaxIndex caps an index document (default 32 MiB; the largest is ~6 MB).
	MaxIndex int64
}

func (l Limits) withDefaults() Limits {
	if l.MaxDownload <= 0 {
		l.MaxDownload = 1 << 30
	}
	if l.MaxEntries <= 0 {
		l.MaxEntries = 20000
	}
	if l.MaxTotal <= 0 {
		l.MaxTotal = 3 << 30
	}
	if l.MaxEntry <= 0 {
		l.MaxEntry = 1 << 30
	}
	if l.MaxIndex <= 0 {
		l.MaxIndex = 32 << 20
	}
	return l
}

// Pins are the build a release process vetted: one version and the sha256 of
// its archive per platform. With pins, "pinned" installs that version and a
// different digest is refused with CodeChecksumMismatch.
type Pins struct {
	Version string              `json:"version"`
	SHA256  map[Platform]string `json:"sha256"`
}

// Progress reports install progress. Phase is "download", "verify",
// "extract" or "done". Total is -1 when unknown.
type Progress struct {
	Version  string   `json:"version"`
	Platform Platform `json:"platform"`
	Phase    string   `json:"phase"`
	Bytes    int64    `json:"bytes"`
	Total    int64    `json:"total"`
}

// Options configure a Manager.
type Options struct {
	// Dir is the cache root, owned by the caller's configuration (for example
	// <user cache dir>/reya-browser/engines/cft). It is created with mode
	// 0700 when missing and refused when it is a symlink, belongs to another
	// user or is writable by group or others.
	Dir string
	// HTTPClient is used for every request. nil means a client that ignores
	// proxy environment variables. Pass a client configured for a proxy to
	// use one.
	HTTPClient *http.Client
	// IndexBaseURL overrides DefaultIndexBaseURL (tests, mirrors). When it is
	// set, AllowedOrigins must list where archives may come from, unless they
	// are served from the same origin as the index.
	IndexBaseURL string
	// AllowedOrigins overrides the archive URL allowlist. Each entry is a URL
	// prefix (scheme, host and path prefix). Empty means DefaultDownloadPrefix,
	// or the index origin when IndexBaseURL is overridden.
	AllowedOrigins []string
	// UserAgent overrides DefaultUserAgent.
	UserAgent string
	// Platform overrides the host platform (tests).
	Platform Platform
	// NeverDownload forbids all network access: only cached builds (and a
	// previously cached index) are used.
	NeverDownload bool
	// Pins, when set, define what "pinned" means and are verified strictly.
	Pins *Pins
	// Limits bound downloads and archives; zero fields take defaults.
	Limits Limits
	// Progress, when set, receives progress at most every ProgressInterval
	// (default 500 ms), plus the start and end of each phase.
	Progress         func(Progress)
	ProgressInterval time.Duration
	// IndexTTL is how long a fetched index is reused without asking the
	// server (default 1 hour; the server's own cache lifetime is 10 minutes
	// and stable releases change a few times a week). A stale index is
	// revalidated with its ETag.
	IndexTTL time.Duration
	// ProbeTimeout bounds `<browser> --version` (default 5 s, as discovery).
	ProbeTimeout time.Duration
	// SkipLibraryCheck disables the Linux shared-library check.
	SkipLibraryCheck bool
	// Now is the clock (tests).
	Now func() time.Time

	// probe overrides running the browser (tests).
	probe func(ctx context.Context, path string) (string, error)
	// libDirs overrides the library search directories (tests).
	libDirs []string
	// forceLibCheck runs the library check whatever the host OS (tests).
	forceLibCheck bool
}

// Manager installs and manages Chrome for Testing builds in one cache
// directory. It is safe for concurrent use.
type Manager struct {
	opts     Options
	dir      string
	platform Platform
	client   *http.Client
	base     *url.URL
	allowed  []*url.URL
	limits   Limits

	progMu   sync.Mutex
	progLast time.Time
}

// New validates the options and the cache directory.
func New(opts Options) (*Manager, error) {
	if opts.Dir == "" {
		return nil, action.New(action.CodeInvalidArgs, "cft: no cache directory given", "Pass Options.Dir.")
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, unsafeCache(opts.Dir, err.Error())
	}
	if err := ensureSafeDir(dir, true); err != nil {
		return nil, err
	}
	m := &Manager{opts: opts, dir: dir, limits: opts.Limits.withDefaults()}
	m.platform = opts.Platform
	if m.platform == "" {
		if m.platform, err = HostPlatform(); err != nil {
			return nil, err
		}
	} else if !m.platform.valid() {
		return nil, unsupported(&UnsupportedPlatformError{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Platform: m.platform})
	}
	baseStr := opts.IndexBaseURL
	if baseStr == "" {
		baseStr = DefaultIndexBaseURL
	}
	if m.base, err = parseOrigin(baseStr); err != nil {
		return nil, action.New(action.CodeInvalidArgs, "cft: bad index base URL: "+err.Error(), "Use an https URL.")
	}
	allowed := opts.AllowedOrigins
	if len(allowed) == 0 {
		if opts.IndexBaseURL == "" {
			allowed = []string{DefaultDownloadPrefix}
		} else {
			allowed = []string{m.base.Scheme + "://" + m.base.Host + "/"}
		}
	}
	for _, a := range allowed {
		u, err := parseOrigin(a)
		if err != nil {
			return nil, action.New(action.CodeInvalidArgs, "cft: bad allowed origin "+a+": "+err.Error(), "Use an https URL prefix.")
		}
		m.allowed = append(m.allowed, u)
	}
	m.client = opts.HTTPClient
	if m.client == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil // proxies only when the caller passes a client for them
		m.client = &http.Client{Transport: t}
	}
	return m, nil
}

// Dir is the absolute cache directory.
func (m *Manager) Dir() string { return m.dir }

// Platform is the platform this manager installs for.
func (m *Manager) Platform() Platform { return m.platform }

func (m *Manager) now() time.Time {
	if m.opts.Now != nil {
		return m.opts.Now()
	}
	return time.Now()
}

func parseOrigin(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("scheme %q is not http(s)", u.Scheme)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("needs a host and no credentials, query or fragment")
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return nil, errors.New("plain http is only allowed for a loopback host")
	}
	if badPath(u) {
		return nil, errors.New("path has dot segments or encoded separators")
	}
	return u, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// badPath reports a path that could mean something else after decoding or
// normalisation: "." or ".." segments (also percent-encoded), encoded slashes
// or backslashes, backslashes, and NUL.
func badPath(u *url.URL) bool {
	esc := strings.ToLower(u.EscapedPath())
	if strings.Contains(esc, "%2f") || strings.Contains(esc, "%5c") || strings.Contains(esc, "%2e") || strings.Contains(esc, "%00") {
		return true
	}
	if strings.ContainsAny(u.Path, "\\\x00") {
		return true
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// originAllowed reports whether u lies under one of the prefixes: same scheme,
// same host (and port), path under the prefix path.
func originAllowed(u *url.URL, prefixes []*url.URL) bool {
	if u == nil || u.User != nil || u.Opaque != "" || badPath(u) {
		return false
	}
	for _, p := range prefixes {
		if !strings.EqualFold(u.Scheme, p.Scheme) || !strings.EqualFold(u.Host, p.Host) {
			continue
		}
		pp := p.EscapedPath()
		up := u.EscapedPath()
		if pp == "" || pp == "/" || strings.HasPrefix(up, strings.TrimSuffix(pp, "/")+"/") || up == pp {
			return true
		}
	}
	return false
}

func (m *Manager) indexOrigins() []*url.URL { return []*url.URL{m.base} }

// do sends req with the generic headers, follows redirects only to allowed
// origins, and checks that an https answer came over a verified chain.
func (m *Manager) do(req *http.Request, allowed []*url.URL) (*http.Response, error) {
	if !originAllowed(req.URL, allowed) {
		return nil, fmt.Errorf("%s is not an allowed origin", redact(req.URL))
	}
	ua := m.opts.UserAgent
	if ua == "" {
		ua = DefaultUserAgent
	}
	req.Header.Set("User-Agent", ua)
	c := *m.client
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if !originAllowed(r.URL, allowed) {
			return fmt.Errorf("redirect to %s is not an allowed origin", redact(r.URL))
		}
		r.Header.Set("User-Agent", ua)
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	final := resp.Request.URL
	if !originAllowed(final, allowed) {
		resp.Body.Close()
		return nil, fmt.Errorf("answer came from %s, not an allowed origin", redact(final))
	}
	if final.Scheme == "https" && (resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0) {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: TLS certificate chain was not verified", final.Host)
	}
	return resp, nil
}

func redact(u *url.URL) string {
	c := *u
	c.User = nil
	c.RawQuery = ""
	return c.String()
}

func randSuffix() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ensureSafeDir creates dir (0700) when allowed and missing, and refuses a
// symlink, a non-directory, another owner, or group/other write permission.
func ensureSafeDir(dir string, create bool) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return unsafeCache(dir, err.Error())
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return unsafeCache(dir, err.Error())
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		return unsafeCache(dir, "it is a symlink")
	case !fi.IsDir():
		return unsafeCache(dir, "it is not a directory")
	case osperm.TooOpen(dir, fi, 0o022):
		return unsafeCache(dir, osperm.Describe(fi)+" lets other users write to it")
	case ownedByOther(dir, fi):
		return unsafeCache(dir, "it belongs to another user")
	}
	return nil
}

// mkdirPrivate creates a cache subdirectory with mode 0700 and checks it like
// the root.
func mkdirPrivate(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return ensureSafeDir(dir, false)
}

// checkRoot re-checks the cache root before it is trusted: its ownership or
// mode may have changed since New.
func (m *Manager) checkRoot() error { return ensureSafeDir(m.dir, false) }
