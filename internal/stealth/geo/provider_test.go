package geo

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func gz(t testing.TB, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// testCSV2 is a later release: 8.8.8.0/24 moved to CA.
var testCSV2 = strings.Replace(testCSV, "8.8.8.255,US", "8.8.8.255,CA", 1)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// dbServer serves the database the way the real host does: ETag and
// Last-Modified validators, 304 for a matching conditional request, 404 for
// months that are not published.
type dbServer struct {
	*httptest.Server
	mu        sync.Mutex
	files     map[string][]byte // path -> body
	etag      map[string]string
	modified  time.Time
	requests  atomic.Int32
	headers   []http.Header
	gate      chan struct{} // when set, responses wait for it
	handler   func(w http.ResponseWriter, r *http.Request) bool
	notModify atomic.Int32
}

func newDBServer(t *testing.T) *dbServer {
	s := &dbServer{files: map[string][]byte{}, etag: map[string]string{}, modified: time.Date(2026, 12, 1, 6, 48, 3, 0, time.UTC)}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *dbServer) set(path string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = body
	sum := sha256.Sum256(body)
	s.etag[path] = `"` + hex.EncodeToString(sum[:8]) + `"`
}

func (s *dbServer) serve(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)
	s.mu.Lock()
	s.headers = append(s.headers, r.Header.Clone())
	gate, h := s.gate, s.handler
	body, ok := s.files[r.URL.Path]
	etag, mod := s.etag[r.URL.Path], s.modified
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	if h != nil && h(w, r) {
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("If-None-Match") == etag {
		s.notModify.Add(1)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", mod.Format(http.TimeFormat))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

func newProvider(t *testing.T, o Options) *Provider {
	t.Helper()
	if o.Dir == "" {
		o.Dir = filepath.Join(t.TempDir(), "geo")
	}
	if o.Limits.MinRows == 0 {
		o.Limits = ParseLimits{MinRows: 5, MaxRows: 1000, MaxBadRowFraction: 0.001}
	}
	p, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func lookup(t *testing.T, p *Provider, ip string) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := p.LookupCountry(ctx, netip.MustParseAddr(ip))
	if err != nil {
		t.Fatalf("lookup %s: %v", ip, err)
	}
	return r
}

// waitIdle waits for a background fetch to finish.
func waitIdle(t *testing.T, p *Provider) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for p.Status().Fetching {
		if time.Now().After(deadline) {
			t.Fatal("fetch did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func noTemps(t *testing.T, dir string) {
	t.Helper()
	for _, n := range listDir(t, dir) {
		if strings.HasPrefix(n, tempPrefix) {
			t.Errorf("temporary file %s left behind", n)
		}
	}
}

func TestFirstUseDownloadsAndLooksUp(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	clk := &clock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", Now: clk.Now})

	r := lookup(t, p, "2.3.4.5")
	g := r.Geo
	if g.Country != "DE" || g.Timezone != "Europe/Berlin" || g.Locale != "de-DE" || g.AccuracyM != CountryAccuracyM || r.MultiZone {
		t.Fatalf("geo = %+v multi=%v", g, r.MultiZone)
	}
	// No release in the file name: the Last-Modified month is used.
	if g.Source != "dbip-country-lite:2026-12" || r.Release != "2026-12" || r.Stale {
		t.Fatalf("source = %q release = %q stale = %v", g.Source, r.Release, r.Stale)
	}
	if g.Lat != nil || g.Lon != nil || g.City != "" {
		t.Errorf("country-level result has coordinates or a city: %+v", g)
	}
	if n, _ := g.Normalize(); n.Source != g.Source || n.Country != g.Country {
		t.Errorf("result does not normalize unchanged: %+v", n)
	}
	us := lookup(t, p, "8.8.8.8")
	if us.Geo.Country != "US" || us.Geo.Timezone != "America/New_York" || !us.MultiZone {
		t.Errorf("8.8.8.8 = %+v multi=%v", us.Geo, us.MultiZone)
	}
	if got := lookup(t, p, "2003:100::80").Geo.Country; got != "CH" {
		t.Errorf("IPv6 lookup = %s", got)
	}
	if got := lookup(t, p, "::ffff:1.0.0.1").Geo.Country; got != "AU" {
		t.Errorf("IPv4-mapped lookup = %s", got)
	}
	if got := lookup(t, p, "64:ff9b::808:808").Geo.Country; got != "US" {
		t.Errorf("NAT64 lookup = %s", got)
	}
	if got := lookup(t, p, "2002:808:808::1").Geo.Country; got != "US" {
		t.Errorf("6to4 lookup = %s", got)
	}
	if srv.requests.Load() != 1 {
		t.Errorf("requests = %d, want 1", srv.requests.Load())
	}
	geo, err := p.Lookup(context.Background(), netip.MustParseAddr("2a00::1"))
	if err != nil || geo.Country != "GB" || geo.Locale != "en-GB" {
		t.Errorf("Lookup = %+v, %v", geo, err)
	}
	if p.Name() != ProviderName {
		t.Errorf("Name = %q", p.Name())
	}
	st := p.Status()
	if st.Rows != 11 || st.Release != "2026-12" || st.Stale || st.LastError != nil || !st.FetchedAt.Equal(clk.Now()) {
		t.Errorf("status = %+v", st)
	}
	noTemps(t, p.opts.Dir)
}

func TestFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	parent := t.TempDir()
	dir := filepath.Join(parent, "cache", "geo")
	// An existing directory with loose permissions is tightened.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz"})
	lookup(t, p, "2.3.4.5")
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v", fi.Mode().Perm())
	}
	for _, n := range listDir(t, dir) {
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v", n, fi.Mode().Perm())
		}
	}
	want := map[string]bool{dataName: true, metaName: true, lockName: true}
	for _, n := range listDir(t, dir) {
		if !want[n] {
			t.Errorf("unexpected file %s", n)
		}
	}
	// A fresh directory is created 0700.
	p2 := newProvider(t, Options{Dir: filepath.Join(parent, "new"), URL: srv.URL + "/db.csv.gz"})
	lookup(t, p2, "2.3.4.5")
	if fi, _ := os.Stat(filepath.Join(parent, "new")); fi.Mode().Perm() != 0o700 {
		t.Errorf("new dir mode = %v", fi.Mode().Perm())
	}
}

func TestRequestHeadersAreGeneric(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", Now: clk.Now})
	lookup(t, p, "2.3.4.5")
	clk.Add(31 * 24 * time.Hour)
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"User-Agent": true, "Accept-Encoding": true, "If-None-Match": true, "If-Modified-Since": true}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.headers) != 2 {
		t.Fatalf("requests = %d", len(srv.headers))
	}
	for i, h := range srv.headers {
		for k := range h {
			if !allowed[k] {
				t.Errorf("request %d sent header %s: %q", i, k, h.Get(k))
			}
		}
		if h.Get("User-Agent") != DefaultUserAgent {
			t.Errorf("User-Agent = %q", h.Get("User-Agent"))
		}
	}
	if srv.headers[0].Get("If-None-Match") != "" || srv.headers[0].Get("If-Modified-Since") != "" {
		t.Error("the first download was conditional")
	}
	if srv.headers[1].Get("If-None-Match") == "" || srv.headers[1].Get("If-Modified-Since") == "" {
		t.Errorf("the refresh was not conditional: %v", srv.headers[1])
	}
}

