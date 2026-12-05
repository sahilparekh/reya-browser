package pace

import (
	"context"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// A server's back-off applies even when pacing is off; other sites stay free.
func TestBackoffHonouredWhenOff(t *testing.T) {
	clk := newFakeClock()
	p := New(Config{Clock: clk, Seed: 1})
	if !p.Off() {
		t.Fatal("zero config should be off")
	}
	p.ObserveStatus("https://a.test/", 429, "7")
	w, err := p.Wait(context.Background(), "https://a.test/x", Navigation)
	if err != nil || w.Backoff != 7*time.Second || w.Slept != 7*time.Second || w.Notice() == nil {
		t.Errorf("off pacer ignored the back-off: %+v %v", w, err)
	}
	if w, _ := p.Wait(context.Background(), "https://b.test/", Navigation); w.Slept != 0 {
		t.Errorf("unrelated site slowed: %+v", w)
	}
}

// Extreme configurations never produce negative or wrapped delays.
func TestNoNegativeDelays(t *testing.T) {
	if d := durationFor(1, 1e-300); d != maxDuration {
		t.Errorf("tiny rate gave %s", d)
	}
	if d := durationFor(1, math.Inf(1)); d != 0 {
		t.Errorf("infinite rate gave %s", d)
	}
	if satAdd(maxDuration, time.Hour) != maxDuration {
		t.Error("satAdd wrapped")
	}
	clk := newFakeClock()
	p := New(Config{Navigation: Rate{1e-300, 1}, BackoffBase: maxDuration / 3, BackoffMax: maxDuration, Clock: clk, Seed: 1})
	for i := 0; i < 5; i++ {
		if d, _ := p.ObserveStatus("a.test", 503, ""); d < 0 {
			t.Fatalf("back-off %s", d)
		}
	}
	p.Wait(context.Background(), "b.test", Navigation)
	w, err := p.Wait(context.Background(), "b.test", Navigation)
	if action.CodeOf(err) != CodeRateLimitedLocal || w.Budget < 0 {
		t.Errorf("near-zero rate: %+v %v", w, err)
	}
	if b := p.Budget("b.test", Navigation); b.NextIn < 0 {
		t.Errorf("negative NextIn %s", b.NextIn)
	}
	// Negative settings are clamped, never subtracted.
	q := New(Config{ThinkMin: -time.Hour, ThinkMax: -time.Second, MaxWait: -1, BackoffBase: -1, Clock: newFakeClock(), Seed: 1})
	if q.cfg.ThinkMin != 0 || q.cfg.ThinkMax != 0 || q.cfg.MaxWait <= 0 || q.cfg.BackoffBase <= 0 {
		t.Errorf("not clamped: %+v", q.cfg)
	}
}

func TestVerdictRetryAfterCapped(t *testing.T) {
	o := Observation{URL: "https://api.test/", Status: 429, Header: http.Header{"Retry-After": {"86400"}}, Now: time.Now()}
	if v := Classify(o); v.RetryAfter != MaxRetryAfter {
		t.Errorf("retry after %s", v.RetryAfter)
	}
}

func TestTextMatchingIgnoresWhitespace(t *testing.T) {
	for _, txt := range []string{
		"Our systems have detected\nunusual traffic from your\tcomputer network",
		"Our systems have  detected unusual traffic from your computer network",
	} {
		o := Observation{URL: "https://www.google.com/search", Status: 200, Text: txt}
		v := Classify(o)
		if v.Kind != WallCaptcha || v.Vendor != "google_sorry" {
			t.Errorf("%q: %s/%s", txt, v.Kind, v.Vendor)
		}
	}
	o := Observation{URL: "https://shop.test/", Status: 403, Title: "Attention Required!  |\nCloudflare"}
	if v := Classify(o); v.Kind != WallBlock || v.Vendor != "cloudflare" {
		t.Errorf("title whitespace: %s/%s", v.Kind, v.Vendor)
	}
}

func TestIDNRegistrable(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.bücher.de/x":  "xn--bcher-kva.de",
		"BÜCHER.de":                "xn--bcher-kva.de",
		"https://xn--bcher-kva.de": "xn--bcher-kva.de",
		"https://shop.例え.jp/":      "xn--r8jz45g.jp",
	} {
		if got := Registrable(in); got != want {
			t.Errorf("Registrable(%q) = %q, want %q", in, got, want)
		}
	}
}
