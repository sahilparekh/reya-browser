package pace

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- Token buckets -------------------------------------------------------------

// Burst first, then one call per 60/PerMinute seconds; a long idle period
// refills only up to the burst.
func TestReviewBucketArithmetic(t *testing.T) {
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk) // 12/min, burst 3
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		w, err := p.Wait(ctx, "https://a.test/", Navigation)
		if err != nil || w.Budget != 0 {
			t.Fatalf("burst call %d: %+v %v", i, w, err)
		}
	}
	w, err := p.Wait(ctx, "https://a.test/", Navigation)
	if err != nil || w.Budget != 5*time.Second {
		t.Fatalf("fourth call waited %s (%v), want 5s", w.Budget, err)
	}
	clk.Advance(1000 * time.Hour)
	b := p.Budget("https://a.test/", Navigation)
	if b.Tokens != 3 {
		t.Errorf("after a long idle period tokens = %v, want the burst", b.Tokens)
	}
	// Zero, negative and NaN rates are unlimited; a zero burst acts as 1.
	for _, r := range []Rate{{0, 5}, {-3, 5}, {math.NaN(), 1}} {
		cfg := Config{Navigation: r, Clock: newFakeClock(), Seed: 1}
		q := New(cfg)
		for i := 0; i < 100; i++ {
			if w, err := q.Wait(ctx, "a.test", Navigation); err != nil || w.Budget != 0 {
				t.Fatalf("rate %+v: %+v %v", r, w, err)
			}
		}
	}
	q := New(Config{Navigation: Rate{60, 0}, Clock: newFakeClock(), Seed: 1})
	q.Wait(ctx, "a.test", Navigation)
	if w, _ := q.Wait(ctx, "a.test", Navigation); w.Budget != time.Second {
		t.Errorf("burst 0: second call waited %s, want 1s", w.Budget)
	}
}

// A cancelled Wait gives its reservation back exactly once; a refused Wait
// consumes nothing.
func TestReviewCancelledWaitRefundsOnce(t *testing.T) {
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		p.Wait(ctx, "a.test", Navigation)
	}
	before := p.Budget("a.test", Navigation).Tokens
	clk.cancelAfter = time.Second
	if _, err := p.Wait(ctx, "a.test", Navigation); err == nil {
		t.Fatal("wait was not cancelled")
	}
	clk.cancelAfter = 0
	after := p.Budget("a.test", Navigation)
	// One second passed: 0.2 tokens were earned; the slot came back.
	if math.Abs(after.Tokens-(before+0.2)) > 1e-9 {
		t.Errorf("tokens %v after a cancelled wait, want %v", after.Tokens, before+0.2)
	}
	// Refused calls (over the cap) take nothing.
	tight, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	for i := 0; i < 5; i++ {
		if _, err := p.Wait(tight, "a.test", Navigation); err == nil {
			t.Fatal("tight deadline accepted")
		}
	}
	if got := p.Budget("a.test", Navigation).Tokens; math.Abs(got-after.Tokens) > 1e-9 {
		t.Errorf("refused waits consumed tokens: %v -> %v", after.Tokens, got)
	}
}

// Wait never plans a sleep longer than MaxWait or the context deadline, think
// time included.
func TestReviewNeverSleepsPastCap(t *testing.T) {
	clk := newFakeClock()
	cfg := Defaults(LevelStrict)
	cfg.Clock, cfg.Seed, cfg.MaxWait = clk, 7, 12*time.Second
	p := New(cfg)
	for i := 0; i < 200; i++ {
		w, err := p.Wait(context.Background(), "a.test", Navigation)
		if err != nil {
			clk.Advance(3 * time.Second)
			continue
		}
		if total := w.Budget + w.Backoff + w.Think; total > cfg.MaxWait || w.Slept > cfg.MaxWait {
			t.Fatalf("call %d planned %s, slept %s, cap %s", i, total, w.Slept, cfg.MaxWait)
		}
	}
}

