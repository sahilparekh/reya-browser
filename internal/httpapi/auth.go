package httpapi

import (
	"container/list"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/mcp"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Who may call, from where.
//
// A request is local when it came in on the Unix socket, or over TCP from a loopback peer that is
// not a declared proxy and carries no forwarding header. Anything else is remote (see origin).
//
// Locally, every credential works as it always has. Remotely:
//   - the request must have come over TLS (the listener's own, or a trusted proxy's that says
//     so), unless server.insecure_remote is set;
//   - an API key is the credential for agents; the agent token is refused unless
//     server.agent_token_remote is set;
//   - the operator token is refused unless server.operator_remote is set;
//   - an address that keeps presenting credentials that are not valid is locked out for a while:
//     its refused credentials get AUTH_LOCKED instead of UNAUTHORIZED. A valid credential is
//     never refused for it, so a guesser sharing an address (NAT, a container gateway) cannot
//     lock anyone out, and nothing is counted per key.
//
// Every refused credential gets the same answer (UNAUTHORIZED, same message and hint) after the
// same work: one SHA-256 of the presented value and constant-time compares against the two
// tokens and a key digest (a fixed one when the id is unknown).

// Error codes of remote access.
const (
	// CodeTLSRequired: a request from another machine came over plain HTTP.
	CodeTLSRequired action.Code = "TLS_REQUIRED"
	// CodeRemoteKeyRequired: the agent token was sent from another machine; remote agents use
	// an API key.
	CodeRemoteKeyRequired action.Code = "REMOTE_KEY_REQUIRED"
	// CodeOperatorLocalOnly: the operator token was sent from another machine.
	CodeOperatorLocalOnly action.Code = "OPERATOR_LOCAL_ONLY"
	// CodeRateLimited: an API key went over its request budget.
	CodeRateLimited action.Code = "RATE_LIMITED"
	// CodeAuthLocked: too many refused credentials came from this address; it must wait.
	CodeAuthLocked action.Code = "AUTH_LOCKED"
)

// Defaults of the remote-access limits.
const (
	// DefaultKeyRate is a key's request budget per minute when neither the key nor the options
	// set one.
	DefaultKeyRate = 600
	// DefaultKeyCheck is how often open streams and clients are checked against the key store
	// (revocations made by a command, expiries).
	DefaultKeyCheck = time.Second
)

// Limits of failed sign-ins (variables for tests).
var (
	// lockAfter refused credentials from one source within lockWindow lock it for lockFor.
	lockAfter  = 10
	lockWindow = 10 * time.Minute
	lockFor    = 15 * time.Minute
	// globalFailRate is how many refused credentials per minute the service answers with
	// UNAUTHORIZED, from every remote source together; past it they get AUTH_LOCKED until the
	// budget refills. Valid credentials are never held back by it.
	globalFailRate = 300
	// maxSources bounds the sources the limiter remembers.
	maxSources = 10000
	// failReportEvery bounds how often one source's refusals are logged and published.
	failReportEvery = time.Minute
)

// credKind is the credential a request presented.
type credKind int

const (
	credNone credKind = iota
	credAgent
	credOperator
	credKey
)

// principal is who a request signed in as, and from where.
type principal struct {
	kind   credKind
	key    apikey.Key // credKey
	remote bool
	addr   netip.Addr // the client's address; loopback on the Unix socket; invalid when unknown
	secure bool       // over TLS, the listener's own or a trusted proxy's
	// label is the front-side tenant a front key acts for (cluster.TenantHeader); "" otherwise.
	label string
}

// tenant is the session tenant of the request's caller: "" for the tokens, an API key's id, and
// for a front key the label it names, namespaced under its id.
func (p principal) tenant() string {
	switch {
	case p.kind != credKey:
		return ""
	case p.key.Restrict.Front:
		return cluster.NodeTenant(p.key.ID, p.label)
	}
	return p.key.ID
}

func (p principal) class() class {
	switch p.kind {
	case credAgent, credKey:
		return classAgent
	case credOperator:
		return classOperator
	}
	return classNone
}

// keyID is the API key's id, "" for the tokens.
func (p principal) keyID() string {
	if p.kind == credKey {
		return p.key.ID
	}
	return ""
}

// reqState rides on each request's context: authorize fills it in, the request log reads it.
type reqState struct {
	mu sync.Mutex
	p  principal
	ok bool
}

type reqKey struct{}

func withReqState(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), reqKey{}, &reqState{}))
}

func stateOf(r *http.Request) *reqState {
	st, _ := r.Context().Value(reqKey{}).(*reqState)
	return st
}

// principalOf is who the request signed in as (zero before authorize).
func principalOf(r *http.Request) principal {
	if st := stateOf(r); st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.p
	}
	return principal{}
}

