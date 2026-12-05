package pace

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// CodeRateLimitedLocal: the pacing delay would exceed the caller's timeout or
// the wait cap. The hint says when to retry.
const CodeRateLimitedLocal action.Code = "RATE_LIMITED_LOCAL"

// NoticePaced is the notice type added when a call was slowed down by the
// budget or by a server back-off.
const NoticePaced = "stealth.paced"

// Kind is what is being paced.
type Kind string

// Kinds.
const (
	Navigation Kind = "navigation" // a main-frame navigation (open, back, reload, a link click that navigates)
	Action     Kind = "action"     // a page action (click, type, scroll, select, ...)
)

// Level names a preset.
type Level string

// Levels.
const (
	LevelOff      Level = "off"
	LevelStandard Level = "standard"
	LevelStrict   Level = "strict"
)

// Rate is a token bucket: PerMinute tokens are added each minute, up to Burst.
// PerMinute <= 0 means unlimited.
type Rate struct {
	PerMinute float64 `json:"per_minute"`
	Burst     int     `json:"burst"`
}

func (r Rate) limited() bool { return r.PerMinute > 0 }

func (r Rate) burst() float64 { return float64(max(r.Burst, 1)) }

// Config configures a Pacer. Zero durations take the defaults noted.
type Config struct {
	Navigation Rate
	Action     Rate
	// ThinkMin and ThinkMax bound the random pause added to every call.
	ThinkMin, ThinkMax time.Duration
	// MaxWait caps one Wait. A call that would need longer fails with
	// RATE_LIMITED_LOCAL instead of sleeping (default 30 s).
	MaxWait time.Duration
	// BackoffBase is the first back-off after a 429/503 without Retry-After;
	// each further strike doubles it (default 5 s).
	BackoffBase time.Duration
	// BackoffMax caps every back-off, Retry-After included (default 10 min).
	BackoffMax time.Duration
	// DecayAfter forgives one strike after this long without a new one
	// (default 2 min). While a domain has strikes its rates are divided by
	// 2^strikes (at most 8).
	DecayAfter time.Duration
	// Seed makes think times reproducible. 0 picks a random seed.
	Seed uint64
	// Clock is the time source; nil means the real clock.
	Clock Clock
	// MaxDomains bounds the tracked domains; idle ones are forgotten first
	// (default 4096).
	MaxDomains int
}

// Defaults returns the preset for a level.
//
// Navigations follow the design: standard 12 per minute with a burst of 3,
// strict 6 per minute with a burst of 2. Think times match the input
// humanizer's speed modes (fast 100-400 ms, careful 300-1200 ms). Action
// buckets are this package's choice: generous enough never to bother a normal
// task (standard 60/min burst 10, strict 30/min burst 5), they only stop
// runaway loops.
func Defaults(l Level) Config {
	switch l {
	case LevelStandard:
		return Config{Navigation: Rate{12, 3}, Action: Rate{60, 10}, ThinkMin: 100 * time.Millisecond, ThinkMax: 400 * time.Millisecond}
	case LevelStrict:
		return Config{Navigation: Rate{6, 2}, Action: Rate{30, 5}, ThinkMin: 300 * time.Millisecond, ThinkMax: 1200 * time.Millisecond}
	}
	return Config{}
}

// withDefaults fills in defaults and clamps nonsense: negative think times
// become 0, negative or zero caps and back-off settings take their defaults,
// and a ThinkMax below ThinkMin is raised to it. Clamping (not refusing) keeps
// New infallible; a negative value can never shorten a required wait.
func (c Config) withDefaults() Config {
	c.ThinkMin = max(c.ThinkMin, 0)
	c.ThinkMax = max(c.ThinkMax, 0)
	if c.MaxWait <= 0 {
		c.MaxWait = 30 * time.Second
	}
	if c.BackoffBase <= 0 {
		c.BackoffBase = 5 * time.Second
	}
	if c.BackoffMax <= 0 {
		c.BackoffMax = 10 * time.Minute
	}
	if c.DecayAfter <= 0 {
		c.DecayAfter = 2 * time.Minute
	}
	if c.MaxDomains <= 0 {
		c.MaxDomains = 4096
	}
	if c.ThinkMax < c.ThinkMin {
		c.ThinkMax = c.ThinkMin
	}
	if c.Clock == nil {
		c.Clock = realClock{}
	}
	return c
}

