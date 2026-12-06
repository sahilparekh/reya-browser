package page

import (
	"encoding/base64"
	"encoding/binary"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/vault"
)

// MinFragment is the shortest piece of a typed secret that is hidden on its
// own: a page (or its requests) may show the start or the end of a value
// ("ends in 4821", a value cut short, a live check sent as it grows).
const MinFragment = 4

// FragmentSet hides, in any text, the pieces of typed secrets: wherever the
// first MinFragment characters of a secret stand, they and the rest of the
// word they are in become "[secret:NAME…]"; wherever its last MinFragment
// characters stand, the word up to and including them becomes
// "[secret:…NAME]"; the whole value becomes "[secret:NAME]" ("[secret]" when
// the name is not known). Values are kept in memory only, per owner (a
// session), until dropped.
//
// How much is hidden around a piece depends on the text alone, never on how
// far the text goes on agreeing with the secret. An agent can put any text
// in front of the masker (a page it wrote, a script result, a title), so a
// label that covered exactly the agreeing characters would answer "is the
// next character X?" and give a typed secret away one character at a time.
// A word here ends at white space, a control character, an unescaped double
// quote, or the end of the text. What the labels can still confirm is a
// guess of the first or the last MinFragment characters, and of the whole
// value; nothing in between. The price: text that follows a piece in the
// same word is hidden with it, and of a secret that itself holds white space
// or a double quote, a piece shown by a page is hidden only up to there.
//
// A piece is found in every spelling the vault masks whole values in
// (vault.SpellingsOf): raw, JSON and \u escapes, HTML entities, Go quoting,
// upper and lower case, percent-encodings in both hex cases and hex, each
// matched one encoded character at a time; and base64, a start from the
// beginning of the value's encoding and an end at each of the three byte
// alignments. A piece of base64 that would start inside a longer encoded
// blob (the value not at a 3-byte boundary of it) is not found.
//
// Labels already in the text ("[secret...]", "[redacted...]") are left as
// they are: no piece is looked for inside one.
//
// Masking is one pass over the text whatever the number of values and
// spellings: each spelling's first and last four characters are looked up at
// every position (a two-byte filter, then a four-byte index); a hit is then
// compared with the whole value, and otherwise widened to its word.
type FragmentSet struct {
	mu     sync.RWMutex
	owners map[string]map[string]string // owner -> value -> name
	idx    *fragIndex
}

// NewFragmentSet returns an empty set.
func NewFragmentSet() *FragmentSet {
	return &FragmentSet{owners: map[string]map[string]string{}}
}

// Add remembers a typed secret, named name ("" when not known), for owner.
func (f *FragmentSet) Add(owner, name, value string) {
	if f == nil || utf8.RuneCountInString(value) < MinFragment {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.owners[owner]
	if o == nil {
		o = map[string]string{}
		f.owners[owner] = o
	}
	if old, ok := o[value]; ok && (old != "" || name == "") {
		return
	}
	o[value] = name
	f.rebuildLocked()
}

// Drop forgets owner's values.
func (f *FragmentSet) Drop(owner string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.owners[owner]; !ok {
		return
	}
	delete(f.owners, owner)
	f.rebuildLocked()
}

func (f *FragmentSet) rebuildLocked() {
	names := map[string]string{}
	for _, o := range f.owners {
		for v, name := range o {
			if old, ok := names[v]; !ok || old == "" {
				names[v] = name
			}
		}
	}
	if len(names) == 0 {
		f.idx = nil
		return
	}
	ix := &fragIndex{byKey: map[uint32][]int{}}
	vals := make([]string, 0, len(names))
	for v := range names {
		vals = append(vals, v)
	}
	sort.Strings(vals)
	for _, v := range vals {
		ix.addValue(v, names[v])
	}
	f.idx = ix
}

// Empty reports whether no value is remembered.
func (f *FragmentSet) Empty() bool {
	if f == nil {
		return true
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.idx == nil
}

// Contains reports whether s holds a piece of a remembered value.
func (f *FragmentSet) Contains(s string) bool {
	if f == nil || len(s) < MinFragment {
		return false
	}
	f.mu.RLock()
	ix := f.idx
	f.mu.RUnlock()
	return ix != nil && len(outsideLabels(s, ix.ranges(s))) > 0
}

// Mask replaces every piece of a remembered value in s with its label.
func (f *FragmentSet) Mask(s string) string {
	if f == nil || len(s) < MinFragment {
		return s
	}
	f.mu.RLock()
	ix := f.idx
	f.mu.RUnlock()
	if ix == nil {
		return s
	}
	rs := outsideLabels(s, ix.ranges(s))
	if len(rs) == 0 {
		return s
	}
	// By start; at one start, the longest first, so it labels the run.
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].start != rs[j].start {
			return rs[i].start < rs[j].start
		}
		return rs[i].end > rs[j].end
	})
	var b strings.Builder
	b.Grow(len(s))
	at := 0
	for i := 0; i < len(rs); {
		first := rs[i]
		start, end := first.start, first.end
		for i++; i < len(rs) && rs[i].start < end; i++ {
			end = max(end, rs[i].end)
		}
		if start < at {
			start = at
		}
		b.WriteString(s[at:start])
		b.WriteString(first.label())
		at = end
	}
	b.WriteString(s[at:])
	return b.String()
}