// origin works out where a request comes from: the client's address (invalid when it cannot be
// established), whether the request counts as remote, and whether it came over TLS.
//
//   - The Unix socket is local.
//   - A peer listed in server.trusted_proxies is a proxy: every request through it is remote,
//     with or without forwarding headers. The client is the address its headers name:
//     X-Forwarded-For (the right-most entry that is not itself a trusted proxy), else the
//     Forwarded header's for=, else X-Real-IP; a value that does not parse, or no header at
//     all, leaves the client unknown. TLS is the listener's own, or X-Forwarded-Proto (else
//     Forwarded proto=) saying https: the proxy must set or overwrite it.
//   - Any other peer is the client. A request from it with a forwarding header is remote and
//     its headers are not believed; from a loopback peer (an undeclared proxy on this machine)
//     the client is then unknown. Without forwarding headers, a loopback peer is local.
func (s *Server) origin(r *http.Request) (addr netip.Addr, remote, secure bool) {
	if onUnixSocket(r) {
		return netip.AddrFrom4([4]byte{127, 0, 0, 1}), false, true
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, true, r.TLS != nil
	}
	peer := ap.Addr().Unmap()
	if s.trusted(peer) {
		return s.forwardedClient(r.Header), true, r.TLS != nil || forwardedProto(r.Header) == "https"
	}
	if !hasForwarding(r.Header) {
		return peer, !peer.IsLoopback(), r.TLS != nil
	}
	if peer.IsLoopback() {
		return netip.Addr{}, true, r.TLS != nil
	}
	return peer, true, r.TLS != nil
}

// hasForwarding reports whether a request carries a header a proxy adds.
func hasForwarding(h http.Header) bool {
	return len(h.Values("X-Forwarded-For")) > 0 || len(h.Values("Forwarded")) > 0 || len(h.Values("X-Real-Ip")) > 0
}

// forwardedClient is the client a trusted proxy names, or an invalid address.
func (s *Server) forwardedClient(h http.Header) netip.Addr {
	var hops []string
	switch {
	case len(h.Values("X-Forwarded-For")) > 0:
		for _, v := range h.Values("X-Forwarded-For") {
			hops = append(hops, strings.Split(v, ",")...)
		}
	case len(h.Values("Forwarded")) > 0:
		for _, v := range h.Values("Forwarded") {
			for _, el := range strings.Split(v, ",") {
				hop := ""
				for _, pair := range strings.Split(el, ";") {
					k, val, _ := strings.Cut(strings.TrimSpace(pair), "=")
					if strings.EqualFold(strings.TrimSpace(k), "for") {
						hop = val
					}
				}
				hops = append(hops, hop)
			}
		}
	default:
		if v := h.Values("X-Real-Ip"); len(v) == 1 {
			hops = []string{v[0]}
		}
	}
	client := netip.Addr{}
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseHop(hops[i])
		if !ok {
			return netip.Addr{}
		}
		client = a
		if !s.trusted(a) {
			break
		}
	}
	return client
}