// Clock is the time source. Sleep returns early with ctx's error.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// maxPenaltyShift caps the rate slowdown at 2^3 = 8x.
const maxPenaltyShift = 3

type bucket struct {
	tokens float64
	last   time.Time
}

type domainState struct {
	buckets      map[Kind]*bucket
	strikes      int
	lastStrike   time.Time
	blockedUntil time.Time
	lastUsed     time.Time
}

// Pacer paces calls per registrable domain. It is safe for concurrent use.
type Pacer struct {
	cfg Config

	mu      sync.Mutex
	rng     *mrand.Rand
	domains map[string]*domainState
}

// New returns a Pacer for cfg.
func New(cfg Config) *Pacer {
	cfg = cfg.withDefaults()
	seed := cfg.Seed
	if seed == 0 {
		var b [8]byte
		_, _ = rand.Read(b[:])
		seed = binary.LittleEndian.Uint64(b[:])
	}
	return &Pacer{cfg: cfg, rng: mrand.New(mrand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), domains: map[string]*domainState{}}
}

// Off reports whether the pacer never delays anything.
func (p *Pacer) Off() bool {
	return !p.cfg.Navigation.limited() && !p.cfg.Action.limited() && p.cfg.ThinkMax <= 0
}

// Waited reports one Wait.
type Waited struct {
	Domain string `json:"domain"`
	Kind   Kind   `json:"kind"`
	// Slept is the time actually spent waiting.
	Slept time.Duration `json:"slept"`
	// Budget is the part owed to the domain's token bucket, Backoff the part
	// owed to a server back-off, Think the random pause. Their sum is what
	// Wait meant to sleep.
	Budget  time.Duration `json:"budget"`
	Backoff time.Duration `json:"backoff"`
	Think   time.Duration `json:"think"`
}

// Slowed reports whether the budget or a back-off delayed the call (think
// time alone is not worth telling the agent about).
func (w Waited) Slowed() bool { return w.Budget > 0 || w.Backoff > 0 }

// Notice returns the stealth.paced notice for a slowed call, or nil.
func (w Waited) Notice() *action.Notice {
	if !w.Slowed() {
		return nil
	}
	why := "the per-site budget"
	if w.Backoff > w.Budget {
		why = "the site asked us to slow down"
	}
	ms := (w.Budget + w.Backoff + w.Think).Milliseconds()
	return &action.Notice{Type: NoticePaced,
		Text: fmt.Sprintf("Waited %s before this %s on %s (%s).", roundDur(w.Budget+w.Backoff+w.Think), w.Kind, w.Domain, why),
		Data: map[string]any{"domain": w.Domain, "kind": string(w.Kind), "delay_ms": ms,
			"budget_ms": w.Budget.Milliseconds(), "backoff_ms": w.Backoff.Milliseconds()}}
}

func roundDur(d time.Duration) time.Duration {
	if d >= 10*time.Second {
		return d.Round(time.Second)
	}
	return d.Round(100 * time.Millisecond)
}

