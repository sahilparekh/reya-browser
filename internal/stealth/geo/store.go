package geo

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Files in the cache directory.
const (
	dataName   = "dbip-country-lite.csv.gz" // as fetched; gzip or plain CSV
	metaName   = "dbip-country-lite.json"
	lockName   = ".lock"
	tempPrefix = ".fetch-"
)

// meta records where the stored copy came from.
type meta struct {
	URL          string    `json:"url"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	Release      string    `json:"release"`
	FetchedAt    time.Time `json:"fetched_at"`
	CheckedAt    time.Time `json:"checked_at"`
	SHA256       string    `json:"sha256"`
	Size         int64     `json:"size"`
	Rows         int       `json:"rows"`
}

func (p *Provider) dataPath() string { return filepath.Join(p.opts.Dir, dataName) }
func (p *Provider) metaPath() string { return filepath.Join(p.opts.Dir, metaName) }

// source is a parsed Options.URL.
type source struct {
	raw      string
	local    string // path, for file sources
	template bool
}

func parseSource(raw string) (source, error) {
	if filepath.IsAbs(raw) {
		return source{raw: raw, local: raw}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return source{}, errors.New("geo: the database URL does not parse")
	}
	switch u.Scheme {
	case "file":
		if u.Path == "" || (u.Host != "" && u.Host != "localhost") {
			return source{}, errors.New("geo: a file database URL must be file:///absolute/path")
		}
		p := u.Path
		if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:] // file:///C:/dir/file names C:/dir/file
		}
		if !filepath.IsAbs(filepath.FromSlash(p)) {
			return source{}, errors.New("geo: a file database URL must be file:///absolute/path")
		}
		return source{raw: raw, local: filepath.FromSlash(p)}, nil
	case "http", "https":
		if u.Host == "" {
			return source{}, fmt.Errorf("geo: database URL %s has no host", redact(raw))
		}
		if u.User != nil {
			return source{}, errors.New("geo: database URL must not contain credentials")
		}
		return source{raw: raw, template: strings.Contains(raw, "{YYYY}") || strings.Contains(raw, "{MM}")}, nil
	}
	return source{}, errors.New("geo: the database URL must be http, https, file or an absolute path")
}

// candidates are the URLs to try, newest first, with the release each
// implies ("" when unknown).
func (s source) candidates(now time.Time) [][2]string {
	if !s.template {
		return [][2]string{{s.raw, ""}}
	}
	now = now.UTC()
	cur := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	prev := cur.AddDate(0, -1, 0)
	out := [][2]string{}
	for _, t := range []time.Time{cur, prev} {
		y, m := strconv.Itoa(t.Year()), fmt.Sprintf("%02d", int(t.Month()))
		u := strings.ReplaceAll(strings.ReplaceAll(s.raw, "{YYYY}", y), "{MM}", m)
		out = append(out, [2]string{u, y + "-" + m})
	}
	return out
}

var releaseInName = regexp.MustCompile(`(20\d\d)-(0[1-9]|1[0-2])`)

// releaseOf guesses a release from a URL or file name, then from a
// modification time.
func releaseOf(name string, mod time.Time) string {
	if m := releaseInName.FindAllStringSubmatch(filepath.Base(name), -1); len(m) > 0 {
		last := m[len(m)-1]
		return last[1] + "-" + last[2]
	}
	return mod.UTC().Format("2006-01")
}

func parseChecksum(s string) (func() hash.Hash, []byte, error) {
	algo, hexSum, ok := strings.Cut(s, ":")
	sum, err := hex.DecodeString(hexSum)
	var h func() hash.Hash
	switch strings.ToLower(algo) {
	case "sha256":
		h = sha256.New
	case "sha1":
		h = sha1.New
	case "md5":
		h = md5.New
	}
	if !ok || err != nil || h == nil || len(sum) != h().Size() {
		return nil, nil, fmt.Errorf("geo: checksum %q: use sha256:<hex>, sha1:<hex> or md5:<hex>", s)
	}
	return h, sum, nil
}

// update runs in the shared fetch goroutine with the directory locked.
func (p *Provider) update(ctx context.Context, force bool) error {
	if err := ensureDir(p.opts.Dir); err != nil {
		return unavailable("cannot create the IP database directory: "+err.Error(), err)
	}
	unlock, err := lockDir(ctx, filepath.Join(p.opts.Dir, lockName))
	if err != nil {
		return unavailable("cannot lock the IP database directory: "+err.Error(), err)
	}
	defer unlock()
	p.removeTemps()

	m, _ := p.readMeta()
	p.mu.Lock()
	have := p.diskSum
	p.mu.Unlock()
	if have == "" || m.SHA256 != have || (force && p.opts.Mode == ModeNever) {
		// Read the copy on disk: the first time, or because another process
		// replaced it.
		db, sum, size, err := p.loadFile()
		switch {
		case err == nil:
			if m.SHA256 != sum || m.Size != size {
				// The metadata does not describe this file (a crash between
				// the two renames, or a hand-placed file): keep the data but
				// do not trust the validators.
				fi, _ := os.Stat(p.dataPath())
				var mod time.Time
				if fi != nil {
					mod = fi.ModTime()
				}
				m = meta{Release: releaseOf(m.URL, mod), FetchedAt: mod, CheckedAt: mod, SHA256: sum, Size: size, Rows: db.Rows()}
			}
			p.mu.Lock()
			p.db, p.meta, p.diskSum = db, m, sum
			p.mu.Unlock()
		case errors.Is(err, fs.ErrNotExist):
		default:
			if p.opts.Mode == ModeNever {
				return unavailable("the IP database file is unusable: "+err.Error(), err)
			}
			// Corrupt: drop it and fetch a fresh copy.
			_ = os.Remove(p.dataPath())
			_ = os.Remove(p.metaPath())
			p.mu.Lock()
			p.db, p.meta, p.diskSum = nil, meta{}, ""
			p.mu.Unlock()
			m = meta{}
		}
	}
	p.mu.Lock()
	db := p.db
	p.mu.Unlock()

	src, _ := parseSource(p.opts.URL)
	if p.opts.Mode == ModeNever && src.local == "" {
		if db == nil {
			return unavailable(fmt.Sprintf("no IP database at %s and downloads are turned off", p.dataPath()), nil)
		}
		return nil
	}
	if db != nil && !force && !p.stale(m) {
		return nil // fresh, perhaps fetched by another process meanwhile
	}
	err = p.fetch(ctx, src, m, db != nil)
	if err != nil && !errors.Is(err, ErrUnavailable) {
		err = unavailable("fetching the IP database failed: "+err.Error(), err)
	}
	return err
}

var errNotPublished = errors.New("not published")

func (p *Provider) fetch(ctx context.Context, src source, m meta, haveCopy bool) error {
	if src.local != "" {
		return p.fetchLocal(ctx, src.local, m, haveCopy)
	}
	var firstErr error
	for _, c := range src.candidates(p.opts.Now()) {
		err := p.fetchHTTP(ctx, c[0], c[1], m, haveCopy)
		if errors.Is(err, errNotPublished) && src.template {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		return err
	}
	return firstErr
}

func (p *Provider) fetchHTTP(ctx context.Context, u, release string, m meta, haveCopy bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return cleanURLError(u, err)
	}
	req.Header.Set("User-Agent", p.opts.UserAgent)
	// The file is already compressed; ask for it as is so no transport
	// decodes it on the way.
	req.Header.Set("Accept-Encoding", "identity")
	conditional := haveCopy && m.URL == u
	if conditional {
		if m.ETag != "" {
			req.Header.Set("If-None-Match", m.ETag)
		}
		if m.LastModified != "" {
			req.Header.Set("If-Modified-Since", m.LastModified)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return cleanURLError(u, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified && conditional:
		return p.touch(m)
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusGone:
		// DB-IP answers 404 for a month not yet published; some mirrors
		// and CDNs answer 403 or 410.
		return fmt.Errorf("%s: %w (%d)", redact(u), errNotPublished, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("%s answered %s", redact(u), resp.Status)
	}
	if resp.ContentLength > p.opts.MaxDownloadBytes {
		return fmt.Errorf("%s is %d bytes, over the %d byte limit", redact(u), resp.ContentLength, p.opts.MaxDownloadBytes)
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" && ce != "identity" && !resp.Uncompressed {
		return fmt.Errorf("%s: unexpected content encoding %q", redact(u), ce)
	}
	if release == "" {
		lm, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
		if lm.IsZero() {
			lm = p.opts.Now()
		}
		release = releaseOf(req.URL.Path, lm)
	}
	return p.install(resp.Body, meta{
		URL: u, ETag: validator(resp.Header.Get("ETag")), LastModified: validator(resp.Header.Get("Last-Modified")), Release: release,
	})
}

func (p *Provider) fetchLocal(ctx context.Context, path string, m meta, haveCopy bool) error {
	f, fi, err := openRegular(path)
	if err != nil {
		return err
	}
	defer f.Close()
	stamp := fi.ModTime().UTC().Format(http.TimeFormat) + " " + strconv.FormatInt(fi.Size(), 10)
	if haveCopy && m.URL == p.opts.URL && m.LastModified == stamp {
		return p.touch(m)
	}
	if fi.Size() > p.opts.MaxDownloadBytes {
		return fmt.Errorf("%s is %d bytes, over the %d byte limit", path, fi.Size(), p.opts.MaxDownloadBytes)
	}
	return p.install(ctxReader{ctx, f}, meta{URL: p.opts.URL, LastModified: stamp, Release: releaseOf(path, fi.ModTime())})
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

// touch records that the source confirmed the copy (304).
func (p *Provider) touch(m meta) error {
	m.CheckedAt = p.opts.Now().UTC()
	if err := p.writeMeta(m); err != nil {
		return err
	}
	p.mu.Lock()
	p.meta = m
	p.mu.Unlock()
	return nil
}

// install streams r into a temporary file while validating it, then renames
// it over the stored copy. A truncated, oversized or invalid download leaves
// the stored copy untouched.
func (p *Provider) install(r io.Reader, m meta) (err error) {
	tmp, err := os.CreateTemp(p.opts.Dir, tempPrefix+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return err
	}
	h := sha256.New()
	lr := &capReader{r: r, n: p.opts.MaxDownloadBytes, err: fmt.Errorf("download exceeds %d bytes", p.opts.MaxDownloadBytes)}
	tee := io.TeeReader(lr, io.MultiWriter(tmp, h))
	db, err := p.parse(tee)
	if err != nil {
		return err
	}
	// Anything after the data (gzip padding) still has to be stored as received.
	if _, err = io.Copy(io.Discard, tee); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	now := p.opts.Now().UTC()
	m.FetchedAt, m.CheckedAt = now, now
	m.SHA256 = hex.EncodeToString(h.Sum(nil))
	m.Size = lr.read
	m.Rows = db.Rows()
	if err = os.Rename(tmp.Name(), p.dataPath()); err != nil {
		return err
	}
	syncDir(p.opts.Dir)
	if err := p.writeMeta(m); err != nil {
		// The data is in place; without metadata the next run rereads it and
		// fetches unconditionally.
		p.mu.Lock()
		p.db, p.meta, p.diskSum = db, m, m.SHA256
		p.mu.Unlock()
		return err
	}
	p.mu.Lock()
	p.db, p.meta, p.diskSum = db, m, m.SHA256
	p.mu.Unlock()
	return nil
}

// parse decompresses (when gzip) and parses a database stream within the
// size cap, checking the optional checksum of the CSV.
func (p *Provider) parse(r io.Reader) (*DB, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var src io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
		defer zr.Close()
		src = zr
	}
	src = &capReader{r: src, n: p.opts.MaxCSVBytes, err: fmt.Errorf("uncompressed data exceeds %d bytes", p.opts.MaxCSVBytes)}
	var h hash.Hash
	var want []byte
	if p.opts.Checksum != "" {
		newHash, sum, _ := parseChecksum(p.opts.Checksum)
		h, want = newHash(), sum
		src = io.TeeReader(src, h)
	}
	db, err := Parse(src, p.opts.Limits)
	if err != nil {
		return nil, fmt.Errorf("invalid database: %w", err)
	}
	if h != nil && hex.EncodeToString(h.Sum(nil)) != hex.EncodeToString(want) {
		return nil, errors.New("checksum mismatch")
	}
	return db, nil
}

// loadFile reads and validates the stored copy.
func (p *Provider) loadFile() (*DB, string, int64, error) {
	fi, err := os.Lstat(p.dataPath())
	if err != nil {
		return nil, "", 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, "", 0, fmt.Errorf("%s is not a regular file", p.dataPath())
	}
	f, _, err := openRegular(p.dataPath())
	if err != nil {
		return nil, "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	lr := &capReader{r: f, n: p.opts.MaxDownloadBytes, err: fmt.Errorf("file exceeds %d bytes", p.opts.MaxDownloadBytes)}
	tee := io.TeeReader(lr, h)
	db, err := p.parse(tee)
	if err != nil {
		return nil, "", 0, err
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return nil, "", 0, err
	}
	return db, hex.EncodeToString(h.Sum(nil)), lr.read, nil
}

func (p *Provider) readMeta() (meta, error) {
	var m meta
	b, err := os.ReadFile(p.metaPath())
	if err != nil {
		return m, err
	}
	if len(b) > 64<<10 {
		return meta{}, errors.New("metadata too large")
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return meta{}, err
	}
	return m, nil
}

func (p *Provider) writeMeta(m meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p.opts.Dir, p.metaPath(), b)
}

func writeFileAtomic(dir, path string, b []byte) (err error) {
	tmp, err := os.CreateTemp(dir, tempPrefix+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return err
	}
	if _, err = tmp.Write(b); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// removeTemps deletes leftovers of interrupted fetches. The directory lock
// is held, so no fetch is writing them.
func (p *Provider) removeTemps() {
	matches, _ := filepath.Glob(filepath.Join(p.opts.Dir, tempPrefix+"*"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		// Its permissions would be changed on the link's target, which
		// may be shared; give the real directory instead.
		return fmt.Errorf("%s is a symbolic link; give the directory it points to", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// capReader fails with err once more than n bytes would be read.
type capReader struct {
	r    io.Reader
	n    int64
	read int64
	err  error
}

func (c *capReader) Read(b []byte) (int, error) {
	if c.read > c.n {
		return 0, c.err
	}
	if rem := c.n - c.read + 1; int64(len(b)) > rem {
		b = b[:rem]
	}
	n, err := c.r.Read(b)
	c.read += int64(n)
	if c.read > c.n {
		return n, c.err
	}
	return n, err
}

// redact reduces a URL to scheme://host/path for messages: user info,
// query and fragment can carry secrets.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		if i := strings.IndexAny(raw, "?#"); i >= 0 {
			raw = raw[:i]
		}
		if i := strings.LastIndex(raw, "@"); i >= 0 {
			raw = raw[i+1:]
		}
		return raw
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// cleanURLError replaces the full URL that net/http puts in its errors with
// the redacted form.
func cleanURLError(raw string, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s %s: %w", ue.Op, redact(raw), ue.Err)
	}
	return err
}

// maxValidator caps a stored ETag or Last-Modified value; longer ones are
// not kept (the next refresh is then unconditional).
const maxValidator = 256

func validator(v string) string {
	if len(v) > maxValidator {
		return ""
	}
	return v
}

// openRegular opens path without blocking (a FIFO would otherwise wait for
// a writer) and insists on a regular file.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|oNonBlock, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, fi, nil
}