// parseHop parses one address of a forwarding header: 192.0.2.1, 192.0.2.1:443, 2001:db8::1,
// [2001:db8::1]:443, optionally quoted.
func parseHop(v string) (netip.Addr, bool) {
	v = strings.Trim(strings.TrimSpace(v), `"`)
	if a, err := netip.ParseAddr(v); err == nil && a.Zone() == "" {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(v); err == nil && ap.Addr().Zone() == "" {
		return ap.Addr().Unmap(), true
	}
	if strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]") {
		if a, err := netip.ParseAddr(v[1 : len(v)-1]); err == nil && a.Zone() == "" {
			return a.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

// forwardedProto is the scheme a trusted proxy reports, lower-case, or "".
func forwardedProto(h http.Header) string {
	if v := h.Values("X-Forwarded-Proto"); len(v) > 0 {
		parts := strings.Split(v[len(v)-1], ",")
		return strings.ToLower(strings.TrimSpace(parts[len(parts)-1]))
	}
	v := h.Values("Forwarded")
	if len(v) == 0 {
		return ""
	}
	els := strings.Split(v[len(v)-1], ",")
	for _, pair := range strings.Split(els[len(els)-1], ";") {
		k, val, _ := strings.Cut(strings.TrimSpace(pair), "=")
		if strings.EqualFold(strings.TrimSpace(k), "proto") {
			return strings.ToLower(strings.Trim(strings.TrimSpace(val), `"`))
		}
	}
	return ""
}

func (s *Server) trusted(a netip.Addr) bool {
	for _, p := range s.o.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// remoteRequest reports whether a request counts as coming from another machine.
func (s *Server) remoteRequest(r *http.Request) bool {
	_, remote, _ := s.origin(r)
	return remote
}

// bearer returns the request's bearer token, or "" (a missing or malformed header).
func bearer(r *http.Request) string {
	v := r.Header.Values("Authorization")
	if len(v) != 1 {
		return ""
	}
	scheme, tok, ok := strings.Cut(strings.TrimSpace(v[0]), " ")
	tok = strings.TrimSpace(tok)
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return tok
}

// unauthorized is the one answer every refused or missing credential gets.
func unauthorized() *tools.Result {
	return fail(tools.CodeUnauthorized, "a valid bearer token is required",
		"Send Authorization: Bearer <token>, with the token from the service's token file.")
}

// initAuth sets up the sign-in state and, with a key store, the key watcher.
func (s *Server) initAuth() {
	if s.o.KeyRate <= 0 {
		s.o.KeyRate = DefaultKeyRate
	}
	if s.o.KeyCheck <= 0 {
		s.o.KeyCheck = DefaultKeyCheck
	}
	s.auth = newAuthLimiter(s)
	s.buckets, s.disps = map[string]*bucket{}, map[string]keyDispatcher{}
	s.keyWake, s.ending = map[string]chan struct{}{}, map[string]bool{}
	if s.o.Keys != nil {
		go s.watchKeys(s.o.KeyCheck)
	}
}

// remoteOptions fills the remote-access options a service's configuration sets.
func remoteOptions(o *Options, svc *runtime.Service) error {
	cfg := svc.Config()
	if o.TrustedProxies == nil {
		for _, v := range cfg.Server.TrustedProxies {
			p, err := config.ParseNet(v)
			if err != nil {
				return fmt.Errorf("httpapi: server.trusted_proxies: %w", err)
			}
			o.TrustedProxies = append(o.TrustedProxies, p)
		}
	}
	o.AgentTokenRemote = o.AgentTokenRemote || cfg.Server.AgentTokenRemote
	o.OperatorRemote = o.OperatorRemote || cfg.Server.OperatorRemote
	o.InsecureRemote = o.InsecureRemote || cfg.Server.InsecureRemote
	o.DashboardRemote = o.DashboardRemote || cfg.Dashboard.AllowRemote
	o.TLS = o.TLS || cfg.Server.TLS()
	if o.KeyRate == 0 {
		o.KeyRate = cfg.Server.KeyRate
	}
	if o.Publish == nil {
		bus := svc.Bus()
		o.Publish = func(e events.Event) { bus.Publish(e) }
	}
	return nil
}

// authenticate decides who a request is. A non-nil result refuses it.
func (s *Server) authenticate(r *http.Request) (principal, *tools.Result) {
	addr, remote, secure := s.origin(r)
	p := principal{remote: remote, addr: addr, secure: secure}
	if remote && !secure && !s.o.InsecureRemote {
		s.auth.count("tls_required")
		return p, fail(CodeTLSRequired, "requests from other machines must use HTTPS",
			"Connect with https://, or ask the operator to set up TLS (server.tls_cert and server.tls_key, or a trusted proxy).")
	}
	src := sourceOf(addr)
	tok := bearer(r)
	if tok == "" {
		s.auth.count("missing")
		return p, unauthorized()
	}
	d := sha256.Sum256([]byte(tok))
	a := subtle.ConstantTimeCompare(d[:], s.tokens.agent[:])
	o := subtle.ConstantTimeCompare(d[:], s.tokens.operator[:])
	var key apikey.Key
	var why apikey.Failure = apikey.FailUnknown
	if s.o.Keys != nil {
		// Done for every presented value, so a token costs the same as a key.
		key, why = s.o.Keys.Authenticate(tok)
	}
	switch {
	case a == 1:
		p.kind = credAgent
		if remote && !s.o.AgentTokenRemote {
			s.auth.count("remote_token")
			return p, fail(CodeRemoteKeyRequired, "the agent token is accepted only on this machine",
				"Agents on other machines use an API key: ask the operator for one (`reya-browser key create`).")
		}
		return p, nil
	case o == 1:
		p.kind = credOperator
		if remote && !s.o.OperatorRemote {
			s.auth.count("remote_operator")
			return p, fail(CodeOperatorLocalOnly, "the operator token is accepted only on this machine",
				"Run operator commands on the machine of the service, or set server.operator_remote = true.")
		}
		return p, nil
	case why == "" && !key.Restrict.AllowsAddr(addr):
		why = "cidr"
	case why == "":
		p.kind, p.key = credKey, key
		if wait, ok := s.keyRate(key); !ok {
			s.auth.count("rate_limited")
			res := fail(CodeRateLimited, "this API key is over its request budget", "Slow down and retry after the time in Retry-After.")
			res.Error.Hint = fmt.Sprintf("Slow down; retry in %ds.", retrySeconds(wait))
			return p, withRetry(res, wait)
		}
		s.auth.keyRequest(key.ID)
		return p, nil
	}
	s.auth.count(string(why))
	keyID := ""
	if s.o.Keys != nil && apikey.Looks(tok) {
		if k, ok := s.o.Keys.Get(apikey.IDOf(tok)); ok {
			keyID = k.ID
		}
	}
	if remote {
		// A locked source's refusals say so; the credential was checked all the same, so the
		// answer takes as long as any other.
		if wait, locked := s.auth.locked(src); locked {
			s.auth.count("locked")
			return p, lockedResult(wait)
		}
		if wait, over := s.auth.fail(src, string(why), keyID); over {
			return p, lockedResult(wait)
		}
	}
	return p, unauthorized()
}

func lockedResult(wait time.Duration) *tools.Result {
	return withRetry(fail(CodeAuthLocked, "too many refused credentials came from this address",
		fmt.Sprintf("Retry in %ds with a valid credential.", retrySeconds(wait))), wait)
}

func retrySeconds(d time.Duration) int { return max(1, int((d+time.Second-1)/time.Second)) }

// withRetry marks a result with the time to wait; write sends it as Retry-After.
func withRetry(res *tools.Result, wait time.Duration) *tools.Result {
	res.Data = map[string]any{"retry_after_s": retrySeconds(wait)}
	return res
}

// sourceOf is what the failure limiter counts against: an IPv4 address, or an IPv6 /64 (one
// host usually holds a whole /64). Requests whose client is unknown share one source of their
// own, apart from every address.
func sourceOf(a netip.Addr) netip.Prefix {
	if !a.IsValid() {
		return netip.Prefix{}
	}
	if a.Is4() {
		return netip.PrefixFrom(a, 32)
	}
	p, _ := a.Prefix(64)
	return p
}

// ---- the failure limiter ----

type srcState struct {
	src         netip.Prefix
	elem        *list.Element // in open or locked
	inLocked    bool
	windowStart time.Time
	fails       int
	lockedUntil time.Time
	lastSeen    time.Time
	reported    time.Time
	unreported  int
	reasons     map[string]int
	keys        map[string]bool
}

// authLimiter counts refused credentials per source and in all, and the service's auth metrics.
type authLimiter struct {
	s   *Server
	now func() time.Time

	mu    sync.Mutex
	bySrc map[netip.Prefix]*srcState
	// open holds the sources not locked, least recently seen first; locked the locked ones, in
	// the order they were locked (so the first lock to end is first).
	open, lockedL *list.List
	budget        float64 // global refusals left
	refill        time.Time
	metrics       *authMetrics
	quota         *keyQuota
}

func newAuthLimiter(s *Server) *authLimiter {
	return &authLimiter{s: s, now: time.Now, bySrc: map[netip.Prefix]*srcState{}, budget: float64(globalFailRate),
		open: list.New(), lockedL: list.New(), metrics: newAuthMetrics(s), quota: newKeyQuota()}
}

func (l *authLimiter) count(reason string) { l.metrics.failures.Inc(reason) }

func (l *authLimiter) keyRequest(id string) { l.metrics.keyRequests.Inc(id) }

// locked reports whether src is locked out, and for how long still.
func (l *authLimiter) locked(src netip.Prefix) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.bySrc[src]
	if st == nil {
		return 0, false
	}
	now := l.now()
	if now.Before(st.lockedUntil) {
		return st.lockedUntil.Sub(now), true
	}
	return 0, false
}

// fail records a refused credential from a remote source. It reports whether the answer must be
// AUTH_LOCKED (the source just got locked, or the global budget is spent) and for how long.
func (l *authLimiter) fail(src netip.Prefix, reason, keyID string) (time.Duration, bool) {
	l.mu.Lock()
	now := l.now()
	// The global budget refills continuously.
	if !l.refill.IsZero() {
		l.budget = min(float64(globalFailRate), l.budget+now.Sub(l.refill).Minutes()*float64(globalFailRate))
	}
	l.refill = now
	st := l.bySrc[src]
	if st == nil {
		if len(l.bySrc) >= maxSources {
			l.evict(now)
		}
		st = &srcState{src: src, windowStart: now, reasons: map[string]int{}, keys: map[string]bool{}}
		st.elem = l.open.PushBack(st)
		l.bySrc[src] = st
	} else if !now.Before(st.lockedUntil) {
		// Seen again, and not locked (any more): the most recently seen.
		if st.inLocked {
			l.lockedL.Remove(st.elem)
			st.elem, st.inLocked = l.open.PushBack(st), false
		} else {
			l.open.MoveToBack(st.elem)
		}
	}
	st.lastSeen = now
	if now.Sub(st.windowStart) > lockWindow {
		st.windowStart, st.fails = now, 0
	}
	st.fails++
	st.unreported++
	st.reasons[reason]++
	if keyID != "" && len(st.keys) < 8 {
		st.keys[keyID] = true
	}
	var wait time.Duration
	over := false
	newlyLocked := false
	if st.fails >= lockAfter {
		st.lockedUntil, st.fails, st.windowStart = now.Add(lockFor), 0, now
		wait, over, newlyLocked = lockFor, true, true
		if st.inLocked {
			l.lockedL.MoveToBack(st.elem)
		} else {
			l.open.Remove(st.elem)
			st.elem, st.inLocked = l.lockedL.PushBack(st), true
		}
	}
	if l.budget < 1 {
		over = true
		wait = max(wait, time.Duration((1-l.budget)/float64(globalFailRate)*float64(time.Minute)))
		l.metrics.limited.Inc("global")
	} else {
		l.budget--
	}
	var report *srcState
	if newlyLocked || now.Sub(st.reported) >= failReportEvery {
		cp := *st
		report = &cp
		st.reported, st.unreported, st.reasons, st.keys = now, 0, map[string]int{}, map[string]bool{}
	}
	l.mu.Unlock()
	if newlyLocked {
		l.metrics.limited.Inc("source")
	}
	if report != nil {
		l.report(src, report, newlyLocked)
	}
	return wait, over
}

// evict forgets one source to make room: one whose lock has ended, else the one seen longest ago
// that is not locked, and only when every source is locked, the one locked longest ago. l.mu is
// held.
func (l *authLimiter) evict(now time.Time) {
	for {
		if e := l.lockedL.Front(); e != nil {
			st := e.Value.(*srcState)
			if l.bySrc[st.src] != st {
				l.lockedL.Remove(e) // forgotten already
				continue
			}
			if !now.Before(st.lockedUntil) {
				l.drop(st)
				return
			}
		}
		if e := l.open.Front(); e != nil {
			st := e.Value.(*srcState)
			if l.bySrc[st.src] != st {
				l.open.Remove(e)
				continue
			}
			l.drop(st)
			return
		}
		if e := l.lockedL.Front(); e != nil {
			l.drop(e.Value.(*srcState))
		}
		return
	}
}

func (l *authLimiter) drop(st *srcState) {
	if st.inLocked {
		l.lockedL.Remove(st.elem)
	} else {
		l.open.Remove(st.elem)
	}
	delete(l.bySrc, st.src)
}

// report logs and publishes refusals from one source: at most once per failReportEvery, and
// when it gets locked. Nothing presented is reported, only key ids that exist.
func (l *authLimiter) report(src netip.Prefix, st *srcState, locked bool) {
	source := "unknown"
	if src.IsValid() {
		source = src.String()
		if src.Bits() == src.Addr().BitLen() {
			source = src.Addr().String()
		}
	}
	keys := make([]string, 0, len(st.keys))
	for k := range st.keys {
		keys = append(keys, k)
	}
	data := map[string]any{"source": source, "count": st.unreported, "reasons": st.reasons}
	if len(keys) > 0 {
		data["keys"] = keys
	}
	l.s.log.Warn("api credentials refused", "source", source, "count", st.unreported, "reasons", fmt.Sprint(st.reasons), "keys", strings.Join(keys, ","))
	l.s.publish(EventAuthFailed, data)
	if locked {
		l.s.log.Warn("api source locked out after refused credentials", "source", source, "for", lockFor.String())
		l.s.publish(EventAuthLocked, map[string]any{"source": source, "for_s": int(lockFor / time.Second)})
	}
}

// ---- per-key request budget ----

type bucket struct {
	tokens float64
	last   time.Time
	rate   int
}

// keyRate takes one request from the key's budget. It reports how long to wait when the budget
// is spent.
func (s *Server) keyRate(k apikey.Key) (time.Duration, bool) {
	rate := k.Restrict.Rate
	if rate <= 0 {
		rate = s.o.KeyRate
	}
	burst := float64(max(10, rate/6))
	s.kmu.Lock()
	defer s.kmu.Unlock()
	now := s.auth.now()
	b := s.buckets[k.ID]
	if b == nil || b.rate != rate {
		b = &bucket{tokens: burst, last: now, rate: rate}
		s.buckets[k.ID] = b
	}
	b.tokens = min(burst, b.tokens+now.Sub(b.last).Minutes()*float64(rate))
	b.last = now
	if b.tokens < 1 {
		s.auth.metrics.limited.Inc("key")
		return time.Duration((1 - b.tokens) / float64(rate) * float64(time.Minute)), false
	}
	b.tokens--
	return 0, true
}

// ---- per-key dispatchers ----

// dispatcher is the tool dispatcher for a request: the service's, narrowed to an API key's tools
// and guarded by its profile list.
func (s *Server) dispatcher(p principal) *mcp.Dispatcher {
	if p.kind != credKey {
		return s.disp
	}
	r := p.key.Restrict
	// A front's own machine (its local label) may run this machine's replay scripts on the
	// sessions it holds here, as this machine's agents may; the front refuses them to its keys.
	frontLocal := r.Front && p.label == cluster.LocalLabel
	sig := strings.Join(r.Tools, ",") + "|" + strings.Join(r.Profiles, ",") + "|" + strings.Join(r.Secrets, ",") +
		"|" + strconv.FormatBool(frontLocal)
	s.kmu.Lock()
	defer s.kmu.Unlock()
	if d, ok := s.disps[p.key.ID]; ok && d.sig == sig {
		return d.d
	}
	g := keyGuard(r)
	if frontLocal {
		g = frontLocalGuard(r)
	}
	d := s.disp.Narrow(r.Tools).WithGuard(g)
	s.disps[p.key.ID] = keyDispatcher{sig: sig, d: d}
	return d
}

type keyDispatcher struct {
	sig string
	d   *mcp.Dispatcher
}

// keyGuard keeps an API key's calls to what is its own: the profile tool to the profiles it may
// use (opening a profile, by session create or open, is checked by the session manager), and no
// replay scripts, which are shared by everything on this machine and managed by its operator.
// Arguments a check cannot read are refused, never passed on for the tool to judge: the tool
// may read them another way.
func keyGuard(r apikey.Restrictions) mcp.Guard {
	return func(tool string, args json.RawMessage) *tools.Result {
		if len(r.Secrets) > 0 {
			if res := secretGuard(r, tool, args); res != nil {
				return res
			}
		}
		if tool != "profile" && tool != "record" {
			return nil
		}
		var p struct {
			Action string `json:"action"`
			Name   string `json:"name"`
			To     string `json:"to"`
		}
		if json.Unmarshal(args, &p) != nil {
			return unreadableArgs(tool)
		}
		if tool == "record" {
			switch p.Action {
			case "", "log", "export", "start", "stop", "status":
				return nil
			}
			return fail(tools.CodeToolDisabled, "replay scripts are not available to API keys",
				"Replay scripts are shared by this machine's agents; ask the operator to run one (reya-browser replay run).")
		}
		if r.AnyProfile() {
			return nil
		}
		if p.Action == "list" {
			return fail(session.CodeProfileNotAllowed, "this API key may not list every profile",
				"Use the profiles the operator allowed for this key by name (GET /v1/auth lists them).")
		}
		for _, n := range []string{p.Name, p.To} {
			if n != "" && !r.AllowsProfile(n) {
				return fail(session.CodeProfileNotAllowed, "this API key may not use the profile "+quote(n),
					"Use a profile the operator allowed for this key, or ask the operator.")
			}
		}
		return nil
	}
}

// unreadableArgs refuses a call whose arguments a key's checks could not read.
func unreadableArgs(tool string) *tools.Result {
	return fail(tools.CodeInvalidParams, "the arguments of "+tool+" could not be read",
		"Send one JSON object with each param given once and of the type the tool documents.")
}

// CodeSecretNotAllowed: an API key named a secret it may not use.
const CodeSecretNotAllowed action.Code = "SECRET_NOT_ALLOWED"

// secretGuard keeps a key with a list of secrets to those: the secret tool refuses to list them
// all or to describe or request another, and no argument of any call may name another in a
// placeholder (<secret>NAME</secret>, <totp>NAME</totp>), in a batch step or a session's
// settings alike, nor by its bare name where an argument takes one (a new session's
// proxy_secret).
func secretGuard(r apikey.Restrictions, tool string, args json.RawMessage) *tools.Result {
	refuse := func() *tools.Result {
		return fail(CodeSecretNotAllowed, "this API key may not use that secret",
			"Use the secrets the operator allowed for this key (GET /v1/auth lists them).")
	}
	var v any
	if json.Unmarshal(args, &v) != nil {
		return unreadableArgs(tool)
	}
	m, _ := v.(map[string]any)
	if tool == "session" {
		// proxy_secret names the secret that holds the proxy's login, without a placeholder.
		for k, val := range m {
			if !strings.EqualFold(k, "proxy_secret") || val == nil {
				continue
			}
			str, ok := val.(string)
			if !ok {
				return unreadableArgs(tool)
			}
			if str = strings.TrimSpace(str); str == "" {
				continue
			}
			if n, err := vault.NormalizeName(str); err != nil || !r.AllowsSecret(n) {
				return refuse()
			}
		}
	}
	if tool == "secret" {
		// The tool's decoding ignores the case of keys, and a key may come twice: every
		// spelling is checked.
		for k, val := range m {
			str, _ := val.(string)
			switch {
			case strings.EqualFold(k, "action") && !strings.EqualFold(strings.TrimSpace(str), "describe") &&
				!strings.EqualFold(strings.TrimSpace(str), "request"):
				return fail(CodeSecretNotAllowed, "this API key may not list every secret",
					"Use the secrets the operator allowed for this key by name (GET /v1/auth lists them).")
			case strings.EqualFold(k, "name") && str != "":
				if n, err := vault.NormalizeName(str); err != nil || !r.AllowsSecret(n) {
					return refuse()
				}
			}
		}
	}
	bad := false
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			if !vault.HasPlaceholder(t) {
				return
			}
			parts, err := vault.ParsePlaceholders(t)
			if err != nil {
				// Every reader of placeholders uses this parser, so the tool fails the same
				// way and refuses the text with the error that says what is wrong with it.
				return
			}
			for _, p := range parts {
				if p.Kind != vault.PartLiteral && !r.AllowsSecret(p.Name) {
					bad = true
				}
			}
		case map[string]any:
			for k, val := range t {
				walk(k)
				walk(val)
			}
		case []any:
			for _, val := range t {
				walk(val)
			}
		}
	}
	walk(v)
	if bad {
		return refuse()
	}
	return nil
}