// Many concurrent waiters on one domain, with server answers interleaved,
// stay consistent under the race detector and every successful call is
// spaced by the budget.
func TestReviewConcurrentWaiters(t *testing.T) {
	clk := newFakeClock()
	clk.frozen = true
	cfg := Defaults(LevelStandard)
	cfg.Clock, cfg.Seed, cfg.MaxWait = clk, 3, time.Hour
	p := New(cfg)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var budgets []time.Duration
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w, err := p.Wait(context.Background(), fmt.Sprintf("https://www%d.a.test/", i%3), Navigation)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			budgets = append(budgets, w.Budget)
			mu.Unlock()
			if i%10 == 0 {
				p.ObserveStatus("https://a.test/", 200, "")
				_ = p.Budgets()
			}
		}(i)
	}
	wg.Wait()
	// With a frozen clock every waiter queues: the k-th waits (k-2)*5s.
	seen := map[time.Duration]bool{}
	for _, b := range budgets {
		if seen[b] && b != 0 {
			t.Errorf("two waiters share the slot at %s", b)
		}
		seen[b] = true
	}
	if b := p.Budget("a.test", Navigation); math.Abs(b.Tokens-(3-40)) > 1e-9 {
		t.Errorf("tokens %v, want %v", b.Tokens, 3-40)
	}
}

// --- Back-off and Retry-After --------------------------------------------------

func TestReviewParseRetryAfterEdges(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"0":                              0,
		" 120 ":                          2 * time.Minute,
		"Fri, 04 Dec 2026 12:01:00 GMT":  time.Minute,
		"Fri, 04 Dec 2026 11:00:00 GMT":  0,                // past
		"Friday, 04-Dec-26 12:00:30 GMT": 30 * time.Second, // RFC 850
		"Fri Dec  4 12:00:10 2026":       10 * time.Second, // asctime
		"Sat, 04 Dec 2100 12:00:00 GMT":  time.Date(2100, 12, 4, 12, 0, 0, 0, time.UTC).Sub(now),
	} {
		got, ok := ParseRetryAfter(in, now)
		if !ok || got != want {
			t.Errorf("%q: %s %v, want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "-5", "1.5", "+5", "soon", "5s", "0x10", "1e3"} {
		if _, ok := ParseRetryAfter(in, now); ok {
			t.Errorf("%q accepted", in)
		}
	}
	// A huge but valid number saturates instead of overflowing.
	if d, ok := ParseRetryAfter("18446744073709551615", now); !ok || d <= 0 {
		t.Errorf("max uint64: %s %v", d, ok)
	}
	// The pacer caps every back-off, a far-future date included.
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk)
	if d, _ := p.ObserveStatus("a.test", 429, "Sat, 04 Dec 2100 12:00:00 GMT"); d != 10*time.Minute {
		t.Errorf("far-future date gave %s", d)
	}
	if d, _ := p.ObserveStatus("b.test", 503, "-1"); d != 5*time.Second {
		t.Errorf("garbage gave %s, want the base back-off", d)
	}
}

// A delay-seconds value too large for uint64 is a valid Retry-After (RFC 9110
// delay-seconds is 1*DIGIT) asking for a very long pause, but it is treated as
// garbage and replaced by the 5 s base back-off instead of the cap.
func TestReviewRetryAfterOverflowIgnored(t *testing.T) {
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk)
	d, _ := p.ObserveStatus("a.test", 429, "99999999999999999999999")
	if d != 10*time.Minute {
		t.Errorf("an enormous Retry-After gave a %s back-off, want the 10m cap", d)
	}
}

// Strikes are never capped: each 429 adds one and only one is forgiven per
// DecayAfter. A server that answers 429 with "Retry-After: 1" for ten minutes
// leaves the domain slowed 8x for hours after it recovered.
func TestReviewStrikesUnbounded(t *testing.T) {
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk)
	for i := 0; i < 600; i++ {
		p.ObserveStatus("https://api.test/", 429, "1")
		clk.Advance(time.Second)
	}
	clk.Advance(time.Hour)
	if b := p.Budget("https://api.test/", Navigation); b.Slowdown != 1 {
		t.Errorf("an hour after the last 429 the domain is still slowed %dx", b.Slowdown)
	}
}

// --- Domain keying ----------------------------------------------------------------

