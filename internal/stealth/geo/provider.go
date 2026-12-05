package geo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/stealth"
)

// Mode says whether the provider may fetch the database.
type Mode int

const (
	// ModeAuto fetches the database on first use and refreshes it when due.
	ModeAuto Mode = iota
	// ModeNever never makes a network request: only the copy already in the
	// cache directory is used (or one imported from a local-file URL).
	ModeNever
)

// Defaults for Options.
const (
	DefaultRefreshInterval   = 30 * 24 * time.Hour
	DefaultRetryInterval     = 6 * time.Hour
	DefaultFetchTimeout      = 5 * time.Minute
	DefaultMaxDownloadBytes  = 32 << 20  // the real file is about 4.5 MB
	DefaultMaxCSVBytes       = 256 << 20 // the real file is about 31 MB uncompressed
	DefaultMinRows           = 100_000   // the real file has about 700,000
	DefaultMaxRows           = 4_000_000
	DefaultMaxBadRowFraction = 0.001
)

// CountryAccuracyM is the AccuracyM of a country-level location: the place
// is only known to be somewhere in the country.
const CountryAccuracyM = 500_000

// Options configure a Provider. Only Dir is required.
type Options struct {
	// Dir is the cache directory the database is kept in. It is created
	// with mode 0700 (and tightened to 0700 if it exists); files in it are
	// 0600. The provider owns the directory's contents.
	Dir string
	// URL is where the database comes from: an http(s) URL, optionally with
	// {YYYY} and {MM} placeholders for the current UTC month (the previous
	// month is tried when the current one answers 404); a file:// URL; or an
	// absolute path to a local file. The file is a "first,last,country" CSV,
	// gzip-compressed or not. Empty means DefaultURL.
	URL string
	// Mode is ModeAuto (default) or ModeNever.
	Mode Mode
	// Client makes the download. Nil uses a client that connects directly
	// (environment proxy settings are ignored), refuses redirects to plain
	// http and has no cookie jar. Pass a client whose transport dials
	// through a proxy to route the download there.
	Client *http.Client
	// UserAgent is the only identifying header sent. Empty means
	// DefaultUserAgent.
	UserAgent string
	// RefreshInterval is how long a copy is used before the source is asked
	// for a newer one (with If-None-Match / If-Modified-Since). Default 30
	// days.
	RefreshInterval time.Duration
	// RetryInterval caps the back-off after failed fetches: the wait starts
	// at one minute and doubles with each consecutive failure up to this
	// value. Lookups during the wait use the copy, or fail at once with
	// ErrUnavailable when there is none. Refresh ignores it. Default 6 hours.
	RetryInterval time.Duration
	// FetchTimeout bounds one fetch, including waiting for another process
	// holding the directory lock. Default 5 minutes. Callers are bounded by
	// their own context instead; a fetch they stop waiting for goes on in the
	// background for the next caller.
	FetchTimeout time.Duration
	// MaxDownloadBytes caps the bytes read from the source. Default 32 MiB.
	MaxDownloadBytes int64
	// MaxCSVBytes caps the uncompressed size (gzip bomb guard). Default 256
	// MiB.
	MaxCSVBytes int64
	// Limits validate the content. Zero fields take the defaults
	// (DefaultMinRows, DefaultMaxRows, DefaultMaxBadRowFraction). Set MinRows
	// to a negative value to accept any number of rows.
	Limits ParseLimits
	// Checksum optionally pins the uncompressed CSV: "sha256:<hex>",
	// "sha1:<hex>" or "md5:<hex>" (DB-IP publishes the last two on its
	// download page). A fetched file that does not match is rejected.
	Checksum string
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

// Status describes the provider's copy of the database.
type Status struct {
	Path      string    // the database file
	Release   string    // "2026-12"; empty when there is no copy
	Rows      int       // valid rows in the copy
	FetchedAt time.Time // when the copy's content was last fetched
	CheckedAt time.Time // when the source last confirmed it (fetch or 304)
	// Stale is true when the copy has not been confirmed within
	// RefreshInterval: offline, never-download mode, or failing refreshes.
	// A stale copy is still used.
	Stale     bool
	Fetching  bool      // a fetch is in progress
	LastTry   time.Time // last fetch attempt
	LastError error     // the last fetch's error; nil after a success
}

// Provider is a stealth.GeoProvider backed by the DB-IP country database. It
// is safe for concurrent use. Close it to stop a background refresh.
type Provider struct {
	opts   Options
	client *http.Client
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	db      *DB
	meta    meta
	diskSum string // sha256 of the file db was read from
	call    *call
	lastTry time.Time
	lastErr error
	fails   int // consecutive failed fetches
	closed  bool
}

type call struct {
	done chan struct{}
	err  error
}

var _ stealth.GeoProvider = (*Provider)(nil)

// New returns a provider. It does no I/O; the database is read or fetched on
// first use (or on Ensure).
func New(opts Options) (*Provider, error) {
	if opts.Dir == "" {
		return nil, errors.New("geo: a cache directory is required")
	}
	if !filepath.IsAbs(opts.Dir) {
		abs, err := filepath.Abs(opts.Dir)
		if err != nil {
			return nil, fmt.Errorf("geo: cache directory: %w", err)
		}
		opts.Dir = abs
	}
	if opts.URL == "" {
		opts.URL = DefaultURL
	}
	if _, err := parseSource(opts.URL); err != nil {
		return nil, err
	}
	if opts.Mode != ModeAuto && opts.Mode != ModeNever {
		return nil, fmt.Errorf("geo: unknown mode %d", opts.Mode)
	}
	if opts.Checksum != "" {
		if _, _, err := parseChecksum(opts.Checksum); err != nil {
			return nil, err
		}
	}
	if opts.UserAgent == "" {
		opts.UserAgent = DefaultUserAgent
	}
	if opts.RefreshInterval <= 0 {
		opts.RefreshInterval = DefaultRefreshInterval
	}
	if opts.RetryInterval <= 0 {
		opts.RetryInterval = DefaultRetryInterval
	}
	if opts.FetchTimeout <= 0 {
		opts.FetchTimeout = DefaultFetchTimeout
	}
	if opts.MaxDownloadBytes <= 0 {
		opts.MaxDownloadBytes = DefaultMaxDownloadBytes
	}
	if opts.MaxCSVBytes <= 0 {
		opts.MaxCSVBytes = DefaultMaxCSVBytes
	}
	switch {
	case opts.Limits.MinRows == 0:
		opts.Limits.MinRows = DefaultMinRows
	case opts.Limits.MinRows < 0:
		opts.Limits.MinRows = 0
	}
	if opts.Limits.MaxRows <= 0 {
		opts.Limits.MaxRows = DefaultMaxRows
	}
	if opts.Limits.MaxBadRowFraction <= 0 {
		opts.Limits.MaxBadRowFraction = DefaultMaxBadRowFraction
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	p := &Provider{opts: opts, client: opts.Client}
	if p.client == nil {
		p.client = defaultClient()
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	return p, nil
}

func defaultClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("refusing a redirect from https to " + req.URL.Scheme)
			}
			return nil
		},
	}
}