func TestRefreshIntervalAndNotModified(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", Now: clk.Now, RefreshInterval: 10 * 24 * time.Hour})
	lookup(t, p, "8.8.8.8")
	first := p.Status()

	// Within the interval: no request at all.
	clk.Add(9 * 24 * time.Hour)
	lookup(t, p, "8.8.8.8")
	waitIdle(t, p)
	if n := srv.requests.Load(); n != 1 {
		t.Fatalf("requests within the interval = %d", n)
	}

	// Past it: the lookup answers from the copy and a conditional refresh
	// runs in the background; the unchanged file answers 304.
	clk.Add(2 * 24 * time.Hour)
	if r := lookup(t, p, "8.8.8.8"); r.Geo.Country != "US" || !r.Stale {
		t.Fatalf("stale lookup = %+v", r)
	}
	waitIdle(t, p)
	if srv.requests.Load() != 2 || srv.notModify.Load() != 1 {
		t.Fatalf("requests = %d, 304s = %d", srv.requests.Load(), srv.notModify.Load())
	}
	st := p.Status()
	if st.Stale || !st.CheckedAt.Equal(clk.Now()) || !st.FetchedAt.Equal(first.FetchedAt) || st.LastError != nil {
		t.Fatalf("after 304: %+v", st)
	}
	// The 304 is persisted: a new provider on the same directory does not ask again.
	p2 := newProvider(t, Options{Dir: p.opts.Dir, URL: srv.URL + "/db.csv.gz", Now: clk.Now, RefreshInterval: 10 * 24 * time.Hour})
	lookup(t, p2, "8.8.8.8")
	if srv.requests.Load() != 2 {
		t.Fatalf("a new provider asked again: %d", srv.requests.Load())
	}

	// A new release replaces the data.
	srv.set("/db.csv.gz", gz(t, testCSV2))
	clk.Add(11 * 24 * time.Hour)
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := lookup(t, p, "8.8.8.8").Geo.Country; got != "CA" {
		t.Fatalf("after the update 8.8.8.8 = %s", got)
	}
	noTemps(t, p.opts.Dir)
}

