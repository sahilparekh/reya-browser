package dashboard

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// How a browser gets into the dashboard, and why an agent cannot.
//
// The only way in is a one-time sign-in code, made on the operator channel (the operator token,
// which agents never hold) by `reya-browser dashboard`. Opening /ui/login?code=… once trades the
// code for a cookie and redirects to a URL without it. The cookie is random, HttpOnly,
// SameSite=Strict and scoped to /ui; the service keeps only its digest, in memory, so a restart
// signs every browser out. Bearer tokens are refused on every dashboard route, so neither the
// agent token nor the operator token opens the dashboard's API or live view directly.
//
// Requests from other web pages are refused: a request that changes something, and every live
// view connection, must carry an Origin equal to the dashboard's own, and API calls must come
// from the same origin (Sec-Fetch-Site) and carry X-Reya-UI: 1, which a cross-site page cannot
// send without a CORS preflight that is never answered.

// CookieName is the dashboard's session cookie.
const CookieName = "rb_ui"

// UIHeader must be sent with every API request that changes something.
const UIHeader = "X-Reya-UI"

// Lifetimes.
const (
	// CodeTTL is how long a sign-in code may be used, once.
	CodeTTL = 2 * time.Minute
	// sessionIdle signs a browser out after this long without a request.
	sessionIdle = 12 * time.Hour
	// sessionMax signs a browser out this long after it signed in, however busy.
	sessionMax = 7 * 24 * time.Hour
	maxCodes   = 16
	maxCookies = 32
)

type loginCode struct {
	expires time.Time
	next    string // where to go after signing in ("" or a session id)
}

type cookieSession struct {
	created, seen time.Time
}

// auth holds the outstanding sign-in codes and the signed-in browsers, by digest.
type auth struct {
	now func() time.Time

	mu       sync.Mutex
	codes    map[[32]byte]loginCode
	sessions map[[32]byte]*cookieSession
}

func newAuth() *auth {
	return &auth{now: time.Now, codes: map[[32]byte]loginCode{}, sessions: map[[32]byte]*cookieSession{}}
}

func randomToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func digest(s string) [32]byte { return sha256.Sum256([]byte(s)) }

// newCode makes a one-time sign-in code that leads to next (a session id, or "").
func (a *auth) newCode(next string) string {
	code := randomToken()
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for d, c := range a.codes {
		if now.After(c.expires) {
			delete(a.codes, d)
		}
	}
	for len(a.codes) >= maxCodes {
		var oldest [32]byte
		var at time.Time
		for d, c := range a.codes {
			if at.IsZero() || c.expires.Before(at) {
				oldest, at = d, c.expires
			}
		}
		delete(a.codes, oldest)
	}
	a.codes[digest(code)] = loginCode{expires: now.Add(CodeTTL), next: next}
	return code
}

// useCode spends a sign-in code: it returns a new cookie value and where to go, or ok false.
func (a *auth) useCode(code string) (cookie, next string, ok bool) {
	if code == "" || len(code) > 128 {
		return "", "", false
	}
	d := digest(code)
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	c, found := a.codes[d]
	if !found {
		return "", "", false
	}
	delete(a.codes, d)
	if now.After(c.expires) {
		return "", "", false
	}
	for len(a.sessions) >= maxCookies {
		var oldest [32]byte
		var at time.Time
		for k, s := range a.sessions {
			if at.IsZero() || s.seen.Before(at) {
				oldest, at = k, s.seen
			}
		}
		delete(a.sessions, oldest)
	}
	cookie = randomToken()
	a.sessions[digest(cookie)] = &cookieSession{created: now, seen: now}
	return cookie, c.next, true
}

// check reports whether the request carries a live dashboard cookie, and keeps it alive.
func (a *auth) check(r *http.Request) bool {
	cs := r.CookiesNamed(CookieName)
	if len(cs) != 1 || cs[0].Value == "" || len(cs[0].Value) > 128 {
		return false
	}
	d := digest(cs[0].Value)
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	// Keys are digests of random values: looking one up says nothing about another.
	s := a.sessions[d]
	if s == nil {
		return false
	}
	if now.Sub(s.seen) > sessionIdle || now.Sub(s.created) > sessionMax {
		delete(a.sessions, d)
		return false
	}
	s.seen = now
	return true
}

// signOut forgets the request's cookie.
func (a *auth) signOut(r *http.Request) {
	for _, c := range r.CookiesNamed(CookieName) {
		a.mu.Lock()
		delete(a.sessions, digest(c.Value))
		a.mu.Unlock()
	}
}

// signOutAll forgets every signed-in browser and unused code; it returns how many browsers.
func (a *auth) signOutAll() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := len(a.sessions)
	clear(a.sessions)
	clear(a.codes)
	return n
}

// sameOrigin reports whether the request's Origin is the dashboard's own (http://Host, or
// https://Host when it was reached over HTTPS).
func sameOrigin(r *http.Request) bool {
	o := r.Header.Values("Origin")
	scheme := "http://"
	if isSecure(r) {
		scheme = "https://"
	}
	return len(o) == 1 && strings.EqualFold(o[0], scheme+r.Host)
}

// fetchSite returns the Sec-Fetch-Site header ("" when absent: not a browser, or an old one).
func fetchSite(r *http.Request) string { return strings.ToLower(r.Header.Get("Sec-Fetch-Site")) }

// isLoopbackConn reports whether the request came in on a loopback listener.
func isLoopbackConn(r *http.Request) bool {
	a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	host, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return false
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
