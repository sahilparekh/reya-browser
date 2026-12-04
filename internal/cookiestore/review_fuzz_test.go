package cookiestore

import (
	"context"
	"strings"
	"testing"
	"time"
)

// FuzzReviewWAL feeds arbitrary write-ahead logs (seeded with well formed
// ones in both checksum byte orders) to a database that is in WAL mode: the
// reader must return rows or an error, in bounded time, and a log can only
// ever replace pages, never grow the page count beyond what it declares.
func FuzzReviewWAL(f *testing.F) {
	const ps = 512
	base := rvWALImage(f, ps, "aaa", "aaa", "aaa")
	v1 := rvWALImage(f, ps, "bbb", "bbb", "bbb")
	n := uint32(len(base) / ps)
	for _, be := range []bool{false, true} {
		f.Add(rvBuildWAL(ps, n, be, 1, 2, []rvFrame{{2, rvPage(v1, ps, 2), true}}))
		f.Add(rvBuildWAL(ps, n, be, 1, 2, []rvFrame{{2, rvPage(v1, ps, 2), false}, {1, rvPage(v1, ps, 1), true}}))
	}
	f.Fuzz(func(t *testing.T, wal []byte) {
		if len(wal) > 1<<16 {
			return
		}
		start := time.Now()
		r, err := readImage(context.Background(), "fuzz", image{main: base, wal: wal}, Options{})
		if err == nil && r == nil {
			t.Fatal("nil result without error")
		}
		if sf, err := openSQLite(base, wal); err == nil {
			if sf.npages > 1<<20 {
				t.Fatalf("page count %d from a %d-byte log", sf.npages, len(wal))
			}
			_ = scanEvery(sf)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("took %v", time.Since(start))
		}
	})
}

// FuzzReviewHostApplies checks properties of host matching on arbitrary
// strings: no panic, a host matches itself, and prefixing a label-less
// string never makes a different registrable name match.
func FuzzReviewHostApplies(f *testing.F) {
	for _, s := range []string{"example.com", ".example.com", "EXAMPLE.com.", "[::1]", "192.168.0.1", "xn--bcher-kva.example", "", ".", "a..b", " x "} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, h string) {
		nh := normalizeHost(h)
		_ = Registrable(h)
		if nh == "" || strings.HasPrefix(nh, ".") || normalizeHost(nh) != nh {
			return
		}
		if !HostApplies(h, h) || !HostApplies(h, nh) {
			t.Fatalf("host %q does not match itself", h)
		}
		if HostApplies(h, "evil"+nh) || HostApplies("evil"+nh, h) {
			t.Fatalf("look-alike of %q matched", h)
		}
	})
}
