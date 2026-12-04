package geo

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"sort"
)

// DB is a parsed country database: sorted range starts per address family
// with a packed country code each, searched with binary search. Adjacent
// ranges of the same country are merged and gaps are stored as "unknown"
// entries, so only starts are kept:
//
//   - IPv4: 4 bytes start + 2 bytes country per entry;
//   - IPv6: 8 bytes (upper half of the start) + 2 bytes country per entry,
//     plus 12 bytes for the few starts whose lower 64 bits are not zero.
//
// A DB is immutable and safe for concurrent use.
type DB struct {
	v4Start []uint32
	v4CC    []uint16

	v6Hi    []uint64
	v6CC    []uint16
	v6LoIdx []uint32 // sorted indexes into v6Hi whose start has non-zero low bits
	v6Lo    []uint64 // the low bits, parallel to v6LoIdx

	rows    int // valid input rows
	badRows int
}

// Rows is the number of valid rows the database was built from.
func (db *DB) Rows() int { return db.rows }

// Entries is the number of stored ranges after merging (IPv4, IPv6).
func (db *DB) Entries() (v4, v6 int) { return len(db.v4Start), len(db.v6Hi) }

// SizeBytes is the memory held by the tables.
func (db *DB) SizeBytes() int {
	return len(db.v4Start)*4 + len(db.v4CC)*2 + len(db.v6Hi)*8 + len(db.v6CC)*2 + len(db.v6LoIdx)*4 + len(db.v6Lo)*8
}

// ccUnknown marks a gap or an unknown country ("ZZ").
const ccUnknown uint16 = 0

func packCC(a, b byte) uint16 { return uint16(a-'A')*26 + uint16(b-'A') + 1 }

func unpackCC(c uint16) string {
	c--
	return string([]byte{byte(c/26) + 'A', byte(c%26) + 'A'})
}

// Country returns the ISO 3166-1 alpha-2 code for ip, or "" when the
// database has none. IPv4-mapped IPv6 addresses are looked up as IPv4.
func (db *DB) Country(ip netip.Addr) string {
	ip = ip.WithZone("").Unmap()
	switch {
	case ip.Is4():
		b := ip.As4()
		x := binary.BigEndian.Uint32(b[:])
		i := sort.Search(len(db.v4Start), func(i int) bool { return db.v4Start[i] > x }) - 1
		if i < 0 || db.v4CC[i] == ccUnknown {
			return ""
		}
		return unpackCC(db.v4CC[i])
	case ip.Is6():
		b := ip.As16()
		hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
		i := sort.Search(len(db.v6Hi), func(i int) bool {
			h := db.v6Hi[i]
			if h != hi {
				return h > hi
			}
			return db.lo(i) > lo
		}) - 1
		if i < 0 || db.v6CC[i] == ccUnknown {
			return ""
		}
		return unpackCC(db.v6CC[i])
	}
	return ""
}

func (db *DB) lo(i int) uint64 {
	if j, ok := slices.BinarySearch(db.v6LoIdx, uint32(i)); ok {
		return db.v6Lo[j]
	}
	return 0
}

// ParseLimits bound what Parse accepts.
type ParseLimits struct {
	// MinRows and MaxRows bound the number of valid rows.
	MinRows, MaxRows int
	// MaxBadRowFraction is the share of rows that may be malformed or out of
	// order (they are skipped); more rejects the file.
	MaxBadRowFraction float64
}