func TestMonthlyURLFallsBackToPreviousMonth(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/free/db-2026-11.csv.gz", gz(t, testCSV))
	clk := &clock{t: time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC)}
	p := newProvider(t, Options{URL: srv.URL + "/free/db-{YYYY}-{MM}.csv.gz", Now: clk.Now})
	r := lookup(t, p, "2.0.0.1")
	if r.Release != "2026-11" || r.Geo.Source != "dbip-country-lite:2026-11" {
		t.Fatalf("release = %q", r.Release)
	}
	if srv.requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2 (404 then the previous month)", srv.requests.Load())
	}
	// January: two months later, the December file appears.
	srv.set("/free/db-2027-01.csv.gz", gz(t, testCSV2))
	clk.Add(40 * 24 * time.Hour)
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := lookup(t, p, "8.8.8.8"); r.Release != "2027-01" || r.Geo.Country != "CA" {
		t.Fatalf("after the new month: %+v", r)
	}
	// Neither month published: an error, the copy stays.
	clk.Add(70 * 24 * time.Hour)
	if _, err := p.Refresh(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("refresh with nothing published: %v", err)
	}
	if r := lookup(t, p, "8.8.8.8"); r.Geo.Country != "CA" || !r.Stale {
		t.Fatalf("stale copy: %+v", r)
	}
}

func TestOfflineWithStaleCopy(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	dir := filepath.Join(t.TempDir(), "geo")
	p := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz", Now: clk.Now})
	lookup(t, p, "2.3.4.5")
	srv.Close() // offline from now on
	clk.Add(45 * 24 * time.Hour)

	start := time.Now()
	r := lookup(t, p, "2.3.4.5")
	if r.Geo.Country != "DE" || !r.Stale {
		t.Fatalf("offline lookup = %+v", r)
	}
	if time.Since(start) > time.Second {
		t.Errorf("lookup with a usable copy waited %v", time.Since(start))
	}
	waitIdle(t, p)
	st := p.Status()
	if !st.Stale || st.LastError == nil || st.Rows != 11 {
		t.Fatalf("status = %+v", st)
	}
	// After a failure, the next attempt waits for RetryInterval.
	tries := st.LastTry
	lookup(t, p, "2.3.4.5")
	waitIdle(t, p)
	if !p.Status().LastTry.Equal(tries) {
		t.Error("retried before RetryInterval")
	}

	// A new process with only the stale file also works offline.
	p2 := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz", Now: clk.Now})
	if r := lookup(t, p2, "1.0.0.1"); r.Geo.Country != "AU" || !r.Stale {
		t.Fatalf("new provider offline = %+v", r)
	}
}

