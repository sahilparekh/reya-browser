package geo

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata"
)

// ---------------------------------------------------------------- lookup

type refRange struct {
	s, e netip.Addr
	cc   string
}

func refLookup(rs []refRange, ip netip.Addr) string {
	for _, r := range rs {
		if r.s.Compare(ip) <= 0 && ip.Compare(r.e) <= 0 {
			if r.cc == "ZZ" {
				return ""
			}
			return r.cc
		}
	}
	return ""
}

func add128(a, d [2]uint64) ([2]uint64, bool) {
	lo := a[1] + d[1]
	c := uint64(0)
	if lo < a[1] {
		c = 1
	}
	hi := a[0] + d[0]
	o := hi < a[0]
	hi2 := hi + c
	if hi2 < hi {
		o = true
	}
	return [2]uint64{hi2, lo}, o
}

func addr6(p [2]uint64) netip.Addr {
	var b [16]byte
	for i := 0; i < 8; i++ {
		b[i] = byte(p[0] >> (56 - 8*uint(i)))
		b[8+i] = byte(p[1] >> (56 - 8*uint(i)))
	}
	return netip.AddrFrom16(b)
}

var reviewCCs = []string{"AU", "CN", "DE", "US", "ZZ", "JP", "BV", "FR"}

func genRanges(r *rand.Rand) (v4, v6 []refRange) {
	cur := uint64(0)
	if r.Intn(2) == 0 {
		cur = uint64(r.Intn(1 << 20))
	}
	for n := 0; n < 80; n++ {
		gaps := []uint64{0, 0, 0, 1, 2, uint64(r.Intn(1000)), uint64(r.Intn(1 << 24))}
		s := cur + gaps[r.Intn(len(gaps))]
		if s > 0xffffffff {
			break
		}
		lens := []uint64{0, 1, uint64(r.Intn(100)), uint64(r.Intn(1 << 22))}
		e := s + lens[r.Intn(len(lens))]
		if e > 0xffffffff || r.Intn(40) == 0 {
			e = 0xffffffff
		}
		v4 = append(v4, refRange{netip.AddrFrom4([4]byte{byte(s >> 24), byte(s >> 16), byte(s >> 8), byte(s)}),
			netip.AddrFrom4([4]byte{byte(e >> 24), byte(e >> 16), byte(e >> 8), byte(e)}), reviewCCs[r.Intn(len(reviewCCs))]})
		if e == 0xffffffff {
			break
		}
		cur = e + 1
	}
	p := [2]uint64{0, 0}
	if r.Intn(2) == 0 {
		p = [2]uint64{r.Uint64() >> 20, r.Uint64()}
	}
	for n := 0; n < 80; n++ {
		ds := [][2]uint64{{0, 0}, {0, 0}, {0, 1}, {0, r.Uint64()}, {0, ^uint64(0)}, {1, 0}, {r.Uint64() >> 40, r.Uint64()}}
		s, o := add128(p, ds[r.Intn(len(ds))])
		if o {
			break
		}
		e, o := add128(s, ds[r.Intn(len(ds))])
		if o || r.Intn(60) == 0 {
			e = [2]uint64{^uint64(0), ^uint64(0)}
		}
		v6 = append(v6, refRange{addr6(s), addr6(e), reviewCCs[r.Intn(len(reviewCCs))]})
		if e == [2]uint64{^uint64(0), ^uint64(0)} {
			break
		}
		p, _ = add128(e, [2]uint64{0, 1})
	}
	return
}

