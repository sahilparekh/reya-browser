package cookiestore

import (
	"context"
	"testing"
)

func fuzzSeeds(f *testing.F) [][]byte {
	// Small seeds keep the fuzzer fast: a short table definition and 512-byte pages.
	s := struct{ sql string }{`CREATE TABLE cookies(creation_utc INTEGER PRIMARY KEY,host_key TEXT,top_frame_site_key TEXT,name TEXT,value TEXT,encrypted_value BLOB,path TEXT,expires_utc INTEGER,samesite INTEGER DEFAULT -1)`}
	var seeds [][]byte
	for _, o := range []wOpts{{pageSize: 512}, {pageSize: 512, enc: encUTF16LE, reserved: 16}, {pageSize: 1024, enc: encUTF16BE}} {
		var rows [][]any
		for i := 0; i < 8; i++ {
			c := tc{host: "h.test", name: "n", value: "v", path: "/", expires: future, topFrame: "https://t.test"}
			if i%3 == 0 {
				c.enc = encryptValue("v10", MockKeychainPassword, 1003, "h.test", "secret", true)
			}
			rows = append(rows, cookieRow(f, s.sql, c, int64(i)))
		}
		rows = append(rows, cookieRow(f, s.sql, tc{host: "big.test", name: "big", value: string(make([]byte, 700)), path: "/"}, 99))
		seeds = append(seeds, (&sqliteWriter{o: o}).build(
			wTable{name: "meta", sql: metaSQL, rows: [][]any{{"version", "24"}}, index: true},
			wTable{name: "cookies", sql: s.sql, rows: rows}))
	}
	return seeds
}

// FuzzOpen feeds arbitrary database images (and logs) to the reader: it
// must return rows or an error, never panic or run away.
func FuzzOpen(f *testing.F) {
	for _, s := range fuzzSeeds(f) {
		f.Add(s, []byte(nil))
	}
	f.Fuzz(func(t *testing.T, img, wal []byte) {
		if len(img) > 1<<16 || len(wal) > 1<<16 {
			return
		}
		r, err := readImage(context.Background(), "fuzz", image{main: img, wal: wal},
			Options{Keys: []Key{StaticKey("k", "v10", 1, []byte("k"))}, Values: true})
		if err == nil && r == nil {
			t.Fatal("nil result without error")
		}
		if f, err := openSQLite(img, wal); err == nil {
			_ = scanEvery(f)
		}
	})
}

// FuzzRecord decodes arbitrary record bytes.
func FuzzRecord(f *testing.F) {
	w := &sqliteWriter{o: wOpts{pageSize: 4096}}
	f.Add(w.encodeRecord([]any{nil, 1, int64(-300), 3.5, "text", []byte{1, 2}, int64(1) << 50}))
	f.Add([]byte{0x02, 0x0a})
	f.Fuzz(func(t *testing.T, b []byte) {
		vals, err := decodeRecord(b)
		if err == nil {
			for _, v := range vals {
				if len(v.b) > len(b) {
					t.Fatal("value longer than record")
				}
			}
		}
	})
}

// FuzzCreateTable parses arbitrary CREATE TABLE text.
func FuzzCreateTable(f *testing.F) {
	for _, s := range cookieSchemas {
		f.Add(s.sql)
	}
	f.Add(`CREATE TABLE "a"([b] INTEGER PRIMARY KEY, 'c' DEFAULT (-1), d /* x */ TEXT DEFAULT 'y''z') WITHOUT ROWID`)
	f.Fuzz(func(t *testing.T, sql string) {
		td, ok := parseCreateTable(sql)
		if ok && td == nil {
			t.Fatal("nil table")
		}
	})
}

// FuzzPatch overwrites bytes of valid databases at arbitrary offsets, which
// reaches the B-tree, overflow and record code far more often than random
// files do.
func FuzzPatch(f *testing.F) {
	seeds := fuzzSeeds(f)
	f.Add(uint8(0), uint32(100), []byte{0x05})
	f.Add(uint8(1), uint32(520), []byte{0xff, 0xff, 0xff, 0xff})
	f.Add(uint8(2), uint32(1030), []byte{0, 0, 0, 3})
	f.Fuzz(func(t *testing.T, which uint8, off uint32, patch []byte) {
		img := append([]byte(nil), seeds[int(which)%len(seeds)]...)
		if len(patch) > 64 {
			patch = patch[:64]
		}
		for i, b := range patch {
			img[(int(off)+i)%len(img)] = b
		}
		_, _ = readImage(context.Background(), "fuzz", image{main: img},
			Options{Keys: []Key{StaticKey("k", "v10", 1, []byte("k"))}, Values: true})
	})
}