func TestNeverDownloadMode(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	dir := filepath.Join(t.TempDir(), "geo")
	never := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz", Mode: ModeNever})
	_, err := never.LookupCountry(context.Background(), netip.MustParseAddr("2.3.4.5"))
	if !errors.Is(err, ErrUnavailable) || action.CodeOf(err) != CodeUnavailable {
		t.Fatalf("never mode without a file: %v", err)
	}
	if srv.requests.Load() != 0 {
		t.Fatal("never mode made a request")
	}

	// Another provider fetches; the never-mode one then uses that file, even
	// when it is long stale, and still makes no request.
	clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	auto := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz", Now: clk.Now})
	lookup(t, auto, "2.3.4.5")
	clk.Add(90 * 24 * time.Hour)
	never2 := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz", Mode: ModeNever, Now: clk.Now})
	r := lookup(t, never2, "2.3.4.5")
	if r.Geo.Country != "DE" || !r.Stale {
		t.Fatalf("never mode with a stale file: %+v", r)
	}
	if _, err := never2.Refresh(context.Background()); err != nil {
		t.Fatalf("never-mode refresh rereads the file: %v", err)
	}
	waitIdle(t, never2)
	if srv.requests.Load() != 1 {
		t.Fatalf("requests = %d, want only the auto provider's", srv.requests.Load())
	}

	// A corrupt file in never mode is an error, and is not deleted.
	if err := os.WriteFile(filepath.Join(dir, dataName), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	never3 := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz", Mode: ModeNever})
	if _, err := never3.LookupCountry(context.Background(), netip.MustParseAddr("2.3.4.5")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("corrupt file in never mode: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, dataName)); string(b) != "garbage" {
		t.Error("never mode removed the file")
	}
}

func TestLocalFileSource(t *testing.T) {
	src := filepath.Join(t.TempDir(), "dbip-country-lite-2026-10.csv")
	if err := os.WriteFile(src, []byte(testCSV), 0o600); err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	fileURL := "file://" + filepath.ToSlash(src)
	if runtime.GOOS == "windows" {
		fileURL = "file:///" + filepath.ToSlash(src) // file:///C:/...
	}
	for _, u := range []string{src, fileURL} {
		// Local files are imported even in never mode: that is not a download.
		p := newProvider(t, Options{URL: u, Mode: ModeNever, Now: clk.Now})
		r := lookup(t, p, "1.0.1.1")
		if r.Geo.Country != "CN" || r.Release != "2026-10" {
			t.Fatalf("%s: %+v", u, r)
		}
	}
	p := newProvider(t, Options{URL: src, Now: clk.Now})
	lookup(t, p, "8.8.8.8")
	fetched := p.Status().FetchedAt
	clk.Add(31 * 24 * time.Hour)
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := p.Status(); !st.FetchedAt.Equal(fetched) || st.Stale {
		t.Fatalf("unchanged local file was reimported: %+v", st)
	}
	if err := os.WriteFile(src, []byte(testCSV2), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(src, time.Now().Add(time.Hour), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := lookup(t, p, "8.8.8.8").Geo.Country; got != "CA" {
		t.Fatalf("changed local file not imported: %s", got)
	}
}

func TestConcurrentFirstUseSharesOneDownload(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	gate := make(chan struct{})
	srv.mu.Lock()
	srv.gate = gate
	srv.mu.Unlock()
	dir := filepath.Join(t.TempDir(), "geo")
	// Two providers on one directory stand for two daemons.
	a := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz"})
	b := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz"})
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 32 {
		p := a
		if i%2 == 1 {
			p = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			g, err := p.Lookup(ctx, netip.MustParseAddr("2.3.4.5"))
			if err == nil && g.Country != "DE" {
				err = fmt.Errorf("country %s", g.Country)
			}
			errs <- err
		}()
	}
	// Let every caller queue up behind the one request.
	deadline := time.Now().Add(5 * time.Second)
	for srv.requests.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := srv.requests.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

func TestCallerBoundAndSharedFetchContinues(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	gate := make(chan struct{})
	srv.mu.Lock()
	srv.gate = gate
	srv.mu.Unlock()
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz"})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Lookup(ctx, netip.MustParseAddr("2.3.4.5"))
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bounded lookup: %v", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("lookup blocked %v past its context", el)
	}
	if !p.Status().Fetching {
		t.Fatal("the fetch stopped with the caller")
	}
	close(gate)
	waitIdle(t, p)
	lookup(t, p, "2.3.4.5")
	if n := srv.requests.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

func TestCloseStopsFetch(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	srv.mu.Lock()
	srv.gate = make(chan struct{}) // never opened
	srv.mu.Unlock()
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _ = p.Lookup(ctx, netip.MustParseAddr("2.3.4.5"))
	done := make(chan struct{})
	go func() { _ = p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the fetch")
	}
	if _, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("lookup after Close: %v", err)
	}
	noTemps(t, p.opts.Dir)
}

func TestTruncatedAndCorruptDownloads(t *testing.T) {
	good := gz(t, testCSV)
	cases := map[string]func(w http.ResponseWriter, r *http.Request) bool{
		// The connection drops before Content-Length bytes arrive.
		"short body": func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Length", strconv.Itoa(len(good)))
			_, _ = w.Write(good[:len(good)/2])
			return true
		},
		// A complete response whose gzip stream is cut off.
		"truncated gzip": func(w http.ResponseWriter, r *http.Request) bool {
			_, _ = w.Write(good[:len(good)-12])
			return true
		},
		"flipped byte": func(w http.ResponseWriter, r *http.Request) bool {
			b := bytes.Clone(good)
			b[len(b)-6] ^= 0xff // CRC/size trailer
			_, _ = w.Write(b)
			return true
		},
		"html error page": func(w http.ResponseWriter, r *http.Request) bool {
			_, _ = w.Write([]byte("<html><body>maintenance</body></html>"))
			return true
		},
		"server error": func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "boom", http.StatusInternalServerError)
			return true
		},
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newDBServer(t)
			srv.set("/db.csv.gz", good)
			srv.mu.Lock()
			srv.handler = bad
			srv.mu.Unlock()
			clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
			p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", Now: clk.Now})
			_, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("bad first download: %v", err)
			}
			if _, err := os.Stat(filepath.Join(p.opts.Dir, dataName)); !os.IsNotExist(err) {
				t.Fatal("a bad download was installed")
			}
			noTemps(t, p.opts.Dir)

			// Within the back-off a lookup fails at once without a request.
			before := srv.requests.Load()
			if _, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5")); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("lookup during back-off: %v", err)
			}
			if srv.requests.Load() != before {
				t.Fatal("a lookup during the back-off made a request")
			}

			// The next attempt, after the back-off, starts over and succeeds.
			srv.mu.Lock()
			srv.handler = nil
			srv.mu.Unlock()
			clk.Add(2 * time.Minute)
			lookup(t, p, "2.3.4.5")
			sum, _ := os.ReadFile(filepath.Join(p.opts.Dir, dataName))

			// A bad refresh leaves the good copy in place.
			srv.mu.Lock()
			srv.handler = bad
			srv.mu.Unlock()
			clk.Add(31 * 24 * time.Hour)
			if _, err := p.Refresh(context.Background()); err == nil {
				t.Fatal("bad refresh succeeded")
			}
			after, _ := os.ReadFile(filepath.Join(p.opts.Dir, dataName))
			if !bytes.Equal(sum, after) {
				t.Fatal("a bad refresh replaced the copy")
			}
			if got := lookup(t, p, "2.3.4.5").Geo.Country; got != "DE" {
				t.Fatalf("after a bad refresh: %s", got)
			}
			noTemps(t, p.opts.Dir)
		})
	}
}