func TestReviewDifferentialLookup(t *testing.T) {
	for seed := int64(1); seed <= 150; seed++ {
		r := rand.New(rand.NewSource(seed))
		v4, v6 := genRanges(r)
		var rows []string
		a, b := v4, v6
		for len(a)+len(b) > 0 {
			var x refRange
			if len(b) == 0 || (len(a) > 0 && r.Intn(2) == 0) {
				x, a = a[0], a[1:]
			} else {
				x, b = b[0], b[1:]
			}
			rows = append(rows, fmt.Sprintf("%s,%s,%s", x.s, x.e, x.cc))
		}
		db, err := Parse(strings.NewReader(strings.Join(rows, "\n")), ParseLimits{MaxBadRowFraction: 0})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if db.Rows() != len(v4)+len(v6) {
			t.Fatalf("seed %d: rows %d, want %d", seed, db.Rows(), len(v4)+len(v6))
		}
		check := func(rs []refRange, ip netip.Addr) {
			if !ip.IsValid() {
				return
			}
			if want, got := refLookup(rs, ip), db.Country(ip); want != got {
				t.Fatalf("seed %d: Country(%s) = %q, want %q", seed, ip, got, want)
			}
		}
		for _, rs := range [][]refRange{v4, v6} {
			for _, x := range rs {
				for _, ip := range []netip.Addr{x.s, x.e, x.s.Prev(), x.e.Next()} {
					if ip.IsValid() && ip.Is6() && ip.Is4In6() {
						continue
					}
					check(rs, ip)
				}
			}
		}
		check(v4, netip.MustParseAddr("0.0.0.0"))
		check(v4, netip.MustParseAddr("255.255.255.255"))
		check(v6, netip.MustParseAddr("::"))
		check(v6, netip.MustParseAddr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"))
		for i := 0; i < 200; i++ {
			check(v4, netip.AddrFrom4([4]byte{byte(r.Intn(256)), byte(r.Intn(256)), byte(r.Intn(256)), byte(r.Intn(256))}))
			x := addr6([2]uint64{r.Uint64(), r.Uint64()})
			if !x.Is4In6() {
				check(v6, x)
			}
		}
	}
}

func TestReviewLookupZonesMappedInvalid(t *testing.T) {
	db := mustParse(t, testCSV)
	for ip, want := range map[string]string{
		"2001:200::1%eth0":    "JP",
		"::ffff:1.0.0.1":      "AU",
		"::ffff:1.0.0.1%eth0": "AU",
		"1.0.0.0":             "AU",
		"1.0.3.255":           "CN",
		"1.0.4.0":             "",
		"0.0.0.0":             "",
		"255.255.255.255":     "",
		"::":                  "",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff": "",
		"2003:100::ff":                          "CH",
		"2003:100::100":                         "FR",
		"2003:ff:ffff:ffff:ffff:ffff:ffff:ffff": "DE",
		"2003:100::":                            "CH",
	} {
		if got := db.Country(netip.MustParseAddr(ip)); got != want {
			t.Errorf("Country(%s) = %q, want %q", ip, got, want)
		}
	}
	if got := db.Country(netip.Addr{}); got != "" {
		t.Errorf("invalid addr: %q", got)
	}
}

func TestReviewProviderNAT64AndZones(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz"})
	for ip, cc := range map[string]string{
		"64:ff9b::808:808":    "US",
		"::ffff:8.8.8.8":      "US",
		"2001:200::1%eth0":    "JP",
		"::ffff:8.8.8.8%eth0": "US",
	} {
		if got := lookup(t, p, ip).Geo.Country; got != cc {
			t.Errorf("%s: %q, want %q", ip, got, cc)
		}
	}
	for _, ip := range []string{"fe80::1%eth0", "64:ff9b::a00:1", "64:ff9b::7f00:1", "::ffff:192.168.0.1%eth0"} {
		_, err := p.LookupCountry(context.Background(), netip.MustParseAddr(ip))
		if !errors.Is(err, ErrNoPublicLocation) {
			t.Errorf("%s: %v", ip, err)
		}
	}
	if _, err := p.LookupCountry(context.Background(), netip.Addr{}); !errors.Is(err, ErrNoPublicLocation) {
		t.Errorf("invalid addr: %v", err)
	}
}

func TestReviewReservedCompleteness(t *testing.T) {
	notPublic := []string{
		"0.0.0.0", "0.255.255.255", "10.0.0.0", "10.255.255.255", "100.64.0.0", "100.127.255.255",
		"127.0.0.1", "127.255.255.255", "169.254.0.0", "169.254.255.255", "172.16.0.0", "172.31.255.255",
		"192.0.0.0", "192.0.0.255", "192.0.2.0", "192.168.0.0", "192.168.255.255", "198.18.0.0", "198.19.255.255",
		"198.51.100.0", "203.0.113.255", "224.0.0.0", "239.255.255.255", "240.0.0.0", "254.255.255.255", "255.255.255.255",
		"::", "::1", "::8.8.8.8", "fc00::", "fdff:ffff::1", "fe80::", "fe80::1%eth0", "febf:ffff::1", "fec0::1",
		"ff00::", "ff02::1", "2001:db8::", "2001:db8:ffff::1", "2001::1", "2001:1ff::1", "100::", "100::ffff:ffff:ffff:ffff",
		"::ffff:10.1.1.1", "::ffff:0.0.0.0", "::ffff:255.255.255.255", "64:ff9b::a00:1", "64:ff9b::c0a8:1", "64:ff9b::6440:1",
		"64:ff9b:1::1", "3fff::", "3fff:fff:ffff::1", "5f00::1",
	}
	public := []string{
		"1.1.1.1", "8.8.8.8", "9.255.255.255", "11.0.0.0", "100.63.255.255", "100.128.0.0", "126.255.255.255", "128.0.0.0",
		"169.253.255.255", "169.255.0.0", "172.15.255.255", "172.32.0.0", "191.255.255.255", "192.0.1.0", "192.167.255.255",
		"192.169.0.0", "198.17.255.255", "198.20.0.0", "198.51.99.255", "198.51.101.0", "203.0.112.255", "203.0.114.0",
		"223.255.255.255", "2001:4860:4860::8888", "2606:4700:4700::1111", "2a00:1450::1", "2001:200::1",
		"2001:db9::1", "2001:db7:ffff::1", "2002:808:808::1", "fbff::1", "fe7f::1", "::ffff:8.8.8.8", "64:ff9b::808:808", "2000::1",
	}
	for _, s := range notPublic {
		if IsPublic(netip.MustParseAddr(s)) {
			t.Errorf("%s must not be public", s)
		}
	}
	for _, s := range public {
		if !IsPublic(netip.MustParseAddr(s)) {
			t.Errorf("%s must be public", s)
		}
	}
	if IsPublic(netip.Addr{}) {
		t.Error("zero Addr is public")
	}
}

// ---------------------------------------------------------------- parser

func TestReviewParseMalformedRows(t *testing.T) {
	good := "1.0.0.0,1.0.0.255,AU\n"
	bad := []string{
		"", "garbage", ",,", "1.0.0.0", "1.0.0.0,1.0.0.255", "1.0.0.0,1.0.0.255,", "1.0.0.0,1.0.0.255,A", "1.0.0.0,1.0.0.255,AUS",
		"1.0.0.0,1.0.0.255,A1", "1.0.0.0,1.0.0.255,ÄU", "1.0.0.0,1.0.0.255,-1", "01.0.0.0,1.0.0.255,AU", "1.0.0,1.0.0.255,AU",
		"1.0.0.0.0,1.0.0.255,AU", "1.0.0.256,1.0.0.255,AU", "1.0.0.255,1.0.0.0,AU", "1.0.0.0,2001::1,AU", "2001::1,1.0.0.255,AU",
		"fe80::1%eth0,fe80::2,AU", "1.0.0.0,1.0.0.255\x00,AU", "0x1.0.0.0,1.0.0.255,AU", "1.0.0.0 1.0.0.255 AU", "1.0.0.0;1.0.0.255;AU",
		"::1,::,AU", "1.0.0.0,1.0.0.255,\"A", "\"1.0.0.0,1.0.0.255,AU",
	}
	for _, b := range bad {
		db, err := Parse(strings.NewReader(good+b+"\n2.0.0.0,2.0.0.255,DE\n"), ParseLimits{MaxBadRowFraction: 1})
		if err != nil {
			t.Fatalf("%q: %v", b, err)
		}
		wantRows, wantBad := 2, 1
		if strings.TrimSpace(b) == "" {
			wantBad = 0
		}
		if db.Rows() != wantRows || db.badRows != wantBad {
			t.Errorf("%q: rows=%d bad=%d, want %d/%d", b, db.Rows(), db.badRows, wantRows, wantBad)
		}
		if db.Country(netip.MustParseAddr("2.0.0.1")) != "DE" {
			t.Errorf("%q: a bad row broke the next row", b)
		}
	}
}

func TestReviewParseFormats(t *testing.T) {
	csv := "\"1.0.0.0\",\"1.0.0.255\",\"au\"\r\n" +
		" 2.0.0.0 , 2.0.0.255 , de \r\n" +
		"3.0.0.0,3.0.0.255,fr,extra,\"fields, with comma\"\r\n" +
		"::ffff:4.0.0.0,::ffff:4.0.0.255,US\r\n" +
		"5.0.0.0,5.0.0.255,zz\r\n" +
		"6.0.0.0,6.0.0.255,Gb" // no final newline
	db, err := Parse(strings.NewReader(csv), ParseLimits{MaxBadRowFraction: 0})
	if err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]string{"1.0.0.9": "AU", "2.0.0.9": "DE", "3.0.0.9": "FR", "4.0.0.9": "US", "5.0.0.9": "", "6.0.0.9": "GB"} {
		if got := db.Country(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %q, want %q", ip, got, want)
		}
	}
}

