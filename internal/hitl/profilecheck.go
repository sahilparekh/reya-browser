package hitl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cookiestore"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Status is what an offline check says of a profile's sign-in to a site.
type Status string

// Statuses.
const (
	// StatusLive: the sign-in cookies are there and not expired.
	StatusLive Status = "live"
	// StatusExpired: the sign-in cookies are there but expired.
	StatusExpired Status = "expired"
	// StatusAbsent: there are no sign-in cookies for the site.
	StatusAbsent Status = "absent"
	// StatusUnreadable: the cookie database could not be read (damaged, mid-write, unknown layout).
	StatusUnreadable Status = "unreadable"
)

// infraCookies are cookies that bot managers, load balancers and consent tools set with the
// HttpOnly and Secure flags, which say nothing about a sign-in. The heuristic ignores them.
var infraCookies = []string{
	"__cf_bm", "cf_clearance", "_cfuvid", "__cflb", "__cfruid", "__cfwaitingroom",
	"awsalb", "awsalbcors", "awsalbtg", "awsalbtgcors", "_abck", "bm_sz", "bm_sv", "bm_mi", "ak_bmsc",
	"datadome", "incap_ses", "visid_incap", "nlbi", "reese84", "__ddg1_", "__ddg2_",
}

func infraCookie(name string) bool {
	n := strings.ToLower(name)
	for _, p := range infraCookies {
		if n == p || strings.HasPrefix(n, p+"_") {
			return true
		}
	}
	return false
}

// CookieStatus is one named cookie's state.
type CookieStatus struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	// Expires is the latest expiry among the cookie's copies (zero for a session cookie).
	Expires time.Time `json:"expires,omitzero"`
	// Session is set when the only copy is a session cookie, which the browser drops at its
	// next start unless it restores the session.
	Session bool `json:"session,omitempty"`
}

// CheckResult is the answer of an offline sign-in check. It never holds a cookie value.
type CheckResult struct {
	Profile string `json:"profile"`
	Site    string `json:"site"`
	Status  Status `json:"status"`
	// Heuristic is set when no cookie names were given: the status is then a guess.
	Heuristic bool `json:"heuristic,omitempty"`
	// Cookies are the named cookies, or the cookies the heuristic counted.
	Cookies []CookieStatus `json:"cookies"`
	// Detail says how the answer was reached, or why the database could not be read.
	Detail string `json:"detail"`
}

// Summary is the answer in one line.
func (r CheckResult) Summary() string {
	s := string(r.Status)
	if r.Heuristic && (r.Status == StatusLive || r.Status == StatusExpired) {
		s = "probably " + s
	}
	return fmt.Sprintf("profile %s on %s: %s — %s", r.Profile, r.Site, s, r.Detail)
}

// CheckOptions configure CheckProfile.
type CheckOptions struct {
	Profile string
	// Site is a host or a registrable domain; its whole registrable domain is looked at.
	Site string
	// Cookies are the sign-in cookie names. Empty uses the heuristic (see CheckProfile).
	Cookies []string
	// Now is the clock (tests).
	Now func() time.Time
	// Holder names who holds the profile while it is read.
	Holder string
}

