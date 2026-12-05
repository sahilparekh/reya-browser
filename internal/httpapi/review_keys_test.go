package httpapi

import (
	"net/netip"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
)

// A trusted proxy that names the client in X-Real-IP (or Forwarded) and not in X-Forwarded-For
// makes the request remote, but the client's address stays the proxy's own. A key restricted to
// this machine (127.0.0.1) is then accepted for any client on the internet behind that proxy.
func TestReviewTrustedProxyRealIPBypassesKeyCIDR(t *testing.T) {
	st := keyStore(t)
	_, loop := mkKey(t, st, "only-here", apikey.Restrictions{CIDRs: []string{"127.0.0.1"}})
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	})
	for _, hdr := range []map[string]string{
		// nginx: proxy_set_header X-Real-IP $remote_addr; proxy_set_header X-Forwarded-Proto $scheme;
		{"X-Real-IP": "198.51.100.23", "X-Forwarded-Proto": "https"},
		// RFC 7239
		{"Forwarded": "for=198.51.100.23;proto=https", "X-Forwarded-Proto": "https"},
	} {
		r := f.at("127.0.0.1:5000", false, req{method: "GET", path: "/v1/version", token: loop, header: hdr})
		if r.status == 200 {
			t.Errorf("a key restricted to 127.0.0.1 was accepted for client 198.51.100.23 behind a trusted proxy (%v): %s", hdr, r.body)
		}
	}
}

// The same collapse makes every client behind such a proxy one source for the failure limiter:
// one guesser locks out every other client's valid key.
func TestReviewTrustedProxyRealIPSharedLockout(t *testing.T) {
	defer func(a int) { lockAfter = a }(lockAfter)
	lockAfter = 3
	st := keyStore(t)
	_, good := mkKey(t, st, "victim", apikey.Restrictions{})
	_, other, _ := apikey.Generate()
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	})
	via := func(client string) map[string]string {
		return map[string]string{"X-Real-IP": client, "X-Forwarded-Proto": "https"}
	}
	for i := 0; i < lockAfter; i++ {
		f.at("127.0.0.1:5000", false, req{method: "GET", path: "/v1/version", token: other, header: via("198.51.100.66")})
	}
	r := f.at("127.0.0.1:5001", false, req{method: "GET", path: "/v1/version", token: good, header: via("203.0.113.20")})
	if r.status != 200 {
		t.Fatalf("another client's valid key behind the same proxy: %d %s", r.status, r.body)
	}
}

// With compose.expose.yaml every client on the host reaches the container through the Docker
// gateway, one address. Any process on the host that sends a few wrong tokens locks the agent
// token (and every key) out of the published port for 15 minutes: a valid credential is refused
// from a locked source.
func TestReviewLockedSourceRefusesValidCredential(t *testing.T) {
	st := keyStore(t)
	_, key := mkKey(t, st, "host-agent", apikey.Restrictions{})
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.InsecureRemote, o.AgentTokenRemote = true, true // as compose.expose.yaml sets them
	})
	const gateway = "172.18.0.1:40000" // what the container sees for every host connection
	for i := 0; i < lockAfter; i++ {
		f.at(gateway, false, req{method: "GET", path: "/v1/version", token: "not-the-token-0123456789"})
	}
	for name, tok := range map[string]string{"agent token": agentTok, "api key": key} {
		if r := f.at(gateway, false, req{method: "GET", path: "/v1/version", token: tok}); r.status != 200 {
			t.Errorf("%s from the host after another process's wrong tokens: %d %s", name, r.status, r.body)
		}
	}
}

// The failure limiter's table is full: forgetting a source must not forget a locked one while
// unlocked ones are there, or a locked guesser frees itself by trying from fresh addresses (an
// IPv6 host has 65536 /64s in a /48).
func TestReviewLimiterEvictsLockedSource(t *testing.T) {
	defer func(a, m int) { lockAfter, maxSources = a, m }(lockAfter, maxSources)
	lockAfter, maxSources = 1, 2
	f := newFixture(t, nil)
	l := f.srv.auth
	now := time.Now()
	l.now = func() time.Time { return now }
	locked := netip.MustParsePrefix("198.51.100.1/32")
	for trial := 0; trial < 64; trial++ {
		l.mu.Lock()
		l.bySrc = map[netip.Prefix]*srcState{}
		l.mu.Unlock()
		now = now.Add(time.Hour)
		l.fail(locked, "mismatch", "") // locked at once (lockAfter = 1)
		lockAfter = 1000
		now = now.Add(time.Second)
		l.fail(netip.MustParsePrefix("198.51.100.2/32"), "mismatch", "")
		now = now.Add(time.Second)
		l.fail(netip.MustParsePrefix("198.51.100.3/32"), "mismatch", "") // the table is full: one goes
		lockAfter = 1
		if _, still := l.locked(locked); !still {
			t.Fatalf("trial %d: the locked source was forgotten while an unlocked one was kept", trial)
		}
	}
}

// One API key may take every client slot of the service (256 by default, no per-key share):
// the agent token on this machine, and every other key, then get BUSY on POST /v1/clients for as
// long as the key keeps its clients alive.
func TestReviewKeyExhaustsSharedClientTable(t *testing.T) {
	st := keyStore(t)
	_, key := mkKey(t, st, "greedy", apikey.Restrictions{MaxSessions: 1, Tools: []string{"echo"}})
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.MaxClients = 16
	})
	for i := 0; i < 16; i++ {
		r := f.at("203.0.113.9:1", true, req{method: "POST", path: "/v1/clients", body: `{"name":"g"}`, token: key})
		if r.status != 200 {
			break
		}
	}
	if r := f.do(req{method: "POST", path: "/v1/clients", body: `{"name":"local"}`, token: agentTok}); r.status != 200 {
		t.Fatalf("this machine's agent after one remote key filled the client table: %d %s", r.status, r.body)
	}
}