func TestReviewBOMIsSkipped(t *testing.T) {
	db, err := Parse(strings.NewReader("\xef\xbb\xbf1.0.0.0,1.0.0.255,AU\n2.0.0.0,2.0.0.255,DE\n"), ParseLimits{MaxBadRowFraction: 0})
	if err != nil {
		t.Fatalf("a UTF-8 byte order mark makes the file unparsable: %v", err)
	}
	if db.Country(netip.MustParseAddr("1.0.0.1")) != "AU" {
		t.Fatal("first range lost to the BOM")
	}
}

func TestReviewParseOverlapDescendingDuplicate(t *testing.T) {
	csv := "10.0.0.0,10.0.0.255,AU\n" +
		"10.0.0.0,10.0.0.255,AU\n" + // duplicate
		"10.0.0.128,10.0.1.10,CN\n" + // overlap
		"9.0.0.0,9.0.0.255,DE\n" + // descending
		"10.0.0.255,10.0.0.255,DE\n" + // touches previous end
		"10.0.1.0,10.0.1.255,FR\n" +
		"2001:200::,2001:200::ff,JP\n" +
		"2001:100::,2001:100::ff,DE\n" + // v6 descending
		"2001:200::80,2001:200::1ff,DE\n" + // v6 overlap
		"2001:200::100,2001:200::1ff,GB\n"
	db, err := Parse(strings.NewReader(csv), ParseLimits{MaxBadRowFraction: 1})
	if err != nil {
		t.Fatal(err)
	}
	if db.Rows() != 4 || db.badRows != 6 {
		t.Fatalf("rows=%d bad=%d", db.Rows(), db.badRows)
	}
	for ip, want := range map[string]string{"10.0.0.200": "AU", "10.0.1.5": "FR", "9.0.0.1": "", "2001:200::90": "JP", "2001:200::150": "GB", "2001:100::1": ""} {
		if got := db.Country(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %q want %q", ip, got, want)
		}
	}
	// A bogus huge first row poisons everything after it; the bad-row limit
	// rejects the file rather than serving a near-empty database.
	var sb strings.Builder
	sb.WriteString("250.0.0.0,250.0.0.1,AU\n")
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&sb, "1.0.%d.0,1.0.%d.255,DE\n", i, i)
	}
	if _, err := Parse(strings.NewReader(sb.String()), ParseLimits{MaxBadRowFraction: 0.001}); err == nil {
		t.Fatal("a mostly-skipped file was accepted")
	}
}

