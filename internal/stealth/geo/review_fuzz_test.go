package geo

import (
	"bytes"
	"net/netip"
	"strings"
	"testing"
)

// refParse is an independent, deliberately naive model of the row rules.
func refParse(data []byte) (v4, v6 []refRange, ok bool) {
	var last4, last6 netip.Addr
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // a leading UTF-8 byte order mark is skipped
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(line) >= 60000 {
			return nil, nil, false
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		parts := make([][]byte, 0, 3)
		rest := line
		for i := 0; i < 3; i++ {
			var f []byte
			var found bool
			f, rest, found = bytes.Cut(rest, []byte(","))
			f = bytes.TrimSpace(f)
			if len(f) >= 2 && f[0] == '"' && f[len(f)-1] == '"' {
				f = f[1 : len(f)-1]
			}
			parts = append(parts, f)
			if !found && i < 2 {
				parts = nil
				break
			}
		}
		if parts == nil || len(parts[2]) != 2 {
			continue
		}
		cc := strings.ToUpper(string(parts[2]))
		if cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' || strings.ToUpper(string(parts[2])) != cc {
			continue
		}
		s, err1 := netip.ParseAddr(string(parts[0]))
		e, err2 := netip.ParseAddr(string(parts[1]))
		if err1 != nil || err2 != nil || s.Zone() != "" || e.Zone() != "" {
			continue
		}
		if s.Is4In6() && e.Is4In6() {
			s, e = s.Unmap(), e.Unmap()
		}
		if s.Is4() != e.Is4() || e.Less(s) {
			continue
		}
		r := refRange{s, e, cc}
		if s.Is4() {
			if last4.IsValid() && s.Compare(last4) <= 0 {
				continue
			}
			last4, v4 = e, append(v4, r)
		} else {
			if last6.IsValid() && s.Compare(last6) <= 0 {
				continue
			}
			last6, v6 = e, append(v6, r)
		}
	}
	return v4, v6, true
}

func checkDBInvariants(t *testing.T, db *DB) {
	t.Helper()
	if len(db.v4Start) != len(db.v4CC) || len(db.v6Hi) != len(db.v6CC) || len(db.v6LoIdx) != len(db.v6Lo) {
		t.Fatal("parallel slices differ in length")
	}
	for i := 1; i < len(db.v4Start); i++ {
		if db.v4Start[i] <= db.v4Start[i-1] {
			t.Fatalf("v4 starts not increasing at %d", i)
		}
		if db.v4CC[i] == db.v4CC[i-1] {
			t.Fatalf("v4 entries %d,%d not merged", i-1, i)
		}
	}
	for i := 1; i < len(db.v6Hi); i++ {
		a, b := [2]uint64{db.v6Hi[i-1], db.lo(i - 1)}, [2]uint64{db.v6Hi[i], db.lo(i)}
		if !less6(a, b) {
			t.Fatalf("v6 starts not increasing at %d", i)
		}
		if db.v6CC[i] == db.v6CC[i-1] {
			t.Fatalf("v6 entries %d,%d not merged", i-1, i)
		}
	}
	for i, ix := range db.v6LoIdx {
		if db.v6Lo[i] == 0 || (i > 0 && ix <= db.v6LoIdx[i-1]) || int(ix) >= len(db.v6Hi) {
			t.Fatalf("bad low-bits index %d", i)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		testCSV, "", "\n", "1.0.0.0,1.0.0.255,AU\r\n2.0.0.0,2.0.0.255,de\r\n", "\xef\xbb\xbf1.0.0.0,1.0.0.255,AU",
		"\"1.0.0.0\",\"1.0.0.255\",\"AU\"\n", "0.0.0.0,255.255.255.255,ZZ\n", "::,ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff,US\n",
		"::ffff:1.0.0.0,::ffff:1.0.0.255,AU\n", "2001:db8::1,2001:db8::2%eth0,AU\n", "1.0.0.0,1.0.0.255,AU\n1.0.0.255,1.0.1.0,DE\n",
		"1.0.0.0,1.0.0.255,AU\n1.0.1.0,1.0.1.255,AU\n1.0.2.1,1.0.2.2,ZZ\n1.0.2.3,1.0.2.4,ZZ\n",
		"2003::,2003:ff:ffff:ffff:ffff:ffff:ffff:ffff,DE\n2003:100::5,2003:100::ff,CH\n2003:100::100,2003:1ff::,FR\n",
		"255.255.255.255,255.255.255.255,US\n", "::ffff:0.0.0.0,::ffff:255.255.255.255,US\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		v4, v6, ok := refParse(data)
		db, err := Parse(bytes.NewReader(data), ParseLimits{MaxBadRowFraction: 1e9})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		checkDBInvariants(t, db)
		if !ok {
			return
		}
		if db.Rows() != len(v4)+len(v6) {
			t.Fatalf("rows = %d, reference accepted %d", db.Rows(), len(v4)+len(v6))
		}
		for _, rs := range [][]refRange{v4, v6} {
			for _, r := range rs {
				for _, ip := range []netip.Addr{r.s, r.e, r.s.Prev(), r.e.Next()} {
					if !ip.IsValid() || (ip.Is6() && ip.Is4In6()) {
						continue
					}
					if want, got := refLookup(rs, ip), db.Country(ip); want != got {
						t.Fatalf("Country(%s) = %q, want %q", ip, got, want)
					}
				}
			}
		}
		_ = db.Country(netip.Addr{})
		_ = db.SizeBytes()
	})
}
