package vault

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// AnyDomain is the stored form of the explicit "any domain" opt-in.
const AnyDomain = "*"

type patternMode uint8

const (
	modeExact      patternMode = iota // app.test
	modeSubdomain                     // *.app.test: subdomains, not the apex
	modeApexAndSub                    // .app.test: the apex and every subdomain
	modeAny                           // *
)

// Pattern is one allowed-domain entry of a secret, parsed and normalized.
//
//	app.test        that host exactly, https, any port
//	*.app.test      any subdomain of app.test, not app.test itself
//	.app.test       app.test and every subdomain
//	http://app.test also allow plain http (otherwise http is refused except on loopback)
//	app.test:8443   only that port
//	*               any host (an explicit opt-in, stored as "*")
//
// Host names are converted to ASCII with IDNA lookup rules, lower-cased and stripped of
// a trailing dot. Wildcards are allowed only as the whole leftmost label, IP literals only
// as exact hosts, and patterns that cover a whole public suffix (*.com, .co.uk) are refused.
type Pattern struct {
	mode      patternMode
	host      string // ASCII, lower-case; IPs in netip canonical form; "" for modeAny
	ip        bool
	port      uint16 // 0 = any port
	allowHTTP bool
}

// ParsePattern parses one domain pattern.
func ParsePattern(s string) (Pattern, error) {
	var p Pattern
	s = strings.TrimSpace(s)
	if s == "" {
		return p, scopeErr("empty domain pattern")
	}
	if len(s) > 300 {
		return p, scopeErr("domain pattern is too long")
	}
	if i := strings.Index(s, "://"); i >= 0 {
		switch strings.ToLower(s[:i]) {
		case "https":
		case "http":
			p.allowHTTP = true
		default:
			return p, scopeErr("domain patterns may only name the http or https scheme")
		}
		s = s[i+3:]
	}
	s = strings.TrimSuffix(s, "/")
	if s == "*" {
		p.mode = modeAny
		return p, nil
	}
	if strings.ContainsAny(s, "/?#@ \t\\%") {
		return p, scopeErr("a domain pattern is a host with an optional port, not a URL path")
	}

	host, port := s, ""
	switch {
	case strings.HasPrefix(s, "["):
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return p, scopeErr("unterminated IPv6 literal")
		}
		host, port = s[1:end], s[end+1:]
		if port != "" {
			if port[0] != ':' {
				return p, scopeErr("unexpected text after IPv6 literal")
			}
			port = port[1:]
			if port == "" {
				return p, scopeErr("empty port")
			}
		}
		if a, err := netip.ParseAddr(host); err != nil || !a.Is6() || a.Zone() != "" {
			return p, scopeErr("invalid IPv6 literal")
		}
	case strings.Count(s, ":") > 1: // bare IPv6 without brackets: no port possible
	default:
		if i := strings.LastIndexByte(s, ':'); i >= 0 {
			host, port = s[:i], s[i+1:]
			if port == "" {
				return p, scopeErr("empty port")
			}
		}
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return p, scopeErr("invalid port")
		}
		p.port = uint16(n)
	}

	switch {
	case strings.HasPrefix(host, "*."):
		p.mode, host = modeSubdomain, host[2:]
	case strings.HasPrefix(host, "."):
		p.mode, host = modeApexAndSub, host[1:]
	}
	if strings.Contains(host, "*") {
		return p, scopeErr("a wildcard is only allowed as the whole leftmost label (*.app.test)")
	}

	// "127.0.0.1." is the same address as "127.0.0.1": strip the dot before parsing.
	if a, err := netip.ParseAddr(strings.TrimSuffix(host, ".")); err == nil {
		if p.mode != modeExact {
			return p, scopeErr("IP addresses can only be allowed exactly")
		}
		if a.Zone() != "" {
			return p, scopeErr("IPv6 zones are not allowed")
		}
		p.host, p.ip = a.Unmap().String(), true
		return p, nil
	}

	h, err := normalizeHost(host)
	if err != nil {
		return p, err
	}
	p.host = h
	if p.mode == modeExact {
		if isListedPublicSuffix(h) {
			return p, scopeErr("the pattern names a public suffix, which would cover unrelated sites")
		}
	} else if _, err := publicsuffix.EffectiveTLDPlusOne(h); err != nil {
		return p, scopeErr("the wildcard covers a whole public suffix, which would include unrelated sites")
	}
	return p, nil
}