func TestReviewParseBadRowThreshold(t *testing.T) {
	mk := func(good, bad int) string {
		var sb strings.Builder
		for i := 0; i < good; i++ {
			fmt.Fprintf(&sb, "1.%d.%d.0,1.%d.%d.255,AU\n", i/256, i%256, i/256, i%256)
		}
		for i := 0; i < bad; i++ {
			sb.WriteString("nonsense\n")
		}
		return sb.String()
	}
	lim := ParseLimits{MaxBadRowFraction: 0.001}
	if _, err := Parse(strings.NewReader(mk(999, 1)), lim); err != nil {
		t.Errorf("exactly 0.1%% bad rejected: %v", err)
	}
	if _, err := Parse(strings.NewReader(mk(998, 2)), lim); err == nil {
		t.Error("0.2% bad accepted")
	}
	if _, err := Parse(strings.NewReader(mk(10, 1)), ParseLimits{MaxBadRowFraction: 0}); err == nil {
		t.Error("zero tolerance accepted a bad row")
	}
	if _, err := Parse(strings.NewReader(mk(0, 3)), ParseLimits{MaxBadRowFraction: 0.5}); err == nil {
		t.Error("a file of only bad rows accepted")
	}
	if _, err := Parse(strings.NewReader(mk(5, 0)), ParseLimits{MinRows: 6}); err == nil {
		t.Error("MinRows not enforced")
	}
	if _, err := Parse(strings.NewReader(mk(5, 0)), ParseLimits{MinRows: 5}); err != nil {
		t.Errorf("MinRows boundary: %v", err)
	}
	if _, err := Parse(strings.NewReader(mk(5, 0)), ParseLimits{MaxRows: 5}); err != nil {
		t.Errorf("MaxRows boundary: %v", err)
	}
	if _, err := Parse(strings.NewReader(mk(6, 0)), ParseLimits{MaxRows: 5}); err == nil {
		t.Error("MaxRows not enforced")
	}
}

func TestReviewParseLongLines(t *testing.T) {
	for _, n := range []int{100, 65535, 65536, 65537, 131072, 300000} {
		long := strings.Repeat("x", n)
		for _, tail := range []string{"\n", ""} {
			csv := "1.0.0.0,1.0.0.255,AU\n" + long + "\n2.0.0.0,2.0.0.255,DE\n3.0.0.0,3.0.0.255,FR" + tail
			db, err := Parse(strings.NewReader(csv), ParseLimits{MaxBadRowFraction: 1})
			if err != nil {
				t.Fatalf("n=%d: %v", n, err)
			}
			if db.Rows() != 3 || db.badRows != 1 {
				t.Errorf("n=%d tail=%q: rows=%d bad=%d", n, tail, db.Rows(), db.badRows)
			}
		}
	}
}

// ---------------------------------------------------------------- download manager

func TestReviewChunkedStreamCapStopsReading(t *testing.T) {
	big := gz(t, testCSV)
	var sent atomic.Int64
	srv := newDBServer(t)
	srv.mu.Lock()
	srv.handler = func(w http.ResponseWriter, r *http.Request) bool {
		for i := 0; i < 5000; i++ {
			n, err := w.Write(big)
			sent.Add(int64(n))
			if err != nil {
				return true
			}
			w.(http.Flusher).Flush()
		}
		return true
	}
	srv.mu.Unlock()
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", MaxDownloadBytes: int64(len(big)) * 3})
	if _, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if sent.Load() > int64(len(big))*3000 {
		t.Errorf("server was allowed to send %d bytes", sent.Load())
	}
	noTemps(t, p.opts.Dir)
	if names := listDir(t, p.opts.Dir); len(names) > 1 {
		t.Errorf("files left after a rejected download: %v", names)
	}
}

func TestReviewCapBoundaries(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain-2026-12.csv")
	zipped := filepath.Join(dir, "z-2026-12.csv.gz")
	if err := os.WriteFile(plain, []byte(testCSV), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zipped, gz(t, testCSV), 0o600); err != nil {
		t.Fatal(err)
	}
	zl := int64(len(gz(t, testCSV)))
	cl := int64(len(testCSV))
	try := func(path string, o Options) error {
		o.URL = path
		p := newProvider(t, o)
		_, err := p.Ensure(context.Background())
		return err
	}
	if err := try(plain, Options{MaxDownloadBytes: cl}); err != nil {
		t.Errorf("file exactly at the download cap: %v", err)
	}
	if err := try(plain, Options{MaxDownloadBytes: cl - 1}); err == nil {
		t.Error("file one byte over the download cap accepted")
	}
	if err := try(zipped, Options{MaxDownloadBytes: zl}); err != nil {
		t.Errorf("gzip exactly at cap: %v", err)
	}
	if err := try(zipped, Options{MaxDownloadBytes: zl - 1}); err == nil {
		t.Error("gzip one byte over cap accepted")
	}
	if err := try(zipped, Options{MaxCSVBytes: cl}); err != nil {
		t.Errorf("csv exactly at cap: %v", err)
	}
	if err := try(zipped, Options{MaxCSVBytes: cl - 1}); err == nil {
		t.Error("csv one byte over cap accepted")
	}
}

