package pace

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// fakeClock advances only when something sleeps on it.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
	// cancelAfter, when set, makes Sleep stop after that long with ctx's
	// error, as if the caller gave up mid-wait.
	cancelAfter time.Duration
	// frozen makes Sleep return at once without moving time.
	frozen bool
}

// newFakeClock starts at the real time (whole seconds), so real context
// deadlines computed from it are in the future.
func newFakeClock() *fakeClock { return &fakeClock{now: time.Now().Truncate(time.Second)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelAfter > 0 && d > c.cancelAfter {
		c.now = c.now.Add(c.cancelAfter)
		return context.Canceled
	}
	if !c.frozen {
		c.now = c.now.Add(d)
	}
	return nil
}

func newTestPacer(l Level, clk *fakeClock, seed uint64) *Pacer {
	cfg := Defaults(l)
	cfg.Clock, cfg.Seed = clk, seed
	return New(cfg)
}

// newExactPacer has no think time, so budgets can be checked exactly.
func newExactPacer(l Level, clk *fakeClock) *Pacer {
	cfg := Defaults(l)
	cfg.Clock, cfg.Seed, cfg.ThinkMin, cfg.ThinkMax = clk, 1, 0, 0
	return New(cfg)
}

// Twenty navigations to one site in a row: standard takes at least a minute,
// strict at least 140 s, off adds nothing; slowed calls carry a notice and
// the delays are jittered.
func TestNavigationBudgetPerLevel(t *testing.T) {
	for _, c := range []struct {
		level    Level
		minTotal time.Duration
		maxTotal time.Duration
	}{
		{LevelStandard, 60 * time.Second, 95 * time.Second},
		{LevelStrict, 140 * time.Second, 200 * time.Second},
		{LevelOff, 0, 0},
	} {
		clk := newFakeClock()
		p := newTestPacer(c.level, clk, 42)
		var total time.Duration
		notices := 0
		delays := map[time.Duration]bool{}
		for range 20 {
			w, err := p.Wait(context.Background(), "https://a.test/page", Navigation)
			if err != nil {
				t.Fatalf("%s: %v", c.level, err)
			}
			total += w.Slept
			if n := w.Notice(); n != nil {
				notices++
				if n.Type != NoticePaced || n.Data["domain"] != "a.test" {
					t.Errorf("notice %+v", n)
				}
			}
			delays[w.Slept] = true
		}
		if total < c.minTotal || total > c.maxTotal {
			t.Errorf("%s: 20 navigations took %s, want %s..%s", c.level, total, c.minTotal, c.maxTotal)
		}
		if c.level == LevelOff {
			if notices != 0 || !p.Off() {
				t.Errorf("off: %d notices", notices)
			}
			continue
		}
		burst := Defaults(c.level).Navigation.Burst
		if notices != 20-burst {
			t.Errorf("%s: %d notices, want %d", c.level, notices, 20-burst)
		}
		if len(delays) < 10 {
			t.Errorf("%s: delays not jittered (%d distinct)", c.level, len(delays))
		}
	}
}

func TestDomainsAndKindsAreIndependent(t *testing.T) {
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk)
	ctx := context.Background()
	for range 3 {
		p.Wait(ctx, "https://www.a.test/", Navigation)
	}
	// a.test's navigation budget is spent; its subdomain shares it, b.test and
	// actions do not.
	if b := p.Budget("https://shop.a.test/x", Navigation); b.Tokens >= 1 || b.NextIn != 5*time.Second {
		t.Errorf("subdomain budget %+v", b)
	}
	for _, c := range []struct {
		target string
		kind   Kind
	}{{"https://b.test/", Navigation}, {"https://a.test/", Action}} {
		w, err := p.Wait(ctx, c.target, c.kind)
		if err != nil || w.Slowed() {
			t.Errorf("%s %s slowed: %+v %v", c.target, c.kind, w, err)
		}
	}
	// Hostless targets are not paced.
	if w, _ := p.Wait(ctx, "about:blank", Navigation); w.Domain != "" || w.Slept != 0 {
		t.Errorf("about:blank %+v", w)
	}
	bs := p.Budgets()
	if len(bs) != 4 || bs[0].Domain != "a.test" || bs[2].Domain != "b.test" {
		t.Errorf("budgets %+v", bs)
	}
}