// Name implements stealth.GeoProvider.
func (p *Provider) Name() string { return ProviderName }

// Close stops a fetch in progress and waits for it. Later calls fail.
func (p *Provider) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
	return nil
}

// Result is a country-level location.
type Result struct {
	// Geo has Country, Timezone, Locale, AccuracyM (CountryAccuracyM) and
	// Source ("dbip-country-lite:<release>"); no coordinates or city.
	Geo stealth.Geo
	// MultiZone: the country spans several UTC offsets and Geo.Timezone is
	// its most populous zone, which may be wrong for this address.
	MultiZone bool
	// Release is the database release ("2026-12").
	Release string
	// Stale: the database copy is older than the refresh interval.
	Stale bool
}

// Lookup implements stealth.GeoProvider. See LookupCountry.
func (p *Provider) Lookup(ctx context.Context, ip netip.Addr) (stealth.Geo, error) {
	r, err := p.LookupCountry(ctx, ip)
	return r.Geo, err
}

// LookupCountry returns the country of ip with its main time zone and
// language. IPv4-mapped, NAT64 (64:ff9b::/96) and 6to4 (2002::/16) IPv6
// addresses are looked up as the IPv4 address they carry.
//
// Errors: non-public addresses (private, loopback, link-local, CGNAT,
// documentation, multicast, ...) give ErrNoPublicLocation (a
// *NoPublicLocationError) without touching the database; addresses the
// database has no country for give ErrNotFound (*NotFoundError); no database
// gives ErrUnavailable. All are *action.Error with this package's codes.
//
// The first call may fetch the database and waits for it until ctx ends. A
// call with a usable copy never waits for the network: a due refresh runs in
// the background and the current copy answers.
func (p *Provider) LookupCountry(ctx context.Context, ip netip.Addr) (Result, error) {
	ip = normalizeAddr(ip)
	if e := checkPublic(ip); e != nil {
		return Result{}, noPublicLocation(e)
	}
	db, m, err := p.ensure(ctx, false)
	if err != nil {
		return Result{}, err
	}
	cc := db.Country(ip)
	if cc == "" {
		return Result{}, notFound(&NotFoundError{IP: ip, Release: m.Release})
	}
	c, ok := CountryInfo(cc)
	if !ok {
		return Result{}, notFound(&NotFoundError{IP: ip, Country: cc, Release: m.Release})
	}
	return Result{
		Geo: stealth.Geo{
			Country:   c.Code,
			Timezone:  c.Timezone,
			Locale:    c.Locale,
			AccuracyM: CountryAccuracyM,
			Source:    ProviderName + ":" + m.Release,
		},
		MultiZone: c.MultiZone,
		Release:   m.Release,
		Stale:     p.stale(m),
	}, nil
}

