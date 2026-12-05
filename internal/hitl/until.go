// Package hitl holds the parts of handing a session to a person that need no browser: the
// conditions that say a person finished (a sign-in landed, a page moved on), the offline check
// of whether a profile is still signed in to a site, and the error codes of both.
//
// Conditions look at what every tab shows (address and title) and at cookie names; a cookie's
// value is never read, compared or reported.
package hitl

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cookiestore"
)

// Error codes of this package.
const (
	// CodeLoginTimeout: the sign-in condition did not become true in time. The session stays
	// paused for the person; calling login again keeps waiting without reloading the page.
	CodeLoginTimeout action.Code = "LOGIN_TIMEOUT"
	// CodeHumanTimeout: a wait for a person to hand the session back ran out; the session
	// stays paused.
	CodeHumanTimeout action.Code = "HUMAN_TIMEOUT"
	// CodeConditionInvalid: an until condition that cannot be read.
	CodeConditionInvalid action.Code = "CONDITION_INVALID"
)

// CondKind is what a condition looks at.
type CondKind string

// Condition kinds.
const (
	// URLContains: some tab's address contains the text.
	URLContains CondKind = "url_contains"
	// URLMatches: some tab's address matches the regular expression.
	URLMatches CondKind = "url_matches"
	// TitleContains: some tab's title contains the text.
	TitleContains CondKind = "title_contains"
	// Cookie: a cookie with the name exists for the site (by name only).
	Cookie CondKind = "cookie"
	// LeftPage: no tab shows the sign-in page any more (its host and path). It is the default
	// when no condition is given.
	LeftPage CondKind = "left_page"
)

// Condition says when a person is done.
type Condition struct {
	Kind  CondKind
	Value string
	// Site is the registrable domain a cookie condition looks at.
	Site string
	re   *regexp.Regexp
}

// Tab is what a condition sees of one tab.
type Tab struct {
	URL, Title string
}

// CookieName is a cookie without its value.
type CookieName struct {
	Name, Domain string
}

// UntilSyntax describes the accepted conditions, for hints.
const UntilSyntax = "url_contains:TEXT, url_matches:REGEX, title_contains:TEXT or cookie:NAME[@site]"

// MaxPattern bounds a url_matches pattern.
const MaxPattern = 500

// ParseUntil reads a condition. loginURL is the sign-in page: an empty condition means leaving
// it, and a cookie condition without a site looks at the sign-in page's site.
func ParseUntil(s, loginURL string) (Condition, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		u, err := url.Parse(loginURL)
		if err != nil || u.Host == "" {
			return Condition{}, invalidCond("the sign-in page has no address to leave, so a condition is needed")
		}
		return Condition{Kind: LeftPage, Value: strings.ToLower(u.Host) + strings.TrimRight(u.EscapedPath(), "/")}, nil
	}
	kind, value, ok := strings.Cut(s, ":")
	if !ok || strings.TrimSpace(value) == "" {
		return Condition{}, invalidCond(fmt.Sprintf("%q is not a condition", s))
	}
	c := Condition{Kind: CondKind(strings.ToLower(strings.TrimSpace(kind))), Value: strings.TrimSpace(value)}
	switch c.Kind {
	case "url":
		c.Kind = URLContains
	case "title":
		c.Kind = TitleContains
	case URLContains, TitleContains:
	case URLMatches:
		if len(c.Value) > MaxPattern {
			return Condition{}, invalidCond(fmt.Sprintf("url_matches: the pattern is over %d characters", MaxPattern))
		}
		re, err := regexp.Compile(c.Value)
		if err != nil {
			return Condition{}, invalidCond("url_matches: the regular expression does not compile")
		}
		c.re = re
	case Cookie:
		name, site, hasSite := strings.Cut(c.Value, "@")
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, " ;=,\t") {
			return Condition{}, invalidCond("cookie: give a cookie name, such as cookie:sid or cookie:sid@app.test")
		}
		if !hasSite {
			u, err := url.Parse(loginURL)
			if err != nil || u.Hostname() == "" {
				return Condition{}, invalidCond("cookie: name the site, such as cookie:sid@app.test")
			}
			site = u.Hostname()
		}
		c.Value, c.Site = name, cookiestore.Registrable(strings.TrimSpace(site))
		if c.Site == "" || cookiestore.IsPublicSuffix(c.Site) {
			return Condition{}, invalidCond(fmt.Sprintf("cookie: %q is not a site", site))
		}
	default:
		return Condition{}, invalidCond(fmt.Sprintf("%q is not a known condition", kind))
	}
	return c, nil
}

func invalidCond(msg string) error {
	return action.New(CodeConditionInvalid, msg, "Use "+UntilSyntax+".")
}

// String is the condition as it is written.
func (c Condition) String() string {
	switch c.Kind {
	case Cookie:
		return "cookie:" + c.Value + "@" + c.Site
	case LeftPage:
		return "left the page " + c.Value
	}
	return string(c.Kind) + ":" + c.Value
}

// NeedsCookies reports whether the condition looks at cookies.
func (c Condition) NeedsCookies() bool { return c.Kind == Cookie }

// Match reports whether the condition holds for these tabs and cookies.
func (c Condition) Match(tabs []Tab, cookies []CookieName) bool {
	switch c.Kind {
	case Cookie:
		for _, k := range cookies {
			if k.Name == c.Value && cookiestore.Registrable(strings.TrimPrefix(k.Domain, ".")) == c.Site {
				return true
			}
		}
		return false
	case LeftPage:
		// Blank and browser pages say nothing; some tab must show a page, and none the sign-in page.
		seen := false
		for _, t := range tabs {
			u, err := url.Parse(t.URL)
			if err != nil || u.Host == "" {
				continue
			}
			if strings.ToLower(u.Host)+strings.TrimRight(u.EscapedPath(), "/") == c.Value {
				return false
			}
			seen = true
		}
		return seen
	}
	for _, t := range tabs {
		switch c.Kind {
		case URLContains:
			if strings.Contains(t.URL, c.Value) {
				return true
			}
		case URLMatches:
			if c.re != nil && c.re.MatchString(t.URL) {
				return true
			}
		case TitleContains:
			if strings.Contains(t.Title, c.Value) {
				return true
			}
		}
	}
	return false
}
