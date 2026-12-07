package vault

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Marker returns the text that replaces a masked value of secret name. It is not the
// <secret>NAME</secret> placeholder on purpose: masked text that an agent pastes back
// into a type or fill action must not silently type the real value.
func Marker(name string) string { return "[secret:" + name + "]" }

// Masker replaces stored secret values, and their common encodings, in text that
// flows back to agents, logs and files. Implementations are safe for concurrent use.
type Masker interface {
	// MaskString returns s with every value replaced by its Marker.
	MaskString(s string) string
	// MaskBytes is MaskString for bytes. It may return b itself when nothing matched.
	MaskBytes(b []byte) []byte
	// Mask returns the masked bytes and where each value was found in b.
	Mask(b []byte) ([]byte, []Hit)
	// MaskJSON walks a decoded JSON value (maps, slices, strings; map keys too) and
	// returns a masked copy. Other values are encoded, masked and decoded as JSON.
	MaskJSON(v any) any
	// NewStream returns a writer that masks what is written to it, across write
	// boundaries, before passing it on to w. Close it to flush the held-back tail.
	NewStream(w io.Writer) *Stream
}

// Hit is one masked occurrence: the secret's name and the byte range in the input.
type Hit struct {
	Name  string `json:"name"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	// Open is set for a value that identifies rather than proves (a user name): it is masked
	// like any other, but finding it somewhere is not counted against the secret.
	Open bool `json:"open,omitempty"`
	// Since is the count of the clock of known values from which the value found is known
	// (MaskEntry.Since; the newest, when several values share the form found). Zero: known
	// from the start.
	Since uint64 `json:"-"`
}

// MaskEntry is one value to mask under a name. Value is never printed.
type MaskEntry struct {
	Name  string
	Value []byte
	// Open marks a value that identifies rather than proves (see Hit.Open).
	Open bool
	// Since is the count of the clock of known values (package epoch) from which this value
	// is known to the service that masks with it; zero for a value it knew from its start.
	// It is told with each hit, so that a thing made before the value was known can be told
	// from one made after.
	Since uint64
}

// String implements fmt.Stringer without the value.
func (e MaskEntry) String() string { return "MaskEntry{" + e.Name + "}" }

// GoString implements fmt.GoStringer without the value.
func (e MaskEntry) GoString() string {
	return "vault.MaskEntry{Name:" + fmt.Sprintf("%q", e.Name) + "}"
}

// Format implements fmt.Formatter so no verb prints the value.
func (e MaskEntry) Format(f fmt.State, _ rune) { io.WriteString(f, e.String()) }

// MarshalJSON encodes the name only.
func (e MaskEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"name": e.Name})
}

// MaskTable is an immutable compiled Masker over a fixed set of values.
type MaskTable struct {
	m          *acMatcher
	names      []string // pattern -> secret name
	standalone []bool   // pattern -> only as a standalone token
	open       []bool   // pattern -> every secret with this form is an open one
	since      []uint64 // pattern -> the newest count at which a value with this form became known
	patterns   int
}

var emptyTable = NewMaskTable(nil)

// NewMaskTable compiles entries. Values shorter than 4 characters are skipped (see
// valueForms for the forms each value contributes). The caller may wipe the entry
// values afterwards.
func NewMaskTable(entries []MaskEntry) *MaskTable {
	pats, names, standalone, open, since := compileForms(entries)
	t := &MaskTable{names: names, standalone: standalone, open: open, since: since, patterns: len(pats)}
	t.m = newACMatcher(pats)
	for _, p := range pats {
		wipe(p)
	}
	return t
}

// compileForms expands entries into distinct patterns, each with the secret name and
// whether it may only match as a standalone token. When two secrets share a form, a
// substring form beats a standalone one, then a secret that is not open beats an open
// one, then the smaller name wins, so the result does not depend on entry order. A form
// is open only when every secret that has it is, and is known since the newest count
// among the values that have it: a form two values share is from before a thing if either is.
func compileForms(entries []MaskEntry) (pats [][]byte, names []string, standalone, open []bool, since []uint64) {
	byForm := map[string]int{}
	for _, e := range entries {
		forms, short := valueForms(e.Value)
		for _, f := range forms {
			k := string(f)
			if i, ok := byForm[k]; ok {
				since[i] = max(since[i], e.Since)
				switch {
				case standalone[i] != short:
					if !short {
						names[i], standalone[i], open[i] = e.Name, short, e.Open
					}
				case open[i] != e.Open:
					if !e.Open {
						names[i], open[i] = e.Name, false
					}
				case e.Name < names[i]:
					names[i] = e.Name
				}
				wipe(f)
				continue
			}
			byForm[k] = len(pats)
			pats = append(pats, f)
			names = append(names, e.Name)
			standalone = append(standalone, short)
			open = append(open, e.Open)
			since = append(since, e.Since)
		}
	}
	clear(byForm)
	return pats, names, standalone, open, since
}

// The table's describing methods have value receivers so that formatting a
// MaskTable by value is as safe as formatting the pointer.

// String describes the table without revealing anything about the values.
func (t MaskTable) String() string { return fmt.Sprintf("vault.MaskTable{%d patterns}", t.patterns) }

// GoString implements fmt.GoStringer.
func (t MaskTable) GoString() string { return t.String() }

// Format implements fmt.Formatter so no verb walks the internals.
func (t MaskTable) Format(f fmt.State, _ rune) { io.WriteString(f, t.String()) }

// Len reports the number of compiled patterns.
func (t *MaskTable) Len() int { return t.patterns }

// isWordRune reports whether r counts as part of a word for the standalone rule of
// short values: Unicode letters and digits.
func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// acceptor builds the standalone-token filter for text: a short value counts only
// when the characters on both sides of it are not letters or digits.
func (t *MaskTable) acceptor(text []byte, final bool) acceptFunc {
	return func(p int32, start, end int) int {
		if !t.standalone[p] {
			return acceptYes
		}
		if r, _ := utf8.DecodeLastRune(text[:start]); isWordRune(r) {
			return acceptNo
		}
		if !final && !utf8.FullRune(text[end:]) {
			return acceptLater // the next character is not known yet
		}
		if r, _ := utf8.DecodeRune(text[end:]); isWordRune(r) {
			return acceptNo
		}
		return acceptYes
	}
}

// sweep is the masking state that carries over between scans of a stream: the end
// of the last masked region and the name of its last marker.
type sweep struct {
	regEnd int
	last   string
}

type runResult struct {
	out     []byte
	hits    []Hit
	safe    int
	changed bool
	scan    scanResult
}

// run scans text[from:] (text[:from] is look-behind context that was already
// emitted) and masks the union of all accepted occurrences: overlapping occurrences
// form one region, replaced by the marker of each secret that extends the region
// (in order, without repeating a name). Output covers text up to the safe offset;
// it is text itself, sliced, when nothing changed.
func (t *MaskTable) run(text []byte, from int, final bool, sw *sweep, wantHits bool) runResult {
	sr := t.m.scan(text, from, final, t.acceptor(text, final))
	res := runResult{safe: sr.frontier, scan: sr}
	cur := max(from, sw.regEnd) // next byte neither emitted nor hidden
	if len(sr.cands) == 0 && cur == from {
		res.out = text[from:res.safe]
		return res
	}
	slices.SortFunc(sr.cands, func(a, b matchCand) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return b.end - a.end
	})
	out := make([]byte, 0, len(text)-from+16*len(sr.cands))
	for _, c := range sr.cands {
		if c.start >= res.safe {
			break
		}
		name := t.names[c.pat]
		if c.start < sw.regEnd { // overlaps the current region
			// A form of the same secret inside the region tells no new hit, but it may be a
			// newer value's: the hit it falls under is known since the newest of them.
			if wantHits {
				for i := len(res.hits) - 1; i >= 0 && res.hits[i].End > c.start; i-- {
					if res.hits[i].Name == name {
						res.hits[i].Since = max(res.hits[i].Since, t.since[c.pat])
						break
					}
				}
			}
			if c.end > sw.regEnd {
				if name != sw.last {
					out = append(out, Marker(name)...)
					sw.last = name
					if wantHits {
						res.hits = append(res.hits, Hit{Name: name, Start: c.start, End: c.end, Open: t.open[c.pat], Since: t.since[c.pat]})
					}
				}
				sw.regEnd, cur = c.end, c.end
			}
			continue
		}
		out = append(out, text[cur:c.start]...)
		out = append(out, Marker(name)...)
		sw.last, sw.regEnd, cur = name, c.end, c.end
		if wantHits {
			res.hits = append(res.hits, Hit{Name: name, Start: c.start, End: c.end, Open: t.open[c.pat], Since: t.since[c.pat]})
		}
	}
	if cur < res.safe {
		out = append(out, text[cur:res.safe]...)
	}
	res.out, res.changed = out, true
	return res
}

// Mask implements Masker.
func (t *MaskTable) Mask(b []byte) ([]byte, []Hit) {
	if t.patterns == 0 || len(b) == 0 {
		return b, nil
	}
	r := t.run(b, 0, true, &sweep{}, true)
	if eh := t.entityHits(b); len(eh) > 0 {
		hits := append(r.hits, eh...)
		return MaskUnion(b, hits), hits
	}
	return r.out, r.hits
}

// MaskBytes implements Masker.
func (t *MaskTable) MaskBytes(b []byte) []byte {
	if t.patterns == 0 || len(b) == 0 {
		return b
	}
	if hasCharRef(b) {
		out, _ := t.Mask(b)
		return out
	}
	return t.run(b, 0, true, &sweep{}, false).out
}

// MaskString implements Masker.
func (t *MaskTable) MaskString(s string) string {
	if t.patterns == 0 || len(s) == 0 {
		return s
	}
	if strings.Contains(s, "&#") {
		out, hits := t.Mask([]byte(s))
		if len(hits) == 0 {
			return s
		}
		return string(out)
	}
	r := t.run([]byte(s), 0, true, &sweep{}, false)
	if !r.changed {
		return s
	}
	return string(r.out)
}

// MaskUnion replaces the union of the hits in b, which may come from several tables:
// overlapping occurrences form one region, replaced by the marker of each secret that
// extends it (in order, without repeating a name), as one table does within itself.
func MaskUnion(b []byte, sets ...[]Hit) []byte {
	var all []Hit
	for _, s := range sets {
		all = append(all, s...)
	}
	if len(all) == 0 {
		return b
	}
	slices.SortStableFunc(all, func(x, y Hit) int {
		if x.Start != y.Start {
			return x.Start - y.Start
		}
		return y.End - x.End
	})
	out := make([]byte, 0, len(b)+16*len(all))
	cur, regEnd, last := 0, -1, ""
	for _, h := range all {
		if h.Start < 0 || h.End > len(b) || h.Start >= h.End {
			continue
		}
		if h.Start < regEnd {
			if h.End > regEnd {
				if h.Name != last {
					out = append(out, Marker(h.Name)...)
					last = h.Name
				}
				regEnd, cur = h.End, h.End
			}
			continue
		}
		out = append(out, b[cur:h.Start]...)
		out = append(out, Marker(h.Name)...)
		last, regEnd, cur = h.Name, h.End, h.End
	}
	return append(out, b[cur:]...)
}

// MaskJSON implements Masker.
func (t *MaskTable) MaskJSON(v any) any { return maskJSON(t, v) }

// NewStream implements Masker.
func (t *MaskTable) NewStream(w io.Writer) *Stream {
	return &Stream{w: w, table: func() *MaskTable { return t }}
}

func maskJSON(m Masker, v any) any {
	switch x := v.(type) {
	case nil, bool, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return v
	case json.Number:
		return v
	case string:
		return m.MaskString(x)
	case []byte:
		return m.MaskBytes(bytes.Clone(x))
	case json.RawMessage:
		return json.RawMessage(m.MaskBytes(bytes.Clone(x)))
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[m.MaskString(k)] = maskJSON(m, val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = maskJSON(m, val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, val := range x {
			out[m.MaskString(k)] = m.MaskString(val)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, val := range x {
			out[i] = m.MaskString(val)
		}
		return out
	}
	// Structs and other types: through JSON, so nothing is skipped.
	b, err := json.Marshal(v)
	if err != nil {
		return "[unencodable value withheld]"
	}
	var out any
	dec := json.NewDecoder(bytes.NewReader(m.MaskBytes(b)))
	dec.UseNumber()
	if dec.Decode(&out) != nil {
		return "[unencodable value withheld]"
	}
	return maskJSON(m, out)
}

// Stream masks a byte stream written in arbitrary chunks. A value split across
// writes is still masked: the stream holds back the shortest tail that could be the
// start of a value (less than the longest form) until more data or Close decides it.
// Output equals masking the concatenated input in one call.
type Stream struct {
	w      io.Writer
	table  func() *MaskTable
	left   []byte // up to utf8.UTFMax bytes before carry, already handled (look-behind)
	carry  []byte // held back, undecided
	sw     sweep  // regEnd is relative to the start of carry
	err    error
	closed bool
}

// String describes the stream without the held-back bytes. The describing methods
// have value receivers so a Stream formatted by value is redacted too.
func (s Stream) String() string { return "vault.Stream{}" }

// GoString implements fmt.GoStringer without the held-back bytes.
func (s Stream) GoString() string { return s.String() }

// Format implements fmt.Formatter so no verb prints the held-back bytes.
func (s Stream) Format(f fmt.State, _ rune) { io.WriteString(f, s.String()) }

func (s *Stream) step(p []byte, final bool) error {
	from := len(s.left)
	buf := make([]byte, 0, from+len(s.carry)+len(p))
	buf = append(append(append(buf, s.left...), s.carry...), p...)
	defer wipe(buf)
	if s.sw.regEnd > 0 {
		s.sw.regEnd += from
	}
	r := s.table().run(buf, from, final, &s.sw, false)
	s.sw.regEnd = max(0, s.sw.regEnd-r.safe)
	keep := max(0, r.safe-utf8.UTFMax)
	wipe(s.left)
	wipe(s.carry)
	s.left = append(s.left[:0], buf[keep:r.safe]...)
	s.carry = append(s.carry[:0], buf[r.safe:]...)
	if len(r.out) > 0 {
		if _, err := s.w.Write(r.out); err != nil {
			s.err = err
			return err
		}
	}
	return nil
}

// Write implements io.Writer. It reports len(p) once p is accepted; bytes may be
// held back until a later Write or Close.
func (s *Stream) Write(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := s.step(p, false); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close flushes the held-back tail, treating it as the end of the stream. It does
// not close the underlying writer.
func (s *Stream) Close() error {
	if s.closed {
		return s.err
	}
	s.closed = true
	if s.err != nil {
		return s.err
	}
	err := s.step(nil, true)
	wipe(s.left)
	s.left, s.carry = nil, nil
	return err
}

// MaskEntries returns the entries the vault masks for one plaintext of the given
// kind: basic-auth secrets contribute the username, the password and "user:pass";
// TOTP seeds contribute the otpauth URL and the bare seed. The caller wipes them.
func maskEntries(name string, kind Kind, pt []byte) []MaskEntry {
	switch kind {
	case KindBasicAuth:
		u, p, err := splitBasicAuth(pt)
		if err != nil {
			return []MaskEntry{{Name: name, Value: bytes.Clone(pt)}}
		}
		up := make([]byte, 0, len(u)+1+len(p))
		up = append(append(append(up, u...), ':'), p...)
		return []MaskEntry{{Name: name, Value: u, Open: true}, {Name: name, Value: p}, {Name: name, Value: up}}
	case KindUsername:
		return []MaskEntry{{Name: name, Value: bytes.Clone(pt), Open: true}}
	case KindTOTPSeed:
		out := []MaskEntry{{Name: name, Value: bytes.Clone(pt)}}
		for _, seed := range totpSeedParams(pt) {
			out = append(out, MaskEntry{Name: name, Value: seed})
		}
		return out
	}
	return []MaskEntry{{Name: name, Value: bytes.Clone(pt)}}
}

// sinceEntries marks entries as known since the count since (MaskEntry.Since).
func sinceEntries(es []MaskEntry, since uint64) []MaskEntry {
	for i := range es {
		es[i].Since = since
	}
	return es
}

// totpSeedParams extracts the secret= query parameters of an otpauth URL. The parameter's name
// is matched without regard to case, as the code generator reads it: a seed stored as
// "Secret=..." makes codes, so its bare seed is masked too. A URL that gives the parameter more
// than once has every value masked (the generator uses the last).
func totpSeedParams(u []byte) [][]byte {
	s := string(u)
	i := strings.IndexByte(s, '?')
	if i < 0 {
		return nil
	}
	var out [][]byte
	for _, kv := range strings.Split(s[i+1:], "&") {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "secret") && v != "" {
			out = append(out, []byte(v))
		}
	}
	return out
}

// tableLocked returns the mask table for the current state, rebuilding it when the
// generation changed or a retired value expired. Caller holds v.mu (read or write).
func (v *Vault) tableLocked() *MaskTable {
	gen := v.gen.Load()
	now := v.now()
	v.maskMu.Lock()
	defer v.maskMu.Unlock()
	if v.mask != nil && v.maskGen == gen && (v.maskExpiry.IsZero() || now.Before(v.maskExpiry)) {
		return v.mask
	}
	if v.keys == nil {
		return emptyTable
	}
	var entries []MaskEntry
	var expiry time.Time
	for _, name := range v.sortedNames() {
		r := v.records[name]
		if !r.readable {
			continue // one unreadable record must not stop masking of the others
		}
		pt, err := v.keys.open(r.nonce, r.ct, recordAAD(v.vaultID, &r.meta))
		if err != nil {
			continue
		}
		entries = append(entries, sinceEntries(maskEntries(name, r.kind, pt), r.since)...)
		wipe(pt)
	}
	cutoff := now.Add(-RetiredTTL)
	for _, rr := range v.retired {
		if !rr.retiredAt.After(cutoff) {
			continue
		}
		pt, err := v.keys.open(rr.nonce, rr.ct, retiredAAD(v.vaultID, rr))
		if err != nil {
			continue
		}
		entries = append(entries, sinceEntries(maskEntries(rr.name, rr.kind, pt), rr.since)...)
		wipe(pt)
		if exp := rr.retiredAt.Add(RetiredTTL); expiry.IsZero() || exp.Before(expiry) {
			expiry = exp
		}
	}
	t := NewMaskTable(entries)
	for _, e := range entries {
		wipe(e.Value)
	}
	v.mask, v.maskGen, v.maskExpiry = t, gen, expiry
	return t
}

// table returns the current mask table.
func (v *Vault) table() *MaskTable {
	v.maybeRefresh()
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		// Keep masking with the last table (built by Close): fail closed.
		v.maskMu.Lock()
		defer v.maskMu.Unlock()
		if v.mask != nil {
			return v.mask
		}
		return emptyTable
	}
	return v.tableLocked()
}

// Masker returns a Masker that always uses the vault's current values: it rebuilds
// its automaton lazily after any change.
func (v *Vault) Masker() Masker { return liveMasker{v: v} }

type liveMasker struct{ v *Vault }

func (m liveMasker) MaskString(s string) string    { return m.v.table().MaskString(s) }
func (m liveMasker) MaskBytes(b []byte) []byte     { return m.v.table().MaskBytes(b) }
func (m liveMasker) Mask(b []byte) ([]byte, []Hit) { return m.v.table().Mask(b) }
func (m liveMasker) MaskJSON(x any) any            { return maskJSON(m.v.table(), x) }
func (m liveMasker) NewStream(w io.Writer) *Stream {
	return &Stream{w: w, table: m.v.table}
}

var (
	_ Masker = (*MaskTable)(nil)
	_ Masker = liveMasker{}
)