// limitsOf are the session limits of an API key. A front key's tenants share its session bound.
func limitsOf(k apikey.Key) *session.Limits {
	l := &session.Limits{MaxSessions: k.Restrict.MaxSessions, Profiles: append([]string{}, k.Restrict.Profiles...)}
	if k.Restrict.Front {
		l.Group = cluster.NodeTenant(k.ID, "")
	}
	return l
}

// frontLocalGuard is keyGuard for a front key acting for the front's own machine: replay
// scripts are allowed, everything else is as for any key.
func frontLocalGuard(r apikey.Restrictions) mcp.Guard {
	g := keyGuard(r)
	return func(tool string, args json.RawMessage) *tools.Result {
		res := g(tool, args)
		if res != nil && tool == "record" && res.Error != nil && res.Error.Code == tools.CodeToolDisabled {
			return nil
		}
		return res
	}
}

// ---- events ----

// Events about keys and sign-ins. They carry key ids, names and source addresses, never a key
// or a token.
const (
	EventKeyCreated = "key.created"
	EventKeyRevoked = "key.revoked"
	EventKeyRotated = "key.rotated"
	EventKeyExpired = "key.expired"
	EventAuthFailed = "auth.failed"
	EventAuthLocked = "auth.locked"
)

func (s *Server) publish(typ string, data map[string]any) {
	if s.o.Publish == nil {
		return
	}
	b, err := json.Marshal(data)
	if err != nil {
		b = []byte(`{}`)
	}
	s.o.Publish(events.Event{Type: typ, Data: b})
}