func TestCorruptFileOnDiskIsReplaced(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	dir := filepath.Join(t.TempDir(), "geo")
	p := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz"})
	lookup(t, p, "2.3.4.5")
	// Simulate a torn write by something else, and a crashed fetch's leftover.
	b, _ := os.ReadFile(filepath.Join(dir, dataName))
	if err := os.WriteFile(filepath.Join(dir, dataName), b[:len(b)/3], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tempPrefix+"leftover"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	p2 := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz"})
	if got := lookup(t, p2, "2.3.4.5").Geo.Country; got != "DE" {
		t.Fatalf("after repair: %s", got)
	}
	if n := srv.requests.Load(); n != 2 {
		t.Fatalf("requests = %d, want a fresh download", n)
	}
	noTemps(t, dir)
}

func TestSizeCaps(t *testing.T) {
	big := gz(t, testCSV)
	t.Run("content length over the cap", func(t *testing.T) {
		srv := newDBServer(t)
		srv.set("/db.csv.gz", big)
		p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", MaxDownloadBytes: int64(len(big) - 1)})
		_, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "limit") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("chunked body over the cap", func(t *testing.T) {
		srv := newDBServer(t)
		srv.mu.Lock()
		srv.handler = func(w http.ResponseWriter, r *http.Request) bool {
			// No Content-Length: the reader cap has to catch it.
			for i := 0; i < 64; i++ {
				_, _ = w.Write(big)
				w.(http.Flusher).Flush()
			}
			return true
		}
		srv.mu.Unlock()
		p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", MaxDownloadBytes: int64(len(big) * 4)})
		_, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v", err)
		}
		noTemps(t, p.opts.Dir)
	})
	t.Run("gzip bomb", func(t *testing.T) {
		// 64 MiB of blank lines compress to about 64 KiB.
		bomb := gz(t, testCSV+strings.Repeat("\n", 64<<20))
		if len(bomb) > 1<<20 {
			t.Fatalf("bomb is %d bytes", len(bomb))
		}
		srv := newDBServer(t)
		srv.set("/db.csv.gz", bomb)
		p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", MaxCSVBytes: 1 << 20})
		_, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "uncompressed") {
			t.Fatalf("err = %v", err)
		}
		noTemps(t, p.opts.Dir)
	})
}

