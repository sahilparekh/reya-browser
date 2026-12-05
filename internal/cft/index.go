package cft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// SpecKind says how a version request is resolved.
type SpecKind string

// Spec kinds.
const (
	SpecPinned    SpecKind = "pinned"    // Options.Pins (stable channel when no pins are configured)
	SpecChannel   SpecKind = "channel"   // newest build of a channel
	SpecMilestone SpecKind = "milestone" // newest build of a major version
	SpecExact     SpecKind = "exact"     // one four-part version
)

// Spec is a parsed version request.
type Spec struct {
	Kind      SpecKind `json:"kind"`
	Channel   string   `json:"channel,omitempty"` // stable, beta, dev, canary
	Milestone int      `json:"milestone,omitempty"`
	Version   string   `json:"version,omitempty"`
}

func (s Spec) String() string {
	switch s.Kind {
	case SpecChannel:
		return s.Channel
	case SpecMilestone:
		return strconv.Itoa(s.Milestone)
	case SpecExact:
		return s.Version
	}
	return "pinned"
}

var channelNames = map[string]string{"stable": "Stable", "beta": "Beta", "dev": "Dev", "canary": "Canary"}

// ParseSpec parses a version request: "" or "pinned"; a channel ("stable",
// "beta", "dev", "canary", optionally prefixed "latest-"); a major version
// ("158"); or an exact version ("158.0.8127.107").
func ParseSpec(s string) (Spec, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	switch {
	case t == "" || t == "pinned":
		return Spec{Kind: SpecPinned}, nil
	case channelNames[strings.TrimPrefix(t, "latest-")] != "":
		return Spec{Kind: SpecChannel, Channel: strings.TrimPrefix(t, "latest-")}, nil
	}
	if n, err := strconv.Atoi(t); err == nil && n > 0 && n < 100000 && strconv.Itoa(n) == t {
		return Spec{Kind: SpecMilestone, Milestone: n}, nil
	}
	if _, ok := parseVersion(t); ok {
		return Spec{Kind: SpecExact, Version: t}, nil
	}
	return Spec{}, action.New(action.CodeInvalidArgs,
		fmt.Sprintf("browser version %q is not understood", s),
		`Use "pinned", "stable", "beta", "dev", "canary", a major version such as "158", or an exact version such as "158.0.8127.107".`)
}

// Release is one resolved build for this manager's platform.
type Release struct {
	Version  string   `json:"version"`
	Revision string   `json:"revision,omitempty"`
	Major    int      `json:"major"`
	Platform Platform `json:"platform"`
	URL      string   `json:"url"`
	// Channel is set when the release was resolved from a channel.
	Channel string `json:"channel,omitempty"`
	// SHA256 is the pinned digest the archive must match, or empty.
	SHA256 string `json:"sha256,omitempty"`
}

type download struct {
	Platform Platform `json:"platform"`
	URL      string   `json:"url"`
}

type indexRelease struct {
	Version   string                `json:"version"`
	Revision  string                `json:"revision"`
	Downloads map[string][]download `json:"downloads"`
}

// Resolve turns a version request into a Release using the published index
// (or a cached copy of it; see Options.IndexTTL and NeverDownload).
func (m *Manager) Resolve(ctx context.Context, spec string) (Release, error) {
	s, err := ParseSpec(spec)
	if err != nil {
		return Release{}, err
	}
	return m.resolve(ctx, s)
}

func (m *Manager) resolve(ctx context.Context, s Spec) (Release, error) {
	var sha string
	if s.Kind == SpecPinned {
		if m.opts.Pins == nil {
			s = Spec{Kind: SpecChannel, Channel: "stable"}
		} else {
			sha = strings.ToLower(m.opts.Pins.SHA256[m.platform])
			if sha == "" {
				return Release{}, action.New(CodeChecksumMismatch,
					fmt.Sprintf("the pinned Chrome for Testing %s has no checksum for %s", m.opts.Pins.Version, m.platform),
					`Ask for "stable" or an exact version instead of "pinned".`)
			}
			s = Spec{Kind: SpecExact, Version: m.opts.Pins.Version}
		}
	}
	var rel indexRelease
	var channel string
	switch s.Kind {
	case SpecChannel:
		var doc struct {
			Channels map[string]indexRelease `json:"channels"`
		}
		if err := m.loadIndex(ctx, indexLastKnownGood, &doc); err != nil {
			return Release{}, err
		}
		r, ok := doc.Channels[channelNames[s.Channel]]
		if !ok {
			return Release{}, unknownVersion(s)
		}
		rel, channel = r, s.Channel
	case SpecMilestone:
		var doc struct {
			Milestones map[string]indexRelease `json:"milestones"`
		}
		if err := m.loadIndex(ctx, indexMilestones, &doc); err != nil {
			return Release{}, err
		}
		r, ok := doc.Milestones[strconv.Itoa(s.Milestone)]
		if !ok {
			return Release{}, unknownVersion(s)
		}
		rel = r
	case SpecExact:
		var doc struct {
			Versions []indexRelease `json:"versions"`
		}
		if err := m.loadIndex(ctx, indexKnownGood, &doc); err != nil {
			return Release{}, err
		}
		found := false
		for _, r := range doc.Versions {
			if r.Version == s.Version {
				rel, found = r, true
				break
			}
		}
		if !found {
			return Release{}, unknownVersion(s)
		}
	}
	return m.release(rel, channel, sha)
}