// MustParsePattern is ParsePattern for constant patterns; it panics on error.
func MustParsePattern(s string) Pattern {
	p, err := ParsePattern(s)
	if err != nil {
		panic(err)
	}
	return p
}

func normalizeHost(host string) (string, error) {
	host = strings.TrimSuffix(host, ".")
	if host == "" || !utf8.ValidString(host) {
		return "", scopeErr("invalid host name")
	}
	a, err := idna.Lookup.ToASCII(host)
	if err != nil || a == "" || len(a) > 253 {
		return "", scopeErr("invalid host name")
	}
	a = strings.ToLower(a)
	labels := strings.Split(a, ".")
	if endsInNumber(labels[len(labels)-1]) {
		// A browser parses such a host as an IPv4 address ("1.2.3", "0x7f.1"); one
		// that is not a plain dotted quad is refused rather than guessed at.
		return "", scopeErr("a host name may not end in a numeric label")
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", scopeErr("invalid host name")
		}
		for i := 0; i < len(label); i++ {
			if c := label[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", scopeErr("invalid host name")
			}
		}
	}
	return a, nil
}

// endsInNumber reports whether a last host label makes a URL parser treat the host as
// IPv4: all decimal digits, or 0x followed by hex digits.
func endsInNumber(label string) bool {
	if label == "" {
		return false
	}
	digits := "0123456789"
	if len(label) >= 2 && label[0] == '0' && (label[1] == 'x' || label[1] == 'X') {
		label, digits = label[2:], "0123456789abcdefABCDEF"
	}
	for i := 0; i < len(label); i++ {
		if strings.IndexByte(digits, label[i]) < 0 {
			return false
		}
	}
	return true
}

// isListedPublicSuffix reports whether host is itself a suffix on the public suffix
// list (com, co.uk, github.io). Unlisted single labels such as "localhost" or an
// intranet name are not, so they may be allowed exactly.
func isListedPublicSuffix(host string) bool {
	ps, icann := publicsuffix.PublicSuffix(host)
	return ps == host && (icann || strings.Contains(ps, "."))
}

// String returns the canonical form of the pattern, as stored.
func (p Pattern) String() string {
	if p.mode == modeAny {
		if p.allowHTTP {
			return "http://*"
		}
		return AnyDomain
	}
	var b strings.Builder
	if p.allowHTTP {
		b.WriteString("http://")
	}
	switch p.mode {
	case modeSubdomain:
		b.WriteString("*.")
	case modeApexAndSub:
		b.WriteString(".")
	}
	if p.ip && strings.Contains(p.host, ":") {
		b.WriteString("[" + p.host + "]")
	} else {
		b.WriteString(p.host)
	}
	if p.port != 0 {
		b.WriteString(":" + strconv.Itoa(int(p.port)))
	}
	return b.String()
}

// IsAny reports whether the pattern is the "any domain" opt-in.
func (p Pattern) IsAny() bool { return p.mode == modeAny }

// MatchResult is the outcome of matching an origin against patterns.
type MatchResult uint8

// Match results.
const (
	NoMatch  MatchResult = iota // host or port not covered
	Matched                     // allowed
	Insecure                    // host and port covered, but http without an http opt-in
)

// Match reports whether origin o is covered by the pattern.
func (p Pattern) Match(o Origin) MatchResult {
	if o.Host == "" {
		return NoMatch
	}
	if p.mode != modeAny {
		if p.port != 0 && p.port != o.Port {
			return NoMatch
		}
		switch p.mode {
		case modeExact:
			if o.Host != p.host {
				return NoMatch
			}
		case modeSubdomain:
			if o.ip || !strings.HasSuffix(o.Host, "."+p.host) {
				return NoMatch
			}
		case modeApexAndSub:
			if o.ip || (o.Host != p.host && !strings.HasSuffix(o.Host, "."+p.host)) {
				return NoMatch
			}
		}
	}
	switch o.Scheme {
	case "https":
		return Matched
	case "http":
		if p.allowHTTP || o.Loopback() {
			return Matched
		}
		return Insecure
	}
	return NoMatch
}

