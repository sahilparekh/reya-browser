package selfupdate

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// DefaultRepo is the GitHub repository releases come from.
const DefaultRepo = "sahilparekh/reya-browser"

// RepoEnv names another GitHub repository (owner/name) to take releases from, as install.sh's
// variable of the same name does. It is read from the environment of the operator's own shell
// or service only: no tool or API call can set it, and releases still come from github.com over
// HTTPS with their checksums verified.
const RepoEnv = "REYA_BROWSER_REPO"

// Limits on what is downloaded.
const (
	DefaultMaxArchive = 256 << 20 // a release archive
	maxChecksums      = 1 << 20   // checksums.txt
	maxAPI            = 4 << 20   // the GitHub API's release list
)

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// RepoFrom returns the repository named by RepoEnv, or DefaultRepo. A malformed name is an
// error, never a guess.
func RepoFrom(getenv func(string) string) (string, error) {
	r := getenv(RepoEnv)
	if r == "" {
		return DefaultRepo, nil
	}
	if !repoPattern.MatchString(r) || strings.Contains(r, "..") {
		return "", fmt.Errorf("%s: %q is not a GitHub repository name (owner/name)", RepoEnv, r)
	}
	return r, nil
}

// Client finds and downloads releases. Its requests carry a User-Agent naming the program and
// its version, and nothing else that could identify the machine or the user.
type Client struct {
	// Repo is owner/name on GitHub; empty means DefaultRepo.
	Repo string
	// Base is the web origin of releases; empty means https://github.com. API is the API origin;
	// empty means https://api.github.com. Both must be https; only tests change them.
	Base, API string
	// Version is the running version, sent in the User-Agent.
	Version string
	// Transport carries the requests; nil means a transport like http.DefaultTransport's.
	Transport http.RoundTripper
	// MaxArchive caps an archive download; 0 means DefaultMaxArchive.
	MaxArchive int64
	// Timeout bounds one whole request including the body; 0 means 10 minutes.
	Timeout time.Duration
}

func (c *Client) repo() string {
	if c.Repo == "" {
		return DefaultRepo
	}
	return c.Repo
}

func (c *Client) base() string {
	if c.Base == "" {
		return "https://github.com"
	}
	return strings.TrimSuffix(c.Base, "/")
}

func (c *Client) api() string {
	if c.API == "" {
		return "https://api.github.com"
	}
	return strings.TrimSuffix(c.API, "/")
}

// UserAgent is the only identifying header the program sends: its name and version.
func UserAgent(version string) string { return "reya-browser/" + version }

func (c *Client) client(follow bool) *http.Client {
	var tr http.RoundTripper
	switch t := c.Transport.(type) {
	case nil:
		tr = noCompression(http.DefaultTransport.(*http.Transport))
	case *http.Transport:
		tr = noCompression(t)
	default:
		tr = t
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}
	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if !follow {
			return http.ErrUseLastResponse
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing a redirect to %s: not https", req.URL.Redacted())
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	}}
}

// noCompression copies t without its automatic Accept-Encoding header, so a request carries the
// User-Agent and nothing more.
func noCompression(t *http.Transport) *http.Transport {
	t = t.Clone()
	t.DisableCompression = true
	return t
}

// get sends a plain GET with only the User-Agent header set.
func (c *Client) get(ctx context.Context, rawURL string, follow bool) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("refusing %s: releases are fetched over https only", u.Redacted())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent(c.Version))
	return c.client(follow).Do(req)
}