func unknownVersion(s Spec) error {
	return action.New(CodeVersionUnknown,
		fmt.Sprintf("Chrome for Testing has no build for %q", s.String()),
		`Ask for "stable", or a version listed at https://googlechromelabs.github.io/chrome-for-testing/.`)
}

// release validates an index entry: the version must be a plain four-part
// number (it becomes a directory name) and the URL an allowed origin.
func (m *Manager) release(r indexRelease, channel, sha string) (Release, error) {
	if _, ok := parseVersion(r.Version); !ok {
		return Release{}, downloadFailed(nil, "the index lists a malformed version %q", r.Version)
	}
	var raw string
	for _, d := range r.Downloads["chrome"] {
		if d.Platform == m.platform {
			raw = d.URL
			break
		}
	}
	if raw == "" {
		return Release{}, unsupported(&UnsupportedPlatformError{Platform: m.platform, Version: r.Version})
	}
	u, err := url.Parse(raw)
	if err != nil || !originAllowed(u, m.allowed) {
		return Release{}, downloadFailed(nil, "the index points Chrome for Testing %s at %q, which is not an allowed download origin", r.Version, raw)
	}
	return Release{Version: r.Version, Revision: r.Revision, Major: majorOf(r.Version), Platform: m.platform,
		URL: u.String(), Channel: channel, SHA256: sha}, nil
}

// cachedIndex is an index document kept on disk with its validator.
type cachedIndex struct {
	URL       string          `json:"url"`
	ETag      string          `json:"etag,omitempty"`
	FetchedAt time.Time       `json:"fetched_at"`
	Body      json.RawMessage `json:"body"`
}

func (m *Manager) indexPath(name string) string { return filepath.Join(m.dir, "index", name) }

func (m *Manager) readCachedIndex(name string) (*cachedIndex, bool) {
	b, err := os.ReadFile(m.indexPath(name))
	if err != nil {
		return nil, false
	}
	var c cachedIndex
	if json.Unmarshal(b, &c) != nil || len(c.Body) == 0 {
		return nil, false
	}
	return &c, true
}

func (m *Manager) loadIndex(ctx context.Context, name string, into any) error {
	body, err := m.fetchIndex(ctx, name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return downloadFailed(err, "the Chrome for Testing index %s is malformed", name)
	}
	return nil
}

func (m *Manager) fetchIndex(ctx context.Context, name string) ([]byte, error) {
	u := m.base.JoinPath(name)
	cached, have := m.readCachedIndex(name)
	if have && cached.URL != u.String() {
		have = false
	}
	ttl := m.opts.IndexTTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	if have && (m.opts.NeverDownload || m.now().Sub(cached.FetchedAt) < ttl) {
		return cached.Body, nil
	}
	if m.opts.NeverDownload {
		return nil, action.Wrap(ErrDownloadDisabled, CodeDownloadDisabled,
			"downloading is off and no Chrome for Testing index is cached",
			"Ask for an exact version that is already installed, or allow downloads.")
	}
	body, etag, err := m.getIndex(ctx, u, cached)
	if err != nil {
		if have {
			return cached.Body, nil // stale but usable; the network is down or the server misbehaved
		}
		return nil, err
	}
	m.saveIndex(name, &cachedIndex{URL: u.String(), ETag: etag, FetchedAt: m.now(), Body: body})
	return body, nil
}

func (m *Manager) getIndex(ctx context.Context, u *url.URL, cached *cachedIndex) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", downloadFailed(err, "bad index URL")
	}
	if cached != nil && cached.ETag != "" {
		req.Header.Set("If-None-Match", cached.ETag)
	}
	resp, err := m.do(req, m.indexOrigins())
	if err != nil {
		return nil, "", downloadFailed(err, "could not fetch the Chrome for Testing index")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified && cached != nil:
		return cached.Body, cached.ETag, nil
	case resp.StatusCode != http.StatusOK:
		return nil, "", downloadFailed(nil, "the Chrome for Testing index answered HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, m.limits.MaxIndex+1))
	if err != nil {
		return nil, "", downloadFailed(err, "reading the Chrome for Testing index")
	}
	if int64(len(b)) > m.limits.MaxIndex {
		return nil, "", downloadFailed(nil, "the Chrome for Testing index is larger than %d bytes", m.limits.MaxIndex)
	}
	if !json.Valid(b) {
		return nil, "", downloadFailed(nil, "the Chrome for Testing index is not valid JSON")
	}
	return bytes.Clone(b), resp.Header.Get("ETag"), nil
}

func (m *Manager) saveIndex(name string, c *cachedIndex) {
	dir := filepath.Join(m.dir, "index")
	if mkdirPrivate(dir) != nil {
		return
	}
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	_ = writeFileAtomic(m.indexPath(name), b)
}

// writeFileAtomic writes b to a temporary file beside path and renames it.
func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp-" + randSuffix()
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