// ---- the key watcher ----

// keySnap is what the watcher last saw of a key.
type keySnap struct {
	status string
	gen    int
	name   string
}

// watchKeys reads the key store again every interval, publishes what changed, ends the clients
// and sessions of keys that stopped being valid, and wakes the event streams of keys that
// changed. It runs until the server stops.
func (s *Server) watchKeys(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	prev := s.keySnapshot(true)
	for {
		select {
		case <-s.base.Done():
			return
		case <-t.C:
			prev = s.checkKeys(prev)
		}
	}
}

func (s *Server) keySnapshot(first bool) map[string]keySnap {
	if err := s.o.Keys.Refresh(); err != nil && first {
		s.log.Error("the API key store cannot be read; every API key is refused until it is fixed", "err", err)
	}
	all, err := s.o.Keys.All()
	if err != nil {
		return map[string]keySnap{}
	}
	now := s.o.Keys.Now()
	out := make(map[string]keySnap, len(all))
	for _, k := range all {
		out[k.ID] = keySnap{status: k.Status(now), gen: k.Generation, name: k.Name}
	}
	return out
}

// checkKeys applies what changed since prev and returns the new snapshot.
func (s *Server) checkKeys(prev map[string]keySnap) map[string]keySnap {
	before := s.o.Keys.Err()
	cur := s.keySnapshot(false)
	if err := s.o.Keys.Err(); err != nil {
		// Requests with keys are refused until the file is fixed, but nothing is ended: a file
		// that cannot be read says nothing about which keys were revoked.
		if before == nil {
			s.log.Error("the API key store cannot be read; every API key is refused until it is fixed (their clients and sessions are kept)", "err", err)
		}
		return prev
	}
	if before != nil {
		s.log.Info("the API key store can be read again")
	}
	for id, c := range cur {
		p, seen := prev[id]
		data := map[string]any{"key": id, "name": c.name}
		switch {
		case !seen && c.status == apikey.StatusActive:
			s.log.Info("api key created", "key", id, "name", c.name)
			s.publish(EventKeyCreated, data)
		case seen && p.status != c.status && c.status == apikey.StatusRevoked:
			s.log.Info("api key revoked", "key", id, "name", c.name)
			s.publish(EventKeyRevoked, data)
		case seen && p.status != c.status && c.status == apikey.StatusExpired:
			s.log.Info("api key expired", "key", id, "name", c.name)
			s.publish(EventKeyExpired, data)
		case seen && p.gen != c.gen && c.status == apikey.StatusActive:
			s.log.Info("api key rotated", "key", id, "name", c.name)
			s.publish(EventKeyRotated, data)
		}
		if seen && (p.status != c.status || p.gen != c.gen) {
			s.wakeKey(id)
		}
	}
	for id := range prev {
		if _, ok := cur[id]; !ok {
			s.wakeKey(id)
		}
	}
	// Clients of keys that are no longer valid (revoked, expired, removed from the file) end.
	for _, id := range s.clients.keyIDs() {
		if !s.o.Keys.Valid(id, -1) {
			s.endKey(id)
		}
	}
	return cur
}

