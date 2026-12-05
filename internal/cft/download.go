package cft

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// partialMeta sits beside a partial download and lets a later attempt resume
// it with a Range request, but only against the same object.
type partialMeta struct {
	URL   string `json:"url"`
	ETag  string `json:"etag,omitempty"`
	Total int64  `json:"total"`          // -1 when the server did not say
	MD5   string `json:"md5,omitempty"`  // base64 object MD5 from x-goog-hash
	Done  bool   `json:"done,omitempty"` // every byte arrived
}

// fetched is a complete, verified archive on disk.
type fetched struct {
	path   string
	size   int64
	sha256 string
}

func (m *Manager) downloadPaths(r Release) (part, meta string) {
	base := filepath.Join(m.dir, "downloads", r.Version+"-"+string(r.Platform)+".zip")
	return base + ".part", base + ".part.json"
}

func readMeta(path string) (partialMeta, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return partialMeta{}, false
	}
	var pm partialMeta
	if json.Unmarshal(b, &pm) != nil {
		return partialMeta{}, false
	}
	return pm, true
}

func writeMeta(path string, pm partialMeta) error {
	b, err := json.Marshal(pm)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

// retryDelay is the pause before the second attempt; each further attempt
// waits one more step (250 ms, 500 ms, ...).
var retryDelay = 250 * time.Millisecond

// maxAttempts bounds how often one fetch call reconnects after a transfer
// broke off mid-body.
const maxAttempts = 3

// fetch downloads r's archive, resuming a partial download when the server
// still serves the same object, and verifies length, the storage MD5 and the
// pinned digest. The caller holds the install lock.
func (m *Manager) fetch(ctx context.Context, r Release) (fetched, error) {
	if err := mkdirPrivate(filepath.Join(m.dir, "downloads")); err != nil {
		return fetched{}, err
	}
	part, metaPath := m.downloadPaths(r)
	pm, ok := readMeta(metaPath)
	if !ok || pm.URL != r.URL {
		pm = partialMeta{URL: r.URL, Total: -1}
		os.Remove(part)
	}
	if !pm.Done || pm.Total < 0 || fileSize(part) != pm.Total {
		if m.opts.NeverDownload {
			return fetched{}, downloadDisabled(r.Version)
		}
		pm.Done = false
		var err error
		for attempt := 1; ; attempt++ {
			pm, err = m.transfer(ctx, r, part, metaPath, pm)
			if err == nil || ctx.Err() != nil || attempt >= maxAttempts || !errors.Is(err, errRetry) {
				break
			}
			// A short, growing pause so a struggling server is not hit
			// again at once.
			t := time.NewTimer(retryDelay * time.Duration(attempt))
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return fetched{}, downloadFailed(ctx.Err(), "download of Chrome for Testing %s interrupted", r.Version)
			}
			return fetched{}, downloadFailed(err, "download of Chrome for Testing %s failed", r.Version)
		}
	}
	m.report(r, "verify", pm.Total, pm.Total, true)
	f, err := m.verifyArchive(r, part, pm)
	if err != nil {
		os.Remove(part)
		os.Remove(metaPath)
		return fetched{}, err
	}
	return f, nil
}

func fileSize(path string) int64 {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return -1
	}
	return fi.Size()
}

// errRetry marks a transfer error after which reconnecting may help.
var errRetry = errors.New("transfer interrupted")