func TestReviewOrphanDataWithStaleMetaIsNotConditional(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV2))
	dir := filepath.Join(t.TempDir(), "geo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Crash between the two renames: new data, old metadata. Plus a partial
	// temporary file from the interrupted write.
	_ = os.WriteFile(filepath.Join(dir, dataName), gz(t, testCSV), 0o600)
	_ = os.WriteFile(filepath.Join(dir, metaName), []byte(`{"url":"`+srv.URL+`/db.csv.gz","etag":"\"old\"","release":"2026-11","sha256":"00","size":1}`), 0o600)
	_ = os.WriteFile(filepath.Join(dir, tempPrefix+"123"), []byte("partial"), 0o600)
	clk := &clock{t: time.Now().Add(90 * 24 * time.Hour)}
	p := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz", Now: clk.Now})
	if got := lookup(t, p, "8.8.8.8").Geo.Country; got != "US" && got != "CA" {
		t.Fatalf("country %q", got)
	}
	waitIdle(t, p)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, h := range srv.headers {
		if h.Get("If-None-Match") != "" || h.Get("If-Modified-Since") != "" {
			t.Errorf("validators of a mismatching metadata file were trusted: %v", h)
		}
	}
	noTemps(t, dir)
}

func TestReviewPermissionsAndSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	base := t.TempDir()

	loose := filepath.Join(base, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	p := newProvider(t, Options{Dir: loose, URL: srv.URL + "/db.csv.gz"})
	lookup(t, p, "2.3.4.5")
	if fi, _ := os.Stat(loose); fi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", fi.Mode().Perm())
	}
	for _, n := range listDir(t, loose) {
		if fi, _ := os.Stat(filepath.Join(loose, n)); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v", n, fi.Mode().Perm())
		}
	}

	// A symlinked data file is replaced, never written through.
	victim := filepath.Join(base, "victim")
	_ = os.WriteFile(victim, []byte("precious"), 0o644)
	dir := filepath.Join(base, "sym")
	_ = os.Mkdir(dir, 0o700)
	_ = os.Symlink(victim, filepath.Join(dir, dataName))
	_ = os.Symlink(victim, filepath.Join(dir, metaName))
	p2 := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz"})
	lookup(t, p2, "2.3.4.5")
	if b, _ := os.ReadFile(victim); string(b) != "precious" {
		t.Errorf("symlink target overwritten: %q", b)
	}
	for _, n := range []string{dataName, metaName} {
		if fi, err := os.Lstat(filepath.Join(dir, n)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s is not a regular file after install (%v)", n, err)
		}
	}

	// A symlinked cache directory is refused with a clear error, and its
	// target is neither written nor re-permissioned.
	real := filepath.Join(base, "real")
	_ = os.Mkdir(real, 0o755)
	link := filepath.Join(base, "link")
	_ = os.Symlink(real, link)
	p3 := newProvider(t, Options{Dir: link, URL: srv.URL + "/db.csv.gz"})
	if _, err := p3.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5")); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("symlinked cache directory: %v", err)
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o755 {
		t.Errorf("link target re-permissioned to %v", fi.Mode().Perm())
	}
	if ents, _ := os.ReadDir(real); len(ents) != 0 {
		t.Errorf("files written through the link: %v", ents)
	}
}

func TestReviewConcurrentProvidersShareOneDownload(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	dir := filepath.Join(t.TempDir(), "geo")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		p := newProvider(t, Options{Dir: dir, URL: srv.URL + "/db.csv.gz"})
		for j := 0; j < 3; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				if _, err := p.LookupCountry(ctx, netip.MustParseAddr("2.3.4.5")); err != nil {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	if n := srv.requests.Load(); n != 1 {
		t.Errorf("%d downloads for one cache directory, want 1", n)
	}
	noTemps(t, dir)
}

func TestReviewBackoffWithoutCopy(t *testing.T) {
	srv := newDBServer(t)
	srv.mu.Lock()
	srv.handler = func(w http.ResponseWriter, r *http.Request) bool {
		http.Error(w, "down", http.StatusInternalServerError)
		return true
	}
	srv.mu.Unlock()
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz"})
	for i := 0; i < 10; i++ {
		_, _ = p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
	}
	if n := srv.requests.Load(); n > 1 {
		t.Fatalf("%d requests for 10 lookups within RetryInterval: no back-off while there is no copy", n)
	}
}

func TestReviewNeverModeStaleStartsNoWork(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "geo")
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, dataName), gz(t, testCSV), 0o600)
	clk := &clock{t: time.Now().Add(365 * 24 * time.Hour)}
	p := newProvider(t, Options{Dir: dir, Mode: ModeNever, Now: clk.Now})
	lookup(t, p, "2.3.4.5")
	waitIdle(t, p)
	first := p.Status().LastTry
	clk.Add(time.Second)
	lookup(t, p, "2.3.4.5")
	waitIdle(t, p)
	if !p.Status().LastTry.Equal(first) {
		t.Fatal("a stale copy in never-download mode starts a background update (lock, glob, metadata read) on every lookup")
	}
}

func TestReviewFetchErrorHidesQueryString(t *testing.T) {
	p := newProvider(t, Options{URL: "http://127.0.0.1:1/db.csv.gz?token=SECRETTOKEN"})
	_, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "SECRETTOKEN") || (p.Status().LastError != nil && strings.Contains(p.Status().LastError.Error(), "SECRETTOKEN")) {
		t.Fatalf("query string leaked into the error: %v", err)
	}
}

func TestReviewLocalFIFODoesNotBlockClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	fifo := filepath.Join(t.TempDir(), "db.fifo")
	if err := exec.Command("mkfifo", fifo).Run(); err != nil {
		t.Skip("mkfifo unavailable")
	}
	p := newProvider(t, Options{URL: fifo})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, _ = p.Ensure(ctx)
	done := make(chan struct{})
	go func() { _ = p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		// Unblock the stuck open so the test does not leak.
		if f, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		<-done
		t.Fatal("Close blocked on opening a FIFO source (os.Open is not interruptible)")
	}
}