// MaskBytes is Mask for bytes.
func (f *FragmentSet) MaskBytes(b []byte) []byte {
	if f.Empty() || len(b) < MinFragment {
		return b
	}
	s := string(b)
	if out := f.Mask(s); out != s {
		return []byte(out)
	}
	return b
}

// fragRange is a run of s that is a piece of a value: [start, end) in s, the
// value's name, and which piece (whole, a start, an end).
type fragRange struct {
	start, end int
	name       string
	whole, top bool
}

func (r fragRange) label() string {
	switch {
	case r.name == "":
		return "[secret]"
	case r.whole:
		return "[secret:" + r.name + "]"
	case r.top:
		return "[secret:" + r.name + "…]"
	}
	return "[secret:…" + r.name + "]"
}

// Pattern kinds.
const (
	unitStart = iota // the first characters of a per-character spelling
	unitEnd          // the last characters of one
	b64Start         // the start of the base64 of a text
	b64End           // the end of the base64 of a text's tail at one alignment
)

// fragPattern is one string looked up in the text, and how a hit extends.
type fragPattern struct {
	pat   string
	kind  int
	name  string
	units []string // unitStart, unitEnd: the spelling, one entry per character
	enc   string   // b64Start, b64End: the whole encoding (no padding)
	full  bool     // b64End: enc encodes the whole text
	need  int      // b64Start: how many encoded characters make a piece long enough
}

// fragIndex finds the patterns of every value in one pass.
type fragIndex struct {
	pats   []fragPattern
	filter [1 << 16 / 64]uint64 // first two bytes of some pattern
	byKey  map[uint32][]int     // first four bytes -> patterns
}

func (ix *fragIndex) add(p fragPattern) {
	if len(p.pat) < 4 {
		return
	}
	k2 := uint32(p.pat[0])<<8 | uint32(p.pat[1])
	ix.filter[k2/64] |= 1 << (k2 % 64)
	k4 := binary.BigEndian.Uint32([]byte(p.pat[:4]))
	ix.byKey[k4] = append(ix.byKey[k4], len(ix.pats))
	ix.pats = append(ix.pats, p)
}

func (ix *fragIndex) addValue(v, name string) {
	sp := vault.SpellingsOf(v)
	for _, units := range sp.Units {
		n := len(units)
		if n < MinFragment {
			continue
		}
		ix.add(fragPattern{pat: strings.Join(units[:MinFragment], ""), kind: unitStart, name: name, units: units})
		ix.add(fragPattern{pat: strings.Join(units[n-MinFragment:], ""), kind: unitEnd, name: name, units: units})
	}
	for _, t := range sp.Texts {
		headBytes := len(runeHead(t, MinFragment))
		tailBytes := len(runeTail(t, MinFragment))
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			e := enc.EncodeToString([]byte(t))
			// A start: at least the characters that carry the first
			// MinFragment characters' bits but the last partial one.
			ix.add(fragPattern{pat: e[:min(4, len(e))], kind: b64Start, name: name, enc: e, need: max(4, (headBytes*8-1)/6)})
			// An end: the tails whose length leaves the same remainder
			// mod 3 share the encoding of the text from that alignment on.
			for start := 0; start < 3 && start < len(t); start++ {
				suffix := t[start:]
				te := enc.EncodeToString([]byte(suffix))
				k := tailBytes
				for (len(suffix)-k)%3 != 0 {
					k++
				}
				if k > len(suffix) {
					continue
				}
				l := (k*4 + 2) / 3
				ix.add(fragPattern{pat: te[len(te)-l:], kind: b64End, name: name, enc: te, full: start == 0})
			}
		}
	}
}