// keyWatch returns a channel closed when the key with id changes (rotated, revoked, expired).
func (s *Server) keyWatch(id string) <-chan struct{} {
	s.kmu.Lock()
	defer s.kmu.Unlock()
	ch := s.keyWake[id]
	if ch == nil {
		ch = make(chan struct{})
		s.keyWake[id] = ch
	}
	return ch
}

func (s *Server) wakeKey(id string) {
	s.kmu.Lock()
	defer s.kmu.Unlock()
	if ch := s.keyWake[id]; ch != nil {
		close(ch)
		delete(s.keyWake, id)
	}
	delete(s.buckets, id)
	delete(s.disps, id)
	// Calls made with the secret it had end: rotated, its old secret's calls; revoked or
	// expired, all of them.
	s.auth.quota.endGen(id)
}

// endKey ends every client of a key that is no longer valid (closing the sessions they hold),
// then closes the key's sessions nobody holds. It runs once per key at a time.
func (s *Server) endKey(id string) {
	s.kmu.Lock()
	if s.ending[id] {
		s.kmu.Unlock()
		return
	}
	s.ending[id] = true
	s.kmu.Unlock()
	s.wakeKey(id)
	go func() {
		defer func() {
			s.kmu.Lock()
			delete(s.ending, id)
			s.kmu.Unlock()
		}()
		n := 0
		for _, cid := range s.clients.ofKey(id) {
			if s.clients.end(cid) {
				n++
			}
		}
		if s.o.Cluster != nil {
			// A front: the key's sessions on the nodes close too, retried until done.
			s.o.Cluster.EndTenant(id)
		}
		closed := 0
		if s.o.Sessions != nil && s.base.Err() == nil {
			ctx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
			for _, i := range s.o.Sessions.List(operatorCaller).Sessions {
				if i.Key != id && !strings.HasPrefix(i.Key, cluster.NodeTenant(id, "")) {
					continue
				}
				if _, _, err := s.o.Sessions.CloseSession(ctx, operatorCaller, i.ID, true); err == nil {
					closed++
				}
			}
			cancel()
		}
		if n > 0 || closed > 0 {
			s.log.Info("an API key is no longer valid: its clients ended and its sessions closed", "key", id,
				"clients", n, "sessions", closed)
		}
	}()
}

