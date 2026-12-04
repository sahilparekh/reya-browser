package cookiestore

import (
	"encoding/binary"
	"fmt"
	"math"
	"testing"
)

// A minimal SQLite file writer for tests: it lays out rowid tables as
// B-trees (leaves, interior pages when needed, overflow chains for large
// payloads) in any page size and text encoding, so tests can build cookie
// databases of every schema without an SQLite engine. Files it writes pass
// sqlite3's PRAGMA integrity_check (see TestWriterIntegrity).

type wTable struct {
	name   string
	sql    string
	rows   [][]any // nil, int, int64, float64, string (text), []byte (blob)
	rowids []int64 // optional; default 1..n
	index  bool    // also add an (empty) index entry to the schema
}

type wOpts struct {
	pageSize int // default 4096
	reserved int
	enc      int // default UTF-8
}

type sqliteWriter struct {
	o     wOpts
	pages [][]byte
}

func putVarint(v uint64) []byte {
	if v <= 0x7f {
		return []byte{byte(v)}
	}
	if v > 0x00ffffffffffffff {
		b := make([]byte, 9)
		b[8] = byte(v)
		v >>= 8
		for i := 7; i >= 0; i-- {
			b[i] = byte(v&0x7f) | 0x80
			v >>= 7
		}
		return b
	}
	var tmp []byte
	for v > 0 {
		tmp = append(tmp, byte(v&0x7f))
		v >>= 7
	}
	out := make([]byte, len(tmp))
	for i := range tmp {
		out[i] = tmp[len(tmp)-1-i]
		if i < len(tmp)-1 {
			out[i] |= 0x80
		}
	}
	return out
}

func (w *sqliteWriter) encodeRecord(vals []any) []byte {
	var types, body []byte
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			types = append(types, putVarint(0)...)
		case int:
			t, b := intSerial(int64(x))
			types = append(types, putVarint(t)...)
			body = append(body, b...)
		case int64:
			t, b := intSerial(x)
			types = append(types, putVarint(t)...)
			body = append(body, b...)
		case bool:
			types = append(types, putVarint(uint64(8+boolInt(x)))...)
		case float64:
			types = append(types, 7)
			body = binary.BigEndian.AppendUint64(body, math.Float64bits(x))
		case string:
			b := encodeText(w.enc(), x)
			types = append(types, putVarint(uint64(13+2*len(b)))...)
			body = append(body, b...)
		case []byte:
			types = append(types, putVarint(uint64(12+2*len(x)))...)
			body = append(body, x...)
		default:
			panic(fmt.Sprintf("unsupported value %T", v))
		}
	}
	hs := len(types) + 1
	for len(putVarint(uint64(hs)))+len(types) != hs {
		hs++
	}
	out := append(putVarint(uint64(hs)), types...)
	return append(out, body...)
}

func (w *sqliteWriter) enc() int {
	if w.o.enc == 0 {
		return encUTF8
	}
	return w.o.enc
}

func intSerial(x int64) (uint64, []byte) {
	switch {
	case x == 0:
		return 8, nil
	case x == 1:
		return 9, nil
	case x >= -128 && x <= 127:
		return 1, []byte{byte(x)}
	case x >= -32768 && x <= 32767:
		return 2, binary.BigEndian.AppendUint16(nil, uint16(x))
	case x >= -(1<<23) && x < 1<<23:
		return 3, []byte{byte(x >> 16), byte(x >> 8), byte(x)}
	case x >= -(1<<31) && x < 1<<31:
		return 4, binary.BigEndian.AppendUint32(nil, uint32(x))
	case x >= -(1<<47) && x < 1<<47:
		b := binary.BigEndian.AppendUint64(nil, uint64(x))
		return 5, b[2:]
	}
	return 6, binary.BigEndian.AppendUint64(nil, uint64(x))
}

func (w *sqliteWriter) usable() int { return w.o.pageSize - w.o.reserved }

func (w *sqliteWriter) alloc() uint32 {
	w.pages = append(w.pages, make([]byte, w.o.pageSize))
	return uint32(len(w.pages))
}

func (w *sqliteWriter) page(n uint32) []byte { return w.pages[n-1] }

// leafCell builds a table-leaf cell, spilling to overflow pages as SQLite does.
func (w *sqliteWriter) leafCell(rowid int64, rec []byte) []byte {
	U := w.usable()
	P := len(rec)
	cell := append(putVarint(uint64(P)), putVarint(uint64(rowid))...)
	X := U - 35
	if P <= X {
		return append(cell, rec...)
	}
	M := (U-12)*32/255 - 23
	K := M + (P-M)%(U-4)
	local := M
	if K <= X {
		local = K
	}
	cell = append(cell, rec[:local]...)
	rest := rec[local:]
	first := w.alloc()
	cell = binary.BigEndian.AppendUint32(cell, first)
	pg := first
	for len(rest) > 0 {
		n := min(len(rest), U-4)
		p := w.page(pg)
		copy(p[4:], rest[:n])
		rest = rest[n:]
		if len(rest) > 0 {
			next := w.alloc()
			binary.BigEndian.PutUint32(p[0:4], next)
			pg = next
		}
	}
	return cell
}