func TestValidation(t *testing.T) {
	sum := sha256.Sum256([]byte(testCSV))
	cases := map[string]struct {
		opts    Options
		body    []byte
		wantErr bool
	}{
		"checksum match":    {Options{Checksum: "sha256:" + hex.EncodeToString(sum[:])}, gz(t, testCSV), false},
		"checksum mismatch": {Options{Checksum: "sha256:" + strings.Repeat("00", 32)}, gz(t, testCSV), true},
		"too few rows":      {Options{Limits: ParseLimits{MinRows: 100}}, gz(t, testCSV), true},
		"too many rows":     {Options{Limits: ParseLimits{MinRows: 1, MaxRows: 3}}, gz(t, testCSV), true},
		"parse errors":      {Options{}, gz(t, testCSV+"x,y,z\n1.2.3.4\n"), true},
		"plain csv":         {Options{}, []byte(testCSV), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newDBServer(t)
			srv.set("/db.csv.gz", c.body)
			o := c.opts
			o.URL = srv.URL + "/db.csv.gz"
			p := newProvider(t, o)
			_, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
		})
	}
}

func TestNotFoundErrors(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz"})
	for _, ip := range []string{"1.0.8.1", "1.0.5.5", "9.9.9.9", "2a01::1"} {
		_, err := p.Lookup(context.Background(), netip.MustParseAddr(ip))
		var nf *NotFoundError
		if !errors.Is(err, ErrNotFound) || !errors.As(err, &nf) || nf.Country != "" || action.CodeOf(err) != CodeNotFound {
			t.Errorf("%s: err = %v", ip, err)
		}
	}
	// In the database, but a country without time zone data.
	_, err := p.Lookup(context.Background(), netip.MustParseAddr("5.0.0.9"))
	var nf *NotFoundError
	if !errors.As(err, &nf) || nf.Country != "BV" {
		t.Errorf("BV: err = %v", err)
	}
}