func TestReviewCandidatesMonthBoundaries(t *testing.T) {
	s, err := parseSource(DefaultURL)
	if err != nil || !s.template {
		t.Fatal(err)
	}
	est := time.FixedZone("est", -5*3600)
	jst := time.FixedZone("jst", 9*3600)
	for _, c := range []struct {
		now       time.Time
		cur, prev string
	}{
		{time.Date(2026, 12, 31, 23, 30, 0, 0, est), "2027-01", "2026-12"}, // already January in UTC
		{time.Date(2027, 1, 1, 5, 0, 0, 0, jst), "2026-12", "2026-11"},     // still December in UTC
		{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "2026-01", "2025-12"},
		{time.Date(2026, 3, 31, 23, 59, 59, 0, time.UTC), "2026-03", "2026-02"},
		{time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), "2026-03", "2026-02"},
		{time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), "2026-12", "2026-11"},
		{time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC), "2028-02", "2028-01"},
	} {
		got := s.candidates(c.now)
		if len(got) != 2 || got[0][1] != c.cur || got[1][1] != c.prev ||
			!strings.HasSuffix(got[0][0], "dbip-country-lite-"+c.cur+".csv.gz") {
			t.Errorf("%v: %v", c.now, got)
		}
	}
}

func TestReviewParseSource(t *testing.T) {
	ok := map[string]string{"file:///tmp/x.csv": "/tmp/x.csv", "file://localhost/tmp/x.csv": "/tmp/x.csv", "/tmp/y.csv.gz": "/tmp/y.csv.gz", "file:///tmp/a%20b.csv": "/tmp/a b.csv"}
	if runtime.GOOS != "windows" {
		for in, want := range ok {
			s, err := parseSource(in)
			if err != nil || s.local != want {
				t.Errorf("%s: %+v %v", in, s, err)
			}
		}
	}
	for _, in := range []string{"file://evil.example/tmp/x", "file://", "file:", "relative/path.csv", "db.csv", "ftp://x/y", "https://", "https://u:p@host/x", "http:///x", "gopher://x", "://x"} {
		if _, err := parseSource(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	// Reported, not asserted as a bug: ".." is not rejected for path sources.
	if s, err := parseSource("file:///tmp/../etc/hosts"); err == nil {
		t.Logf("file URL keeps .. segments: %q", s.local)
	}
}

func TestReviewRedirectHTTPSToHTTPRefused(t *testing.T) {
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		_, _ = w.Write(gz(t, testCSV))
	}))
	t.Cleanup(plain.Close)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/db.csv.gz", http.StatusFound)
	}))
	t.Cleanup(tlsSrv.Close)
	c := defaultClient()
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	c.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}
	p := newProvider(t, Options{URL: tlsSrv.URL + "/db.csv.gz", Client: c})
	_, err := p.Lookup(context.Background(), netip.MustParseAddr("2.3.4.5"))
	if !errors.Is(err, ErrUnavailable) || plainHits.Load() != 0 {
		t.Fatalf("redirect to http followed: err=%v hits=%d", err, plainHits.Load())
	}
}

func TestReviewLastModifiedOnlyValidators(t *testing.T) {
	lm := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC).Format(http.TimeFormat)
	var reqs, notMod atomic.Int32
	body := gz(t, testCSV)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		if r.Header.Get("If-Modified-Since") == lm {
			notMod.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Last-Modified", lm)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	clk := &clock{t: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	p := newProvider(t, Options{URL: srv.URL + "/dbip-country-lite-2026-12.csv.gz", Now: clk.Now})
	lookup(t, p, "2.3.4.5")
	clk.Add(31 * 24 * time.Hour)
	r := lookup(t, p, "2.3.4.5")
	if !r.Stale {
		t.Error("a 31 day old copy is not stale")
	}
	waitIdle(t, p)
	if reqs.Load() != 2 || notMod.Load() != 1 {
		t.Fatalf("requests=%d 304s=%d", reqs.Load(), notMod.Load())
	}
	if st := p.Status(); st.Stale || st.LastError != nil || !st.CheckedAt.Equal(clk.Now()) {
		t.Errorf("status after 304: %+v", st)
	}
}

func TestReviewConcurrentStress(t *testing.T) {
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	clk := &clock{t: time.Now()}
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz", Now: clk.Now, RefreshInterval: time.Hour, RetryInterval: time.Minute})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for {
				select {
				case <-stop:
					return
				default:
				}
				switch i % 4 {
				case 0:
					_, _ = p.LookupCountry(ctx, netip.MustParseAddr("2.3.4.5"))
				case 1:
					_, _ = p.Refresh(ctx)
				case 2:
					_ = p.Status()
					clk.Add(30 * time.Minute)
				default:
					_, _ = p.Lookup(ctx, netip.MustParseAddr("8.8.8.8"))
				}
			}
		}(i)
	}
	time.Sleep(400 * time.Millisecond)
	_ = p.Close()
	close(stop)
	wg.Wait()
	_ = p.Close()
	noTemps(t, p.opts.Dir)
}