// packPage writes cells into page pg as a B-tree page of type typ.
func (w *sqliteWriter) packPage(pg uint32, typ byte, cells [][]byte, right uint32) {
	p := w.page(pg)
	hdr := 0
	if pg == 1 {
		hdr = 100
	}
	hsize := 8
	if typ == 0x05 {
		hsize = 12
	}
	p[hdr] = typ
	binary.BigEndian.PutUint16(p[hdr+3:], uint16(len(cells)))
	content := w.usable()
	for i, c := range cells {
		content -= len(c)
		copy(p[content:], c)
		binary.BigEndian.PutUint16(p[hdr+hsize+2*i:], uint16(content))
	}
	if content == 65536 {
		content = 0
	}
	binary.BigEndian.PutUint16(p[hdr+5:], uint16(content))
	if typ == 0x05 {
		binary.BigEndian.PutUint32(p[hdr+8:], right)
	}
}

// fits reports whether cells fit on one page with header size hsize.
func (w *sqliteWriter) fits(hdr, hsize int, cells [][]byte) bool {
	n := hdr + hsize
	for _, c := range cells {
		n += 2 + len(c)
	}
	return n <= w.usable()
}

// writeTree writes a table B-tree of cells (with their rowids) and returns
// its root page. root, when non-zero, is the page the root must use.
func (w *sqliteWriter) writeTree(cells [][]byte, rowids []int64, root uint32) uint32 {
	hdr := 0
	if root == 1 {
		hdr = 100
	}
	if w.fits(hdr, 8, cells) {
		if root == 0 {
			root = w.alloc()
		}
		w.packPage(root, 0x0d, cells, 0)
		return root
	}
	type child struct {
		pg     uint32
		maxKey int64
	}
	var level []child
	for i := 0; i < len(cells); {
		j := i
		for j < len(cells) && w.fits(0, 8, cells[i:j+1]) {
			j++
		}
		if j == i {
			panic("cell larger than a page")
		}
		if root == 1 && i == 0 && j == len(cells) && j > 1 {
			j-- // page 1 must be an interior page with at least two children
		}
		pg := w.alloc()
		w.packPage(pg, 0x0d, cells[i:j], 0)
		level = append(level, child{pg, rowids[j-1]})
		i = j
	}
	for len(level) > 1 {
		if root == 1 {
			var ic [][]byte
			for _, c := range level[:len(level)-1] {
				ic = append(ic, append(binary.BigEndian.AppendUint32(nil, c.pg), putVarint(uint64(c.maxKey))...))
			}
			if w.fits(100, 12, ic) {
				w.packPage(1, 0x05, ic, level[len(level)-1].pg)
				return 1
			}
		}
		var next []child
		for i := 0; i < len(level); {
			if i == len(level)-1 {
				next = append(next, level[i])
				break
			}
			// Interior cells for level[i:j-1], level[j-1] is the right pointer.
			j := i + 1
			var ic [][]byte
			for j < len(level) {
				c := binary.BigEndian.AppendUint32(nil, level[j-1].pg)
				c = append(c, putVarint(uint64(level[j-1].maxKey))...)
				if !w.fits(0, 12, append(ic, c)) {
					break
				}
				ic = append(ic, c)
				j++
			}
			pg := w.alloc()
			w.packPage(pg, 0x05, ic, level[j-1].pg)
			next = append(next, child{pg, level[j-1].maxKey})
			i = j
		}
		level = next
	}
	return level[0].pg
}

// build returns the file image.
func (w *sqliteWriter) build(tables ...wTable) []byte {
	if w.o.pageSize == 0 {
		w.o.pageSize = 4096
	}
	w.alloc() // page 1: schema
	var schemaRows [][]any
	for _, t := range tables {
		var cells [][]byte
		rowids := t.rowids
		if rowids == nil {
			for i := range t.rows {
				rowids = append(rowids, int64(i+1))
			}
		}
		for i, r := range t.rows {
			cells = append(cells, w.leafCell(rowids[i], w.encodeRecord(r)))
		}
		root := w.writeTree(cells, rowids, 0)
		schemaRows = append(schemaRows, []any{"table", t.name, t.name, int64(root), t.sql})
		if t.index {
			ip := w.alloc()
			w.page(ip)[0] = 0x0a // empty index leaf
			binary.BigEndian.PutUint16(w.page(ip)[5:], uint16(w.usable()%65536))
			schemaRows = append(schemaRows, []any{"index", "sqlite_autoindex_" + t.name + "_1", t.name, int64(ip), nil})
		}
	}
	var cells [][]byte
	var ids []int64
	for i, r := range schemaRows {
		cells = append(cells, w.leafCell(int64(i+1), w.encodeRecord(r)))
		ids = append(ids, int64(i+1))
	}
	w.writeTree(cells, ids, 1)
	h := w.page(1)
	copy(h, sqliteMagic)
	ps := w.o.pageSize
	if ps == 65536 {
		ps = 1
	}
	binary.BigEndian.PutUint16(h[16:], uint16(ps))
	h[18], h[19] = 1, 1
	h[20] = byte(w.o.reserved)
	h[21], h[22], h[23] = 64, 32, 32
	binary.BigEndian.PutUint32(h[24:], 1)                    // change counter
	binary.BigEndian.PutUint32(h[28:], uint32(len(w.pages))) // pages
	binary.BigEndian.PutUint32(h[40:], 1)                    // schema cookie
	binary.BigEndian.PutUint32(h[44:], 4)                    // schema format
	binary.BigEndian.PutUint32(h[56:], uint32(w.enc()))
	binary.BigEndian.PutUint32(h[92:], 1)
	binary.BigEndian.PutUint32(h[96:], 3045000)
	var out []byte
	for _, p := range w.pages {
		out = append(out, p...)
	}
	return out
}

func buildDB(t testing.TB, o wOpts, tables ...wTable) []byte {
	t.Helper()
	w := &sqliteWriter{o: o}
	return w.build(tables...)
}