// matchPatterns returns the best result over a list: Matched beats Insecure beats NoMatch.
func matchPatterns(ps []Pattern, o Origin) MatchResult {
	best := NoMatch
	for _, p := range ps {
		switch p.Match(o) {
		case Matched:
			return Matched
		case Insecure:
			best = Insecure
		}
	}
	return best
}

// ParsePatterns parses a list of patterns, drops duplicates and returns them sorted by
// canonical form. "*" may not be combined with other patterns.
func ParsePatterns(list []string) ([]Pattern, error) {
	out := make([]Pattern, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, s := range list {
		p, err := ParsePattern(s)
		if err != nil {
			return nil, err
		}
		k := p.String()
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, p)
	}
	for _, p := range out {
		if p.IsAny() && len(out) > 1 {
			return nil, scopeErr(`"*" (any domain) cannot be combined with other patterns`)
		}
	}
	sortPatterns(out)
	return out, nil
}

func sortPatterns(ps []Pattern) {
	// insertion sort: lists are short
	for i := 1; i < len(ps); i++ {
		for j := i; j > 0 && ps[j].String() < ps[j-1].String(); j-- {
			ps[j], ps[j-1] = ps[j-1], ps[j]
		}
	}
}

func patternStrings(ps []Pattern) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
	}
	return out
}

// Origin is a web origin (scheme, host, port) as used for frames.
type Origin struct {
	Scheme string // "https" or "http"
	Host   string // ASCII, lower-case, no trailing dot; IPs in canonical form
	Port   uint16 // explicit or the scheme's default
	ip     bool
}

// ParseOrigin parses an origin such as "https://app.test" or "http://127.0.0.1:8080".
// A full URL is accepted and reduced to its origin. Opaque origins ("null", about:,
// data:, blob:, file:) and schemes other than http and https are refused: a secret is
// never released to a frame whose origin cannot be checked.
func ParseOrigin(s string) (Origin, error) {
	var o Origin
	s = strings.TrimSpace(s)
	if s == "" || s == "null" {
		return o, newErr(CodeDomainDenied, "the frame has an opaque origin")
	}
	u, err := url.Parse(s)
	if err != nil {
		return o, newErr(CodeDomainDenied, "the frame origin cannot be parsed")
	}
	o.Scheme = strings.ToLower(u.Scheme)
	switch o.Scheme {
	case "https":
		o.Port = 443
	case "http":
		o.Port = 80
	default:
		return o, newErr(CodeDomainDenied, "the frame origin is not http or https")
	}
	host := u.Hostname()
	if host == "" {
		return o, newErr(CodeDomainDenied, "the frame origin has no host")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return o, newErr(CodeDomainDenied, "the frame origin has an invalid port")
		}
		o.Port = uint16(n)
	}
	if a, err := netip.ParseAddr(strings.TrimSuffix(host, ".")); err == nil {
		if a.Zone() != "" {
			return o, newErr(CodeDomainDenied, "the frame origin has an IPv6 zone")
		}
		o.Host, o.ip = a.Unmap().String(), true
		return o, nil
	}
	h, err := normalizeHost(host)
	if err != nil {
		return o, newErr(CodeDomainDenied, "the frame origin has an invalid host")
	}
	o.Host = h
	return o, nil
}

// Loopback reports whether the origin is a loopback host (localhost, *.localhost,
// 127.0.0.0/8, ::1). Plain http is accepted there without an opt-in.
func (o Origin) Loopback() bool {
	if o.ip {
		a, err := netip.ParseAddr(o.Host)
		return err == nil && a.IsLoopback()
	}
	return o.Host == "localhost" || strings.HasSuffix(o.Host, ".localhost")
}

// String returns the serialized origin, omitting the default port.
func (o Origin) String() string {
	if o.Host == "" {
		return "null"
	}
	h := o.Host
	if o.ip && strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	if (o.Scheme == "https" && o.Port == 443) || (o.Scheme == "http" && o.Port == 80) {
		return o.Scheme + "://" + h
	}
	return o.Scheme + "://" + h + ":" + strconv.Itoa(int(o.Port))
}

func scopeErr(msg string) error { return newErr(CodeScopeInvalid, msg) }