func TestRegistrable(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.Shop.example.co.uk/x?y": "example.co.uk",
		"http://a.b.c.example.com:8080/":     "example.com",
		"example.com":                        "example.com",
		"example.com:443":                    "example.com",
		"WWW.EXAMPLE.COM.":                   "example.com",
		"http://localhost:3000/":             "localhost",
		"localhost:3000":                     "localhost",
		"http://127.0.0.1:9/":                "127.0.0.1",
		"http://[::1]:9/":                    "::1",
		"::1":                                "::1",
		"https://user:pw@app.test/":          "app.test",
		"co.uk":                              "co.uk",
		"about:blank":                        "",
		"data:text/html,hi":                  "",
		"javascript:void(0)":                 "",
		"":                                   "",
	} {
		if got := Registrable(in); got != want {
			t.Errorf("Registrable(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWaitCapAndDeadline(t *testing.T) {
	clk := newFakeClock()
	cfg := Defaults(LevelStandard)
	cfg.Clock, cfg.Seed, cfg.ThinkMin, cfg.ThinkMax = clk, 7, 0, 0
	cfg.MaxWait = 3 * time.Second
	p := New(cfg)
	ctx := context.Background()
	for range 3 {
		p.Wait(ctx, "a.test", Navigation)
	}
	// The next navigation needs 5 s: over the 3 s cap.
	before := clk.Now()
	w, err := p.Wait(ctx, "a.test", Navigation)
	if action.CodeOf(err) != CodeRateLimitedLocal || w.Slept != 0 || clk.Now() != before {
		t.Fatalf("want an immediate RATE_LIMITED_LOCAL, got %+v %v", w, err)
	}
	var ae *action.Error
	errors.As(err, &ae)
	if ae.Hint == "" || !contains(ae.Hint, "Retry after 5s") {
		t.Errorf("hint %q", ae.Hint)
	}
	// Nothing was consumed: after 5 s exactly one token is back.
	clk.Advance(5 * time.Second)
	if b := p.Budget("a.test", Navigation); math.Abs(b.Tokens-1) > 1e-6 {
		t.Errorf("tokens %v after refusal", b.Tokens)
	}
	// A context deadline shorter than the delay is refused the same way.
	p2 := newExactPacer(LevelStandard, clk)
	for range 3 {
		p2.Wait(ctx, "a.test", Navigation)
	}
	dctx, cancel := context.WithDeadline(ctx, clk.Now().Add(2*time.Second))
	defer cancel()
	if _, err := p2.Wait(dctx, "a.test", Navigation); action.CodeOf(err) != CodeRateLimitedLocal {
		t.Errorf("deadline: %v", err)
	}
}

func TestWaitHonoursCancellation(t *testing.T) {
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk)
	ctx := context.Background()
	for range 3 {
		p.Wait(ctx, "a.test", Navigation)
	}
	tokens := p.Budget("a.test", Navigation).Tokens
	clk.cancelAfter = time.Second
	w, err := p.Wait(ctx, "a.test", Navigation)
	if !errors.Is(err, context.Canceled) || w.Slept != time.Second {
		t.Fatalf("got %+v %v", w, err)
	}
	// The reserved slot was handed back (plus a second's refill).
	got := p.Budget("a.test", Navigation).Tokens
	if want := tokens + 1.0/60*12; math.Abs(got-want) > 1e-6 {
		t.Errorf("tokens %v, want %v", got, want)
	}
	clk.cancelAfter = 0
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Wait(cctx, "b.test", Action); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: %v", err)
	}
}