// CheckProfile reports whether a kept profile is still signed in to a site, from its cookie
// database alone: no browser is started, no cookie value is decrypted or returned (names,
// flags and expiry only). The profile is locked while it is read, so no session can start on it
// meanwhile, and a profile a browser uses is refused (PROFILE_IN_USE): its database may be
// mid-write.
//
// With cookie names (given, or kept in the profile's metadata for the site), the site is live when every named cookie is there and unexpired, expired
// when one is only there expired, and absent when one is missing. Without names a heuristic
// decides, and says so: a site is probably live when it has an unexpired persistent cookie
// marked both HttpOnly and Secure (how sign-in cookies are set), not counting the cookies of
// bot managers and load balancers; probably expired when it only has expired ones; absent
// otherwise.
func CheckProfile(ctx context.Context, store *profile.Store, o CheckOptions) (CheckResult, error) {
	host, err := cookiestore.NormalizeHost(strings.TrimSpace(o.Site))
	if err != nil || host == "" {
		return CheckResult{}, action.New(tools.CodeInvalidParams, fmt.Sprintf("%q is not a site", o.Site), "Give a host such as app.example.com.")
	}
	if cookiestore.IsPublicSuffix(host) {
		return CheckResult{}, action.New(tools.CodeInvalidParams,
			fmt.Sprintf("%q is a public suffix, under which unrelated sites register; it names no site", o.Site),
			"Give the site's own host, such as app.example.com.")
	}
	site := cookiestore.Registrable(host)
	res := CheckResult{Profile: o.Profile, Site: site, Heuristic: len(o.Cookies) == 0, Cookies: []CookieStatus{}}
	if o.Holder == "" {
		o.Holder = "profile check"
	}
	b, err := store.Acquire(o.Profile, o.Holder)
	if err != nil {
		return CheckResult{}, err
	}
	defer b.Release()
	// The profile may name the site's sign-in cookies itself.
	if len(o.Cookies) == 0 {
		if m, err := b.Meta(); err == nil {
			for _, k := range []string{host, site} {
				if names := m.AuthCookies[k]; len(names) > 0 {
					o.Cookies = names
					res.Heuristic = false
					break
				}
			}
		}
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	got, err := cookiestore.Read(ctx, cookiestore.Options{UserDataDir: b.UserDataDir(), Now: now,
		Filter: cookiestore.Filter{Hosts: []string{site}, Site: true, IncludeExpired: true}})
	switch {
	case errors.Is(err, cookiestore.ErrNoDatabase):
		res.Status, res.Detail = StatusAbsent, "the profile has no cookies yet"
		res.Cookies = namedAbsent(o.Cookies)
		return res, nil
	case errors.Is(err, cookiestore.ErrProfileInUse):
		return CheckResult{}, action.Wrap(err, profile.CodeInUse, "profile "+o.Profile+" is in use by a running browser",
			"Close the session on it (or its browser) and check again; a live database may be mid-write.")
	case err != nil:
		if ctx.Err() != nil {
			return CheckResult{}, err
		}
		res.Status, res.Detail = StatusUnreadable, "the cookie database could not be read: "+readProblem(err)
		return res, nil
	}
	t := now()
	if len(o.Cookies) > 0 {
		res.Status = StatusLive
		for _, name := range o.Cookies {
			cs := named(got.Cookies, name, t)
			res.Cookies = append(res.Cookies, cs)
			switch {
			case cs.Status == StatusAbsent:
				res.Status = StatusAbsent
			case cs.Status == StatusExpired && res.Status == StatusLive:
				res.Status = StatusExpired
			}
		}
		res.Detail = fmt.Sprintf("checked %d named cookie(s)", len(o.Cookies))
		return res, nil
	}
	var live, expired []CookieStatus
	for _, c := range got.Cookies {
		if !c.HTTPOnly || !c.Secure || !c.Persistent || c.Partitioned() || infraCookie(c.Name) {
			continue
		}
		cs := CookieStatus{Name: c.Name, Status: StatusLive, Expires: c.Expires}
		if c.Expired(t) {
			cs.Status = StatusExpired
			expired = append(expired, cs)
		} else {
			live = append(live, cs)
		}
	}
	switch {
	case len(live) > 0:
		res.Status, res.Cookies = StatusLive, dedupe(live)
		res.Detail = "an unexpired HttpOnly+Secure cookie is there (a guess: name the sign-in cookies with --cookie to be sure)"
	case len(expired) > 0:
		res.Status, res.Cookies = StatusExpired, dedupe(expired)
		res.Detail = "only expired HttpOnly+Secure cookies are there (a guess: name the sign-in cookies with --cookie to be sure)"
	default:
		res.Status = StatusAbsent
		res.Detail = "no HttpOnly+Secure cookie is there for the site"
	}
	return res, nil
}

func namedAbsent(names []string) []CookieStatus {
	out := []CookieStatus{}
	for _, n := range names {
		out = append(out, CookieStatus{Name: n, Status: StatusAbsent})
	}
	return out
}

// named is the state of one named cookie among the site's copies: live if any copy is live.
func named(cs []cookiestore.Cookie, name string, now time.Time) CookieStatus {
	out := CookieStatus{Name: name, Status: StatusAbsent}
	for _, c := range cs {
		if c.Name != name {
			continue
		}
		switch {
		case !c.Expired(now):
			if out.Status != StatusLive || (!c.Session && out.Session) {
				out.Session = c.Session
			}
			out.Status = StatusLive
		case out.Status == StatusAbsent:
			out.Status = StatusExpired
		}
		if c.Expires.After(out.Expires) {
			out.Expires = c.Expires
		}
	}
	return out
}

// dedupe keeps one entry per name: the one that expires last.
func dedupe(cs []CookieStatus) []CookieStatus {
	slices.SortFunc(cs, func(a, b CookieStatus) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return b.Expires.Compare(a.Expires)
	})
	return slices.CompactFunc(cs, func(a, b CookieStatus) bool { return a.Name == b.Name })
}

// readProblem says why a database could not be read, without paths.
func readProblem(err error) string {
	switch {
	case errors.Is(err, cookiestore.ErrHotJournal):
		return "it holds an unfinished write (a browser may have crashed)"
	case errors.Is(err, cookiestore.ErrCorrupt):
		return "it is damaged or not a cookie database"
	case errors.Is(err, cookiestore.ErrUnsupported):
		return "its layout is not one this version reads"
	case errors.Is(err, cookiestore.ErrNotRegular):
		return "it is not a regular file"
	}
	return "an unexpected error"
}