// Wait blocks until the domain's budget for kind allows another call, plus a
// think time, and reports how long it slept. target is a URL or a host;
// targets without a host (about:blank, data:) are not paced.
//
// Wait never sleeps longer than Config.MaxWait or past ctx's deadline: when
// the budget or a back-off would need longer, it returns at once with a
// RATE_LIMITED_LOCAL error whose hint says when to retry, and consumes
// nothing. If ctx ends during the sleep the reserved slot is given back and
// ctx's error is returned.
func (p *Pacer) Wait(ctx context.Context, target string, kind Kind) (Waited, error) {
	domain := Registrable(target)
	w := Waited{Domain: domain, Kind: kind}
	if domain == "" {
		return w, ctx.Err()
	}
	p.mu.Lock()
	if _, known := p.domains[domain]; !known && p.Off() {
		// Pacing is off and the server never asked us to slow down.
		p.mu.Unlock()
		return w, ctx.Err()
	}
	now := p.cfg.Clock.Now()
	d := p.state(domain, now)
	rate := p.rate(kind)
	var b *bucket
	if rate.limited() {
		b = p.refill(d, kind, rate, now)
		if b.tokens < 1 {
			w.Budget = durationFor(1-b.tokens, p.effective(rate, d))
		}
	}
	if d.blockedUntil.After(now) {
		w.Backoff = d.blockedUntil.Sub(now)
	}
	// A back-off and the bucket overlap in time: count only what the
	// back-off adds on top of the budget.
	if w.Backoff > w.Budget {
		w.Backoff -= w.Budget
	} else {
		w.Backoff = 0
	}
	limit := p.cfg.MaxWait
	if dl, ok := ctx.Deadline(); ok {
		limit = min(limit, dl.Sub(now))
	}
	need := satAdd(w.Budget, w.Backoff)
	if need > limit {
		p.mu.Unlock()
		return w, rateLimited(domain, kind, need, limit)
	}
	w.Think = min(p.think(), limit-need)
	if b != nil {
		b.tokens-- // reserve: later callers queue behind this one
	}
	d.lastUsed = now
	p.mu.Unlock()

	total := satAdd(satAdd(w.Budget, w.Backoff), w.Think)
	start := p.cfg.Clock.Now()
	err := p.cfg.Clock.Sleep(ctx, total)
	w.Slept = p.cfg.Clock.Now().Sub(start)
	if err != nil {
		if b != nil {
			p.mu.Lock()
			b.tokens = math.Min(b.tokens+1, rate.burst())
			p.mu.Unlock()
		}
		return w, err
	}
	return w, nil
}

func rateLimited(domain string, kind Kind, need, limit time.Duration) error {
	retry := need.Round(time.Second)
	if retry < time.Second {
		retry = time.Second
	}
	return action.New(CodeRateLimitedLocal,
		fmt.Sprintf("the next %s on %s must wait %s, longer than the %s allowed for this call", kind, domain, roundDur(need), roundDur(limit)),
		fmt.Sprintf("Retry after %s, or raise the timeout. Reya Browser paces each site so it is not overloaded.", retry))
}

func (p *Pacer) rate(kind Kind) Rate {
	if kind == Navigation {
		return p.cfg.Navigation
	}
	return p.cfg.Action
}

// effective is the rate slowed by the domain's strikes.
func (p *Pacer) effective(r Rate, d *domainState) float64 {
	return r.PerMinute / float64(int(1)<<min(d.strikes, maxPenaltyShift))
}

// maxDuration is the largest representable duration.
const maxDuration = time.Duration(math.MaxInt64)

// durationFor is how long it takes to earn tokens at perMinute. A rate so
// small that the answer does not fit saturates instead of wrapping negative.
func durationFor(tokens, perMinute float64) time.Duration {
	if tokens <= 0 {
		return 0
	}
	x := math.Ceil(tokens / perMinute * float64(time.Minute))
	if math.IsNaN(x) || x >= float64(maxDuration) {
		return maxDuration
	}
	return time.Duration(x)
}

// satAdd adds two non-negative durations, saturating instead of overflowing.
func satAdd(a, b time.Duration) time.Duration {
	if a > maxDuration-b {
		return maxDuration
	}
	return a + b
}

// state returns the domain's state, decaying strikes. The caller holds mu.
func (p *Pacer) state(domain string, now time.Time) *domainState {
	d, ok := p.domains[domain]
	if !ok {
		if len(p.domains) >= p.cfg.MaxDomains {
			p.evict(now)
		}
		d = &domainState{buckets: map[Kind]*bucket{}, lastUsed: now}
		p.domains[domain] = d
	}
	for d.strikes > 0 && now.Sub(d.lastStrike) >= p.cfg.DecayAfter {
		d.strikes--
		d.lastStrike = d.lastStrike.Add(p.cfg.DecayAfter)
	}
	return d
}