// Ensure makes a usable copy available: it reads the cached copy, or fetches
// one if there is none (ModeAuto), waiting until ctx ends. Use it to warm the
// provider at startup. A due refresh is started in the background.
func (p *Provider) Ensure(ctx context.Context) (Status, error) {
	_, _, err := p.ensure(ctx, false)
	return p.Status(), err
}

// Refresh asks the source for a newer copy now, regardless of the refresh
// interval (still conditional, so an unchanged file is not transferred), and
// waits for the answer until ctx ends. In ModeNever it only rereads the file.
func (p *Provider) Refresh(ctx context.Context) (Status, error) {
	_, _, err := p.ensure(ctx, true)
	return p.Status(), err
}

// Status reports the current copy.
func (p *Provider) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := Status{
		Path:      p.dataPath(),
		Release:   p.meta.Release,
		FetchedAt: p.meta.FetchedAt,
		CheckedAt: p.meta.CheckedAt,
		Fetching:  p.call != nil,
		LastTry:   p.lastTry,
		LastError: p.lastErr,
	}
	if p.db != nil {
		s.Rows = p.db.Rows()
		s.Stale = p.stale(p.meta)
	}
	return s
}

func (p *Provider) stale(m meta) bool {
	return p.opts.Now().Sub(m.CheckedAt) >= p.opts.RefreshInterval
}

// ensure returns a usable database, starting or joining a fetch as needed.
func (p *Provider) ensure(ctx context.Context, force bool) (*DB, meta, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, meta{}, unavailable("the IP database provider is closed", nil)
	}
	db, m := p.db, p.meta
	if db != nil && !force {
		// A stale copy is refreshed in the background, at most once per
		// back-off period after a failure, and never in ModeNever.
		if p.opts.Mode != ModeNever && p.stale(m) && p.call == nil && p.retryDue() {
			p.start(false)
		}
		p.mu.Unlock()
		return db, m, nil
	}
	c := p.call
	if c == nil {
		if !force && !p.retryDue() {
			// No copy and a recent failure: fail fast instead of hammering
			// the source; Refresh retries at once.
			err := p.lastErr
			p.mu.Unlock()
			return nil, meta{}, err
		}
		c = p.start(force)
	}
	p.mu.Unlock()

	select {
	case <-c.done:
	case <-ctx.Done():
		return nil, meta{}, unavailable("gave up waiting for the IP database: "+ctx.Err().Error(), ctx.Err())
	}
	p.mu.Lock()
	db, m = p.db, p.meta
	p.mu.Unlock()
	switch {
	case db == nil && c.err != nil:
		return nil, meta{}, c.err
	case db == nil:
		return nil, meta{}, unavailable("no IP database is available", nil)
	case force && c.err != nil:
		return db, m, c.err
	}
	return db, m, nil
}

// retryDue reports whether a fetch may start after the last failure: the
// wait doubles from minRetryDelay with each consecutive failure, up to
// RetryInterval. p.mu must be held.
func (p *Provider) retryDue() bool {
	if p.lastErr == nil || p.fails == 0 {
		return true
	}
	wait := p.opts.RetryInterval
	if p.fails < 20 {
		if d := minRetryDelay << (p.fails - 1); d < wait {
			wait = d
		}
	}
	return p.opts.Now().Sub(p.lastTry) >= wait
}

// minRetryDelay is the wait after the first failed fetch.
const minRetryDelay = time.Minute

// start launches the shared fetch. p.mu must be held.
func (p *Provider) start(force bool) *call {
	c := &call{done: make(chan struct{})}
	p.call = c
	p.lastTry = p.opts.Now()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ctx, cancel := context.WithTimeout(p.ctx, p.opts.FetchTimeout)
		err := p.update(ctx, force)
		cancel()
		p.mu.Lock()
		c.err = err
		p.lastErr = err
		if err != nil {
			p.fails++
		} else {
			p.fails = 0
		}
		p.call = nil
		p.mu.Unlock()
		close(c.done)
	}()
	return c
}

// Cached reports the copy in the cache directory from its metadata, without
// reading the database, fetching, locking or writing anything: for a
// diagnostic that must leave the cache as it is. Release is empty when there
// is no usable copy (no metadata, or a data file that is missing or not the
// size the metadata records).
func (p *Provider) Cached() Status {
	s := Status{Path: p.dataPath()}
	m, err := p.readMeta()
	if err != nil || m.Release == "" {
		return s
	}
	fi, err := os.Lstat(p.dataPath())
	if err != nil || !fi.Mode().IsRegular() || (m.Size > 0 && fi.Size() != m.Size) {
		return s
	}
	s.Release, s.Rows, s.FetchedAt, s.CheckedAt = m.Release, m.Rows, m.FetchedAt, m.CheckedAt
	s.Stale = p.stale(m)
	return s
}