func TestNewRejectsBadOptions(t *testing.T) {
	for name, o := range map[string]Options{
		"no dir":          {},
		"ftp url":         {Dir: t.TempDir(), URL: "ftp://example.com/db.csv.gz"},
		"relative path":   {Dir: t.TempDir(), URL: "db.csv.gz"},
		"credentials":     {Dir: t.TempDir(), URL: "https://user:pw@example.com/db"},
		"remote file url": {Dir: t.TempDir(), URL: "file://host/db"},
		"bad checksum":    {Dir: t.TempDir(), Checksum: "sha256:abc"},
		"unknown algo":    {Dir: t.TempDir(), Checksum: "crc32:00000000"},
		"bad mode":        {Dir: t.TempDir(), Mode: 7},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	p, err := New(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.opts.URL != DefaultURL || p.opts.RefreshInterval != 30*24*time.Hour || p.opts.Limits.MinRows != DefaultMinRows {
		t.Errorf("defaults not applied: %+v", p.opts)
	}
}

func TestInjectedClientIsUsed(t *testing.T) {
	var used atomic.Int32
	body := gz(t, testCSV)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		used.Add(1)
		if r.URL.Host != "mirror.test" {
			return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Header: http.Header{}, Request: r}, nil
	})}
	p := newProvider(t, Options{URL: "https://mirror.test/dbip-country-lite-2026-09.csv.gz", Client: client})
	if r := lookup(t, p, "2.3.4.5"); r.Release != "2026-09" {
		t.Errorf("release from the file name = %q", r.Release)
	}
	if used.Load() != 1 {
		t.Fatalf("client used %d times", used.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMonthlyURLFallsBackOn403And410(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusGone} {
		srv := newDBServer(t)
		srv.set("/free/db-2026-11.csv.gz", gz(t, testCSV))
		srv.mu.Lock()
		srv.handler = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.Contains(r.URL.Path, "2026-12") {
				w.WriteHeader(code)
				return true
			}
			return false
		}
		srv.mu.Unlock()
		clk := &clock{t: time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC)}
		p := newProvider(t, Options{URL: srv.URL + "/free/db-{YYYY}-{MM}.csv.gz", Now: clk.Now})
		if r := lookup(t, p, "2.0.0.1"); r.Release != "2026-11" {
			t.Errorf("%d: release = %q", code, r.Release)
		}
	}
}

func TestOversizedValidatorsAreNotStored(t *testing.T) {
	srv := newDBServer(t)
	body := gz(t, testCSV)
	srv.mu.Lock()
	srv.handler = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("ETag", `"`+strings.Repeat("e", 4000)+`"`)
		w.Header().Set("Last-Modified", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat))
		_, _ = w.Write(body)
		return true
	}
	srv.mu.Unlock()
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz"})
	lookup(t, p, "2.3.4.5")
	m, err := p.readMeta()
	if err != nil {
		t.Fatal(err)
	}
	if m.ETag != "" || m.LastModified == "" {
		t.Errorf("validators stored: etag %d bytes, last-modified %q", len(m.ETag), m.LastModified)
	}
}

// Cached reports the copy in the cache from its metadata alone: nothing before the first
// import (and no directory made), the release and rows after, nothing once the data file no
// longer matches; it never fetches or writes.
func TestCachedReadsMetadataOnly(t *testing.T) {
	src := filepath.Join(t.TempDir(), "dbip-country-lite-2026-10.csv")
	if err := os.WriteFile(src, []byte(testCSV), 0o600); err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	dir := filepath.Join(t.TempDir(), "geo")
	fresh := newProvider(t, Options{URL: src, Dir: dir, Now: clk.Now})
	if st := fresh.Cached(); st.Release != "" || st.Path == "" {
		t.Fatalf("before any import: %+v", st)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Cached made the cache directory: %v", err)
	}
	session := newProvider(t, Options{URL: src, Dir: dir, Now: clk.Now})
	lookup(t, session, "8.8.8.8")
	want := session.Status()
	other := newProvider(t, Options{URL: src, Dir: dir, Now: clk.Now})
	st := other.Cached()
	if st.Release != want.Release || st.Rows != want.Rows || st.Rows == 0 || !st.CheckedAt.Equal(want.CheckedAt) || st.Stale {
		t.Fatalf("Cached = %+v, the session's copy is %+v", st, want)
	}
	if other.Status().Release != "" {
		t.Error("Cached loaded the database")
	}
	clk.Add(400 * 24 * time.Hour)
	if !other.Cached().Stale {
		t.Error("an old copy is not stale")
	}
	before, _ := os.ReadDir(dir)
	if err := os.WriteFile(filepath.Join(dir, dataName), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := other.Cached(); st.Release != "" {
		t.Errorf("a data file that does not match its metadata is reported: %+v", st)
	}
	if after, _ := os.ReadDir(dir); len(after) != len(before) {
		t.Errorf("Cached changed the cache: %d entries, then %d", len(before), len(after))
	}
}
