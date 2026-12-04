package cookiestore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf16"
)

// A small read-only reader for the SQLite file format, enough to scan the
// rows of a rowid table. It replaces a full SQLite engine (several MB of
// binary) for the one job of reading a closed browser's cookie database.
//
// It reads the whole file into memory, parses the 100-byte header, follows
// table B-tree pages (interior and leaf) and overflow chains, and decodes
// records of every serial type in the database's text encoding (UTF-8,
// UTF-16LE or UTF-16BE). Committed frames of a write-ahead log are applied
// when the database is in WAL mode. Every page number, offset and length is
// checked, every B-tree page is visited at most once, and overflow chains are
// bounded by the payload size, so a damaged or hostile file yields
// ErrCorrupt, never a panic or a loop.

// ErrCorrupt means the database file is not a well-formed SQLite file.
var ErrCorrupt = errors.New("cookiestore: the cookie database is damaged or not an SQLite file")

// ErrHotJournal means a rollback journal holds an unfinished transaction:
// the browser did not close cleanly, and the main file may be half written.
var ErrHotJournal = errors.New("cookiestore: the cookie database has an unfinished transaction (the browser did not close cleanly)")

const (
	sqliteMagic = "SQLite format 3\x00"
	maxBTreeDep = 64 // SQLite itself never builds trees deeper than about 20

	encUTF8    = 1
	encUTF16LE = 2
	encUTF16BE = 3
)

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrCorrupt}, a...)...)
}

// sqliteFile is a parsed database image.
type sqliteFile struct {
	data     []byte
	pageSize int
	usable   int
	npages   uint32
	avail    uint64 // pages that exist (file pages plus WAL frames), to bound sizes
	enc      int
	wal      map[uint32][]byte // committed WAL frames, newest per page
}

