package proxy

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func mustUpstreams(t *testing.T, raws ...string) []*Upstream {
	t.Helper()
	var out []*Upstream
	for _, r := range raws {
		u, err := ParseUpstream(r)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

func TestPoolStickySelectionAndTemplate(t *testing.T) {
	ups := mustUpstreams(t, "http://base:pw@a.example:1", "http://base:pw@b.example:1", "http://base:pw@c.example:1")
	p, err := NewPool("res", ups, PoolOptions{StickyTemplate: "{user}-session-{sticky}"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := p.Pick("k3f9q2")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		again, _ := p.Pick("k3f9q2")
		if again.Addr() != first.Addr() || again.user != "base-session-k3f9q2" || again.pass != "pw" {
			t.Fatalf("sticky pick moved or template wrong: %s user=%q", again, again.user)
		}
	}
	spread := map[string]bool{}
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		u, _ := p.Pick(k)
		spread[u.Addr()] = true
	}
	if len(spread) < 2 {
		t.Error("sticky keys all landed on one member")
	}
	if strings.Contains(first.String(), "base") || strings.Contains(first.String(), "k3f9q2") {
		t.Errorf("String leaks user: %s", first)
	}
	if _, err := p.Pick("bad:key"); err == nil {
		t.Error("key with ':' accepted")
	}
	if _, err := NewPool("x", ups, PoolOptions{StickyTemplate: "user-only"}); err == nil {
		t.Error("template without {sticky} accepted")
	}
	if _, err := NewPool("x", nil, PoolOptions{}); err == nil {
		t.Error("empty pool accepted")
	}
}

func TestPoolStickyTemplateReachesUpstream(t *testing.T) {
	tb := newTestbed(t)
	hp := newFakeHTTPProxy(t, tb.fnet, "provider", secretPass, nil)
	u, _ := ParseUpstream("http://"+hp.addr(), WithCredentials("provider", secretPass))
	p, _ := NewPool("res", []*Upstream{u}, PoolOptions{StickyTemplate: "user-session-{sticky}"})
	picked, _ := p.Pick("abc123")
	f := startForwarder(t, Options{Upstream: picked, OnUpstreamResult: p.Observer()})
	c, br, code := rawConnect(t, f, "echo.test:7")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if err := echoRoundTrip(c, br, "hi"); err != nil {
		t.Fatal(err)
	}
	_, _, users, _ := hp.snapshot()
	if len(users) != 1 || users[0] != "user-session-abc123" {
		t.Fatalf("upstream saw usernames %v", users)
	}
}

func TestPoolFailuresCooldownAndNext(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	ups := mustUpstreams(t, "socks5://a.example:1", "socks5://b.example:1", "socks5://c.example:1")
	var unhealthy []string
	p, _ := NewPool("pool", ups, PoolOptions{
		Strategy: StrategyRoundRobin, Cooldown: time.Minute, Now: clk.now,
		OnUnhealthy: func(pool, member string, err error) { unhealthy = append(unhealthy, pool+" "+member) },
	})
	dialErr := &UpstreamError{Kind: ErrUnreachable, Upstream: ups[0].String()}
	// Target refusals and successes do not count against the upstream.
	p.Record(ups[0], &UpstreamError{Kind: ErrTargetRefused})
	p.Record(ups[0], dialErr)
	p.Record(ups[0], dialErr)
	p.Record(ups[0], nil)
	p.Record(ups[0], dialErr)
	p.Record(ups[0], dialErr)
	if !p.Healthy(ups[0]) {
		t.Fatal("unhealthy before the threshold")
	}
	if !p.Record(ups[0], dialErr) {
		t.Fatal("third consecutive failure should mark unhealthy")
	}
	if p.Record(ups[0], dialErr) {
		t.Fatal("already cooling: must not fire again")
	}
	if len(unhealthy) != 1 || unhealthy[0] != "pool socks5://a.example:1" {
		t.Fatalf("OnUnhealthy calls %v", unhealthy)
	}
	for i := 0; i < 6; i++ {
		u, err := p.Pick("")
		if err != nil || u.Addr() == "a.example:1" {
			t.Fatalf("round robin picked cooling member or failed: %v %v", u, err)
		}
	}
	next, err := p.Next("", ups[2])
	if err != nil || next.Addr() != "b.example:1" {
		t.Fatalf("Next after c skipping cooling a: %v %v", next, err)
	}
	st := p.Status()
	if st[0].Healthy || st[0].ConsecutiveFailures != 4 || st[0].CoolingUntil.IsZero() || st[0].LastError == "" {
		t.Fatalf("status %+v", st[0])
	}
	clk.advance(61 * time.Second)
	if !p.Healthy(ups[0]) {
		t.Fatal("cool-down did not expire")
	}
	// Still at the threshold: one more failure cools it again.
	if !p.Record(ups[0], dialErr) {
		t.Fatal("failure after cool-down should re-cool")
	}
	p.Record(ups[1], dialErr)
	p.Record(ups[1], dialErr)
	p.Record(ups[1], dialErr)
	p.Record(ups[2], dialErr)
	p.Record(ups[2], dialErr)
	p.Record(ups[2], dialErr)
	if _, err := p.Pick(""); !errors.Is(err, ErrNoHealthyUpstream) {
		t.Fatalf("want ErrNoHealthyUpstream, got %v", err)
	}
	if _, err := p.Next("", ups[0]); !errors.Is(err, ErrNoHealthyUpstream) {
		t.Fatalf("want ErrNoHealthyUpstream, got %v", err)
	}
}

func TestPoolForwarderFailoverLoop(t *testing.T) {
	tb := newTestbed(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	good := newFakeSOCKS5(t, tb.fnet, "", "")
	ups := mustUpstreams(t, "socks5://"+dead, "socks5://"+good.addr())
	var mu sync.Mutex
	var fired []string
	p, _ := NewPool("eph", ups, PoolOptions{OnUnhealthy: func(_, m string, _ error) {
		mu.Lock()
		fired = append(fired, m)
		mu.Unlock()
	}})
	f := startForwarder(t, Options{Upstream: ups[0], OnUpstreamResult: p.Observer()})
	for i := 0; i < 3; i++ {
		if _, _, code := rawConnect(t, f, "echo.test:7"); code != 502 {
			t.Fatalf("status %d", code)
		}
	}
	mu.Lock()
	if len(fired) != 1 {
		t.Fatalf("unhealthy fired %v", fired)
	}
	mu.Unlock()
	// An ephemeral session's owner decides to fail over.
	next, err := p.Next("", f.Upstream())
	if err != nil {
		t.Fatal(err)
	}
	f.SetUpstream(next, RotateCut)
	c, br, code := rawConnect(t, f, "echo.test:7")
	if code != 200 || echoRoundTrip(c, br, "ok") != nil {
		t.Fatal("failover target did not work")
	}
}

func TestPoolRandomAndSingleMember(t *testing.T) {
	ups := mustUpstreams(t, "http://a.example:1", "http://b.example:1")
	p, _ := NewPool("r", ups, PoolOptions{Strategy: StrategyRandom})
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		u, err := p.Pick("")
		if err != nil {
			t.Fatal(err)
		}
		seen[u.Addr()] = true
	}
	if len(seen) != 2 {
		t.Errorf("random saw %v", seen)
	}
	one, _ := NewPool("one", ups[:1], PoolOptions{})
	if u, err := one.Next("", ups[0]); err != nil || u != ups[0] {
		t.Errorf("single-member Next: %v %v", u, err)
	}
	if _, err := NewPool("x", ups, PoolOptions{Strategy: "weird"}); err == nil {
		t.Error("unknown strategy accepted")
	}
}

func TestHealthCheck(t *testing.T) {
	tb := newTestbed(t)
	hp := newFakeHTTPProxy(t, tb.fnet, secretUser, secretPass, nil)
	sp := newFakeSOCKS5(t, tb.fnet, secretUser, secretPass)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	good1, _ := ParseUpstream("http://"+hp.addr(), WithCredentials(secretUser, secretPass))
	good2, _ := ParseUpstream("socks5://"+sp.addr(), WithCredentials(secretUser, secretPass))
	bad, _ := ParseUpstream("http://"+hp.addr(), WithCredentials(secretUser, "nope"))
	gone, _ := ParseUpstream("socks5://" + dead)
	ctx := context.Background()

	r := CheckHealth(ctx, good1, Probe{URL: "https://ip.test/ip", TLSConfig: tb.clientTL})
	if !r.OK || r.ExitIP != "203.0.113.7" || r.Latency <= 0 || r.StatusCode != 200 {
		t.Fatalf("%+v", r)
	}
	r = CheckHealth(ctx, good2, Probe{URL: "https://ip.test/json", TLSConfig: tb.clientTL})
	if !r.OK || r.ExitIP != "198.51.100.4" {
		t.Fatalf("%+v", r)
	}
	r = CheckHealth(ctx, good2, Probe{URL: "http://plain.test/x"})
	if !r.OK || r.ExitIP != "" {
		t.Fatalf("%+v", r)
	}
	r = CheckHealth(ctx, bad, Probe{URL: "https://ip.test/ip", TLSConfig: tb.clientTL})
	if r.OK || !errors.Is(r.Err, ErrAuthFailed) || strings.Contains(r.Err.Error(), secretUser) {
		t.Fatalf("%+v", r)
	}
	r = CheckHealth(ctx, gone, Probe{URL: "https://ip.test/ip"})
	if r.OK || !errors.Is(r.Err, ErrUnreachable) {
		t.Fatalf("%+v", r)
	}
	r = CheckHealth(ctx, good1, Probe{URL: "https://ip.test/fail", TLSConfig: tb.clientTL})
	if r.OK || r.StatusCode != 503 {
		t.Fatalf("%+v", r)
	}
	if r := CheckHealth(ctx, good1, Probe{URL: "ftp://x"}); r.Err == nil {
		t.Fatal("bad probe URL accepted")
	}

	p, _ := NewPool("hc", []*Upstream{good1, gone}, PoolOptions{FailureThreshold: 1})
	res := p.Check(ctx, Probe{URL: "https://ip.test/ip", TLSConfig: tb.clientTL})
	if !res[0].OK || res[1].OK {
		t.Fatalf("pool check %+v", res)
	}
	st := p.Status()
	if !st[0].Healthy || st[0].ExitIP != "203.0.113.7" || st[1].Healthy {
		t.Fatalf("status %+v", st)
	}
}

func TestParseExitIP(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7\n":                    "203.0.113.7",
		"2001:db8::1":                      "2001:db8::1",
		`{"origin":"192.0.2.1, 10.0.0.1"}`: "192.0.2.1",
		"<html>nope</html>":                "",
		`{"ip":"not-an-ip"}`:               "",
	} {
		if got := parseExitIP([]byte(in)); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
