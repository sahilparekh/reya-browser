package geo

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func TestReservedAddressesHaveNoLocation(t *testing.T) {
	// ModeNever with an empty directory: any database access would fail with
	// ErrUnavailable, so these must be answered before it.
	p := newProvider(t, Options{Mode: ModeNever})
	cases := map[string]string{
		"0.1.2.3":           "\"this network\"",
		"10.1.2.3":          "private",
		"100.64.0.1":        "shared address space (CGNAT)",
		"100.127.255.254":   "shared address space (CGNAT)",
		"127.0.0.1":         "loopback",
		"169.254.1.1":       "link-local",
		"172.16.0.1":        "private",
		"172.31.255.255":    "private",
		"192.0.0.8":         "IETF protocol assignment",
		"192.0.2.1":         "documentation",
		"192.168.1.1":       "private",
		"198.18.0.1":        "benchmarking",
		"198.51.100.7":      "documentation",
		"203.0.113.7":       "documentation",
		"224.0.0.251":       "multicast",
		"240.0.0.1":         "reserved",
		"255.255.255.255":   "reserved",
		"::":                "unspecified",
		"::1":               "loopback",
		"::ffff:10.0.0.1":   "private", // IPv4-mapped
		"::ffff:100.64.1.1": "shared address space (CGNAT)",
		"64:ff9b::a00:1":    "private", // NAT64 of 10.0.0.1
		"64:ff9b:1::1":      "local-use NAT64",
		"100::1":            "discard-only",
		"2001:db8::1":       "documentation",
		"3fff::1":           "documentation",
		"fc00::1":           "unique local (private)",
		"fd12:3456::1":      "unique local (private)",
		"fe80::1":           "link-local",
		"fe80::1%eth0":      "link-local",
		"ff02::1":           "multicast",
		"0:ffff::1":         "IETF reserved",
		"::ffff:0:a00:1":    "IETF reserved", // SIIT-translated
		"2620:4f:8000::1":   "AS112 service",
		"2002:a00:1::1":     "private", // 6to4 of 10.0.0.1
	}
	for s, reason := range cases {
		ip := netip.MustParseAddr(s)
		_, err := p.Lookup(context.Background(), ip)
		var npl *NoPublicLocationError
		if !errors.As(err, &npl) || !errors.Is(err, ErrNoPublicLocation) || action.CodeOf(err) != CodeNoPublicLocation {
			t.Errorf("%s: err = %v", s, err)
			continue
		}
		if npl.Reason != reason || !npl.Prefix.IsValid() {
			t.Errorf("%s: reason %q prefix %v, want %q", s, npl.Reason, npl.Prefix, reason)
		}
		if IsPublic(ip) {
			t.Errorf("IsPublic(%s) = true", s)
		}
	}
	if _, err := p.Lookup(context.Background(), netip.Addr{}); !errors.Is(err, ErrNoPublicLocation) {
		t.Errorf("invalid address: %v", err)
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "100.63.255.255", "100.128.0.0", "172.32.0.1", "2a00:1450::1", "2003::1", "::ffff:8.8.8.8", "64:ff9b::808:808", "2002:808:808::1", "2620:4f:8001::1"} {
		if !IsPublic(netip.MustParseAddr(s)) {
			t.Errorf("IsPublic(%s) = false", s)
		}
	}
}
