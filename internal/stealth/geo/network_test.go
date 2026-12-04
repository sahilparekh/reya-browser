package geo

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestRealDatabase fetches the real database and checks well-known
// addresses. It needs the network: set REYA_TEST_NETWORK=1.
func TestRealDatabase(t *testing.T) {
	if os.Getenv("REYA_TEST_NETWORK") != "1" {
		t.Skip("set REYA_TEST_NETWORK=1 to fetch the real IP database")
	}
	dir := filepath.Join(t.TempDir(), "geo")
	p, err := New(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	start := time.Now()
	st, err := p.Ensure(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fetched release %s, %d rows in %v", st.Release, st.Rows, time.Since(start))

	cases := map[string]string{
		"8.8.8.8":      "US",
		"194.25.2.129": "DE",
		"2003:0:1::1":  "DE",
		"202.12.27.33": "JP",
		"212.58.244.1": "GB",
		"200.160.0.8":  "BR",
	}
	for s, want := range cases {
		r, err := p.LookupCountry(ctx, netip.MustParseAddr(s))
		if err != nil || r.Geo.Country != want {
			t.Errorf("%s: %+v, %v; want %s", s, r.Geo, err, want)
		}
	}

	// Memory and speed of a fresh load from the cached file.
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	p2, err := New(Options{Dir: dir, Mode: ModeNever})
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	start = time.Now()
	if _, err := p2.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	load := time.Since(start)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	runtime.GC()
	runtime.ReadMemStats(&after)
	p2.mu.Lock()
	db := p2.db
	p2.mu.Unlock()
	v4, v6 := db.Entries()
	t.Logf("load %v; tables %d bytes (%d IPv4 + %d IPv6 entries); retained heap %+d bytes; allocated during load %d bytes",
		load, db.SizeBytes(), v4, v6, int64(after.HeapAlloc)-int64(before.HeapAlloc), allocated)
	ip := netip.MustParseAddr("194.25.2.129")
	const n = 200000
	start = time.Now()
	for range n {
		db.Country(ip)
	}
	t.Logf("lookup %v per address", time.Since(start)/n)

	exit, err := ExitIP(ctx, nil, ExitIPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !IsPublic(exit) {
		t.Errorf("exit address %v is not public", exit)
	}
}