func (p *Pacer) refill(d *domainState, kind Kind, r Rate, now time.Time) *bucket {
	b, ok := d.buckets[kind]
	if !ok {
		b = &bucket{tokens: r.burst(), last: now}
		d.buckets[kind] = b
	}
	if el := now.Sub(b.last); el > 0 {
		b.tokens = math.Min(r.burst(), b.tokens+el.Minutes()*p.effective(r, d))
		b.last = now
	}
	return b
}

// evict forgets idle domains (full buckets, no strikes, no back-off), oldest
// first, until there is room. The caller holds mu.
func (p *Pacer) evict(now time.Time) {
	type cand struct {
		name string
		used time.Time
	}
	var idle []cand
	for name, d := range p.domains {
		if d.strikes > 0 || d.blockedUntil.After(now) {
			continue
		}
		full := true
		for k, b := range d.buckets {
			r := p.rate(k)
			if b.tokens+now.Sub(b.last).Minutes()*r.PerMinute < r.burst() {
				full = false
			}
		}
		if full {
			idle = append(idle, cand{name, d.lastUsed})
		}
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].used.Before(idle[j].used) })
	for _, c := range idle {
		if len(p.domains) < p.cfg.MaxDomains {
			return
		}
		delete(p.domains, c.name)
	}
	if len(p.domains) >= p.cfg.MaxDomains {
		// Everything is busy: drop the least recently used anyway.
		var oldest string
		var at time.Time
		for name, d := range p.domains {
			if oldest == "" || d.lastUsed.Before(at) {
				oldest, at = name, d.lastUsed
			}
		}
		delete(p.domains, oldest)
	}
}

// think draws a think time: the mean of two uniform draws over
// [ThinkMin, ThinkMax], so values cluster around the middle like a person's
// rather than spreading evenly. The caller holds mu.
func (p *Pacer) think() time.Duration {
	lo, hi := p.cfg.ThinkMin, p.cfg.ThinkMax
	if hi <= 0 {
		return 0
	}
	u := (p.rng.Float64() + p.rng.Float64()) / 2
	return lo + time.Duration(u*float64(hi-lo))
}

// ObserveStatus tells the pacer how the server answered. A 429 or 503 is a
// strike: the domain is blocked for Retry-After (seconds or an HTTP date) or,
// without one, for BackoffBase doubled per recent strike, never more than
// BackoffMax, and its rates are slowed until the strikes decay. It returns
// the back-off applied and whether the status counted.
func (p *Pacer) ObserveStatus(target string, status int, retryAfter string) (time.Duration, bool) {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return 0, false
	}
	domain := Registrable(target)
	if domain == "" {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.cfg.Clock.Now()
	d := p.state(domain, now)
	// Settle the buckets at the old rate before the penalty applies.
	for k := range d.buckets {
		p.refill(d, k, p.rate(k), now)
	}
	// Strikes stop at the largest slowdown (8x), so the slowdown is gone
	// within maxPenaltyShift*DecayAfter of the last 429/503.
	d.strikes = min(d.strikes+1, maxPenaltyShift)
	d.lastStrike = now
	delay, ok := ParseRetryAfter(retryAfter, now)
	if !ok {
		delay = p.cfg.BackoffBase
		for i := 1; i < d.strikes && delay < p.cfg.BackoffMax; i++ {
			if delay > maxDuration/2 {
				delay = maxDuration
				break
			}
			delay *= 2
		}
	}
	delay = max(min(delay, p.cfg.BackoffMax), 0)
	if until := now.Add(delay); until.After(d.blockedUntil) {
		d.blockedUntil = until
	}
	return delay, true
}

// ParseRetryAfter parses a Retry-After value: delay-seconds or an HTTP date
// (IMF-fixdate, RFC 850 or asctime). A date in the past gives 0. A
// delay-seconds value too large to represent saturates at the largest
// duration (callers cap it).
func ParseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if isDigits(v) {
		const maxSecs = uint64(math.MaxInt64 / int64(time.Second))
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n > maxSecs {
			return maxDuration, true // 1*DIGIT, just enormous
		}
		return time.Duration(n) * time.Second, true
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}
	return max(t.Sub(now), 0), true
}