func TestReviewRegistrableEdges(t *testing.T) {
	for in, want := range map[string]string{
		"https://WWW.Example.CO.UK:8443/x?y#z": "example.co.uk",
		"example.com.":                         "example.com",
		"example.com:8080":                     "example.com",
		"[::1]:9222":                           "::1",
		"http://[::1]:9222/json":               "::1",
		"::1":                                  "::1",
		"127.0.0.1:80":                         "127.0.0.1",
		"http://10.0.0.1/":                     "10.0.0.1",
		"localhost":                            "localhost",
		"http://localhost:3000/":               "localhost",
		"co.uk":                                "co.uk",
		"https://a.b.internal/":                "b.internal",
		"https://user:pw@shop.example.com/":    "example.com",
		"about:blank":                          "",
		"data:text/html,hi":                    "",
		"javascript:alert(1)":                  "",
		"mailto:a@example.com":                 "",
		"":                                     "",
		"   ":                                  "",
		"http://":                              "",
		"file:///etc/passwd":                   "",
		"example.com:abc":                      "",
	} {
		if got := Registrable(in); got != want {
			t.Errorf("Registrable(%q) = %q, want %q", in, got, want)
		}
	}
}

// Unicode and punycode spellings of one host are different keys, so a
// back-off recorded under the final URL (browsers report punycode) does not
// apply to the next request that names the host in Unicode.
func TestReviewIDNKeying(t *testing.T) {
	if a, b := Registrable("https://bücher.de/"), Registrable("https://xn--bcher-kva.de/"); a != b {
		t.Errorf("one site, two keys: %q and %q", a, b)
	}
	clk := newFakeClock()
	p := newExactPacer(LevelStandard, clk)
	p.ObserveStatus("https://xn--bcher-kva.de/", 429, "60")
	if b := p.Budget("https://bücher.de/", Navigation); b.BackoffUntil.IsZero() {
		t.Error("back-off for the punycode host does not apply to its Unicode spelling")
	}
}

// The domain map stays bounded.
func TestReviewDomainMapBounded(t *testing.T) {
	clk := newFakeClock()
	cfg := Defaults(LevelStandard)
	cfg.Clock, cfg.Seed, cfg.MaxDomains, cfg.ThinkMin, cfg.ThinkMax = clk, 1, 50, 0, 0
	p := New(cfg)
	for i := 0; i < 2000; i++ {
		p.Wait(context.Background(), fmt.Sprintf("https://site%d.test/", i), Navigation)
		if i%7 == 0 {
			p.ObserveStatus(fmt.Sprintf("https://site%d.test/", i), 429, "")
		}
	}
	if n := len(p.Budgets()) / 2; n > 50 {
		t.Errorf("%d domains tracked, cap 50", n)
	}
}

// Think time stays within its bounds.
func TestReviewThinkBounds(t *testing.T) {
	cfg := Config{ThinkMin: 100 * time.Millisecond, ThinkMax: 400 * time.Millisecond, Seed: 9, Clock: newFakeClock()}
	p := New(cfg)
	for i := 0; i < 10000; i++ {
		d := p.think()
		if d < cfg.ThinkMin || d > cfg.ThinkMax {
			t.Fatalf("think %s outside [%s, %s]", d, cfg.ThinkMin, cfg.ThinkMax)
		}
	}
	// ThinkMax below ThinkMin is raised to it.
	q := New(Config{ThinkMin: time.Second, ThinkMax: time.Millisecond, Clock: newFakeClock()})
	if d := q.think(); d != time.Second {
		t.Errorf("inverted bounds gave %s", d)
	}
}

// A negative ThinkMin is not rejected; the "think time" then subtracts from
// the budget and calls go out sooner than the bucket allows.
func TestReviewNegativeThinkShortensBudget(t *testing.T) {
	clk := newFakeClock()
	cfg := Defaults(LevelStandard)
	cfg.Clock, cfg.Seed, cfg.ThinkMin, cfg.ThinkMax = clk, 1, -4*time.Second, time.Millisecond
	p := New(cfg)
	for i := 0; i < 3; i++ {
		p.Wait(context.Background(), "a.test", Navigation)
	}
	w, err := p.Wait(context.Background(), "a.test", Navigation)
	if err != nil {
		t.Fatal(err)
	}
	if w.Slept < w.Budget {
		t.Errorf("slept %s although the budget required %s", w.Slept, w.Budget)
	}
}

// --- Classification ------------------------------------------------------------