// Latest returns the newest release. On the stable channel that is GitHub's "latest release"
// (never a pre-release), found from where /releases/latest redirects, as install.sh does; on the
// beta channel it is the highest version among the recent releases, pre-releases included.
func (c *Client) Latest(ctx context.Context, channel string) (Version, error) {
	if channel == "beta" {
		return c.latestBeta(ctx)
	}
	res, err := c.get(ctx, c.base()+"/"+c.repo()+"/releases/latest", false)
	if err != nil {
		return Version{}, fmt.Errorf("could not reach GitHub to find the latest release: %w", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	loc := res.Header.Get("Location")
	if res.StatusCode < 300 || res.StatusCode > 399 || loc == "" {
		return Version{}, fmt.Errorf("no published release found for %s (GitHub answered %s)", c.repo(), res.Status)
	}
	u, err := res.Request.URL.Parse(loc)
	if err != nil {
		return Version{}, fmt.Errorf("the latest-release redirect is not a URL: %w", err)
	}
	tag := u.Path[strings.LastIndex(u.Path, "/")+1:]
	v, ok := ParseVersion(tag)
	if !ok || !strings.HasPrefix(tag, "v") || !strings.Contains(u.Path, "/releases/tag/") {
		return Version{}, fmt.Errorf("no published release found for %s", c.repo())
	}
	return v, nil
}

func (c *Client) latestBeta(ctx context.Context) (Version, error) {
	res, err := c.get(ctx, c.api()+"/repos/"+c.repo()+"/releases?per_page=30", true)
	if err != nil {
		return Version{}, fmt.Errorf("could not reach GitHub to list releases: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Version{}, fmt.Errorf("listing the releases of %s: GitHub answered %s", c.repo(), res.Status)
	}
	var list []struct {
		Tag   string `json:"tag_name"`
		Draft bool   `json:"draft"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAPI)).Decode(&list); err != nil {
		return Version{}, fmt.Errorf("listing the releases of %s: %w", c.repo(), err)
	}
	var best Version
	found := false
	for _, r := range list {
		v, ok := ParseVersion(r.Tag)
		if !ok || r.Draft || !strings.HasPrefix(r.Tag, "v") {
			continue
		}
		if !found || v.Compare(best) > 0 {
			best, found = v, true
		}
	}
	if !found {
		return Version{}, fmt.Errorf("no published release found for %s", c.repo())
	}
	return best, nil
}

// ArchiveName is the release archive of a version for a platform: a .zip for Windows, a
// .tar.gz elsewhere.
func ArchiveName(v Version, goos, goarch string) string {
	return "reya-browser_" + v.String() + "_" + goos + "_" + goarch + archiveExt(goos)
}

// Download fetches the archive of version v for this platform and checksums.txt into dir, and
// verifies the archive's SHA-256. It returns the archive's path only when the sum matches.
func (c *Client) Download(ctx context.Context, v Version, dir string) (string, error) {
	return c.download(ctx, v, runtime.GOOS, runtime.GOARCH, dir)
}

func (c *Client) download(ctx context.Context, v Version, goos, goarch, dir string) (string, error) {
	name := ArchiveName(v, goos, goarch)
	base := c.base() + "/" + c.repo() + "/releases/download/" + v.Tag() + "/"
	sums, err := c.fetch(ctx, base+"checksums.txt", maxChecksums)
	if err != nil {
		return "", fmt.Errorf("checksums.txt: %w", err)
	}
	want, err := checksumFor(sums, name)
	if err != nil {
		return "", err
	}
	res, err := c.get(ctx, base+name, true)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: the server answered %s", name, res.Status)
	}
	limit := c.MaxArchive
	if limit <= 0 {
		limit = DefaultMaxArchive
	}
	if res.ContentLength > limit {
		return "", fmt.Errorf("download %s: %d bytes is more than the %d allowed", name, res.ContentLength, limit)
	}
	f, err := os.CreateTemp(dir, "archive-*"+archiveExt(goos))
	if err != nil {
		return "", err
	}
	path := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(path)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(res.Body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return "", fmt.Errorf("download %s: %w", name, diskFull(err))
	case n > limit:
		return "", fmt.Errorf("download %s: more than the %d bytes allowed", name, limit)
	case res.ContentLength >= 0 && n != res.ContentLength:
		return "", fmt.Errorf("download %s: truncated (%d of %d bytes)", name, n, res.ContentLength)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "", fmt.Errorf("checksum mismatch for %s (expected %s, got %s): nothing was changed", name, want, got)
	}
	ok = true
	return path, nil
}

// fetch downloads a small file whole.
func (c *Client) fetch(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	res, err := c.get(ctx, rawURL, true)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server answered %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("more than the %d bytes allowed", limit)
	}
	return b, nil
}

// checksumFor finds the SHA-256 of name in a checksums.txt ("<hex>  <name>" lines, the name
// optionally marked binary with "*"), as install.sh reads it.
func checksumFor(sums []byte, name string) (string, error) {
	found := ""
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 || (f[1] != name && f[1] != "*"+name) {
			continue
		}
		sum := strings.ToLower(f[0])
		if b, err := hex.DecodeString(sum); err != nil || len(b) != sha256.Size {
			return "", fmt.Errorf("checksums.txt has a malformed sum for %s", name)
		}
		if found != "" && found != sum {
			return "", fmt.Errorf("checksums.txt lists %s twice with different sums", name)
		}
		found = sum
	}
	if found == "" {
		return "", fmt.Errorf("%s is not listed in checksums.txt: nothing was changed", name)
	}
	return found, nil
}