// Parse reads a country CSV: one "first_ip,last_ip,country_code" row per
// range, IPv4 and IPv6 rows each in ascending order (the DB-IP "IP to
// Country Lite" layout; fields may be quoted, extra fields are ignored). A
// country code of "ZZ" means unknown. Rows that are malformed, overlap the
// previous row or go backwards count as bad rows.
func Parse(r io.Reader, lim ParseLimits) (*DB, error) {
	b := newBuilder()
	br := bufio.NewReaderSize(r, 64<<10)
	lineNo := 0
	var long bool
	for {
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// An absurdly long line: skip to its end and count it bad.
			long = true
			continue
		}
		if len(line) > 0 {
			lineNo++
			if lineNo == 1 {
				line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf")) // UTF-8 byte order mark
			}
			if long {
				b.bad++
				long = false
			} else if !b.add(line) {
				b.bad++
			}
			if lim.MaxRows > 0 && b.rows > lim.MaxRows {
				return nil, fmt.Errorf("more than %d rows", lim.MaxRows)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	db := b.finish()
	if db.rows < lim.MinRows {
		return nil, fmt.Errorf("only %d valid rows (at least %d expected)", db.rows, lim.MinRows)
	}
	if db.badRows > 0 && float64(db.badRows) > lim.MaxBadRowFraction*float64(db.rows+db.badRows) {
		return nil, fmt.Errorf("%d of %d rows are malformed or out of order", db.badRows, db.rows+db.badRows)
	}
	return db, nil
}

type builder struct {
	v4Start []uint32
	v4CC    []uint16
	v4End   uint32
	v4Any   bool
	v4Full  bool // the last range ended at 255.255.255.255

	v6Hi    []uint64
	v6CC    []uint16
	v6LoIdx []uint32
	v6Lo    []uint64
	v6End   [2]uint64
	v6Any   bool
	v6Full  bool

	rows, bad int
}

func newBuilder() *builder {
	return &builder{
		v4Start: make([]uint32, 0, 1<<16), v4CC: make([]uint16, 0, 1<<16),
		v6Hi: make([]uint64, 0, 1<<16), v6CC: make([]uint16, 0, 1<<16),
	}
}

// field cuts the next comma-separated field, without surrounding quotes and
// spaces.
func field(line []byte) (f, rest []byte, ok bool) {
	f, rest, ok = bytes.Cut(line, []byte{','})
	f = bytes.TrimSpace(f)
	if len(f) >= 2 && f[0] == '"' && f[len(f)-1] == '"' {
		f = f[1 : len(f)-1]
	}
	return f, rest, ok
}

func (b *builder) add(line []byte) bool {
	line = bytes.TrimRight(line, "\r\n")
	if len(bytes.TrimSpace(line)) == 0 {
		return true // blank lines are not rows
	}
	f1, rest, ok := field(line)
	if !ok {
		return false
	}
	f2, rest, ok := field(rest)
	if !ok {
		return false
	}
	f3, _, _ := field(rest)
	if len(f3) != 2 {
		return false
	}
	c1, c2 := f3[0]&^0x20, f3[1]&^0x20 // upper case
	if c1 < 'A' || c1 > 'Z' || c2 < 'A' || c2 > 'Z' {
		return false
	}
	cc := packCC(c1, c2)
	if c1 == 'Z' && c2 == 'Z' {
		cc = ccUnknown
	}
	start, ok := parseAddr(f1)
	if !ok {
		return false
	}
	end, ok := parseAddr(f2)
	if !ok {
		return false
	}
	if start.Is4In6() && end.Is4In6() {
		start, end = start.Unmap(), end.Unmap()
	}
	if start.Is4() != end.Is4() || end.Less(start) {
		return false
	}
	if start.Is4() {
		if !b.add4(start, end, cc) {
			return false
		}
	} else if !b.add6(start, end, cc) {
		return false
	}
	b.rows++
	return true
}

func (b *builder) add4(start, end netip.Addr, cc uint16) bool {
	s4, e4 := start.As4(), end.As4()
	s, e := binary.BigEndian.Uint32(s4[:]), binary.BigEndian.Uint32(e4[:])
	if b.v4Any && (b.v4Full || s <= b.v4End) {
		return false // overlaps or goes backwards
	}
	n := len(b.v4Start)
	switch {
	case n > 0 && s == b.v4End+1 && b.v4CC[n-1] == cc:
		// Contiguous with the same country: extend.
	default:
		if n > 0 && s != b.v4End+1 && b.v4CC[n-1] != ccUnknown {
			b.v4Start = append(b.v4Start, b.v4End+1)
			b.v4CC = append(b.v4CC, ccUnknown)
		}
		if !(cc == ccUnknown && len(b.v4CC) > 0 && b.v4CC[len(b.v4CC)-1] == ccUnknown) {
			b.v4Start = append(b.v4Start, s)
			b.v4CC = append(b.v4CC, cc)
		}
	}
	b.v4End, b.v4Any, b.v4Full = e, true, e == ^uint32(0)
	return true
}

func split6(a netip.Addr) [2]uint64 {
	x := a.As16()
	return [2]uint64{binary.BigEndian.Uint64(x[:8]), binary.BigEndian.Uint64(x[8:])}
}

func less6(a, b [2]uint64) bool { return a[0] < b[0] || (a[0] == b[0] && a[1] < b[1]) }

func next6(a [2]uint64) [2]uint64 {
	if a[1] == ^uint64(0) {
		return [2]uint64{a[0] + 1, 0}
	}
	return [2]uint64{a[0], a[1] + 1}
}

func (b *builder) push6(s [2]uint64, cc uint16) {
	if s[1] != 0 {
		b.v6LoIdx = append(b.v6LoIdx, uint32(len(b.v6Hi)))
		b.v6Lo = append(b.v6Lo, s[1])
	}
	b.v6Hi = append(b.v6Hi, s[0])
	b.v6CC = append(b.v6CC, cc)
}

func (b *builder) add6(start, end netip.Addr, cc uint16) bool {
	s, e := split6(start), split6(end)
	if b.v6Any && (b.v6Full || !less6(b.v6End, s)) {
		return false
	}
	n := len(b.v6Hi)
	contiguous := n > 0 && next6(b.v6End) == s
	switch {
	case contiguous && b.v6CC[n-1] == cc:
	default:
		if n > 0 && !contiguous && b.v6CC[n-1] != ccUnknown {
			b.push6(next6(b.v6End), ccUnknown)
		}
		if !(cc == ccUnknown && len(b.v6CC) > 0 && b.v6CC[len(b.v6CC)-1] == ccUnknown) {
			b.push6(s, cc)
		}
	}
	b.v6End, b.v6Any, b.v6Full = e, true, e == [2]uint64{^uint64(0), ^uint64(0)}
	return true
}

func (b *builder) finish() *DB {
	// Close the last range of each family.
	if b.v4Any && !b.v4Full && len(b.v4CC) > 0 && b.v4CC[len(b.v4CC)-1] != ccUnknown {
		b.v4Start = append(b.v4Start, b.v4End+1)
		b.v4CC = append(b.v4CC, ccUnknown)
	}
	if b.v6Any && !b.v6Full && len(b.v6CC) > 0 && b.v6CC[len(b.v6CC)-1] != ccUnknown {
		b.push6(next6(b.v6End), ccUnknown)
	}
	// Copy to exact sizes so append's spare capacity is not kept.
	return &DB{
		v4Start: slices.Clone(b.v4Start), v4CC: slices.Clone(b.v4CC),
		v6Hi: slices.Clone(b.v6Hi), v6CC: slices.Clone(b.v6CC),
		v6LoIdx: slices.Clone(b.v6LoIdx), v6Lo: slices.Clone(b.v6Lo),
		rows: b.rows, badRows: b.bad,
	}
}

// parseAddr parses an address without a zone. Dotted IPv4, most of the
// rows, is parsed without allocating.
func parseAddr(b []byte) (netip.Addr, bool) {
	if bytes.IndexByte(b, ':') < 0 {
		return parseIPv4(b)
	}
	a, err := netip.ParseAddr(string(b))
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, false
	}
	return a, true
}

// parseIPv4 accepts exactly what netip.ParseAddr accepts for IPv4: four
// decimal octets, no leading zeros.
func parseIPv4(b []byte) (netip.Addr, bool) {
	var out [4]byte
	part, val, digits := 0, 0, 0
	for i := 0; i <= len(b); i++ {
		if i == len(b) || b[i] == '.' {
			if digits == 0 || part > 3 {
				return netip.Addr{}, false
			}
			out[part] = byte(val)
			part, val, digits = part+1, 0, 0
			continue
		}
		c := b[i]
		if c < '0' || c > '9' || (digits == 1 && val == 0) {
			return netip.Addr{}, false
		}
		val = val*10 + int(c-'0')
		digits++
		if val > 255 {
			return netip.Addr{}, false
		}
	}
	if part != 4 {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4(out), true
}
