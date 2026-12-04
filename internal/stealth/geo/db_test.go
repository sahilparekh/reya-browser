package geo

import (
	"net/netip"
	"strings"
	"testing"
)

// testCSV is a small synthetic database: IPv4 and IPv6 ranges, a gap, an
// unknown ("ZZ") range, a country without table data (BV) and IPv6
// boundaries inside a /64.
const testCSV = `1.0.0.0,1.0.0.255,AU
1.0.1.0,1.0.3.255,CN
1.0.4.0,1.0.7.255,ZZ
2.0.0.0,2.255.255.255,DE
5.0.0.0,5.0.0.255,BV
8.8.8.0,8.8.8.255,US
2001:200::,2001:200:ffff:ffff:ffff:ffff:ffff:ffff,JP
2003::,2003:ff:ffff:ffff:ffff:ffff:ffff:ffff,DE
2003:100::,2003:100::ff,CH
2003:100::100,2003:1ff:ffff:ffff:ffff:ffff:ffff:ffff,FR
2a00::,2a00:ffff:ffff:ffff:ffff:ffff:ffff:ffff,GB
`

var anyRows = ParseLimits{MinRows: 1, MaxRows: 1000, MaxBadRowFraction: 0.001}

func mustParse(t *testing.T, csv string) *DB {
	t.Helper()
	db, err := Parse(strings.NewReader(csv), anyRows)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestDBLookupEdges(t *testing.T) {
	db := mustParse(t, testCSV)
	if db.Rows() != 11 {
		t.Fatalf("rows = %d, want 11", db.Rows())
	}
	cases := map[string]string{
		"0.255.255.255":                          "", // before the first range
		"1.0.0.0":                                "AU",
		"1.0.0.255":                              "AU",
		"1.0.1.0":                                "CN",
		"1.0.3.255":                              "CN",
		"1.0.4.0":                                "", // ZZ
		"1.0.7.255":                              "",
		"1.0.8.0":                                "", // gap
		"1.255.255.255":                          "",
		"2.0.0.0":                                "DE",
		"2.255.255.255":                          "DE",
		"3.0.0.0":                                "",
		"5.0.0.1":                                "BV",
		"8.8.8.8":                                "US",
		"8.8.9.0":                                "", // after the last IPv4 range
		"255.255.255.255":                        "",
		"::ffff:8.8.8.8":                         "US", // IPv4-mapped
		"::ffff:2.1.2.3":                         "DE",
		"2001:1ff:ffff:ffff:ffff:ffff:ffff:ffff": "",
		"2001:200::":                             "JP",
		"2001:200:ffff:ffff:ffff:ffff:ffff:ffff": "JP",
		"2001:201::":                             "",
		"2003::1":                                "DE",
		"2003:ff:ffff:ffff:ffff:ffff:ffff:ffff":  "DE",
		"2003:100::":                             "CH",
		"2003:100::ff":                           "CH",
		"2003:100::100":                          "FR",
		"2003:100::1:0":                          "FR",
		"2003:1ff::":                             "FR",
		"2003:200::":                             "",
		"2a00:1450::1":                           "GB",
		"2a01::":                                 "",
		"ffff::":                                 "",
		"fe80::1%eth0":                           "", // zone dropped, not in the data
	}
	for s, want := range cases {
		if got := db.Country(netip.MustParseAddr(s)); got != want {
			t.Errorf("Country(%s) = %q, want %q", s, got, want)
		}
	}
	if got := db.Country(netip.Addr{}); got != "" {
		t.Errorf("Country(invalid) = %q", got)
	}
}

func TestDBMergesAndStoresCompactly(t *testing.T) {
	db := mustParse(t, "1.0.0.0,1.0.0.255,AU\n1.0.1.0,1.0.1.255,AU\n1.0.2.0,1.0.2.255,AU\n"+
		"2001::,2001::ffff,DE\n2001::1:0,2001::1:ffff,DE\n")
	v4, v6 := db.Entries()
	// One AU range and the closing gap; one DE range and its closing gap.
	if v4 != 2 || v6 != 2 {
		t.Fatalf("entries = %d, %d; want 2, 2", v4, v6)
	}
	if got := db.Country(netip.MustParseAddr("1.0.2.200")); got != "AU" {
		t.Errorf("merged range lookup = %q", got)
	}
	if got := db.Country(netip.MustParseAddr("2001::1:ffff")); got != "DE" {
		t.Errorf("merged IPv6 lookup = %q", got)
	}
	if got := db.Country(netip.MustParseAddr("2001::2:0")); got != "" {
		t.Errorf("after the IPv6 range = %q", got)
	}
	if db.SizeBytes() > 64 {
		t.Errorf("size = %d bytes for 4 entries", db.SizeBytes())
	}
}

func TestDBFullRangeEnds(t *testing.T) {
	db := mustParse(t, "0.0.0.0,255.255.255.255,US\n::,ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff,DE\n")
	for s, want := range map[string]string{"0.0.0.0": "US", "255.255.255.255": "US", "::": "DE", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff": "DE"} {
		if got := db.Country(netip.MustParseAddr(s)); got != want {
			t.Errorf("Country(%s) = %q, want %q", s, got, want)
		}
	}
	// Nothing may follow a range that ends at the top of the space.
	if _, err := Parse(strings.NewReader("0.0.0.0,255.255.255.255,US\n1.0.0.0,1.0.0.1,DE\n"), ParseLimits{MinRows: 1, MaxBadRowFraction: 0.0001}); err == nil {
		t.Error("a row after the end of the IPv4 space was accepted")
	}
}

func TestParseFormats(t *testing.T) {
	db := mustParse(t, "\"1.0.0.0\",\"1.0.0.255\",\"au\",Oceania,extra\r\n\r\n 2.0.0.0 , 2.0.0.255 , DE \r\n")
	if db.Rows() != 2 {
		t.Fatalf("rows = %d", db.Rows())
	}
	if got := db.Country(netip.MustParseAddr("1.0.0.7")); got != "AU" {
		t.Errorf("quoted lower-case row = %q", got)
	}
	if got := db.Country(netip.MustParseAddr("2.0.0.7")); got != "DE" {
		t.Errorf("spaced CRLF row = %q", got)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]struct {
		csv string
		lim ParseLimits
	}{
		"too few rows":      {testCSV, ParseLimits{MinRows: 12, MaxBadRowFraction: 0.5}},
		"too many rows":     {testCSV, ParseLimits{MinRows: 1, MaxRows: 5, MaxBadRowFraction: 0.5}},
		"bad rows":          {testCSV + "garbage\n", ParseLimits{MinRows: 1, MaxBadRowFraction: 0.05}},
		"backwards":         {"2.0.0.0,2.0.0.255,DE\n1.0.0.0,1.0.0.255,AU\n", ParseLimits{MinRows: 1, MaxBadRowFraction: 0.1}},
		"overlap":           {"1.0.0.0,1.0.0.255,AU\n1.0.0.128,1.0.1.255,DE\n", ParseLimits{MinRows: 1, MaxBadRowFraction: 0.1}},
		"end before start":  {"1.0.0.9,1.0.0.1,AU\n", ParseLimits{MinRows: 0, MaxBadRowFraction: 0.1}},
		"mixed families":    {"1.0.0.0,2001::,AU\n", ParseLimits{MinRows: 0, MaxBadRowFraction: 0.1}},
		"bad country":       {"1.0.0.0,1.0.0.1,A1\n", ParseLimits{MinRows: 0, MaxBadRowFraction: 0.1}},
		"three-letter code": {"1.0.0.0,1.0.0.1,AUS\n", ParseLimits{MinRows: 0, MaxBadRowFraction: 0.1}},
		"zone":              {"fe80::1%en0,fe80::2,AU\n", ParseLimits{MinRows: 0, MaxBadRowFraction: 0.1}},
		"long line":         {"1.0.0.0,1.0.0.1,AU" + strings.Repeat(",x", 70000) + "\n", ParseLimits{MinRows: 0, MaxBadRowFraction: 0.1}},
		"empty":             {"", ParseLimits{MinRows: 1}},
	}
	for name, c := range cases {
		if db, err := Parse(strings.NewReader(c.csv), c.lim); err == nil {
			t.Errorf("%s: accepted (%d rows)", name, db.Rows())
		}
	}
	// A few bad rows within the threshold are skipped.
	db, err := Parse(strings.NewReader(testCSV+"garbage\n"), ParseLimits{MinRows: 1, MaxBadRowFraction: 0.1})
	if err != nil || db.Rows() != 11 {
		t.Fatalf("tolerated bad row: %v", err)
	}
}

func TestPackCCRoundTrip(t *testing.T) {
	for a := byte('A'); a <= 'Z'; a++ {
		for b := byte('A'); b <= 'Z'; b++ {
			c := packCC(a, b)
			if c == ccUnknown || unpackCC(c) != string([]byte{a, b}) {
				t.Fatalf("%c%c -> %d -> %s", a, b, c, unpackCC(c))
			}
		}
	}
}

func TestParseIPv4MatchesNetip(t *testing.T) {
	for _, s := range []string{"0.0.0.0", "1.2.3.4", "255.255.255.255", "256.1.1.1", "01.2.3.4", "1.2.3", "1.2.3.4.5",
		"1..3.4", ".1.2.3", "1.2.3.", "a.b.c.d", "1.2.3.4 ", "", "1.2.3.-4", "10.0.0.00", "100.200.250.255", "999.1.1.1"} {
		want, err := netip.ParseAddr(s)
		got, ok := parseIPv4([]byte(s))
		if ok != (err == nil) || (ok && got != want) {
			t.Errorf("parseIPv4(%q) = %v, %v; netip says %v, %v", s, got, ok, want, err)
		}
	}
}