func TestRealClockSleepsAndCancels(t *testing.T) {
	p := New(Config{ThinkMin: 20 * time.Millisecond, ThinkMax: 20 * time.Millisecond, Seed: 1})
	start := time.Now()
	w, err := p.Wait(context.Background(), "a.test", Action)
	if err != nil || w.Think != 20*time.Millisecond || time.Since(start) < 20*time.Millisecond {
		t.Errorf("%+v %v %s", w, err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	p2 := New(Config{ThinkMin: time.Hour, ThinkMax: time.Hour, MaxWait: 2 * time.Hour, Seed: 1})
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	start = time.Now()
	if _, err := p2.Wait(ctx, "a.test", Action); !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Errorf("cancel during sleep: %v after %s", err, time.Since(start))
	}
}

func TestThinkTimeDistribution(t *testing.T) {
	draw := func(seed uint64, n int) []time.Duration {
		clk := newFakeClock()
		p := New(Config{ThinkMin: 100 * time.Millisecond, ThinkMax: 400 * time.Millisecond, Seed: seed, Clock: clk})
		out := make([]time.Duration, n)
		for i := range out {
			w, _ := p.Wait(context.Background(), "a.test", Action)
			out[i] = w.Think
		}
		return out
	}
	a, b, c := draw(99, 2000), draw(99, 2000), draw(100, 2000)
	same, sum, sq := true, 0.0, 0.0
	for i := range a {
		if a[i] != b[i] {
			t.Fatal("same seed gave different think times")
		}
		if a[i] != c[i] {
			same = false
		}
		if a[i] < 100*time.Millisecond || a[i] > 400*time.Millisecond {
			t.Fatalf("think time %s out of range", a[i])
		}
		ms := float64(a[i].Milliseconds())
		sum += ms
		sq += ms * ms
	}
	if same {
		t.Error("different seeds gave the same sequence")
	}
	mean := sum / float64(len(a))
	sd := math.Sqrt(sq/float64(len(a)) - mean*mean)
	// Mean of two uniforms over [100, 400]: mean 250, sd 300/sqrt(24) ~ 61.
	if math.Abs(mean-250) > 8 || sd < 50 || sd > 72 {
		t.Errorf("mean %.1f ms, sd %.1f ms", mean, sd)
	}
	// The middle third is denser than either outer third (triangular shape).
	var mid int
	for _, d := range a {
		if d >= 200*time.Millisecond && d < 300*time.Millisecond {
			mid++
		}
	}
	if mid < len(a)/2 {
		t.Errorf("only %d of %d in the middle third", mid, len(a))
	}
	// Think time never pushes a call past its deadline.
	clk := &fakeClock{now: time.Now()}
	p := New(Config{ThinkMin: time.Second, ThinkMax: time.Second, Clock: clk, Seed: 1})
	ctx, cancel := context.WithDeadline(context.Background(), clk.Now().Add(300*time.Millisecond))
	defer cancel()
	if w, err := p.Wait(ctx, "a.test", Action); err != nil || w.Think != 300*time.Millisecond {
		t.Errorf("trimmed think: %+v %v", w, err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"120":                            120 * time.Second,
		" 0 ":                            0,
		"Fri, 04 Dec 2026 12:01:30 GMT":  90 * time.Second,
		"Friday, 04-Dec-26 12:00:10 GMT": 10 * time.Second,
		"Fri Dec  4 12:00:05 2026":       5 * time.Second,
		"Fri, 04 Dec 2026 11:00:00 GMT":  0, // in the past
		"99999999999999999999999":        0, // overflow: rejected below
	} {
		got, ok := ParseRetryAfter(in, now)
		if in == "99999999999999999999999" {
			// Valid delay-seconds, just enormous: saturates (callers cap it).
			if !ok || got != maxDuration {
				t.Errorf("overflowing value: %s %v", got, ok)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("ParseRetryAfter(%q) = %s, %v; want %s", in, got, ok, want)
		}
	}
	if d, ok := ParseRetryAfter("9223372036", now); !ok || d <= 0 {
		t.Errorf("huge seconds: %s %v", d, ok)
	}
	for _, bad := range []string{"", "-5", "1.5", "soon", "Fri, 32 Dec 2026"} {
		if _, ok := ParseRetryAfter(bad, now); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestBackoffAndDecay(t *testing.T) {
	clk := newFakeClock()
	p := newTestPacer(LevelStandard, clk, 5)
	ctx := context.Background()
	if _, ok := p.ObserveStatus("https://a.test/", 200, ""); ok {
		t.Error("200 counted")
	}
	// 429 with Retry-After in seconds.
	d, ok := p.ObserveStatus("https://www.a.test/x", 429, "20")
	if !ok || d != 20*time.Second {
		t.Fatalf("backoff %s %v", d, ok)
	}
	w, err := p.Wait(ctx, "a.test", Action)
	if err != nil || w.Backoff != 20*time.Second || w.Notice() == nil {
		t.Fatalf("wait during backoff: %+v %v", w, err)
	}
	if b := p.Budget("a.test", Action); b.Slowdown != 2 || b.PerMinute != 30 {
		t.Errorf("after one strike: %+v", b)
	}
	// Without Retry-After: base doubled per strike, capped.
	d2, _ := p.ObserveStatus("a.test", 503, "")
	d3, _ := p.ObserveStatus("a.test", 503, "")
	if d2 != 10*time.Second || d3 != 20*time.Second {
		t.Errorf("exponential backoff %s %s", d2, d3)
	}
	d4, _ := p.ObserveStatus("a.test", 429, "86400")
	if d4 != 10*time.Minute {
		t.Errorf("Retry-After not capped: %s", d4)
	}
	if b := p.Budget("a.test", Navigation); b.Slowdown != 8 || b.BackoffUntil.IsZero() {
		t.Errorf("after four strikes: %+v", b)
	}
	// Date form.
	// (The HTTP date has whole seconds; earlier think time left the clock
	// mid-second.)
	if d, _ := p.ObserveStatus("c.test", 429, clk.Now().Add(45*time.Second).UTC().Format(http.TimeFormat)); d <= 44*time.Second || d > 45*time.Second {
		t.Errorf("date form %s", d)
	}
	// A back-off longer than the cap is refused, not slept.
	if _, err := p.Wait(ctx, "a.test", Action); action.CodeOf(err) != CodeRateLimitedLocal {
		t.Errorf("long backoff: %v", err)
	}
	// Strikes decay one per DecayAfter (2 min) back to normal.
	clk.Advance(10*time.Minute + time.Second)
	if b := p.Budget("a.test", Action); b.Slowdown != 1 || !b.BackoffUntil.IsZero() || b.NextIn != 0 {
		t.Errorf("after decay: %+v", b)
	}
	clk2 := newFakeClock()
	p2 := newTestPacer(LevelStandard, clk2, 5)
	p2.ObserveStatus("a.test", 429, "1")
	p2.ObserveStatus("a.test", 429, "1")
	clk2.Advance(2*time.Minute + time.Second)
	if b := p2.Budget("a.test", Action); b.Slowdown != 2 {
		t.Errorf("one strike should remain after one decay period: %+v", b)
	}
}

func TestConcurrentWaitsQueue(t *testing.T) {
	clk := newFakeClock()
	clk.frozen = true
	p := newExactPacer(LevelStandard, clk)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var budget time.Duration
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := p.Wait(context.Background(), "a.test", Navigation)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			budget += w.Budget
			mu.Unlock()
		}()
	}
	wg.Wait()
	// Three go at once, the other three queue behind reserved slots at 5,
	// 10 and 15 s; the queue never collapses to everyone waiting 5 s.
	if budget != 30*time.Second {
		t.Errorf("queued budget %s, want 30s", budget)
	}
}

func TestEviction(t *testing.T) {
	clk := newFakeClock()
	cfg := Defaults(LevelStandard)
	cfg.Clock, cfg.Seed, cfg.MaxDomains = clk, 1, 3
	p := New(cfg)
	for _, d := range []string{"a.test", "b.test", "c.test", "d.test", "e.test"} {
		p.Wait(context.Background(), d, Action)
		clk.Advance(time.Minute)
	}
	if n := len(p.Budgets()) / 2; n > 3 {
		t.Errorf("%d domains tracked, max 3", n)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || len(s) >= len(sub) && (s[:len(sub)] == sub || contains(s[1:], sub))
}