// ranges returns the pieces of values in s.
func (ix *fragIndex) ranges(s string) []fragRange {
	var out []fragRange
	for i := 0; i+4 <= len(s); i++ {
		k2 := uint32(s[i])<<8 | uint32(s[i+1])
		if ix.filter[k2/64]&(1<<(k2%64)) == 0 {
			continue
		}
		for _, pi := range ix.byKey[binary.BigEndian.Uint32([]byte(s[i:i+4]))] {
			p := &ix.pats[pi]
			if !strings.HasPrefix(s[i:], p.pat) {
				continue
			}
			if r, ok := p.extend(s, i); ok {
				out = append(out, r)
			}
		}
	}
	return out
}

func isB64(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '-' || c == '_'
}

// wordBreak reports whether the character c, at s[i:], ends a word: white
// space, a control character, or a double quote that is not escaped by a
// backslash (so a label stays inside the JSON or HTML string it is in).
func wordBreak(s string, i int, c rune) bool {
	if c == '"' {
		n := 0
		for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
			n++
		}
		return n%2 == 0
	}
	return unicode.IsSpace(c) || unicode.IsControl(c)
}

// wordEnd returns the end of the word that s[pos:] continues.
func wordEnd(s string, pos int) int {
	for pos < len(s) {
		c, w := utf8.DecodeRuneInString(s[pos:])
		if wordBreak(s, pos, c) {
			break
		}
		pos += w
	}
	return pos
}

// wordStart returns the start of the word that s[:pos] ends.
func wordStart(s string, pos int) int {
	for pos > 0 {
		c, w := utf8.DecodeLastRuneInString(s[:pos])
		if wordBreak(s, pos-w, c) {
			break
		}
		pos -= w
	}
	return pos
}

// extend turns a hit of p at i into the run to hide: exactly the value when
// the text holds all of it, otherwise the hit widened to the end (a start)
// or the beginning (an end) of its word. See FragmentSet for why the run
// never follows the value further than the hit itself.
func (p *fragPattern) extend(s string, i int) (fragRange, bool) {
	switch p.kind {
	case unitStart:
		pos, k := i+len(p.pat), MinFragment
		for k < len(p.units) && strings.HasPrefix(s[pos:], p.units[k]) {
			pos += len(p.units[k])
			k++
		}
		if k == len(p.units) {
			return fragRange{start: i, end: pos, name: p.name, whole: true, top: true}, true
		}
		return fragRange{start: i, end: wordEnd(s, i+len(p.pat)), name: p.name, top: true}, true
	case unitEnd:
		st, end, k := i, i+len(p.pat), MinFragment
		n := len(p.units)
		for k < n && strings.HasSuffix(s[:st], p.units[n-k-1]) {
			st -= len(p.units[n-k-1])
			k++
		}
		if k == n {
			return fragRange{start: st, end: end, name: p.name, whole: true}, true
		}
		return fragRange{start: wordStart(s, i), end: end, name: p.name}, true
	case b64Start:
		pos, j := i+len(p.pat), len(p.pat)
		for pos < len(s) && j < len(p.enc) && s[pos] == p.enc[j] {
			pos++
			j++
		}
		if j < p.need {
			return fragRange{}, false
		}
		if j == len(p.enc) {
			for n := 0; n < 2 && pos < len(s) && s[pos] == '='; n++ {
				pos++
			}
			return fragRange{start: i, end: pos, name: p.name, whole: true, top: true}, true
		}
		return fragRange{start: i, end: wordEnd(s, i+p.need), name: p.name, top: true}, true
	case b64End:
		st, end, covered := i, i+len(p.pat), len(p.pat)
		for n := 0; n < 2 && end < len(s) && s[end] == '='; n++ {
			end++
		}
		for st >= 4 && covered+4 <= len(p.enc) && s[st-4:st] == p.enc[len(p.enc)-covered-4:len(p.enc)-covered] {
			st -= 4
			covered += 4
		}
		if p.full && covered == len(p.enc) {
			return fragRange{start: st, end: end, name: p.name, whole: true}, true
		}
		return fragRange{start: wordStart(s, i), end: end, name: p.name}, true
	}
	return fragRange{}, false
}