func TestReviewPrivacyNothingLoggedOrPersisted(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	srv := newDBServer(t)
	srv.set("/db.csv.gz", gz(t, testCSV))
	p := newProvider(t, Options{URL: srv.URL + "/db.csv.gz"})
	const ip = "2.3.4.5"
	lookup(t, p, ip)
	_, _ = p.LookupCountry(context.Background(), netip.MustParseAddr("192.168.7.7"))
	_ = p.Close()
	if strings.Contains(buf.String(), ip) || strings.Contains(buf.String(), "192.168.7.7") {
		t.Errorf("logged: %q", buf.String())
	}
	for _, n := range listDir(t, p.opts.Dir) {
		b, _ := os.ReadFile(filepath.Join(p.opts.Dir, n))
		if bytes.Contains(b, []byte(ip)) || bytes.Contains(b, []byte("192.168.7.7")) {
			t.Errorf("%s contains a looked-up address", n)
		}
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, h := range srv.headers {
		for k, v := range h {
			if strings.Contains(strings.Join(v, ","), ip) {
				t.Errorf("header %s carries a looked-up address", k)
			}
		}
	}
}

// ---------------------------------------------------------------- country table

func TestReviewCountryTableAgainstTzdata(t *testing.T) {
	for _, c := range Countries() {
		if _, err := time.LoadLocation(c.Timezone); err != nil {
			t.Errorf("%s: %s: %v", c.Code, c.Timezone, err)
		}
	}
	b, err := os.ReadFile("/usr/share/zoneinfo/zone.tab")
	if err != nil {
		t.Log("no system zone.tab; skipping the cross-check")
		return
	}
	zones := map[string]map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		if l == "" || l[0] == '#' {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) < 3 {
			continue
		}
		if zones[f[0]] == nil {
			zones[f[0]] = map[string]bool{}
		}
		zones[f[0]][f[2]] = true
	}
	alias := map[string]string{"Europe/Kyiv": "Europe/Kiev"}
	for _, c := range Countries() {
		if c.Code == "XK" || zones[c.Code] == nil {
			continue
		}
		if !zones[c.Code][c.Timezone] && !zones[c.Code][alias[c.Timezone]] {
			t.Errorf("%s: zone %s is not one of the country's zones in zone.tab", c.Code, c.Timezone)
		}
		if len(zones[c.Code]) == 1 && c.MultiZone {
			t.Logf("%s: flagged MultiZone with a single zone in zone.tab", c.Code)
		}
	}
	for code := range zones {
		if _, ok := CountryInfo(code); !ok {
			t.Errorf("zone.tab has %s, the table does not", code)
		}
	}
}

func TestReviewCountrySpotChecks(t *testing.T) {
	for _, w := range []Country{
		{"EG", "Africa/Cairo", "ar-EG", false, false}, {"NG", "Africa/Lagos", "en-NG", false, false}, {"ZA", "Africa/Johannesburg", "en-ZA", false, false},
		{"KR", "Asia/Seoul", "ko-KR", false, false}, {"SG", "Asia/Singapore", "en-SG", false, false}, {"TH", "Asia/Bangkok", "th-TH", false, false},
		{"VN", "Asia/Ho_Chi_Minh", "vi-VN", false, false}, {"ID", "Asia/Jakarta", "id-ID", true, false}, {"PH", "Asia/Manila", "en-PH", false, false},
		{"TR", "Europe/Istanbul", "tr-TR", false, false}, {"SA", "Asia/Riyadh", "ar-SA", false, false}, {"AE", "Asia/Dubai", "ar-AE", false, false},
		{"IL", "Asia/Jerusalem", "he-IL", false, false}, {"PL", "Europe/Warsaw", "pl-PL", false, false}, {"SE", "Europe/Stockholm", "sv-SE", false, false},
		{"NO", "Europe/Oslo", "nb-NO", false, false}, {"FI", "Europe/Helsinki", "fi-FI", false, false}, {"DK", "Europe/Copenhagen", "da-DK", false, false},
		{"ES", "Europe/Madrid", "es-ES", true, false}, {"IT", "Europe/Rome", "it-IT", false, false}, {"NL", "Europe/Amsterdam", "nl-NL", false, false},
		{"AT", "Europe/Vienna", "de-AT", false, false}, {"PT", "Europe/Lisbon", "pt-PT", true, false}, {"GR", "Europe/Athens", "el-GR", false, false},
		{"IE", "Europe/Dublin", "en-IE", false, false}, {"NZ", "Pacific/Auckland", "en-NZ", true, false}, {"CL", "America/Santiago", "es-419", true, false},
		{"CO", "America/Bogota", "es-419", false, false}, {"PE", "America/Lima", "es-419", false, false}, {"PK", "Asia/Karachi", "en-PK", false, false},
		{"HK", "Asia/Hong_Kong", "zh-HK", false, false}, {"UA", "Europe/Kyiv", "uk-UA", true, false},
	} {
		if got, ok := CountryInfo(w.Code); !ok || got != w {
			t.Errorf("%s: got %+v, want %+v", w.Code, got, w)
		}
	}
}

// ---------------------------------------------------------------- ExitIP

type exitEcho struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hdrs []http.Header
	hits atomic.Int32
	body atomic.Value // string
	code atomic.Int32
}

func newExitEcho(t *testing.T) *exitEcho {
	e := &exitEcho{}
	e.body.Store("")
	e.code.Store(200)
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		e.mu.Lock()
		e.hdrs = append(e.hdrs, r.Header.Clone())
		e.mu.Unlock()
		w.WriteHeader(int(e.code.Load()))
		_, _ = w.Write([]byte(e.body.Load().(string)))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *exitEcho) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, e.srv.Listener.Addr().String())
}

