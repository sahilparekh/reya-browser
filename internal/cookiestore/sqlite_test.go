package cookiestore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// readAll returns every row of table name as Go values.
func readAll(t testing.TB, f *sqliteFile, name string) [][]any {
	t.Helper()
	schema, err := f.schema()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range schema {
		if e.typ == "table" && e.name == name {
			var out [][]any
			err := f.scanTable(context.Background(), e.root, 0, func(r row) error {
				var vals []any
				for _, v := range r.vals {
					switch v.kind {
					case kindNull:
						vals = append(vals, nil)
					case kindInt:
						vals = append(vals, v.i)
					case kindFloat:
						vals = append(vals, v.f)
					case kindText:
						vals = append(vals, f.text(v))
					case kindBlob:
						vals = append(vals, bytes.Clone(v.b))
					}
				}
				out = append(out, vals)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	t.Fatalf("no table %q", name)
	return nil
}

func sameValues(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if xi, ok := x.(int); ok {
			x = int64(xi)
		}
		if yi, ok := y.(int); ok {
			y = int64(yi)
		}
		if xb, ok := x.(bool); ok {
			x = boolInt(xb)
		}
		switch xv := x.(type) {
		case []byte:
			yv, ok := y.([]byte)
			if !ok || !bytes.Equal(xv, yv) {
				return false
			}
		default:
			if x != y {
				return false
			}
		}
	}
	return true
}

func sampleRows(n, big int) [][]any {
	ints := []int64{0, 1, -1, 127, -128, 128, 32767, -32768, 1 << 20, -(1 << 23), 1 << 30, -(1 << 31), 1 << 40, -(1 << 47), math.MaxInt64, math.MinInt64}
	var rows [][]any
	for i := 0; i < n; i++ {
		blob := bytes.Repeat([]byte{byte(i)}, i%7)
		if big > 0 && i%5 == 0 {
			blob = make([]byte, big+i)
			for k := range blob {
				blob[k] = byte(k * 31)
			}
		}
		rows = append(rows, []any{ints[i%len(ints)], fmt.Sprintf("name-%d-ünïcødé-שלום-😀", i), float64(i) / 3, nil, blob, strings.Repeat("v", i%300)})
	}
	return rows
}

func TestReaderRoundTrip(t *testing.T) {
	for _, ps := range []int{512, 1024, 4096, 65536} {
		for _, enc := range []int{encUTF8, encUTF16LE, encUTF16BE} {
			for _, reserved := range []int{0, 32} {
				name := fmt.Sprintf("page%d-enc%d-res%d", ps, enc, reserved)
				t.Run(name, func(t *testing.T) {
					rows := sampleRows(300, 3*ps)
					img := buildDB(t, wOpts{pageSize: ps, enc: enc, reserved: reserved},
						wTable{name: "t", sql: "CREATE TABLE t(a,b,c,d,e,f)", rows: rows, index: true})
					f, err := openSQLite(img, nil)
					if err != nil {
						t.Fatal(err)
					}
					got := readAll(t, f, "t")
					if len(got) != len(rows) {
						t.Fatalf("got %d rows, want %d", len(got), len(rows))
					}
					for i := range rows {
						if !sameValues(rows[i], got[i]) {
							t.Fatalf("row %d differs", i)
						}
					}
				})
			}
		}
	}
}

func sqlite3Path(t testing.TB) string {
	t.Helper()
	p, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 command not installed")
	}
	return p
}

func runSQLite(t testing.TB, db, script string) string {
	t.Helper()
	cmd := exec.Command(sqlite3Path(t), "-batch", db)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestWriterIntegrity checks the test writer against SQLite itself, so the
// synthetic databases are real ones.
func TestWriterIntegrity(t *testing.T) {
	sqlite3Path(t)
	for _, ps := range []int{512, 4096, 65536} {
		for _, enc := range []int{encUTF8, encUTF16LE, encUTF16BE} {
			img := buildDB(t, wOpts{pageSize: ps, enc: enc, reserved: 8},
				wTable{name: "t", sql: "CREATE TABLE t(a,b,c,d,e,f)", rows: sampleRows(400, 2*ps)})
			p := filepath.Join(t.TempDir(), "w.db")
			if err := os.WriteFile(p, img, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := runSQLite(t, p, "PRAGMA integrity_check;"); got != "ok" {
				t.Fatalf("page %d enc %d: integrity_check: %s", ps, enc, got)
			}
			if got := runSQLite(t, p, "SELECT count(*), sum(length(e)), sum(length(f)) FROM t;"); got == "" || strings.HasPrefix(got, "0|") {
				t.Fatalf("page %d enc %d: select: %q", ps, enc, got)
			}
		}
	}
}

// TestWriterIntegrityCookies checks a cookie database whose schema spans
// several pages (page 1 is then an interior page).
func TestWriterIntegrityCookies(t *testing.T) {
	sqlite3Path(t)
	s := cookieSchemas[len(cookieSchemas)-1]
	var rows [][]any
	for i := 0; i < 50; i++ {
		rows = append(rows, cookieRow(t, s.sql, tc{host: fmt.Sprintf("h%d.test", i), name: "n", value: strings.Repeat("v", i*13), path: "/"}, int64(i)))
	}
	img := buildDB(t, wOpts{pageSize: 512},
		// No UNIQUE here: SQLite would expect the index that backs it.
		wTable{name: "meta", sql: "CREATE TABLE meta(key LONGVARCHAR NOT NULL, value LONGVARCHAR)", rows: [][]any{{"version", "24"}}},
		wTable{name: "cookies", sql: s.sql, rows: rows})
	p := filepath.Join(t.TempDir(), "Cookies")
	if err := os.WriteFile(p, img, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runSQLite(t, p, "PRAGMA integrity_check;"); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}
	if got := runSQLite(t, p, "SELECT count(*), max(length(value)) FROM cookies; SELECT value FROM meta WHERE key='version';"); got != "50|637\n24" {
		t.Fatalf("select: %q", got)
	}
	res, err := ReadFile(t.Context(), p, Options{Values: true})
	if err != nil || len(res.Cookies) != 50 || res.Version != 24 {
		t.Fatalf("%v %+v", err, res)
	}
}

// TestReadsSQLiteFiles reads files that SQLite wrote: large pages, both
// UTF-16 byte orders, multi-level trees and long overflow chains.
func TestReadsSQLiteFiles(t *testing.T) {
	sqlite3Path(t)
	cases := []struct{ pageSize, enc string }{
		{"512", "UTF-8"}, {"4096", "UTF-16le"}, {"65536", "UTF-16be"}, {"65536", "UTF-8"}, {"1024", "UTF-16le"},
	}
	for _, c := range cases {
		t.Run(c.pageSize+"-"+c.enc, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "s.db")
			runSQLite(t, p, fmt.Sprintf(`PRAGMA page_size=%s; PRAGMA encoding='%s';
CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT, n INTEGER, x REAL, b BLOB);
WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 2000)
INSERT INTO t SELECT i*3, 'nm' || i || 'é', i*i - 5000, i/7.0, zeroblob((i*37) %% 300) FROM c;
INSERT INTO t VALUES(100000, 'big', -1, 0.5, zeroblob(300000));
INSERT INTO t VALUES(100001, replace(hex(zeroblob(70000)), '00', 'é'), 2, 1.5, NULL);
CREATE INDEX ti ON t(name);`, c.pageSize, c.enc))
			img, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			f, err := openSQLite(img, nil)
			if err != nil {
				t.Fatal(err)
			}
			rows := readAll(t, f, "t")
			if len(rows) != 2002 {
				t.Fatalf("got %d rows", len(rows))
			}
			for i := 1; i <= 2000; i++ {
				r := rows[i-1]
				// id is the rowid alias: stored as NULL in the record. SQLite
				// stores a whole REAL as an integer.
				x, ok := r[3].(float64)
				if n, isInt := r[3].(int64); isInt {
					x, ok = float64(n), true
				}
				if r[0] != nil || r[1] != fmt.Sprintf("nm%dé", i) || r[2] != int64(i*i-5000) || !ok || x != float64(i)/7.0 {
					t.Fatalf("row %d = %v", i, r[:4])
				}
				if b, _ := r[4].([]byte); len(b) != (i*37)%300 {
					t.Fatalf("row %d blob length %d", i, len(b))
				}
			}
			if b, _ := rows[2000][4].([]byte); len(b) != 300000 {
				t.Fatalf("big blob length %d", len(b))
			}
			if s, _ := rows[2001][1].(string); s != strings.Repeat("é", 70000) {
				t.Fatalf("big text length %d", len(s))
			}
		})
	}
}

// TestWAL reads a database whose recent transactions are only in its
// write-ahead log, and ignores a transaction whose commit frame is missing.
func TestWAL(t *testing.T) {
	sqlite3Path(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "w.db")
	cp := filepath.Join(dir, "copy.db")
	runSQLite(t, p, fmt.Sprintf(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
CREATE TABLE t(a INTEGER, b TEXT);
BEGIN; INSERT INTO t VALUES(1, 'one'); INSERT INTO t VALUES(2, 'two'); COMMIT;
BEGIN; INSERT INTO t VALUES(3, 'three'); COMMIT;
.system cp %q %q
.system cp %q %q
`, p, cp, p+"-wal", cp+"-wal"))
	img, err := os.ReadFile(cp)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(cp + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if img[18] != 2 || len(wal) == 0 {
		t.Fatalf("not a WAL database (version %d, wal %d bytes)", img[18], len(wal))
	}
	f, err := openSQLite(img, wal)
	if err != nil {
		t.Fatal(err)
	}
	if rows := readAll(t, f, "t"); len(rows) != 3 || rows[2][1] != "three" {
		t.Fatalf("rows = %v", rows)
	}
	// Drop the last frame: the last transaction is no longer committed.
	ps := int(binary.BigEndian.Uint32(wal[8:12]))
	f, err = openSQLite(img, wal[:len(wal)-(24+ps)])
	if err != nil {
		t.Fatal(err)
	}
	if rows := readAll(t, f, "t"); len(rows) != 2 {
		t.Fatalf("rows after dropping the commit frame = %v", rows)
	}
	// A damaged frame ends the log there.
	bad := bytes.Clone(wal)
	bad[len(bad)-1] ^= 0xff
	f, err = openSQLite(img, bad)
	if err != nil {
		t.Fatal(err)
	}
	if rows := readAll(t, f, "t"); len(rows) != 2 {
		t.Fatalf("rows with a damaged last frame = %v", rows)
	}
	// Without the log the table is not even in the main file yet.
	if f, err := openSQLite(img, nil); err == nil {
		if s, err := f.schema(); err == nil && len(s) > 0 {
			t.Fatalf("schema without the log: %v", s)
		}
	}
}

func TestCorruptFiles(t *testing.T) {
	good := buildDB(t, wOpts{pageSize: 512}, wTable{name: "t", sql: "CREATE TABLE t(a,b)", rows: sampleRows(200, 1500)[:200]})
	mut := func(f func(b []byte) []byte) []byte { return f(bytes.Clone(good)) }
	cases := map[string][]byte{
		"empty":     nil,
		"magic":     mut(func(b []byte) []byte { b[0] = 'X'; return b }),
		"pagesize":  mut(func(b []byte) []byte { binary.BigEndian.PutUint16(b[16:], 1000); return b }),
		"reserved":  mut(func(b []byte) []byte { b[20] = 255; return b }),
		"encoding":  mut(func(b []byte) []byte { binary.BigEndian.PutUint32(b[56:], 9); return b }),
		"truncated": good[:1500],
	}
	for name, img := range cases {
		f, err := openSQLite(img, nil)
		if err == nil {
			_, err = f.schema()
			if err == nil {
				err = scanEvery(f)
			}
		}
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: err = %v, want ErrCorrupt", name, err)
		}
	}
}

// scanEvery scans every table of f.
func scanEvery(f *sqliteFile) error {
	s, err := f.schema()
	if err != nil {
		return err
	}
	for _, e := range s {
		if e.typ == "table" {
			if err := f.scanTable(context.Background(), e.root, 0, func(row) error { return nil }); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestCyclesAreCorrupt(t *testing.T) {
	img := buildDB(t, wOpts{pageSize: 512}, wTable{name: "t", sql: "CREATE TABLE t(a,b)", rows: sampleRows(200, 0)})
	f, err := openSQLite(img, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := f.schema()
	root := s[0].root
	pg, _ := f.page(root)
	if pg[0] != 0x05 {
		t.Fatalf("root is not an interior page")
	}
	// The right-most child points back at the root.
	binary.BigEndian.PutUint32(pg[8:12], root)
	if err := scanEvery(f); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("cycle: err = %v", err)
	}

	// An overflow chain that loops.
	img = buildDB(t, wOpts{pageSize: 512}, wTable{name: "t", sql: "CREATE TABLE t(a)", rows: [][]any{{bytes.Repeat([]byte("x"), 5000)}}})
	f, err = openSQLite(img, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Pages 2.. are the overflow chain; make the second link to the first.
	p3, _ := f.page(3)
	binary.BigEndian.PutUint32(p3[0:4], 2)
	if err := scanEvery(f); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("overflow loop: err = %v", err)
	}
}

func TestHotJournal(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "Cookies")
	img := buildDB(t, wOpts{}, wTable{name: "cookies", sql: "CREATE TABLE cookies(host_key, name, value)", rows: [][]any{{"a.test", "n", "v"}}})
	os.WriteFile(p, img, 0o600)
	if _, err := ReadFile(t.Context(), p, Options{}); err != nil {
		t.Fatal(err)
	}
	// A journal with a zeroed header (persist mode) is not hot.
	os.WriteFile(p+"-journal", make([]byte, 512), 0o600)
	if _, err := ReadFile(t.Context(), p, Options{}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p+"-journal", append([]byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}, make([]byte, 504)...), 0o600)
	if _, err := ReadFile(t.Context(), p, Options{}); !errors.Is(err, ErrHotJournal) {
		t.Fatalf("err = %v, want ErrHotJournal", err)
	}
}

func TestVarint(t *testing.T) {
	for _, v := range []uint64{0, 1, 127, 128, 16383, 16384, 1 << 32, 1<<56 - 1, 1 << 56, math.MaxUint64} {
		b := putVarint(v)
		got, n, err := readVarint(b, 0)
		if err != nil || got != v || n != len(b) {
			t.Fatalf("varint %d: got %d (%d bytes, %v), encoded %d bytes", v, got, n, err, len(b))
		}
	}
	if _, _, err := readVarint([]byte{0x80, 0x80}, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatal("truncated varint accepted")
	}
}