var contentRangeRE = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`)

// transfer performs one request and appends what it receives to part.
func (m *Manager) transfer(ctx context.Context, r Release, part, metaPath string, pm partialMeta) (partialMeta, error) {
	offset := fileSize(part)
	if offset < 0 || pm.ETag == "" || pm.Total < 0 || offset > pm.Total {
		offset = 0 // without a validator we cannot prove a resumed range is the same object
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return pm, err
	}
	req.Header.Set("Accept-Encoding", "identity") // byte offsets must refer to the stored object
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
		req.Header.Set("If-Range", pm.ETag)
	}
	resp, err := m.do(req, m.allowed)
	if err != nil {
		if ctx.Err() == nil && !strings.Contains(err.Error(), "allowed origin") && !strings.Contains(err.Error(), "TLS") {
			return pm, fmt.Errorf("%w: %v", errRetry, err)
		}
		return pm, err
	}
	defer resp.Body.Close()

	var total int64
	switch resp.StatusCode {
	case http.StatusOK:
		offset = 0
		total = resp.ContentLength
	case http.StatusPartialContent:
		mm := contentRangeRE.FindStringSubmatch(resp.Header.Get("Content-Range"))
		if mm == nil {
			return pm, fmt.Errorf("unexpected Content-Range %q", resp.Header.Get("Content-Range"))
		}
		start, _ := strconv.ParseInt(mm[1], 10, 64)
		if start != offset || offset == 0 {
			return pm, fmt.Errorf("server resumed at byte %d, wanted %d", start, offset)
		}
		total = -1
		if mm[3] != "*" {
			total, _ = strconv.ParseInt(mm[3], 10, 64)
		}
		if total != pm.Total || resp.Header.Get("ETag") != pm.ETag {
			// Not the object we started; start over.
			os.Remove(part)
			return partialMeta{URL: r.URL, Total: -1}, errRetry
		}
	case http.StatusRequestedRangeNotSatisfiable:
		os.Remove(part)
		return partialMeta{URL: r.URL, Total: -1}, errRetry
	default:
		err := fmt.Errorf("HTTP %d", resp.StatusCode)
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			err = fmt.Errorf("%w: %v", errRetry, err)
		}
		return pm, err
	}
	if total > m.limits.MaxDownload {
		return pm, fmt.Errorf("archive is %d bytes, more than the %d byte limit", total, m.limits.MaxDownload)
	}
	if resp.StatusCode == http.StatusOK {
		pm = partialMeta{URL: r.URL, ETag: resp.Header.Get("ETag"), Total: total, MD5: googMD5(resp.Header)}
	}
	if err := writeMeta(metaPath, pm); err != nil {
		return pm, err
	}
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	f, err := openNoFollow(part, flags, 0o600)
	if err != nil {
		return pm, err
	}
	limit := m.limits.MaxDownload - offset
	if total >= 0 {
		limit = total - offset
	}
	n, cerr := m.copyProgress(r, f, io.LimitReader(resp.Body, limit+1), offset, total)
	if err := f.Close(); cerr == nil {
		cerr = err
	}
	got := offset + n
	switch {
	case total < 0 && got > m.limits.MaxDownload, total >= 0 && got > total:
		os.Remove(part)
		return partialMeta{URL: r.URL, Total: -1}, fmt.Errorf("server sent more than the announced %d bytes", total)
	case cerr != nil:
		if ctx.Err() != nil {
			return pm, ctx.Err()
		}
		return pm, fmt.Errorf("%w: %v", errRetry, cerr)
	case total >= 0 && got < total:
		return pm, fmt.Errorf("%w: got %d of %d bytes", errRetry, got, total)
	}
	if total < 0 {
		pm.Total = got
	}
	pm.Done = true
	return pm, writeMeta(metaPath, pm)
}

// googMD5 returns the base64 MD5 from Google Cloud Storage's x-goog-hash
// header, which describes the whole stored object (also on range answers).
func googMD5(h http.Header) string {
	for _, v := range h.Values("X-Goog-Hash") {
		for _, p := range strings.Split(v, ",") {
			if s, ok := strings.CutPrefix(strings.TrimSpace(p), "md5="); ok {
				return s
			}
		}
	}
	return ""
}

func (m *Manager) copyProgress(r Release, dst io.Writer, src io.Reader, done, total int64) (int64, error) {
	buf := make([]byte, 256<<10)
	var n int64
	m.report(r, "download", done, total, true)
	for {
		k, rerr := src.Read(buf)
		if k > 0 {
			if _, err := dst.Write(buf[:k]); err != nil {
				return n, err
			}
			n += int64(k)
			m.report(r, "download", done+n, total, false)
		}
		if rerr == io.EOF {
			m.report(r, "download", done+n, total, true)
			return n, nil
		}
		if rerr != nil {
			return n, rerr
		}
	}
}

// verifyArchive hashes the complete archive and checks it against what the
// server announced and against the pin.
func (m *Manager) verifyArchive(r Release, part string, pm partialMeta) (fetched, error) {
	f, err := openNoFollow(part, os.O_RDONLY, 0)
	if err != nil {
		return fetched{}, downloadFailed(err, "opening the downloaded archive")
	}
	defer f.Close()
	sh, md := sha256.New(), md5.New()
	n, err := io.Copy(io.MultiWriter(sh, md), f)
	if err != nil {
		return fetched{}, downloadFailed(err, "reading the downloaded archive")
	}
	if pm.Total >= 0 && n != pm.Total {
		return fetched{}, downloadFailed(nil, "archive has %d bytes, the server announced %d", n, pm.Total)
	}
	if pm.MD5 != "" && base64.StdEncoding.EncodeToString(md.Sum(nil)) != pm.MD5 {
		return fetched{}, downloadFailed(nil, "archive MD5 does not match the storage server's x-goog-hash; the download was corrupted")
	}
	sum := hex.EncodeToString(sh.Sum(nil))
	if r.SHA256 != "" && !strings.EqualFold(sum, r.SHA256) {
		return fetched{}, checksumMismatch(sum, r.SHA256)
	}
	return fetched{path: part, size: n, sha256: sum}, nil
}

func (m *Manager) report(r Release, phase string, bytes, total int64, force bool) {
	if m.opts.Progress == nil {
		return
	}
	every := m.opts.ProgressInterval
	if every <= 0 {
		every = 500 * time.Millisecond
	}
	now := time.Now()
	m.progMu.Lock()
	if !force && now.Sub(m.progLast) < every {
		m.progMu.Unlock()
		return
	}
	m.progLast = now
	m.progMu.Unlock()
	m.opts.Progress(Progress{Version: r.Version, Platform: r.Platform, Phase: phase, Bytes: bytes, Total: total})
}

func checksumMismatch(got, want string) error {
	return action.New(CodeChecksumMismatch,
		fmt.Sprintf("downloaded archive sha256 %s does not match the pinned %s; nothing was installed", got, want),
		"Retry later; if it persists, report it, and install Google Chrome or set REYA_BROWSER_CHROME_PATH to another Chrome meanwhile.")
}

func downloadDisabled(version string) error {
	return action.Wrap(ErrDownloadDisabled, CodeDownloadDisabled,
		fmt.Sprintf("Chrome for Testing %s is not in the cache and downloading is off", version),
		"Install Google Chrome, set REYA_BROWSER_CHROME_PATH to a Chrome or Chromium binary, or run `reya-browser browser install` to download Chrome for Testing.")
}

// openNoFollow opens path, refusing to follow a symlink in its last element.
func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|oNoFollow, perm)
}