// ---- the caller's own view ----

// whoami serves GET /v1/auth: what the request's credential is and what it may do. A key's
// holder sees its id, name, expiry and restrictions, never anything secret.
func (s *Server) whoami(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r)
	out := map[string]any{"remote": p.remote, "tls": r.TLS != nil || (p.remote && p.secure)}
	switch p.kind {
	case credKey:
		out["credential"] = "key"
		out["key"] = p.key.Info(s.o.Keys.Now())
		if p.key.Restrict.Front && s.o.NodeInfo != nil {
			out["node"] = s.o.NodeInfo(p.key)
		}
	case credAgent:
		out["credential"] = "agent_token"
	}
	s.writeData(w, r, out)
}

func (s *Server) authRoutes(add func(string, route)) {
	add("/v1/auth", route{http.MethodGet: {classAgent, s.whoami}})
}

// retryAfter sets Retry-After for results that carry a wait.
func retryAfter(h http.Header, res *tools.Result) {
	if res == nil || res.Error == nil {
		return
	}
	switch res.Error.Code {
	case CodeRateLimited, CodeAuthLocked:
	default:
		return
	}
	if m, ok := res.Data.(map[string]any); ok {
		if v, ok := m["retry_after_s"].(int); ok {
			h.Set("Retry-After", strconv.Itoa(v))
		}
	}
}

// routeEntry is one registered route.
type routeEntry struct {
	pattern string
	route   route
}
