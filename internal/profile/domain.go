package profile

import (
	"errors"
	"net"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// normalizeHost lower-cases a host or cookie domain and drops a leading dot (cookie host keys
// for domain cookies start with one) and a trailing dot (the fully qualified form).
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimSuffix(h, ".")
	return strings.TrimPrefix(h, ".")
}

// Registrable returns the registrable domain (eTLD+1) of a host: "www.App.test." gives
// "app.test" and "a.b.example.co.uk" gives "example.co.uk". IP addresses and single-label
// hosts (localhost) are returned as they are.
func Registrable(host string) (string, error) {
	h := strings.TrimPrefix(normalizeHost(host), "www.")
	if h == "" {
		return "", errors.New("empty domain")
	}
	if strings.ContainsAny(h, "/:@ ") && net.ParseIP(strings.Trim(h, "[]")) == nil {
		return "", errors.New("not a domain: " + host)
	}
	if net.ParseIP(strings.Trim(h, "[]")) != nil || !strings.Contains(h, ".") {
		return h, nil
	}
	r, err := publicsuffix.EffectiveTLDPlusOne(h)
	if err != nil {
		// The host is itself a public suffix (for example "co.uk").
		return h, nil
	}
	return r, nil
}

// HostApplies reports whether a cookie stored for host (a cookie host key, possibly with a
// leading dot) is relevant to domain d: the same host, a parent of d (the browser sends a
// parent-domain cookie to d), or a subdomain of d. Siblings and look-alike suffixes
// ("notexample.com" for "example.com") never match.
func HostApplies(host, d string) bool {
	h, dd := normalizeHost(host), normalizeHost(d)
	if h == "" || dd == "" {
		return false
	}
	return h == dd || strings.HasSuffix(dd, "."+h) || strings.HasSuffix(h, "."+dd)
}
