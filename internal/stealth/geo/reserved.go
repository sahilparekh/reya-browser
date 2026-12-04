package geo

import (
	"net/netip"
)

type reservedRange struct {
	prefix netip.Prefix
	reason string
}

// reserved lists ranges that are not globally routable unicast space (IANA
// special-purpose registries for IPv4 and IPv6). Addresses in them never
// identify where a person is.
var reserved = func() []reservedRange {
	rows := []struct{ p, r string }{
		{"0.0.0.0/8", "\"this network\""},
		{"10.0.0.0/8", "private"},
		{"100.64.0.0/10", "shared address space (CGNAT)"},
		{"127.0.0.0/8", "loopback"},
		{"169.254.0.0/16", "link-local"},
		{"172.16.0.0/12", "private"},
		{"192.0.0.0/24", "IETF protocol assignment"},
		{"192.0.2.0/24", "documentation"},
		{"192.31.196.0/24", "AS112 service"},
		{"192.52.193.0/24", "AMT"},
		{"192.88.99.0/24", "deprecated 6to4 relay anycast"},
		{"192.168.0.0/16", "private"},
		{"192.175.48.0/24", "AS112 service"},
		{"198.18.0.0/15", "benchmarking"},
		{"198.51.100.0/24", "documentation"},
		{"203.0.113.0/24", "documentation"},
		{"224.0.0.0/4", "multicast"},
		{"240.0.0.0/4", "reserved"},
		{"::/128", "unspecified"},
		{"::1/128", "loopback"},
		{"::/96", "deprecated IPv4-compatible"},
		{"64:ff9b:1::/48", "local-use NAT64"},
		{"100::/64", "discard-only"},
		{"2001::/23", "IETF protocol assignment"},
		{"2001:db8::/32", "documentation"},
		{"2620:4f:8000::/48", "AS112 service"},
		{"3fff::/20", "documentation"},
		{"5f00::/16", "segment routing"},
		{"fc00::/7", "unique local (private)"},
		{"fe80::/10", "link-local"},
		{"fec0::/10", "deprecated site-local"},
		{"ff00::/8", "multicast"},
		// Last: the rest of ::/8, including 0:ffff::/96 and the SIIT
		// ::ffff:0:0:0/96; the narrower ranges above give better reasons.
		{"::/8", "IETF reserved"},
	}
	out := make([]reservedRange, len(rows))
	for i, r := range rows {
		out[i] = reservedRange{netip.MustParsePrefix(r.p), r.r}
	}
	return out
}()

// nat64 is the well-known NAT64 prefix (RFC 6052): the last 32 bits are the
// IPv4 address being reached.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// sixToFour is the 6to4 prefix (RFC 3056): bits 16-47 are the IPv4 address
// of the site's relay router, which is where the traffic comes from.
var sixToFour = netip.MustParsePrefix("2002::/16")

// normalizeAddr maps IPv4-mapped, NAT64 and 6to4 IPv6 addresses to the IPv4
// address they carry and drops any zone.
func normalizeAddr(ip netip.Addr) netip.Addr {
	ip = ip.WithZone("").Unmap()
	if !ip.Is6() {
		return ip
	}
	b := ip.As16()
	switch {
	case nat64.Contains(ip):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	case sixToFour.Contains(ip):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
	}
	return ip
}

// checkPublic returns a *NoPublicLocationError when ip (already normalized)
// is not a globally routable unicast address.
func checkPublic(ip netip.Addr) *NoPublicLocationError {
	if !ip.IsValid() {
		return &NoPublicLocationError{IP: ip, Reason: "invalid"}
	}
	for _, r := range reserved {
		if r.prefix.Addr().Is4() == ip.Is4() && r.prefix.Contains(ip) {
			return &NoPublicLocationError{IP: ip, Prefix: r.prefix, Reason: r.reason}
		}
	}
	return nil
}

// IsPublic reports whether ip (after unmapping IPv4-mapped, NAT64 and 6to4
// forms)
// is a globally routable unicast address that can have a location.
func IsPublic(ip netip.Addr) bool { return checkPublic(normalizeAddr(ip)) == nil }