// Budget is a domain's current allowance for one kind of call.
type Budget struct {
	Domain string `json:"domain"`
	Kind   Kind   `json:"kind"`
	// Tokens is how many calls can go now without waiting (may be fractional
	// or negative while calls are queued).
	Tokens float64 `json:"tokens"`
	Burst  int     `json:"burst"`
	// PerMinute is the current refill rate, after any slowdown.
	PerMinute float64 `json:"per_minute"`
	// Slowdown is the factor the rate is divided by (1 = normal).
	Slowdown int `json:"slowdown"`
	// NextIn is how long the next call would wait, think time excluded.
	NextIn time.Duration `json:"next_in"`
	// BackoffUntil is set while the server asked us to wait.
	BackoffUntil time.Time `json:"backoff_until,omitzero"`
	Unlimited    bool      `json:"unlimited,omitempty"`
}

// Budget reports the allowance for target's domain and kind, without
// consuming anything.
func (p *Pacer) Budget(target string, kind Kind) Budget {
	domain := Registrable(target)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.budgetLocked(domain, kind, p.cfg.Clock.Now())
}

func (p *Pacer) budgetLocked(domain string, kind Kind, now time.Time) Budget {
	r := p.rate(kind)
	out := Budget{Domain: domain, Kind: kind, Burst: r.Burst, Slowdown: 1, Unlimited: !r.limited()}
	d, ok := p.domains[domain]
	if !ok {
		out.Tokens, out.PerMinute = r.burst(), r.PerMinute
		return out
	}
	for d.strikes > 0 && now.Sub(d.lastStrike) >= p.cfg.DecayAfter {
		d.strikes--
		d.lastStrike = d.lastStrike.Add(p.cfg.DecayAfter)
	}
	out.Slowdown = 1 << min(d.strikes, maxPenaltyShift)
	if r.limited() {
		b := p.refill(d, kind, r, now)
		out.Tokens, out.PerMinute = b.tokens, p.effective(r, d)
		if b.tokens < 1 {
			out.NextIn = durationFor(1-b.tokens, out.PerMinute)
		}
	}
	if d.blockedUntil.After(now) {
		out.BackoffUntil = d.blockedUntil
		out.NextIn = max(out.NextIn, d.blockedUntil.Sub(now))
	}
	return out
}

// Budgets reports every tracked domain's allowance for both kinds, sorted by
// domain.
func (p *Pacer) Budgets() []Budget {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.cfg.Clock.Now()
	names := make([]string, 0, len(p.domains))
	for n := range p.domains {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []Budget
	for _, n := range names {
		out = append(out, p.budgetLocked(n, Navigation, now), p.budgetLocked(n, Action, now))
	}
	return out
}

// Registrable returns the registrable domain (eTLD+1) a URL or host belongs
// to, lower-cased: "https://www.Shop.example.co.uk/x" gives
// "example.co.uk". IP addresses and single-label hosts are returned as they
// are; a public suffix on its own is returned unchanged. Targets without a
// host give "".
func Registrable(target string) string {
	h := strings.TrimSpace(target)
	switch {
	case net.ParseIP(strings.Trim(h, "[]")) != nil:
		// a bare IP address
	case strings.Contains(h, "://") || strings.HasPrefix(h, "//"):
		u, err := url.Parse(h)
		if err != nil {
			return ""
		}
		h = u.Hostname()
	default:
		if host, port, err := net.SplitHostPort(h); err == nil && isDigits(port) {
			h = host
		} else if strings.Contains(h, ":") {
			return "" // about:blank, data:, javascript:, mailto: ... have no host
		}
	}
	h = strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
	if h == "" || strings.ContainsAny(h, "/ @") {
		return ""
	}
	if net.ParseIP(h) != nil {
		return h
	}
	// Key by the ASCII form: browsers report punycode, agents may type
	// Unicode, and both must share one budget.
	if a, err := idna.Lookup.ToASCII(h); err == nil && a != "" {
		h = strings.ToLower(a)
	} else if !isASCIIString(h) {
		return ""
	}
	if !strings.Contains(h, ".") {
		return h
	}
	r, err := publicsuffix.EffectiveTLDPlusOne(h)
	if err != nil {
		return h
	}
	return r
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