// openSQLite parses the database image data. wal is the content of the
// "-wal" file (nil when there is none); it is used only when the header says
// the database is in WAL mode.
func openSQLite(data, wal []byte) (*sqliteFile, error) {
	if len(data) < 100 || string(data[:16]) != sqliteMagic {
		return nil, corrupt("bad header")
	}
	ps := int(binary.BigEndian.Uint16(data[16:18]))
	if ps == 1 {
		ps = 65536
	}
	if ps < 512 || ps > 65536 || ps&(ps-1) != 0 {
		return nil, corrupt("page size %d", ps)
	}
	if data[19] > 2 || data[18] > 2 {
		return nil, corrupt("unsupported file format version %d", data[19])
	}
	reserved := int(data[20])
	usable := ps - reserved
	if usable < 480 {
		return nil, corrupt("usable page size %d", usable)
	}
	if data[21] != 64 || data[22] != 32 || data[23] != 32 {
		return nil, corrupt("payload fractions")
	}
	f := &sqliteFile{data: data, pageSize: ps, usable: usable}
	filePages := uint64(len(data) / ps)
	n := uint64(binary.BigEndian.Uint32(data[28:32]))
	if n == 0 || binary.BigEndian.Uint32(data[24:28]) != binary.BigEndian.Uint32(data[92:96]) || n > filePages {
		n = filePages
	}
	if n == 0 {
		return nil, corrupt("empty file")
	}
	f.npages = uint32(n)
	f.avail = filePages
	switch e := binary.BigEndian.Uint32(data[56:60]); e {
	case 0, encUTF8:
		f.enc = encUTF8
	case encUTF16LE, encUTF16BE:
		f.enc = int(e)
	default:
		return nil, corrupt("text encoding %d", e)
	}
	if data[18] == 2 && len(wal) > 0 {
		if err := f.applyWAL(wal); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// applyWAL reads the committed frames of a write-ahead log: frames whose
// salts match the log header and whose running checksum is valid, up to the
// last commit frame. Later frames (an unfinished transaction) are ignored,
// as SQLite does.
func (f *sqliteFile) applyWAL(w []byte) error {
	if len(w) < 32 {
		return nil // an empty or truncated log has no frames
	}
	magic := binary.BigEndian.Uint32(w[0:4])
	if magic != 0x377f0682 && magic != 0x377f0683 {
		return nil // not a log SQLite would use either
	}
	if int(binary.BigEndian.Uint32(w[8:12])) != f.pageSize {
		return nil
	}
	order := binary.ByteOrder(binary.LittleEndian)
	if magic&1 == 1 {
		order = binary.BigEndian
	}
	s0, s1 := walChecksum(order, w[:24], 0, 0)
	if s0 != binary.BigEndian.Uint32(w[24:28]) || s1 != binary.BigEndian.Uint32(w[28:32]) {
		return nil
	}
	salt1, salt2 := binary.BigEndian.Uint32(w[16:20]), binary.BigEndian.Uint32(w[20:24])
	frame := 24 + f.pageSize
	pending := map[uint32][]byte{}
	committed := map[uint32][]byte{}
	var size uint32
	for off := 32; off+frame <= len(w); off += frame {
		h := w[off : off+24]
		if binary.BigEndian.Uint32(h[8:12]) != salt1 || binary.BigEndian.Uint32(h[12:16]) != salt2 {
			break
		}
		s0, s1 = walChecksum(order, h[:8], s0, s1)
		s0, s1 = walChecksum(order, w[off+24:off+frame], s0, s1)
		if s0 != binary.BigEndian.Uint32(h[16:20]) || s1 != binary.BigEndian.Uint32(h[20:24]) {
			break
		}
		pg := binary.BigEndian.Uint32(h[0:4])
		if pg == 0 {
			break
		}
		pending[pg] = w[off+24 : off+frame]
		if c := binary.BigEndian.Uint32(h[4:8]); c != 0 {
			for k, v := range pending {
				committed[k] = v
			}
			clear(pending)
			size = c
		}
	}
	if size == 0 {
		return nil
	}
	f.wal = committed
	f.npages = size
	f.avail = uint64(len(f.data)/f.pageSize) + uint64(len(committed))
	return nil
}

// walChecksum is SQLite's WAL checksum over b (a multiple of 8 bytes).
func walChecksum(order binary.ByteOrder, b []byte, s0, s1 uint32) (uint32, uint32) {
	for i := 0; i+8 <= len(b); i += 8 {
		s0 += order.Uint32(b[i:]) + s1
		s1 += order.Uint32(b[i+4:]) + s0
	}
	return s0, s1
}

// page returns page n (1-based), newest version first.
func (f *sqliteFile) page(n uint32) ([]byte, error) {
	if n == 0 || n > f.npages {
		return nil, corrupt("page %d out of range", n)
	}
	if p, ok := f.wal[n]; ok {
		return p, nil
	}
	off := int64(n-1) * int64(f.pageSize)
	if off+int64(f.pageSize) > int64(len(f.data)) {
		// A page past the end of the main file that no WAL frame supplies.
		return nil, corrupt("page %d missing", n)
	}
	return f.data[off : off+int64(f.pageSize)], nil
}

// readVarint decodes an SQLite varint at b[i:].
func readVarint(b []byte, i int) (uint64, int, error) {
	var v uint64
	for k := 0; k < 9; k++ {
		if i+k >= len(b) {
			return 0, 0, corrupt("truncated varint")
		}
		c := b[i+k]
		if k == 8 {
			return v<<8 | uint64(c), 9, nil
		}
		v = v<<7 | uint64(c&0x7f)
		if c < 0x80 {
			return v, k + 1, nil
		}
	}
	return v, 9, nil
}

// value is one decoded column value.
type value struct {
	kind byte // 0 null, 1 integer, 2 float, 3 text, 4 blob
	i    int64
	f    float64
	b    []byte // raw bytes for text (in the file's encoding) and blob
}

const (
	kindNull = iota
	kindInt
	kindFloat
	kindText
	kindBlob
)

// row is one table row: its rowid and its record's values in column order.
type row struct {
	rowid int64
	vals  []value
}

// maxColumns is SQLite's hard limit on the columns of a table.
const maxColumns = 32767

// scanTable calls fn for every row of the table B-tree rooted at root, in
// rowid order, decoding at most the first cols columns of each record (all
// when cols <= 0). It stops at the first error fn returns, or when ctx ends.
func (f *sqliteFile) scanTable(ctx context.Context, root uint32, cols int, fn func(row) error) error {
	visited := map[uint32]bool{}
	// Each overflow page belongs to one chain; sharing (or a page that is
	// also a B-tree page) would let a small file expand without bound.
	overflow := visited
	type item struct {
		pg    uint32
		depth int
	}
	// Depth-first, children pushed in reverse so rows come out in order.
	stack := []item{{root, 0}}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if it.depth > maxBTreeDep {
			return corrupt("B-tree too deep")
		}
		if visited[it.pg] {
			return corrupt("page %d linked twice", it.pg)
		}
		visited[it.pg] = true
		p, err := f.page(it.pg)
		if err != nil {
			return err
		}
		hdr := 0
		if it.pg == 1 {
			hdr = 100
		}
		if hdr+8 > len(p) {
			return corrupt("page %d header", it.pg)
		}
		typ := p[hdr]
		ncells := int(binary.BigEndian.Uint16(p[hdr+3 : hdr+5]))
		switch typ {
		case 0x0d: // table leaf
			ptrs := hdr + 8
			if ptrs+2*ncells > f.usable {
				return corrupt("page %d cell count", it.pg)
			}
			// Cells may not overlap: otherwise one large record could be
			// decoded once per pointer, and a small file would cost
			// minutes. Checking extents first bounds the work of a page
			// to its own bytes plus each cell's overflow chain.
			offs := make([]int, ncells)
			spans := make([][2]int, ncells)
			for c := 0; c < ncells; c++ {
				off := int(binary.BigEndian.Uint16(p[ptrs+2*c:]))
				if off < ptrs+2*ncells {
					return corrupt("page %d cell offset", it.pg)
				}
				end, err := f.cellEnd(p, off)
				if err != nil {
					return err
				}
				offs[c] = off
				spans[c] = [2]int{off, end}
			}
			slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
			for c := 1; c < len(spans); c++ {
				if spans[c][0] < spans[c-1][1] {
					return corrupt("page %d has overlapping cells", it.pg)
				}
			}
			for _, off := range offs {
				r, err := f.leafCell(p, off, overflow, cols)
				if err != nil {
					return err
				}
				if err := fn(r); err != nil {
					return err
				}
			}
		case 0x05: // table interior
			if hdr+12 > len(p) {
				return corrupt("page %d header", it.pg)
			}
			ptrs := hdr + 12
			if ptrs+2*ncells > f.usable {
				return corrupt("page %d cell count", it.pg)
			}
			right := binary.BigEndian.Uint32(p[hdr+8 : hdr+12])
			stack = append(stack, item{right, it.depth + 1})
			for c := ncells - 1; c >= 0; c-- {
				off := int(binary.BigEndian.Uint16(p[ptrs+2*c:]))
				if off < ptrs+2*ncells || off+4 > f.usable {
					return corrupt("page %d cell offset", it.pg)
				}
				stack = append(stack, item{binary.BigEndian.Uint32(p[off : off+4]), it.depth + 1})
			}
		default:
			return corrupt("page %d is not a table page (type %#x)", it.pg, typ)
		}
		if uint64(len(visited)) > f.avail {
			return corrupt("too many pages")
		}
	}
	return nil
}

// localSize returns how many payload bytes of a P-byte payload a table-leaf
// cell keeps on its page (the rest goes to overflow pages).
func (f *sqliteFile) localSize(P int) int {
	U := f.usable
	X := U - 35
	if P <= X {
		return P
	}
	M := ((U-12)*32/255 - 23)
	K := M + (P-M)%(U-4)
	if K <= X {
		return K
	}
	return M
}

// cellEnd returns the offset just past the on-page bytes of the table-leaf
// cell at p[off:].
func (f *sqliteFile) cellEnd(p []byte, off int) (int, error) {
	U := f.usable
	if off < 8 || off >= U {
		return 0, corrupt("cell offset %d", off)
	}
	cell := p[off:U]
	size, n1, err := readVarint(cell, 0)
	if err != nil {
		return 0, err
	}
	_, n2, err := readVarint(cell, n1)
	if err != nil {
		return 0, err
	}
	if size > f.avail*uint64(U) {
		return 0, corrupt("payload size %d", size)
	}
	n := n1 + n2 + f.localSize(int(size))
	if int(size) > f.localSize(int(size)) {
		n += 4
	}
	if n > len(cell) {
		return 0, corrupt("cell runs past its page")
	}
	return off + n, nil
}

// leafCell decodes the table-leaf cell at p[off:], at most cols columns.
func (f *sqliteFile) leafCell(p []byte, off int, seen map[uint32]bool, cols int) (row, error) {
	U := f.usable
	if off < 8 || off >= U {
		return row{}, corrupt("cell offset %d", off)
	}
	cell := p[off:U]
	size, n1, err := readVarint(cell, 0)
	if err != nil {
		return row{}, err
	}
	rid, n2, err := readVarint(cell, n1)
	if err != nil {
		return row{}, err
	}
	// The payload can never be larger than every page of the file together.
	if size > f.avail*uint64(U) {
		return row{}, corrupt("payload size %d", size)
	}
	P := int(size)
	body := cell[n1+n2:]
	local := f.localSize(P)
	if local > len(body) {
		return row{}, corrupt("cell runs past its page")
	}
	payload := body[:local:local]
	if local < P {
		if local+4 > len(body) {
			return row{}, corrupt("cell runs past its page")
		}
		next := binary.BigEndian.Uint32(body[local : local+4])
		buf := make([]byte, 0, P)
		buf = append(buf, payload...)
		for len(buf) < P {
			if next == 0 || seen[next] {
				return row{}, corrupt("overflow chain")
			}
			seen[next] = true
			op, err := f.page(next)
			if err != nil {
				return row{}, err
			}
			take := min(P-len(buf), U-4)
			buf = append(buf, op[4:4+take]...)
			next = binary.BigEndian.Uint32(op[0:4])
		}
		payload = buf
	}
	vals, err := decodeRecordCols(payload, cols)
	if err != nil {
		return row{}, err
	}
	return row{rowid: int64(rid), vals: vals}, nil
}

// decodeRecord decodes every column of an SQLite record.
func decodeRecord(rec []byte) ([]value, error) { return decodeRecordCols(rec, 0) }

// decodeRecordCols decodes an SQLite record (header of serial types, then
// body), stopping after limit columns when limit > 0.
func decodeRecordCols(rec []byte, limit int) ([]value, error) {
	hsize, n, err := readVarint(rec, 0)
	if err != nil {
		return nil, err
	}
	if hsize < uint64(n) || hsize > uint64(len(rec)) {
		return nil, corrupt("record header size")
	}
	h := int(hsize)
	body := h
	var vals []value
	for i := n; i < h; {
		if limit > 0 && len(vals) >= limit {
			break
		}
		if len(vals) >= maxColumns {
			return nil, corrupt("more than %d columns", maxColumns)
		}
		st, k, err := readVarint(rec[:h], i)
		if err != nil {
			return nil, err
		}
		i += k
		var v value
		var size int
		switch {
		case st == 0:
		case st >= 1 && st <= 6:
			size = []int{0, 1, 2, 3, 4, 6, 8}[st]
			v.kind = kindInt
		case st == 7:
			size = 8
			v.kind = kindFloat
		case st == 8 || st == 9:
			v.kind = kindInt
			v.i = int64(st - 8)
		case st == 10 || st == 11:
			return nil, corrupt("reserved serial type")
		default:
			if st > uint64(len(rec))*2+13 {
				return nil, corrupt("value length")
			}
			size = int((st - 12) / 2)
			v.kind = kindBlob
			if st%2 == 1 {
				v.kind = kindText
			}
		}
		if body+size > len(rec) {
			return nil, corrupt("record body")
		}
		b := rec[body : body+size]
		body += size
		switch v.kind {
		case kindInt:
			if size > 0 {
				x := int64(int8(b[0]))
				for _, c := range b[1:] {
					x = x<<8 | int64(c)
				}
				v.i = x
			}
		case kindFloat:
			v.f = math.Float64frombits(binary.BigEndian.Uint64(b))
		case kindText, kindBlob:
			v.b = b
		}
		vals = append(vals, v)
	}
	return vals, nil
}

// text returns a text or blob value as a Go string, decoding the database's
// text encoding; numbers are formatted.
func (f *sqliteFile) text(v value) string {
	switch v.kind {
	case kindText:
		return decodeText(f.enc, v.b)
	case kindBlob:
		return string(v.b)
	case kindInt:
		return fmt.Sprint(v.i)
	case kindFloat:
		return fmt.Sprint(v.f)
	}
	return ""
}

func decodeText(enc int, b []byte) string {
	if enc == encUTF8 {
		return string(b)
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		if enc == encUTF16LE {
			u[i] = binary.LittleEndian.Uint16(b[2*i:])
		} else {
			u[i] = binary.BigEndian.Uint16(b[2*i:])
		}
	}
	return string(utf16.Decode(u))
}

// schemaEntry is one row of sqlite_schema.
type schemaEntry struct {
	typ, name string
	root      uint32
	sql       string
}

// schema reads sqlite_schema (page 1).
func (f *sqliteFile) schema() ([]schemaEntry, error) {
	var out []schemaEntry
	err := f.scanTable(context.Background(), 1, 5, func(r row) error {
		if len(r.vals) < 5 {
			return corrupt("schema row")
		}
		e := schemaEntry{typ: f.text(r.vals[0]), name: f.text(r.vals[1]), sql: f.text(r.vals[4])}
		if r.vals[3].kind == kindInt && r.vals[3].i > 0 && r.vals[3].i <= math.MaxUint32 {
			e.root = uint32(r.vals[3].i)
		}
		out = append(out, e)
		return nil
	})
	return out, err
}

// isHotJournal reports whether j is a rollback journal with a live header.
func isHotJournal(j []byte) bool {
	return len(j) >= 8 && bytes.Equal(j[:8], []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7})
}