// outsideLabels drops the parts of rs that fall inside a label already in s, so a label is
// never cut up. Only the labels the maskers write count ("[secret]", "[secret:NAME]",
// "[secret:NAME…]", "[secret:…NAME]", "[redacted]", NAME a canonical secret name): text a page
// shaped like a label around other characters is masked as usual.
func outsideLabels(s string, rs []fragRange) []fragRange {
	if len(rs) == 0 {
		return rs
	}
	var spans [][2]int
	for _, open := range []string{"[secret", "[redacted"} {
		for i := 0; ; {
			j := strings.Index(s[i:], open)
			if j < 0 {
				break
			}
			a := i + j
			if e, ok := labelAt(s, a); ok && (e < len(s) || strings.HasSuffix(s, "]")) {
				spans = append(spans, [2]int{a, e})
				i = e
				continue
			}
			i = a + len(open)
		}
	}
	if len(spans) == 0 {
		return rs
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	var out []fragRange
	for _, r := range rs {
		parts := []fragRange{r}
		for _, sp := range spans {
			var next []fragRange
			for _, p := range parts {
				if sp[1] <= p.start || sp[0] >= p.end {
					next = append(next, p)
					continue
				}
				if p.start < sp[0] {
					q := p
					q.end, q.whole = sp[0], false
					next = append(next, q)
				}
				if sp[1] < p.end {
					q := p
					q.start, q.whole = sp[1], false
					next = append(next, q)
				}
			}
			parts = next
		}
		out = append(out, parts...)
	}
	return out
}

// labelAt returns the end of the label that starts at s[a:] (see outsideLabels).
func labelAt(s string, a int) (int, bool) {
	rest := s[a:]
	if strings.HasPrefix(rest, "[redacted") {
		const l = "[redacted]"
		if strings.HasPrefix(rest, l) {
			return a + len(l), true
		}
		return len(s), strings.HasPrefix(l, rest)
	}
	i := len("[secret")
	if i == len(rest) {
		return len(s), true
	}
	if rest[i] == ']' {
		return a + i + 1, true
	}
	if rest[i] != ':' {
		return 0, false
	}
	i++
	const ell = "…"
	lead := false
	if strings.HasPrefix(rest[i:], ell) {
		lead, i = true, i+len(ell)
	} else if strings.HasPrefix(ell, rest[i:]) {
		return len(s), true // cut inside the ellipsis
	}
	n := i
	for n < len(rest) && n-i < 64 && (rest[n] >= 'A' && rest[n] <= 'Z' || n > i && (rest[n] >= '0' && rest[n] <= '9' || rest[n] == '_')) {
		n++
	}
	if n == len(rest) {
		return len(s), true // cut inside the name (or before it)
	}
	if n-i < 2 {
		return 0, false
	}
	if !lead && strings.HasPrefix(rest[n:], ell) {
		n += len(ell)
	} else if !lead && strings.HasPrefix(ell, rest[n:]) {
		return len(s), true
	}
	if n == len(rest) {
		return len(s), true
	}
	if rest[n] != ']' {
		return 0, false
	}
	return a + n + 1, true
}

// runeHead returns the first n characters of v ("" when it has fewer).
func runeHead(v string, n int) string {
	i := 0
	for c := 0; c < n; c++ {
		if i >= len(v) {
			return ""
		}
		_, w := utf8.DecodeRuneInString(v[i:])
		i += w
	}
	return v[:i]
}

// runeTail returns the last n characters of v ("" when it has fewer).
func runeTail(v string, n int) string {
	i := len(v)
	for c := 0; c < n; c++ {
		if i <= 0 {
			return ""
		}
		_, w := utf8.DecodeLastRuneInString(v[:i])
		i -= w
	}
	return v[i:]
}
