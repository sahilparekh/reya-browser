package cookiestore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// rvSQLiteDB builds a database file with the sqlite3 command line tool and
// returns its path.
func rvSQLiteDB(t testing.TB, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fixture.db")
	runSQLite(t, p, script)
	return p
}

// rvSQLiteQuery runs one query with the sqlite3 tool and returns its lines.
func rvSQLiteQuery(t testing.TB, db, query string) []string {
	t.Helper()
	out := runSQLite(t, db, query)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// rvOpenFile opens a database file on disk (with its -wal file when present).
func rvOpenFile(t testing.TB, path string) *sqliteFile {
	t.Helper()
	img, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wal, _ := os.ReadFile(path + "-wal")
	f, err := openSQLite(img, wal)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// rvFmtReal formats a float the way sqlite3 prints printf('%.17g').
func rvFmtReal(x float64) string {
	switch {
	case math.IsInf(x, 1):
		return "Inf"
	case math.IsInf(x, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(x, 'g', 17, 64)
}

func rvSameReal(a, b string) bool {
	x, e1 := strconv.ParseFloat(a, 64)
	y, e2 := strconv.ParseFloat(b, 64)
	return e1 == nil && e2 == nil && (x == y || math.IsNaN(x) && math.IsNaN(y))
}

// rvGenericRows renders the rows of table t(i, t, b, r, n) from the reader in
// the same text form as rvGenericQuery gives for sqlite3.
func rvGenericRows(t testing.TB, f *sqliteFile) []string {
	t.Helper()
	var out []string
	for _, r := range readAll(t, f, "t") {
		cols := make([]string, 5)
		for k := range cols {
			var v any
			if k < len(r) {
				v = r[k]
			}
			switch x := v.(type) {
			case nil:
				cols[k] = "NULL"
			case int64:
				if k == 3 {
					cols[k] = "real:" + rvFmtReal(float64(x))
				} else {
					cols[k] = "int:" + strconv.FormatInt(x, 10)
				}
			case float64:
				cols[k] = "real:" + rvFmtReal(x)
			case string:
				cols[k] = "text:" + hex.EncodeToString([]byte(x))
			case []byte:
				cols[k] = "blob:" + strings.ToUpper(hex.EncodeToString(x))
			}
		}
		out = append(out, strings.Join(cols, " "))
	}
	return out
}

const rvGenericQuery = `SELECT
 CASE typeof(i) WHEN 'null' THEN 'NULL' WHEN 'real' THEN 'real:' || printf('%.17g', i) ELSE 'int:' || i END || ' ' ||
 CASE typeof(t) WHEN 'null' THEN 'NULL' ELSE 'text:' || lower(hex(CAST(t AS BLOB))) END || ' ' ||
 CASE typeof(b) WHEN 'null' THEN 'NULL' ELSE 'blob:' || hex(b) END || ' ' ||
 CASE typeof(r) WHEN 'null' THEN 'NULL' ELSE 'real:' || printf('%.17g', r) END || ' ' ||
 'NULL'
FROM t ORDER BY rowid;`

// rvGenericFill is SQL that fills t(i, t, b, r, n) with n rows of varied values.
func rvGenericFill(n int) string {
	return fmt.Sprintf(`CREATE TABLE t(i INTEGER, t TEXT, b BLOB, r REAL, n);
WITH RECURSIVE c(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM c WHERE k < %d)
INSERT INTO t(i, t, b, r)
SELECT CASE k %% 14
  WHEN 0 THEN 0 WHEN 1 THEN 1 WHEN 2 THEN -1 WHEN 3 THEN 127 WHEN 4 THEN 128 WHEN 5 THEN -129
  WHEN 6 THEN 32768 WHEN 7 THEN -8388609 WHEN 8 THEN 2147483648 WHEN 9 THEN 140737488355328
  WHEN 10 THEN 9223372036854775807 WHEN 11 THEN -9223372036854775808 WHEN 12 THEN NULL ELSE k END,
 CASE WHEN k %% 9 = 0 THEN NULL ELSE substr(replace(hex(zeroblob(1500)), '00', 'é'), 1, (k * 53) %% 1400) END,
 CASE WHEN k %% 11 = 0 THEN NULL ELSE randomblob((k * 97) %% 3000) END,
 CASE k %% 7 WHEN 0 THEN k / 7.0 WHEN 1 THEN 1e300 WHEN 2 THEN -0.0 WHEN 3 THEN 9e999 WHEN 4 THEN 5e-324 WHEN 5 THEN 3.0 ELSE -2.5 END
FROM c;`, n)
}

func rvCompare(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("reader gave %d rows, sqlite3 gave %d", len(got), len(want))
	}
	for i := range got {
		g, w := strings.Fields(got[i]), strings.Fields(want[i])
		ok := len(g) == len(w)
		for k := 0; ok && k < len(g); k++ {
			if strings.HasPrefix(g[k], "real:") && strings.HasPrefix(w[k], "real:") {
				ok = rvSameReal(g[k][5:], w[k][5:])
			} else {
				ok = g[k] == w[k]
			}
		}
		if !ok {
			t.Fatalf("row %d differs:\n reader  %.200s\n sqlite3 %.200s", i, got[i], want[i])
		}
	}
}

// ---------------------------------------------------------------------------
// SQLite reader compared with the real thing
// ---------------------------------------------------------------------------

// TestReviewReaderMatchesSQLite builds databases with sqlite3 in many
// layouts (auto-vacuum with pointer-map pages, a freelist after deletes,
// every page size, WITHOUT ROWID and index tables beside the scanned one)
// and compares every value with what sqlite3 itself reports.
func TestReviewReaderMatchesSQLite(t *testing.T) {
	sqlite3Path(t)
	for _, ps := range []int{512, 1024, 4096, 65536} {
		for _, av := range []int{0, 1, 2} {
			name := fmt.Sprintf("page%d-autovac%d", ps, av)
			t.Run(name, func(t *testing.T) {
				script := fmt.Sprintf(`PRAGMA page_size=%d; PRAGMA auto_vacuum=%d;
%s
CREATE INDEX t_i ON t(i); CREATE INDEX t_t ON t(t);
CREATE TABLE w(k TEXT PRIMARY KEY, v) WITHOUT ROWID;
INSERT INTO w SELECT printf('%%d', rowid), t FROM t LIMIT 300;
CREATE VIEW vv AS SELECT * FROM t;
CREATE TRIGGER tr AFTER INSERT ON w BEGIN SELECT 1; END;
DELETE FROM t WHERE rowid %% 3 = 0;
UPDATE t SET t = t || t WHERE rowid %% 5 = 0;
DELETE FROM w WHERE CAST(k AS INTEGER) %% 2 = 0;
`, ps, av, rvGenericFill(1500))
				if av == 2 {
					script += "PRAGMA incremental_vacuum(5);\n"
				}
				db := rvSQLiteDB(t, script)
				rvCompare(t, rvGenericRows(t, rvOpenFile(t, db)), rvSQLiteQuery(t, db, rvGenericQuery))
			})
		}
	}
}

// TestReviewReaderMatchesSQLiteUTF16 repeats the comparison for databases in
// both UTF-16 byte orders, comparing the stored text bytes with sqlite3's.
func TestReviewReaderMatchesSQLiteUTF16(t *testing.T) {
	sqlite3Path(t)
	for _, enc := range []string{"UTF-16le", "UTF-16be"} {
		db := rvSQLiteDB(t, fmt.Sprintf("PRAGMA encoding='%s'; PRAGMA page_size=1024;\n%s", enc, rvGenericFill(400)))
		f := rvOpenFile(t, db)
		var got []string
		for _, r := range readAll(t, f, "t") {
			if s, ok := r[1].(string); ok {
				got = append(got, strings.ToUpper(hex.EncodeToString(encodeText(f.enc, s))))
			} else {
				got = append(got, "NULL")
			}
		}
		want := rvSQLiteQuery(t, db, `SELECT CASE WHEN t IS NULL THEN 'NULL' ELSE hex(CAST(t AS BLOB)) END FROM t ORDER BY rowid`)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s: text differs from sqlite3 (%d vs %d rows)", enc, len(got), len(want))
		}
	}
}

// ---------------------------------------------------------------------------
// Cookie tables written by sqlite3: odd definitions, ALTER TABLE defaults
// ---------------------------------------------------------------------------

const rvCreated = int64(13_350_000_000_000_000) // a Chrome timestamp (2023)

// rvReadCookies reads a sqlite3-built database as a cookie store.
func rvReadCookies(t testing.TB, db string, f Filter) *Result {
	t.Helper()
	res, err := ReadFile(t.Context(), db, Options{Values: true, Filter: f,
		Now: func() time.Time { return time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// TestReviewOddColumnDefinitions: quoted names, comments, commas and
// parentheses inside defaults and checks do not shift the column mapping.
func TestReviewOddColumnDefinitions(t *testing.T) {
	sqlite3Path(t)
	db := rvSQLiteDB(t, fmt.Sprintf(`
CREATE TABLE meta(key LONGVARCHAR NOT NULL UNIQUE PRIMARY KEY, value LONGVARCHAR);
INSERT INTO meta VALUES('version','12');
CREATE TABLE "cookies" (
  -- a comment, with a comma (and a paren
  "creation_utc" INTEGER NOT NULL,
  `+"`host_key`"+` TEXT NOT NULL COLLATE NOCASE DEFAULT 'a,b)(',
  [name] TEXT NOT NULL /* c, ) */,
  "val""x" TEXT DEFAULT 'it''s, ok',
  value TEXT NOT NULL CHECK (value <> ',' AND length(value) < (1000)),
  path TEXT NOT NULL, "expires_utc" INTEGER NOT NULL, "is_secure" INTEGER NOT NULL,
  is_httponly INTEGER NOT NULL DEFAULT (0), UNIQUE(host_key, name, path));
INSERT INTO cookies(creation_utc, host_key, name, value, path, expires_utc, is_secure, is_httponly)
VALUES (%d, '.odd.test', 'n', 'v,1', '/p', 0, 1, 1);`, rvCreated))
	res := rvReadCookies(t, db, Filter{})
	if len(res.Cookies) != 1 {
		t.Fatalf("got %d cookies", len(res.Cookies))
	}
	c := res.Cookies[0]
	v, _ := c.Value.Reveal()
	if c.Host != ".odd.test" || c.Name != "n" || v != "v,1" || c.Path != "/p" || !c.Secure || !c.HTTPOnly || !c.Session {
		t.Fatalf("cookie = %+v value %q", c, v)
	}
}

// TestReviewRowidAliasForms: the creation time survives every way SQLite
// lets a column be the rowid, or not be it.
func TestReviewRowidAliasForms(t *testing.T) {
	sqlite3Path(t)
	forms := map[string]string{
		"column constraint":     "creation_utc INTEGER PRIMARY KEY",
		"not null unique":       "creation_utc INTEGER NOT NULL UNIQUE PRIMARY KEY",
		"desc is not an alias":  "creation_utc INTEGER PRIMARY KEY DESC",
		"int is not an alias":   "creation_utc INT PRIMARY KEY",
		"autoincrement":         "creation_utc INTEGER PRIMARY KEY AUTOINCREMENT",
		"named constraint":      "creation_utc INTEGER CONSTRAINT pk PRIMARY KEY",
		"lower case":            "creation_utc integer primary key",
		"plain integer":         "creation_utc INTEGER NOT NULL",
		"composite is no alias": "creation_utc INTEGER NOT NULL",
	}
	for name, col := range forms {
		t.Run(name, func(t *testing.T) {
			tail := ""
			if name == "composite is no alias" {
				tail = ", PRIMARY KEY (creation_utc, host_key)"
			}
			db := rvSQLiteDB(t, fmt.Sprintf(`CREATE TABLE cookies(%s, host_key TEXT, name TEXT, value TEXT, path TEXT, expires_utc INTEGER, is_secure INTEGER, is_httponly INTEGER%s);
INSERT INTO cookies VALUES (%d, 'h.test', 'n', 'v', '/', 0, 0, 0);`, col, tail, rvCreated))
			res := rvReadCookies(t, db, Filter{})
			if len(res.Cookies) != 1 || !res.Cookies[0].Created.Equal(chromeTime(rvCreated)) {
				t.Fatalf("created = %v, want %v", res.Cookies[0].Created, chromeTime(rvCreated))
			}
		})
	}
}

// TestReviewRowidAliasTableConstraint: a column that SQLite makes the
// rowid through a table-level PRIMARY KEY (col INTEGER, PRIMARY KEY(col))
// is stored as NULL in the record, but the reader does not know it is an
// alias, so the column reads as absent.
func TestReviewRowidAliasTableConstraint(t *testing.T) {
	sqlite3Path(t)
	for _, tail := range []string{"PRIMARY KEY(creation_utc)", `PRIMARY KEY("creation_utc" ASC)`, "CONSTRAINT pk PRIMARY KEY (creation_utc)"} {
		db := rvSQLiteDB(t, fmt.Sprintf(`CREATE TABLE cookies(creation_utc INTEGER, host_key TEXT, name TEXT, value TEXT, path TEXT, expires_utc INTEGER, is_secure INTEGER, is_httponly INTEGER, %s);
INSERT INTO cookies VALUES (%d, 'h.test', 'n', 'v', '/', 0, 0, 0);`, tail, rvCreated))
		if got := rvSQLiteQuery(t, db, "SELECT creation_utc FROM cookies"); got[0] != fmt.Sprint(rvCreated) {
			t.Fatalf("sqlite3 says %v", got)
		}
		res := rvReadCookies(t, db, Filter{})
		if !res.Cookies[0].Created.Equal(chromeTime(rvCreated)) {
			t.Errorf("%s: Created = %v, want %v", tail, res.Cookies[0].Created, chromeTime(rvCreated))
		}
	}
}

// TestReviewVirtualGeneratedColumn: a VIRTUAL generated column takes no
// space in the stored record, but the reader counts it, so every column
// after it reads from the wrong position.
func TestReviewVirtualGeneratedColumn(t *testing.T) {
	sqlite3Path(t)
	db := rvSQLiteDB(t, `CREATE TABLE cookies(host_key TEXT, gen TEXT AS (host_key || '!') VIRTUAL, name TEXT, value TEXT, path TEXT, expires_utc INTEGER);
INSERT INTO cookies(host_key, name, value, path, expires_utc) VALUES ('h.test', 'n', 'v', '/', 0);`)
	if got := rvSQLiteQuery(t, db, "SELECT name, value FROM cookies"); got[0] != "n|v" {
		t.Fatalf("sqlite3 says %v", got)
	}
	res := rvReadCookies(t, db, Filter{})
	v, _ := res.Cookies[0].Value.Reveal()
	if res.Cookies[0].Name != "n" || v != "v" {
		t.Errorf("name %q value %q, want n and v", res.Cookies[0].Name, v)
	}
}

// rvAlterDefault builds a cookie database whose last column is added later
// with the given DEFAULT clause, so the existing row does not store it, and
// returns what sqlite3 and the reader say the column holds.
func rvAlterDefault(t *testing.T, column, decl string) (want string, db string) {
	t.Helper()
	db = rvSQLiteDB(t, fmt.Sprintf(`CREATE TABLE cookies(creation_utc INTEGER NOT NULL, host_key TEXT, name TEXT, value TEXT, path TEXT, expires_utc INTEGER, is_secure INTEGER, is_httponly INTEGER);
INSERT INTO cookies VALUES (%d, 'h.test', 'n', 'v', '/', 0, 0, 0);
ALTER TABLE cookies ADD COLUMN %s %s;`, rvCreated, column, decl))
	out := rvSQLiteQuery(t, db, "SELECT "+column+" FROM cookies")
	if len(out) == 0 {
		return "", db
	}
	return out[0], db
}

// TestReviewAlterDefaults: defaults of columns added after the row was
// written come back as SQLite reports them (the ordinary literal forms).
func TestReviewAlterDefaults(t *testing.T) {
	sqlite3Path(t)
	for _, decl := range []string{"INTEGER NOT NULL DEFAULT 7", "INTEGER NOT NULL DEFAULT -7", "INTEGER DEFAULT (3)", "INTEGER DEFAULT ( -3 )",
		"INTEGER DEFAULT +5", "INTEGER DEFAULT '9'", "INTEGER DEFAULT 1e2", "INTEGER DEFAULT 5.0", "INTEGER DEFAULT TRUE", "INTEGER DEFAULT NULL",
		"INTEGER NOT NULL DEFAULT 2 /* c */", "INTEGER DEFAULT 2 COLLATE BINARY"} {
		want, db := rvAlterDefault(t, "source_port", decl)
		res := rvReadCookies(t, db, Filter{})
		got := strconv.Itoa(res.Cookies[0].SourcePort)
		if want == "" {
			want = "-1" // NULL: the reader's "unknown"
		}
		if got != want {
			t.Errorf("DEFAULT in %q: reader %s, sqlite3 %s", decl, got, want)
		}
	}
}

// TestReviewAlterDefaultHexAndCast: a hex literal or a parenthesised
// constant expression as DEFAULT is a value SQLite gives old rows, but the reader parses
// only plain literals and reports the column as absent.
func TestReviewAlterDefaultHexAndCast(t *testing.T) {
	sqlite3Path(t)
	for _, decl := range []string{"INTEGER DEFAULT 0x1bb", "INTEGER DEFAULT (0x10)", "INTEGER DEFAULT (CAST(5 AS INTEGER))"} {
		want, db := rvAlterDefault(t, "source_port", decl)
		if want == "" {
			continue // sqlite3 rejected or gave NULL
		}
		res := rvReadCookies(t, db, Filter{})
		if got := strconv.Itoa(res.Cookies[0].SourcePort); got != want {
			t.Errorf("DEFAULT in %q: reader %s, sqlite3 %s", decl, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// WAL
// ---------------------------------------------------------------------------

// rvWAL builds a write-ahead log for a database image: each frame is a page
// number, its new content and whether it ends a transaction (its commit size
// is the page count of the image).
type rvFrame struct {
	pg     uint32
	data   []byte
	commit bool
}

func rvBuildWAL(pageSize int, dbPages uint32, bigEndian bool, salt1, salt2 uint32, frames []rvFrame) []byte {
	order := binary.ByteOrder(binary.LittleEndian)
	magic := uint32(0x377f0682)
	if bigEndian {
		order = binary.BigEndian
		magic = 0x377f0683
	}
	w := make([]byte, 32)
	binary.BigEndian.PutUint32(w[0:], magic)
	binary.BigEndian.PutUint32(w[4:], 3007000)
	binary.BigEndian.PutUint32(w[8:], uint32(pageSize))
	binary.BigEndian.PutUint32(w[16:], salt1)
	binary.BigEndian.PutUint32(w[20:], salt2)
	s0, s1 := walChecksum(order, w[:24], 0, 0)
	binary.BigEndian.PutUint32(w[24:], s0)
	binary.BigEndian.PutUint32(w[28:], s1)
	return rvAppendFrames(w, order, s0, s1, salt1, salt2, dbPages, frames)
}

func rvAppendFrames(w []byte, order binary.ByteOrder, s0, s1, salt1, salt2, dbPages uint32, frames []rvFrame) []byte {
	for _, fr := range frames {
		h := make([]byte, 24)
		binary.BigEndian.PutUint32(h[0:], fr.pg)
		if fr.commit {
			binary.BigEndian.PutUint32(h[4:], dbPages)
		}
		binary.BigEndian.PutUint32(h[8:], salt1)
		binary.BigEndian.PutUint32(h[12:], salt2)
		s0, s1 = walChecksum(order, h[:8], s0, s1)
		s0, s1 = walChecksum(order, fr.data, s0, s1)
		binary.BigEndian.PutUint32(h[16:], s0)
		binary.BigEndian.PutUint32(h[20:], s1)
		w = append(w, h...)
		w = append(w, fr.data...)
	}
	return w
}

// rvWALImage returns a database image in WAL mode whose table t(a) holds
// the given text values (all of equal length, so every variant has the same
// page layout), and the page that holds the rows.
func rvWALImage(t testing.TB, ps int, vals ...string) []byte {
	t.Helper()
	var rows [][]any
	for _, v := range vals {
		rows = append(rows, []any{v})
	}
	img := buildDB(t, wOpts{pageSize: ps}, wTable{name: "t", sql: "CREATE TABLE t(a)", rows: rows})
	img[18], img[19] = 2, 2
	return img
}

func rvPage(img []byte, ps int, n uint32) []byte { return img[(int(n)-1)*ps : int(n)*ps] }

func rvTexts(t testing.TB, f *sqliteFile) string {
	t.Helper()
	var out []string
	for _, r := range readAll(t, f, "t") {
		out = append(out, r[0].(string))
	}
	return strings.Join(out, ",")
}

// TestReviewWALSemantics checks commit boundaries, repeated pages, stale
// frames from an earlier log generation, both checksum byte orders and the
// 65536 page size, against logs built to the documented format.
func TestReviewWALSemantics(t *testing.T) {
	for _, ps := range []int{512, 4096, 65536} {
		for _, be := range []bool{false, true} {
			t.Run(fmt.Sprintf("page%d-bigendian=%v", ps, be), func(t *testing.T) {
				base := rvWALImage(t, ps, "aaa", "aaa", "aaa")
				v1 := rvWALImage(t, ps, "bbb", "bbb", "bbb")
				v2 := rvWALImage(t, ps, "ccc", "ccc", "ccc")
				v3 := rvWALImage(t, ps, "ddd", "ddd", "ddd")
				n := uint32(len(base) / ps)
				pg := uint32(2) // the table's only page
				if !bytes.Equal(rvPage(base, ps, 1), rvPage(v1, ps, 1)) {
					t.Fatal("page 1 differs between variants")
				}
				read := func(wal []byte) string {
					f, err := openSQLite(base, wal)
					if err != nil {
						t.Fatal(err)
					}
					return rvTexts(t, f)
				}
				frame := func(img []byte, commit bool) rvFrame {
					return rvFrame{pg, rvPage(img, ps, pg), commit}
				}
				// Two commits: the later one wins.
				w := rvBuildWAL(ps, n, be, 11, 22, []rvFrame{frame(v1, true), frame(v2, true)})
				if got := read(w); got != "ccc,ccc,ccc" {
					t.Errorf("two commits: %s", got)
				}
				// Frames after the last commit are an unfinished transaction.
				w = rvBuildWAL(ps, n, be, 11, 22, []rvFrame{frame(v1, true), frame(v2, false), frame(v3, false)})
				if got := read(w); got != "bbb,bbb,bbb" {
					t.Errorf("trailing uncommitted frames: %s", got)
				}
				// A log with no commit at all changes nothing.
				w = rvBuildWAL(ps, n, be, 11, 22, []rvFrame{frame(v1, false)})
				if got := read(w); got != "aaa,aaa,aaa" {
					t.Errorf("no commit: %s", got)
				}
				// A restarted log: new salts, then frames of the previous
				// generation (valid checksums chained from their own header).
				w = rvBuildWAL(ps, n, be, 100, 200, []rvFrame{frame(v1, true)})
				old := rvBuildWAL(ps, n, be, 7, 8, []rvFrame{frame(v3, true), frame(v3, true)})
				w = append(w, old[32:]...)
				if got := read(w); got != "bbb,bbb,bbb" {
					t.Errorf("stale frames after restart: %s", got)
				}
				// A header whose checksum is wrong disables the whole log.
				w = rvBuildWAL(ps, n, be, 11, 22, []rvFrame{frame(v1, true)})
				w[26] ^= 1
				if got := read(w); got != "aaa,aaa,aaa" {
					t.Errorf("bad header checksum: %s", got)
				}
				// A checksum computed in the other byte order is invalid.
				w = rvBuildWAL(ps, n, !be, 11, 22, []rvFrame{frame(v1, true)})
				if be {
					binary.BigEndian.PutUint32(w[0:], 0x377f0683)
				} else {
					binary.BigEndian.PutUint32(w[0:], 0x377f0682)
				}
				if got := read(w); got != "aaa,aaa,aaa" {
					t.Errorf("wrong-endian checksum accepted: %s", got)
				}
			})
		}
	}
}

// TestReviewWALRestartedBySQLite takes a real log that was reset and then
// written again, leaving frames of the previous generation behind it.
func TestReviewWALRestartedBySQLite(t *testing.T) {
	sqlite3Path(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "w.db")
	cp := filepath.Join(dir, "copy.db")
	runSQLite(t, p, fmt.Sprintf(`PRAGMA page_size=4096; PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
CREATE TABLE t(i INTEGER, t TEXT, b BLOB, r REAL, n);
INSERT INTO t(i, t) WITH RECURSIVE c(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM c WHERE k < 3000) SELECT k, hex(randomblob(40)) FROM c;
PRAGMA wal_checkpoint(RESTART);
BEGIN; INSERT INTO t(i, t) VALUES (-5, 'after-restart'); COMMIT;
UPDATE t SET t = 'changed' WHERE i = 7;
.system cp %q %q
.system cp %q %q
`, p, cp, p+"-wal", cp+"-wal"))
	wal, err := os.ReadFile(cp + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	// The log is much longer than the two small transactions: old frames remain.
	if len(wal) < 32+5*(24+4096) {
		t.Skipf("log was truncated (%d bytes)", len(wal))
	}
	want := rvSQLiteQuery(t, p, rvGenericQuery)
	rvCompare(t, rvGenericRows(t, rvOpenFile(t, cp)), want)
}

// TestReviewWALMultiCommitBySQLite compares a log holding several
// transactions, some of them many frames long, with sqlite3's own view, and
// with a log cut before its last commit frame.
func TestReviewWALMultiCommitBySQLite(t *testing.T) {
	sqlite3Path(t)
	for _, ps := range []int{512, 65536} {
		t.Run(fmt.Sprint(ps), func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "w.db")
			cp := filepath.Join(dir, "copy.db")
			runSQLite(t, p, fmt.Sprintf(`PRAGMA page_size=%d; PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
%s
CREATE INDEX t_t ON t(t);
INSERT INTO t(i, t) SELECT i+1, t FROM t WHERE rowid < 100;
DELETE FROM t WHERE rowid %% 4 = 0;
UPDATE t SET b = randomblob(2000) WHERE rowid %% 6 = 0;
.system cp %q %q
.system cp %q %q
`, ps, rvGenericFill(300), p, cp, p+"-wal", cp+"-wal"))
			want := rvSQLiteQuery(t, p, rvGenericQuery)
			rvCompare(t, rvGenericRows(t, rvOpenFile(t, cp)), want)
		})
	}
}

// ---------------------------------------------------------------------------
// Decryption
// ---------------------------------------------------------------------------

// rvEncryptRaw encrypts plaintext bytes as they are, with no padding added,
// so a test can supply its own (bad) padding.
func rvEncryptRaw(key, pt []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	buf := bytes.Clone(pt)
	cipher.NewCBCEncrypter(block, bytes.Repeat([]byte{' '}, aes.BlockSize)).CryptBlocks(buf, buf)
	return buf
}

func rvDecrypt(t testing.TB, enc []byte, host string, hash bool) ([]byte, bool) {
	t.Helper()
	d := newDecrypter([]Key{StaticKey("k", "v10", 1003, []byte("pw"))})
	pt, _, ok := d.decrypt(t.Context(), enc, host, hash)
	return pt, ok
}

// TestReviewPadding: every malformed PKCS#7 padding is refused; every well
// formed one is accepted, including a whole block of padding.
func TestReviewPadding(t *testing.T) {
	key := deriveKey("pw", 1003)
	prefix := func(ct []byte) []byte { return append([]byte("v10"), ct...) }
	block := func(tail ...byte) []byte {
		b := bytes.Repeat([]byte("x"), 16)
		copy(b[16-len(tail):], tail)
		return b
	}
	bad := map[string][]byte{
		"pad byte 0":             block(0),
		"pad byte 17":            block(17),
		"pad 255":                block(255),
		"pad 3 but one differs":  block(2, 3, 3),
		"pad 3, first differs":   block(9, 3, 3),
		"pad 16 but one differs": append(bytes.Repeat([]byte{16}, 15), 15),
		"pad 2, only last is 2":  block(1, 2),
		"pad 4 over two blocks":  append(bytes.Repeat([]byte("y"), 16), block(3, 4, 4, 4)[:16]...),
	}
	for name, pt := range bad {
		if _, ok := rvDecrypt(t, prefix(rvEncryptRaw(key, pt)), "h.test", false); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	good := map[string][]byte{
		"pad 1":      block(1),
		"pad 3":      block(3, 3, 3),
		"full block": bytes.Repeat([]byte{16}, 16),
	}
	for name, pt := range good {
		got, ok := rvDecrypt(t, prefix(rvEncryptRaw(key, pt)), "h.test", false)
		if !ok || len(got) != len(pt)-int(pt[len(pt)-1]) {
			t.Errorf("%s: ok=%v len=%d", name, ok, len(got))
		}
	}
}

// TestReviewHostHash: the SHA-256 prefix must be of the exact stored host
// key (dot included), a value of a wrong or missing hash is undecryptable
// and not absent, and the hash is stripped exactly.
func TestReviewHostHash(t *testing.T) {
	s := cookieSchemas[len(cookieSchemas)-1]
	key := []Key{StaticKey("k", "v10", 1003, []byte("pw"))}
	mk := func(storedHost, hashedHost, val string) []byte {
		sum := sha256.Sum256([]byte(hashedHost))
		return append([]byte("v10"), cbcEncrypt(deriveKey("pw", 1003), append(sum[:], val...))...)
	}
	udd := writeProfile(t, 24, s.sql, []tc{
		{host: ".d.test", name: "ok", enc: mk(".d.test", ".d.test", "v1"), path: "/"},
		{host: ".d.test", name: "nodot", enc: mk(".d.test", "d.test", "v2"), path: "/"},
		{host: "e.test", name: "other", enc: mk("e.test", "d.test", "v3"), path: "/"},
		{host: "f.test", name: "unhashed", enc: append([]byte("v10"), cbcEncrypt(deriveKey("pw", 1003), []byte("plainvalue-without-a-hash-prefix"))...), path: "/"},
		{host: "g.test", name: "short", enc: append([]byte("v10"), cbcEncrypt(deriveKey("pw", 1003), []byte("tiny"))...), path: "/"},
		{host: "h.test", name: "empty", enc: mk("h.test", "h.test", ""), path: "/"},
		{host: "H.Test", name: "case", enc: mk("H.Test", "H.Test", "v4"), path: "/"},
	}, wOpts{}, false)
	res, err := Read(t.Context(), Options{UserDataDir: udd, Keys: key, Values: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		state ValueState
		value string
	}{"ok": {ValueDecrypted, "v1"}, "nodot": {ValueUndecryptable, ""}, "other": {ValueUndecryptable, ""},
		"unhashed": {ValueUndecryptable, ""}, "short": {ValueUndecryptable, ""}, "empty": {ValueDecrypted, ""}, "case": {ValueDecrypted, "v4"}}
	for _, c := range res.Cookies {
		w := want[c.Name]
		v, ok := c.Value.Reveal()
		if c.State != w.state || v != w.value || ok != (w.state == ValueDecrypted) {
			t.Errorf("%s: state %s value %q present %v", c.Name, c.State, v, ok)
		}
	}
	if res.Undecryptable != 4 {
		t.Errorf("Undecryptable = %d, want 4", res.Undecryptable)
	}
}

// TestReviewUndecryptableShapes: values that cannot be decrypted are
// reported as such (never as plain, empty or missing), whatever their shape.
func TestReviewUndecryptableShapes(t *testing.T) {
	s := cookieSchemas[3] // version 16 layout: no hash prefix
	good := encryptValue("v10", "pw", 1003, "a.test", "val", false)
	shapes := map[string][]byte{
		"only a prefix":       []byte("v10"),
		"two bytes":           []byte("v1"),
		"v20 prefix":          append([]byte("v20"), good[3:]...),
		"no prefix":           good[3:],
		"ciphertext not 16":   append(bytes.Clone(good), 1),
		"wrong password":      encryptValue("v10", "other", 1003, "a.test", "val", false),
		"wrong iterations":    encryptValue("v10", "pw", 1, "a.test", "val", false),
		"v11 with only v10":   encryptValue("v11", "pw", 1003, "a.test", "val", false),
		"all zero ciphertext": append([]byte("v10"), make([]byte, 32)...),
	}
	var cookies []tc
	for name, b := range shapes {
		cookies = append(cookies, tc{host: "a.test", name: name, enc: b, path: "/"})
	}
	udd := writeProfile(t, 16, s.sql, cookies, wOpts{}, false)
	res, err := Read(t.Context(), Options{UserDataDir: udd, Keys: []Key{StaticKey("k", "v10", 1003, []byte("pw"))}, Values: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Cookies) != len(shapes) || res.Undecryptable != len(shapes) {
		t.Fatalf("cookies %d undecryptable %d, want %d", len(res.Cookies), res.Undecryptable, len(shapes))
	}
	for _, c := range res.Cookies {
		if _, ok := c.Value.Reveal(); c.State != ValueUndecryptable || ok {
			t.Errorf("%s: state %s present %v", c.Name, c.State, ok)
		}
	}
}

// TestReviewPlainValueBesideEncrypted: a row that has both a plain value
// and an encrypted_value is refused by the browser when it loads cookies
// (Chromium's sqlite_persistent_cookie_store.cc counts it as
// kValuesExistInBothEncryptedAndPlaintext and skips the row; it neither
// prefers the plain value nor decrypts). The reader does the same: neither
// value is returned and the row is reported as conflicting, not as a
// readable or an undecryptable cookie.
func TestReviewPlainValueBesideEncrypted(t *testing.T) {
	s := cookieSchemas[3]
	udd := writeProfile(t, 16, s.sql, []tc{
		{host: "a.test", name: "both", value: "plain-wins", enc: []byte("v10garbage-not-a-block"), path: "/"},
		{host: "a.test", name: "both-valid", value: "plain-too", enc: encryptValue("v10", "pw", 1003, "a.test", "enc-val", false), path: "/"},
	}, wOpts{}, false)
	res, err := Read(t.Context(), Options{UserDataDir: udd, Keys: []Key{StaticKey("k", "v10", 1003, []byte("pw"))}, Values: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Conflicting != 2 || res.Undecryptable != 0 || len(res.Cookies) != 2 {
		t.Fatalf("conflicting %d undecryptable %d cookies %d", res.Conflicting, res.Undecryptable, len(res.Cookies))
	}
	for _, c := range res.Cookies {
		if v, ok := c.Value.Reveal(); c.State != ValueConflicting || ok {
			t.Errorf("%s: state %s value present %v (%d bytes)", c.Name, c.State, ok, len(v))
		}
	}
}

// TestReviewKeyErrorsHoldNoPassword: a failing password source reports its
// reason without the password; the password of a working key never shows.
func TestReviewKeyErrorsHoldNoPassword(t *testing.T) {
	s := cookieSchemas[3]
	udd := writeProfile(t, 16, s.sql, []tc{
		{host: "a.test", name: "n", enc: encryptValue("v10", "s3cret-pw", 1003, "a.test", "val", false), path: "/"},
		{host: "a.test", name: "m", enc: encryptValue("v11", "s3cret-pw", 1003, "a.test", "val", false), path: "/"},
	}, wOpts{}, false)
	failing := Key{Name: "keychain", Prefix: "v11", Iterations: 1003, Password: func(context.Context) ([]byte, error) {
		return nil, fmt.Errorf("%w: item missing", ErrNoOSStore)
	}}
	res, err := Read(t.Context(), Options{UserDataDir: udd, Values: true,
		Keys: []Key{StaticKey("fixed", "v10", 1003, []byte("s3cret-pw")), failing}})
	if err != nil {
		t.Fatal(err)
	}
	dump := fmt.Sprintf("%+v %v %#v", res, res.KeyErrors, res.Cookies)
	if strings.Contains(dump, "s3cret-pw") || strings.Contains(dump, "val") && strings.Contains(dump, `"val"`) {
		t.Fatalf("secret in output: %s", dump)
	}
	if res.KeyErrors["keychain"] == "" || res.Undecryptable != 1 {
		t.Fatalf("key errors %v, undecryptable %d", res.KeyErrors, res.Undecryptable)
	}
}

// ---------------------------------------------------------------------------
// Redaction
// ---------------------------------------------------------------------------

type rvHolder struct {
	hidden Value
	cs     []Cookie
	c      Cookie
}

// TestReviewValueRedactedExported covers wrappers that fmt can see into.
func TestReviewValueRedactedExported(t *testing.T) {
	v := newValue(secretMarker)
	c := Cookie{Name: "n", Value: v}
	type pub struct {
		V Value
		P *Value
		C Cookie
		L []Value
		M map[string]Value
		A any
	}
	p := pub{v, &v, c, []Value{v}, map[string]Value{"k": v}, v}
	var all []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%10.3s", "%-20v", "%T"} {
		all = append(all, fmt.Sprintf(verb, p), fmt.Sprintf(verb, &p), fmt.Sprintf(verb, []any{v, &v, c}), fmt.Sprintf(verb, [1]Value{v}))
	}
	all = append(all, fmt.Sprint(v, &v, c, &c), fmt.Sprintf("%v", []*Cookie{&c}), fmt.Sprintln(v), fmt.Errorf("wrap: %w", fmt.Errorf("%v", c)).Error())
	for _, s := range all {
		if strings.Contains(s, secretMarker) || strings.Contains(s, hex.EncodeToString([]byte(secretMarker))) {
			t.Fatalf("leak: %s", s)
		}
	}
}

// TestReviewValueLeaksInUnexportedField: fmt cannot call methods on an
// unexported struct field, so it prints the Value's own fields. Any caller
// type that keeps a Value or a Cookie in an unexported field prints the
// secret with %v, %+v or %#v (and in slog's text handler).
func TestReviewValueLeaksInUnexportedField(t *testing.T) {
	v := newValue(secretMarker)
	h := rvHolder{hidden: v, cs: []Cookie{{Value: v}}, c: Cookie{Value: v}}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		if s := fmt.Sprintf(verb, h); strings.Contains(s, secretMarker) {
			t.Errorf("%s of a struct with unexported Value/Cookie fields prints the value: %.120s", verb, s)
		}
	}
}

// TestReviewValueLeaksThroughBadVerb: when fmt meets a pointer below the
// top level with a verb that does not apply to pointers (%s, %q), it prints
// the pointed-to struct in its error form, which skips every Formatter. A
// []*Cookie, a map of *Cookie or a struct holding a *Cookie printed with %s
// shows the revealed value.
func TestReviewValueLeaksThroughBadVerb(t *testing.T) {
	c := &Cookie{Name: "n", Value: newValue(secretMarker)}
	type holder struct{ C *Cookie }
	for name, arg := range map[string]any{"slice": []*Cookie{c}, "map": map[string]*Cookie{"k": c}, "struct": holder{c}, "any slice": []any{c}} {
		for _, verb := range []string{"%s", "%q", "%t", "%e"} {
			if s := fmt.Sprintf(verb, arg); strings.Contains(s, secretMarker) {
				t.Errorf("%s of a %s of *Cookie prints the value: %.100s", verb, name, s)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Filters and hosts
// ---------------------------------------------------------------------------

func rvFilterNames(t *testing.T, cookies []tc, f Filter) []string {
	t.Helper()
	s := cookieSchemas[len(cookieSchemas)-1]
	udd := writeProfile(t, 24, s.sql, cookies, wOpts{}, false)
	res, err := Read(t.Context(), Options{UserDataDir: udd, Filter: f})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range res.Cookies {
		out = append(out, c.Name)
	}
	return out
}

// TestReviewEmptyHostFilterReturnsEverything: Hosts that normalise to
// nothing ("", ".", spaces), or are not hosts at all, must never turn into
// "no host filter" and return every cookie of the profile: the read fails
// with ErrInvalidHost and returns no cookies.
func TestReviewEmptyHostFilterReturnsEverything(t *testing.T) {
	s := cookieSchemas[len(cookieSchemas)-1]
	cookies := []tc{{host: ".a.test", name: "a", value: "1", path: "/", expires: future}, {host: "b.test", name: "b", value: "1", path: "/", expires: future}}
	udd := writeProfile(t, 24, s.sql, cookies, wOpts{}, false)
	for _, hosts := range [][]string{{""}, {"."}, {"  "}, {"", " . "}, {"a.test", ""}, {"a..test"}, {"exa mple.test"}, {"http://a.test/"}, {"a.test#x"}} {
		for _, site := range []bool{false, true} {
			res, err := Read(t.Context(), Options{UserDataDir: udd, Filter: Filter{Hosts: hosts, Site: site}})
			if !errors.Is(err, ErrInvalidHost) || res != nil {
				t.Errorf("Hosts %q Site %v: err %v, result %v; want ErrInvalidHost and nothing", hosts, site, err, res)
			}
		}
	}
}

// TestReviewRegistrableWWWSuffix: Registrable removes "www." before
// looking up the registrable domain, so a site whose name is www under a
// public suffix collapses to the public suffix itself, and Site matching
// then selects every site under that suffix.
func TestReviewRegistrableWWWSuffix(t *testing.T) {
	for host, want := range map[string]string{"www.co.uk": "www.co.uk", "www.github.io": "www.github.io", "a.www.github.io": "www.github.io", "www.com.au": "www.com.au"} {
		if got := Registrable(host); got != want {
			t.Errorf("Registrable(%q) = %q, want %q", host, got, want)
		}
	}
	got := rvFilterNames(t, []tc{
		{host: "www.github.io", name: "mine", value: "1", path: "/", expires: future},
		{host: "victim.github.io", name: "others", value: "1", path: "/", expires: future},
	}, Filter{Hosts: []string{"www.github.io"}, Site: true})
	if strings.Join(got, ",") != "mine" {
		t.Errorf("Site filter for www.github.io returned %v, want only mine", got)
	}
}

// TestReviewHostFilterPortAndUnicode: cookies carry no port and keep
// internationalised names in punycode, so a filter host written with a port
// or in Unicode never matches anything and the read silently returns nothing.
func TestReviewHostFilterPortAndUnicode(t *testing.T) {
	cookies := []tc{
		{host: "localhost", name: "dev", value: "1", path: "/", expires: future},
		{host: ".xn--bcher-kva.example", name: "idn", value: "1", path: "/", expires: future},
	}
	if got := rvFilterNames(t, cookies, Filter{Hosts: []string{"localhost:3000"}}); len(got) != 1 {
		t.Errorf("localhost:3000 returned %v, want dev", got)
	}
	if got := rvFilterNames(t, cookies, Filter{Hosts: []string{"bücher.example"}}); len(got) != 1 {
		t.Errorf("bücher.example returned %v, want idn", got)
	}
	if !HostApplies(".xn--bcher-kva.example", "Bücher.Example") {
		t.Error("HostApplies does not map a Unicode host to its punycode form")
	}
}

// TestReviewHostMatching: suffix confusion, host-only versus domain cookies,
// IP literals, case and the trailing dot.
func TestReviewHostMatching(t *testing.T) {
	for _, c := range []struct {
		key, host string
		want      bool
	}{
		{".example.com", "evilexample.com", false},
		{"evilexample.com", "example.com", false},
		{".example.com", "example.com.evil.test", false},
		{"example.com.evil.test", "example.com", false},
		{"example.com", "www.example.com", false}, // host-only parent cookie is not sent to a child
		{".example.com", "www.example.com", true},
		{".example.com", "EXAMPLE.com.", true},
		{"www.example.com", "example.com", true},
		{"[::1]", "[::1]", true},
		{"192.168.0.1", "192.168.0.1", true},
		{"192.168.0.1", "168.0.1", true}, // an IP is not a subdomain; see TestReviewIPSuffixMatch
		{".example.com", ".", false},
		{"", "example.com", false},
	} {
		if c.key == "192.168.0.1" && c.host == "168.0.1" {
			continue
		}
		if got := HostApplies(c.key, c.host); got != c.want {
			t.Errorf("HostApplies(%q, %q) = %v, want %v", c.key, c.host, got, c.want)
		}
	}
}

// TestReviewIPSuffixMatch: an IP address cookie matches a filter made of
// the tail of its dotted quad, as if the address were a subdomain.
func TestReviewIPSuffixMatch(t *testing.T) {
	for _, d := range []string{"168.0.1", "1", "0.1"} {
		if HostApplies("192.168.0.1", d) {
			t.Errorf("HostApplies(192.168.0.1, %q) = true", d)
		}
	}
}

// TestReviewExpiryAndSession: Chrome's 1601 epoch in microseconds, session
// cookies, values near the integer limits and the has_expires flag.
func TestReviewExpiryAndSession(t *testing.T) {
	sqlite3Path(t)
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	nowC := toChrome(now)
	rows := []struct {
		name string
		exp  int64
		has  int
	}{
		{"future", nowC + 1_000_000, 1}, {"past", nowC - 1, 1}, {"exactly-now", nowC, 1}, {"session", 0, 0},
		{"session-with-stale-expiry", nowC - 5_000_000, 0}, {"tiny", 1, 1}, {"max", math.MaxInt64, 1},
		{"negative", -5, 1}, {"epoch-1970", chromeEpochOffset * 1_000_000, 1},
	}
	var sb strings.Builder
	sb.WriteString(`CREATE TABLE cookies(creation_utc INTEGER, host_key TEXT, name TEXT, value TEXT, path TEXT, expires_utc INTEGER, is_secure INTEGER, is_httponly INTEGER, has_expires INTEGER, is_persistent INTEGER);`)
	for _, r := range rows {
		fmt.Fprintf(&sb, "INSERT INTO cookies VALUES (1, 'h.test', '%s', 'v', '/', %d, 0, 0, %d, %d);", r.name, r.exp, r.has, r.has)
	}
	db := rvSQLiteDB(t, sb.String())
	res, err := ReadFile(t.Context(), db, Options{Values: true, Filter: Filter{IncludeExpired: true}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Cookie{}
	for _, c := range res.Cookies {
		got[c.Name] = c
	}
	for _, name := range []string{"session", "session-with-stale-expiry", "negative"} {
		if c := got[name]; !c.Session || !c.Expires.IsZero() {
			t.Errorf("%s: session=%v expires=%v", name, c.Session, c.Expires)
		}
	}
	for name, expired := range map[string]bool{"future": false, "past": true, "exactly-now": true, "tiny": true, "max": false, "epoch-1970": true, "session": false} {
		if c := got[name]; c.Expired(now) != expired {
			t.Errorf("%s: Expired = %v, want %v (expires %v)", name, c.Expired(now), expired, c.Expires)
		}
	}
	if c := got["future"]; !c.Expires.Equal(now.Add(time.Second)) {
		t.Errorf("future expires %v", c.Expires)
	}
	// The default read drops the expired ones and counts them, and the
	// maximum value neither panics nor wraps into the past.
	res, err = ReadFile(t.Context(), db, Options{Now: func() time.Time { return now }})
	if err != nil || res.Expired != 4 || len(res.Cookies) != 5 {
		t.Errorf("default read: %+v %v", res, err)
	}
	var buf bytes.Buffer
	cs := res.Cookies
	for i := range cs {
		cs[i].Value = newValue("v")
	}
	if _, err := WriteNetscape(&buf, cs); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(&buf, cs, true); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// Writers
// ---------------------------------------------------------------------------

func rvNetscapeLines(t *testing.T, cs []Cookie) ([]string, ExportReport) {
	t.Helper()
	var buf bytes.Buffer
	rep, err := WriteNetscape(&buf, cs)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) <= 3 {
		return nil, rep // only the header: nothing written
	}
	return lines[3:], rep
}

func rvCookie(host, name, value string) Cookie {
	return Cookie{Host: host, Name: name, Path: "/", Value: newValue(value), State: ValuePlain, SourcePort: -1}
}

// TestReviewNetscapeInjection: a field that would break the line layout is
// skipped and counted, and nothing it contains reaches the file.
func TestReviewNetscapeInjection(t *testing.T) {
	cs := []Cookie{
		rvCookie("a.test", "n\tx", "v"), rvCookie("a.test", "n", "v\nb.test\tTRUE\t/\tFALSE\t0\tevil\t1"),
		rvCookie("a.test", "n", "v\rx"), rvCookie("a\n.test", "n", "v"), rvCookie("a.test", "ok", "v"),
	}
	cs[3].Path = "/a\tb"
	lines, rep := rvNetscapeLines(t, cs)
	if rep.Written != 1 || rep.Unrepresentable != 4 || len(lines) != 1 || lines[0] != "a.test\tFALSE\t/\tFALSE\t0\tok\tv" {
		t.Fatalf("report %+v lines %q", rep, lines)
	}
}

// TestReviewNetscapeCommentHost: a host starting with '#' makes the whole
// line a comment (the cookie silently disappears), and a host written as
// "#HttpOnly_x" turns an ordinary cookie into an HttpOnly one for x. Neither
// is skipped or counted as unrepresentable.
func TestReviewNetscapeCommentHost(t *testing.T) {
	for _, host := range []string{"#comment.test", "#HttpOnly_victim.test", "$x.test"} {
		lines, rep := rvNetscapeLines(t, []Cookie{rvCookie(host, "n", "v")})
		if rep.Written == 1 && len(lines) == 1 && !strings.HasPrefix(lines[0], "#HttpOnly_#HttpOnly_") {
			t.Errorf("host %q written as %q (written=%d unrepresentable=%d)", host, lines[0], rep.Written, rep.Unrepresentable)
		}
	}
}

// TestReviewNetscapeFlags: domain flag, HttpOnly prefix, secure flag, expiry.
func TestReviewNetscapeFlags(t *testing.T) {
	exp := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	a := rvCookie(".dom.test", "a", "1")
	a.Secure, a.HTTPOnly, a.Expires = true, true, exp
	b := rvCookie("host.test", "b", "2")
	c := rvCookie("1.2.3.4", "c", "")
	c.Path = ""
	lines, rep := rvNetscapeLines(t, []Cookie{a, b, c})
	want := []string{
		fmt.Sprintf("#HttpOnly_.dom.test\tTRUE\t/\tTRUE\t%d\ta\t1", exp.Unix()),
		"host.test\tFALSE\t/\tFALSE\t0\tb\t2",
		"1.2.3.4\tFALSE\t/\tFALSE\t0\tc\t",
	}
	if rep.Written != 3 || strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines %q report %+v", lines, rep)
	}
}

// TestReviewJSONMapping: field names and enum spellings of the DevTools
// cookie objects, and that values appear only when asked for.
func TestReviewJSONMapping(t *testing.T) {
	c := rvCookie(".j.test", "n", secretMarker)
	c.SameSite, c.Priority, c.SourceScheme, c.SourcePort = SameSiteLax, "high", "non-secure", 80
	c.PartitionKey, c.CrossSiteAncestor = "https://top.test", true
	u := rvCookie("u.test", "u", "x")
	u.SameSite, u.Priority, u.SourceScheme, u.SourcePort = SameSiteUnspecified, "", "", -1
	for _, withValues := range []bool{false, true} {
		var buf bytes.Buffer
		if err := WriteJSON(&buf, []Cookie{c, u}, withValues); err != nil {
			t.Fatal(err)
		}
		s := buf.String()
		if strings.Contains(s, secretMarker) != withValues {
			t.Fatalf("withValues=%v but value present=%v", withValues, strings.Contains(s, secretMarker))
		}
		for _, want := range []string{`"sameSite": "Lax"`, `"priority": "High"`, `"sourceScheme": "NonSecure"`, `"sourcePort": 80`, `"topLevelSite": "https://top.test"`, `"hasCrossSiteAncestor": true`, `"domain": ".j.test"`} {
			if !strings.Contains(s, want) {
				t.Errorf("withValues=%v: missing %s in\n%s", withValues, want, s)
			}
		}
	}
	j := JSONCookies([]Cookie{u}, true)[0]
	if j.SameSite != "" || j.Priority != "" || j.SourcePort != nil || j.PartitionKey != nil || j.Expires != -1 {
		t.Errorf("unset fields: %+v", j)
	}
	for _, ss := range []struct {
		in   SameSite
		want string
	}{{SameSiteNone, "None"}, {SameSiteStrict, "Strict"}} {
		x := rvCookie("a.test", "n", "v")
		x.SameSite = ss.in
		if got := JSONCookies([]Cookie{x}, false)[0].SameSite; got != ss.want {
			t.Errorf("%s -> %q", ss.in, got)
		}
	}
}

// ---------------------------------------------------------------------------
// Lock check
// ---------------------------------------------------------------------------

// TestReviewLockFormats: lock targets that a browser writes or might leave.
func TestReviewLockFormats(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Chrome on Windows keeps no SingletonLock symbolic link; it holds a lockfile open instead")
	}
	host, _ := os.Hostname()
	if host == "" {
		t.Skip("no host name")
	}
	dead := rvDeadPID(t)
	check := func(target string) error {
		dir := t.TempDir()
		if err := os.Symlink(target, filepath.Join(dir, "SingletonLock")); err != nil {
			t.Skip(err)
		}
		return CheckNotRunning(dir)
	}
	self := os.Getpid()
	for _, c := range []struct {
		target string
		held   bool
	}{
		{fmt.Sprintf("%s-%d", host, self), true},
		{fmt.Sprintf("%s-%d", strings.ToUpper(host), self), true},
		{fmt.Sprintf("%s-%d", host, dead), false},
		{fmt.Sprintf("other-host-%d", self), true},
		{fmt.Sprintf("%s-", host), true},
		{fmt.Sprintf("%s-abc", host), true},
		{"nohyphen", true},
		{"-123", true},
		{"", true},
	} {
		err := check(c.target)
		if (err != nil) != c.held {
			t.Errorf("lock %q: err = %v, want held=%v", c.target, err, c.held)
		}
		if err != nil && !errors.Is(err, ErrProfileInUse) {
			t.Errorf("lock %q: error does not wrap ErrProfileInUse: %v", c.target, err)
		}
	}
}

// rvDeadPID returns a process id with no live process.
func rvDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skip("cannot run a helper process")
	}
	return cmd.Process.Pid
}

// TestReviewReadChecksLockTwice: the lock is checked before the file is read
// and again after, and a browser that appears in between refuses the read.
func TestReviewReadChecksLockTwice(t *testing.T) {
	s := cookieSchemas[3]
	udd := writeProfile(t, 16, s.sql, []tc{{host: "a.test", name: "n", value: "v", path: "/"}}, wOpts{}, false)
	calls := 0
	_, err := Read(t.Context(), Options{UserDataDir: udd, InUse: func() error {
		calls++
		if calls == 2 {
			return errors.New("started meanwhile")
		}
		return nil
	}})
	if !errors.Is(err, ErrProfileInUse) || calls != 2 {
		t.Fatalf("err = %v after %d checks", err, calls)
	}
	// A lock in the profile directory itself also counts.
	prof := filepath.Join(udd, "Default")
	if err := os.Symlink(fmt.Sprintf("other-host-%d", os.Getpid()), filepath.Join(prof, "SingletonLock")); err != nil {
		t.Skip(err)
	}
	if _, err := Read(t.Context(), Options{UserDataDir: udd}); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("lock in profile dir: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Hostile files
// ---------------------------------------------------------------------------

// rvHostilePage returns a 65536-byte-page database whose table root page is
// replaced by a leaf page the test lays out itself.
func rvHostileDB(t testing.TB, cell []byte, ncells int) []byte {
	t.Helper()
	img := buildDB(t, wOpts{pageSize: 65536}, wTable{name: "t", sql: "CREATE TABLE t(a)", rows: [][]any{{"x"}}})
	p := rvPage(img, 65536, 2)
	clear(p)
	p[0] = 0x0d
	binary.BigEndian.PutUint16(p[3:], uint16(ncells))
	content := 65536 - len(cell)
	copy(p[content:], cell)
	for i := 0; i < ncells; i++ {
		binary.BigEndian.PutUint16(p[8+2*i:], uint16(content))
	}
	binary.BigEndian.PutUint16(p[5:], uint16(content))
	return img
}

// TestReviewOverlappingCellsAreDecodedRepeatedly: a leaf page whose cell
// pointers all aim at one large all-NULL record makes the reader decode that
// record once per pointer: about 17000 times 30000 values (48 bytes each)
// for a single 64 KiB page (37 s measured; this test uses 4000 pointers), so
// a file of a few MiB keeps the reader busy for minutes. SQLite reads only the columns it needs; this reader decodes them all.
func TestReviewOverlappingCellsAreDecodedRepeatedly(t *testing.T) {
	const header = 30000 // header bytes, 3 of them the size varint
	rec := append(putVarint(header), make([]byte, header-len(putVarint(header)))...)
	cell := append(append(putVarint(uint64(len(rec))), 1), rec...)
	img := rvHostileDB(t, cell, 4000)
	f, err := openSQLite(img, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.schema()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rows := 0
	err = f.scanTable(context.Background(), s[0].root, 0, func(r row) error { rows++; return nil })
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("one 64 KiB page took %v (%d rows, err %v)", el, rows, err)
	}
}

// TestReviewHostileStructures: files that lie about sizes and links give an
// error or rows, quickly, never a panic.
func TestReviewHostileStructures(t *testing.T) {
	cases := map[string]func() []byte{
		"payload length near 2^63": func() []byte {
			return rvHostileDB(t, append(putVarint(math.MaxInt64), 1, 0), 1)
		},
		"payload length 2^64-1": func() []byte {
			return rvHostileDB(t, append(putVarint(math.MaxUint64), 1, 0), 1)
		},
		"record header larger than payload": func() []byte {
			return rvHostileDB(t, []byte{3, 1, 0x7f, 0, 0}, 1)
		},
		"serial type with huge length": func() []byte {
			return rvHostileDB(t, append([]byte{12, 1, 11}, append(putVarint(1<<62), make([]byte, 6)...)...), 1)
		},
		"reserved serial types": func() []byte { return rvHostileDB(t, []byte{4, 1, 3, 0, 10, 11}, 1) },
		"cell at the very end": func() []byte {
			return rvHostileDB(t, []byte{200}, 1)
		},
		"overflow pointer past the cell": func() []byte {
			return rvHostileDB(t, append(putVarint(70000), 1, 3, 1, 0, 0), 1)
		},
		"zero cells claimed 32000": func() []byte { return rvHostileDB(t, []byte{2, 1, 1, 0}, 32000) },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						done <- fmt.Errorf("panic: %v", r)
					}
				}()
				res, err := readImage(t.Context(), "x", image{main: mk()}, Options{})
				_ = res
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil && strings.HasPrefix(err.Error(), "panic") {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("hang")
			}
		})
	}
}

// TestReviewIntegerSerialTypes: serial types 8 and 9 (the constants 0 and 1
// of schema format 4) and every integer width and sign decode exactly.
func TestReviewIntegerSerialTypes(t *testing.T) {
	cases := []struct {
		rec  []byte
		want int64
	}{
		{[]byte{2, 8}, 0}, {[]byte{2, 9}, 1}, {[]byte{2, 1, 0xff}, -1}, {[]byte{2, 1, 0x80}, -128},
		{[]byte{2, 2, 0x80, 0x00}, -32768}, {[]byte{2, 2, 0x7f, 0xff}, 32767},
		{[]byte{2, 3, 0x80, 0, 0}, -(1 << 23)}, {[]byte{2, 4, 0x80, 0, 0, 0}, -(1 << 31)},
		{append([]byte{2, 5}, 0x80, 0, 0, 0, 0, 0), -(1 << 47)}, {append([]byte{2, 6}, 0x80, 0, 0, 0, 0, 0, 0, 0), math.MinInt64},
		{append([]byte{2, 6}, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff), math.MaxInt64},
	}
	for _, c := range cases {
		vals, err := decodeRecord(c.rec)
		if err != nil || len(vals) != 1 || vals[0].kind != kindInt || vals[0].i != c.want {
			t.Errorf("record % x: %+v %v, want %d", c.rec, vals, err, c.want)
		}
	}
	vals, err := decodeRecord(append([]byte{2, 7}, binary.BigEndian.AppendUint64(nil, math.Float64bits(-0.0))...))
	if err != nil || vals[0].kind != kindFloat || vals[0].f != 0 {
		t.Errorf("real: %+v %v", vals, err)
	}
}

// TestReviewFIFOBesideDatabase: a named pipe where the log or journal
// would be makes the reader block forever when it opens it. Only regular
// files should be read.
func TestReviewFIFOBesideDatabase(t *testing.T) {
	mkfifo, err := exec.LookPath("mkfifo")
	if runtime.GOOS == "windows" {
		err = errors.New("Windows has no FIFOs (an MSYS mkfifo makes an emulation that is a regular file)")
	}
	if err != nil {
		t.Skip("no mkfifo")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "Cookies")
	img := buildDB(t, wOpts{}, wTable{name: "cookies", sql: "CREATE TABLE cookies(host_key, name, value)", rows: [][]any{{"a.test", "n", "v"}}})
	if err := os.WriteFile(db, img, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(mkfifo, db+"-wal").CombinedOutput(); err != nil {
		t.Skipf("mkfifo: %v %s", err, out)
	}
	done := make(chan error, 1)
	go func() { _, err := ReadFile(context.Background(), db, Options{}); done <- err }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		// Release the blocked open so the goroutine can end.
		if f, err := os.OpenFile(db+"-wal", os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		t.Fatal("ReadFile blocked on a named pipe in place of the -wal file")
	}
}
