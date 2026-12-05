package cookiestore

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// ErrInvalidHost means a host given to a filter is not a host name or IP
// address. A filter never silently becomes "no filter".
var ErrInvalidHost = errors.New("cookiestore: invalid host")

// NormalizeHost turns a host as a person or a URL gives it into the form
// cookie host keys use: lower case, no leading or trailing dot, no port,
// internationalised names in punycode ("Bücher.Example:8080" gives
// "xn--bcher-kva.example"), IPv6 addresses in brackets. It fails with
// ErrInvalidHost for anything else, including an empty host.
func NormalizeHost(h string) (string, error) {
	in := h
	h = strings.TrimSpace(h)
	if ip := parseIP(h); ip != nil {
		return ipKey(ip), nil
	}
	if host, port, err := net.SplitHostPort(h); err == nil && isPort(port) {
		h = host
		if ip := parseIP(h); ip != nil {
			return ipKey(ip), nil
		}
	}
	h = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(h, "."), "."))
	if h == "" {
		return "", fmt.Errorf("%w: %q", ErrInvalidHost, in)
	}
	a, err := idna.Punycode.ToASCII(h)
	if err != nil || !validHostName(a) {
		return "", fmt.Errorf("%w: %q", ErrInvalidHost, in)
	}
	return a, nil
}

// isPort reports whether p is a decimal port number.
func isPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}

// parseIP parses an IP address, bare or in brackets.
func parseIP(h string) net.IP {
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return net.ParseIP(h)
}

// ipKey is the form a browser stores an IP host in: dotted IPv4, bracketed
// IPv6.
func ipKey(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return "[" + ip.String() + "]"
}

// validHostName reports whether h is an ASCII host name made of non-empty
// labels of letters, digits, '-' and '_'.
func validHostName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if l == "" || len(l) > 63 {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

// normalizeHost is NormalizeHost with "" for an invalid host.
func normalizeHost(h string) string {
	n, err := NormalizeHost(h)
	if err != nil {
		return ""
	}
	return n
}

// keyHost normalises a stored cookie host key (dropping its leading dot);
// a key NormalizeHost refuses is only lower-cased and trimmed, so it can
// still match itself exactly.
func keyHost(k string) string {
	if n := normalizeHost(k); n != "" {
		return n
	}
	k = strings.ToLower(strings.TrimSpace(k))
	return strings.TrimSuffix(strings.TrimPrefix(k, "."), ".")
}

// Registrable returns the registrable domain (eTLD+1) of a host: "www.App.test."
// gives "app.test" and "a.b.example.co.uk" gives "example.co.uk". A host
// that is itself a public suffix, an IP address or a single label is
// returned normalised but otherwise as it is; an invalid host gives "".
func Registrable(host string) string {
	h, err := NormalizeHost(host)
	if err != nil {
		return ""
	}
	if parseIP(h) != nil || !strings.Contains(h, ".") {
		return h
	}
	r, err := publicsuffix.EffectiveTLDPlusOne(h)
	if err != nil {
		return h
	}
	return r
}

// HostApplies reports whether a cookie stored under hostKey concerns host
// d: it is d's own cookie, a domain cookie of a parent domain (which the
// browser sends to d), or a cookie of a subdomain of d. Siblings, host-only
// cookies of a parent, look-alike suffixes ("notexample.com" for
// "example.com") and parts of IP addresses never match. d is normalised as
// NormalizeHost does; an invalid d matches nothing.
func HostApplies(hostKey, d string) bool {
	h := keyHost(hostKey)
	dd, err := NormalizeHost(d)
	if h == "" || err != nil {
		return false
	}
	if parseIP(h) != nil || parseIP(dd) != nil {
		if ip := parseIP(h); ip != nil {
			h = ipKey(ip)
		}
		return h == dd
	}
	if h == dd || strings.HasSuffix(h, "."+dd) {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(hostKey), ".") && strings.HasSuffix(dd, "."+h)
}

// IsPublicSuffix reports whether host is a public suffix ("com", "co.uk", "github.io"): a name
// under which unrelated sites register, so it names no site of its own. IP addresses and
// single-label private names (localhost) are not public suffixes. host is normalised as
// NormalizeHost does; an invalid host counts as one, so callers refuse it.
func IsPublicSuffix(host string) bool {
	h, err := NormalizeHost(host)
	if err != nil {
		return true
	}
	if parseIP(h) != nil {
		return false
	}
	ps, icann := publicsuffix.PublicSuffix(h)
	return ps == h && (icann || strings.Contains(h, "."))
}