func TestReviewExitIPStrictBodies(t *testing.T) {
	e := newExitEcho(t)
	long := strings.Repeat("x", 5000)
	cases := []struct {
		body string
		code int
		want string // "" = error
	}{
		{"8.8.8.8", 200, "8.8.8.8"},
		{"8.8.8.8\r\n", 200, "8.8.8.8"},
		{"  8.8.8.8  \n", 200, "8.8.8.8"},
		{"2606:4700:4700::1111", 200, "2606:4700:4700::1111"},
		{"::ffff:8.8.8.8", 200, "8.8.8.8"},
		{`{"ip":"8.8.8.8"}`, 200, "8.8.8.8"},
		{"8.8.8.8 1.1.1.1", 200, ""},
		{"8.8.8.8\n1.1.1.1\n", 200, ""},
		{"8.8.8.8,1.1.1.1", 200, ""},
		{"<html><body>8.8.8.8</body></html>", 200, ""},
		{"Your IP: 8.8.8.8", 200, ""},
		{"8.8.8.8" + long, 200, ""},
		{long + "8.8.8.8", 200, ""},
		{"fe80::1%eth0", 200, ""},
		{"2606:4700:4700::1111%eth0", 200, ""},
		{"08.8.8.8", 200, ""},
		{"0x8.8.8.8", 200, ""},
		{"8.8.8.8\x00", 200, ""},
		{"", 200, ""},
		{"10.0.0.1", 200, ""},
		{"169.254.169.254", 200, ""},
		{"::ffff:10.0.0.1", 200, ""},
		{"127.0.0.1", 200, ""},
		{"8.8.8.8", 500, ""},
		{"8.8.8.8", 404, ""},
		{"8.8.8.8", 302, ""},
	}
	for _, c := range cases {
		e.body.Store(c.body)
		e.code.Store(int32(c.code))
		ip, err := ExitIP(context.Background(), e.dial, ExitIPOptions{Endpoints: []string{"http://echo.test/"}})
		switch {
		case c.want == "" && err == nil:
			t.Errorf("%.40q (%d): accepted as %v", c.body, c.code, ip)
		case c.want == "" && !errors.Is(err, ErrExitIP):
			t.Errorf("%.40q: err %v", c.body, err)
		case c.want != "" && (err != nil || ip.String() != c.want):
			t.Errorf("%.40q: %v, %v; want %s", c.body, ip, err, c.want)
		}
	}
}

func TestReviewExitIPRefusesNAT64OfPrivate(t *testing.T) {
	e := newExitEcho(t)
	e.body.Store("64:ff9b::a00:1") // NAT64 of 10.0.0.1
	if ip, err := ExitIP(context.Background(), e.dial, ExitIPOptions{Endpoints: []string{"http://echo.test/"}}); err == nil {
		t.Fatalf("%v accepted as a public exit address though IsPublic and LookupCountry treat it as private", ip)
	}
}

func TestReviewExitIPHeadersNoFallbackAndMasking(t *testing.T) {
	e := newExitEcho(t)
	e.body.Store("8.8.8.8")
	if _, err := ExitIP(context.Background(), e.dial, ExitIPOptions{Endpoints: []string{"http://echo.test/"}}); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	for _, h := range e.hdrs {
		if _, has := h["User-Agent"]; has {
			t.Errorf("User-Agent sent: %v", h["User-Agent"])
		}
		for k := range h {
			if k != "Accept-Encoding" && k != "Connection" {
				t.Errorf("unexpected header %s", k)
			}
		}
		t.Logf("headers sent: %v", h)
	}
	e.mu.Unlock()

	// The dial fails: the endpoint must not be reached any other way.
	e.hits.Store(0)
	failing := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("proxy down")
	}
	_, err := ExitIP(context.Background(), failing, ExitIPOptions{Endpoints: []string{e.srv.URL, e.srv.URL + "/other"}})
	if !errors.Is(err, ErrExitIP) || e.hits.Load() != 0 {
		t.Fatalf("err=%v hits=%d", err, e.hits.Load())
	}
	// Credentials of an endpoint do not reach the error text.
	_, err = ExitIP(context.Background(), failing, ExitIPOptions{Endpoints: []string{"https://user:hunter2@echo.test/ip"}})
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("endpoint credentials in error: %v", err)
	}
}

func TestReviewExitIPErrorHidesEndpointQuery(t *testing.T) {
	failing := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("proxy down")
	}
	_, err := ExitIP(context.Background(), failing, ExitIPOptions{Endpoints: []string{"https://echo.test/ip?key=SECRETKEY"}})
	if err == nil || strings.Contains(err.Error(), "SECRETKEY") {
		t.Fatalf("endpoint query string in error: %v", err)
	}
}

func TestReviewExitIPTimeoutPerEndpointAndCancel(t *testing.T) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-hang:
			return nil, errors.New("closed")
		}
	}
	start := time.Now()
	_, err := ExitIP(context.Background(), dial, ExitIPOptions{Endpoints: []string{"http://a.test/", "http://b.test/"}, Timeout: 150 * time.Millisecond})
	if !errors.Is(err, ErrExitIP) || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = ExitIP(ctx, dial, ExitIPOptions{Endpoints: []string{"http://a.test/", "http://b.test/"}, Timeout: time.Minute})
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("caller context ignored: %v after %v", err, time.Since(start))
	}
}