func obs(url string, status int, text string) Observation {
	return Observation{URL: url, RequestedURL: url, Status: status, Text: text, Header: http.Header{},
		Now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
}

// Ordinary pages that mention wall wording, real sign-in pages asked for
// directly, and pages that load captcha scripts only are not walls.
func TestReviewNoFalsePositives(t *testing.T) {
	long := strings.Repeat("An ordinary paragraph of article text that goes on for a while. ", 80)
	cases := map[string]Observation{}
	o := obs("https://blog.test/post", 200, long+" We may ask you to verify you are human. Are you a robot? Press and hold. Too many requests.")
	cases["long article quoting walls"] = o
	o = obs("https://app.test/login", 200, "Sign in to continue to App. Please log in.")
	o.PasswordField = true
	cases["sign-in page asked for"] = o
	o = obs("https://shop.test/contact", 200, "Contact us. Name, email, message.")
	o.ScriptURLs = []string{"https://www.google.com/recaptcha/api.js?render=KEY", "https://challenges.cloudflare.com/turnstile/v0/api.js"}
	o.FrameURLs = []string{"https://www.google.com/recaptcha/api2/anchor?ar=1&k=KEY&size=invisible"}
	cases["invisible captcha only"] = o
	o = obs("https://spa.test/", 200, "")
	o.Title = "Just a moment..."
	o.Header.Set("Server", "cloudflare")
	cases["spa loading title on cloudflare"] = o
	o = obs("https://api.test/v1", 503, "Service temporarily unavailable for maintenance.")
	cases["plain 503"] = o
	o = obs("https://docs.test/http/429", 200, "HTTP 429 Too Many Requests means the client sent too many requests.")
	cases["docs about 429"] = o
	for name, o := range cases {
		if v := Classify(o); v.Wall() {
			t.Errorf("%s: %s/%s %.2f %v", name, v.Kind, v.Vendor, v.Confidence, v.Evidence)
		}
	}
}

// A short page on a Cloudflare-proxied site (Server: cloudflare is on every
// such response) that merely contains "verify you are human" scores
// 1 - 0.9*0.55 = 0.505 and is reported as a Cloudflare challenge.
func TestReviewCloudflareSiteWordingFalsePositive(t *testing.T) {
	o := obs("https://forum.test/faq", 200, "FAQ. Why do I see a check when posting? To keep spam out we sometimes ask you to verify you are human before your first post is published.")
	o.Header.Set("Server", "cloudflare")
	if v := Classify(o); v.Wall() {
		t.Errorf("an FAQ page is a %s/%s (%.2f): %v", v.Kind, v.Vendor, v.Confidence, v.Evidence)
	}
}

// A visible captcha widget anywhere on a page (a comment form under a long
// article, a contact form) makes the whole page a CAPTCHA wall, whatever the
// page length; frame signatures are not scaled like text ones.
func TestReviewEmbeddedWidgetIsAWall(t *testing.T) {
	long := strings.Repeat("The article body continues with ordinary readable content. ", 100)
	for name, frame := range map[string]string{
		"recaptcha checkbox": "https://www.google.com/recaptcha/api2/anchor?ar=1&k=KEY&co=x&hl=en&v=1&size=normal&cb=1",
		"turnstile":          "https://challenges.cloudflare.com/cdn-cgi/challenge-platform/h/b/turnstile/if/ov2/av0/rcv0/0/abc/0x4AAA/auto/fbE/normal/auto/",
		"hcaptcha checkbox":  "https://newassets.hcaptcha.com/captcha/v1/abc/static/hcaptcha.html#frame=checkbox&id=0&host=blog.test&sitekey=k",
	} {
		o := obs("https://blog.test/post/42", 200, long+" Leave a comment. Name. Email. Comment. Post comment.")
		o.FrameURLs = []string{frame}
		if v := Classify(o); v.Wall() {
			t.Errorf("%s in a comment form: %s/%s %.2f", name, v.Kind, v.Vendor, v.Confidence)
		}
	}
}

// Akamai's reference pattern has no status gate and also matches dotted
// section numbers, so a short page citing "Reference # 4.2.1.3" is reported
// as an Akamai block (next step: stop).
func TestReviewAkamaiReferenceFalsePositive(t *testing.T) {
	o := obs("https://standards.test/clause-7", 200, "Clause 7. Fire doors. See Reference # 4.2.1.3 for the test procedure.")
	if v := Classify(o); v.Wall() {
		t.Errorf("a standards page is a %s/%s (%.2f, next %s): %v", v.Kind, v.Vendor, v.Confidence, v.Next, v.Evidence)
	}
}

// A long forum page that was asked for, with a visible sidebar login box and
// "please log in to reply", scores 1 - 0.55*0.8 = 0.56: login wall.
func TestReviewSidebarLoginFalsePositive(t *testing.T) {
	long := strings.Repeat("Reply text in the forum thread with ordinary content. ", 100)
	o := obs("https://forum.test/t/1234", 200, long+" Please log in to reply. Username Password Remember me")
	o.PasswordField = true
	if v := Classify(o); v.Wall() {
		t.Errorf("a readable thread is a %s (%.2f): %v", v.Kind, v.Confidence, v.Evidence)
	}
}

// Small variations of real walls are still recognised.
func TestReviewNoFalseNegatives(t *testing.T) {
	cases := map[string]Observation{}
	o := obs("https://shop.test/", 403, "")
	o.Header.Set("cf-mitigated", "challenge")
	o.Title = "Just a moment..."
	cases["cloudflare lower-case header"] = o
	o = obs("https://shop.test/", 503, "VERIFYING YOU ARE HUMAN. THIS MAY TAKE A FEW SECONDS.")
	o.ScriptURLs = []string{"https://shop.test/cdn-cgi/challenge-platform/h/b/orchestrate/chl_page/v1?ray=abc"}
	cases["cloudflare upper-case wording"] = o
	o = obs("https://www.google.de/sorry/index?continue=https://www.google.de/search%3Fq%3Dx", 429, "")
	cases["google sorry on a country domain"] = o
	o = obs("https://api.test/x", 429, "")
	o.Header.Set("Retry-After", "Fri, 04 Dec 2026 12:05:00 GMT")
	cases["429 with date"] = o
	o = obs("https://shop.test/", 200, "")
	o.Header.Set("X-Amzn-Waf-Action", "CAPTCHA")
	cases["aws waf upper-case"] = o
	o = obs("https://shop.test/", 200, "")
	o.FrameURLs = []string{"https://www.recaptcha.net/recaptcha/enterprise/bframe?hl=en&v=1&k=KEY"}
	cases["recaptcha enterprise bframe on recaptcha.net"] = o
	for name, o := range cases {
		if v := Classify(o); !v.Wall() {
			t.Errorf("%s: missed (%.2f)", name, v.Confidence)
		}
	}
	v := Classify(cases["429 with date"])
	if v.RetryAfter != 5*time.Minute {
		t.Errorf("retry after %s", v.RetryAfter)
	}
}

// Evidence and notices never carry a query string, a fragment or more than a
// short excerpt of the page.
func TestReviewEvidenceIsShort(t *testing.T) {
	secret := "token=SECRET123"
	long := strings.Repeat("x", 3000)
	o := obs("https://www.google.com/sorry/index?"+secret+"#"+secret, 429, "Our systems have detected unusual traffic from your computer network. "+long)
	o.RequestedURL = "https://www.google.com/search?q=" + secret
	o.Title = "Sorry " + long
	o.FrameURLs = []string{"https://geo.captcha-delivery.com/captcha/?initialCid=" + secret + "#" + secret}
	o.ScriptURLs = []string{"https://shop.test/cdn-cgi/challenge-platform/x?" + secret}
	o.Header.Set("Retry-After", "30")
	o.Header.Set("X-Datadome", long)
	for _, oo := range []Observation{o, func() Observation { c := o; c.Status = 403; return c }()} {
		v := Classify(oo)
		for _, e := range v.Evidence {
			if strings.Contains(e, "SECRET") || len([]rune(e)) > 130 {
				t.Errorf("evidence %q", e)
			}
		}
		if n := v.Notice(oo.URL); n != nil {
			if strings.Contains(n.Text, "SECRET") || strings.Contains(fmt.Sprint(n.Data), "SECRET") {
				t.Errorf("notice carries the query: %+v", n)
			}
		}
	}
}

// Credentials in a URL's userinfo survive stripQuery and are copied into the
// evidence and the notice data.
func TestReviewEvidenceKeepsUserinfo(t *testing.T) {
	o := obs("https://alice:hunter2@app.test/login", 200, "Sign in")
	o.RequestedURL = "https://app.test/account"
	o.PasswordField = true
	v := Classify(o)
	if !v.Wall() {
		t.Skip("not classified as a wall")
	}
	for _, e := range v.Evidence {
		if strings.Contains(e, "hunter2") {
			t.Errorf("evidence carries credentials: %q", e)
		}
	}
	if n := v.Notice(o.URL); n != nil && strings.Contains(fmt.Sprint(n.Data["url"]), "hunter2") {
		t.Errorf("notice url carries credentials: %v", n.Data["url"])
	}
}
