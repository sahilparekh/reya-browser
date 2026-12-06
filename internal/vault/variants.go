package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Masking thresholds, counted in characters (runes).
const (
	// minMaskRunes: shorter values are never masked (too many false hits).
	minMaskRunes = 4
	// minSubstringRunes: shorter values are masked only as standalone tokens.
	minSubstringRunes = 6
	// minEncodedRunes: values this long also get encoded variants.
	minEncodedRunes = 8
)

func maskLen(v []byte) int {
	if utf8.Valid(v) {
		return utf8.RuneCount(v)
	}
	return len(v)
}

// valueForms returns the byte strings to mask for one value, and whether they may
// only match as standalone tokens.
//
//	< 4 chars   nothing
//	4–5 chars   the raw value, standalone tokens only
//	6–7 chars   raw, JSON-escaped (with and without HTML escaping), lower and upper case
//	≥ 8 chars   also percent-encodings (see percentForms), HTML escapes (see
//	            htmlForms), base64 (std/url, padded or not) and base64 "cores" at the
//	            three byte alignments (a value inside a longer base64 blob, e.g. a
//	            Basic auth header or base64 JSON), each base64 form percent-encoded
//	            (see base64PercentForms), hex in both cases, \uXXXX escapes (alone
//	            and on top of JSON escaping), Go quoting, and what a browser's URL
//	            parser makes of the raw value in a path, query or fragment (see
//	            urlParserForms); and the encodings software stacks on one another
//	            (see nestedForms): a percent-encoding percent-encoded again, JSON
//	            inside a JSON string, JSON percent-encoded, base64 of a
//	            percent-encoding; and the value in UTF-16 and, when it fits, in
//	            windows-1252 (see charsetForms)
func valueForms(v []byte) (forms [][]byte, standalone bool) {
	n := maskLen(v)
	switch {
	case n < minMaskRunes:
		return nil, false
	case n < minSubstringRunes:
		return [][]byte{bytes.Clone(v)}, true
	}
	set := newFormSet()
	s := string(v)
	set.add(s)
	jsonHTML, jsonPlain := jsonEscape(s, true), jsonEscape(s, false)
	set.add(jsonHTML)
	set.add(jsonPlain)
	set.add(strings.ToLower(s))
	set.add(strings.ToUpper(s))
	if n >= minEncodedRunes {
		var percent []string
		for _, e := range percentForms(v) {
			percent = append(percent, e, lowerPercentHex(e))
		}
		for _, e := range urlParserForms(v) {
			percent = append(percent, e, lowerPercentHex(e))
		}
		for _, e := range percent {
			set.add(e)
		}
		for _, e := range nestedForms(s, jsonPlain, jsonHTML, percent) {
			set.add(e)
		}
		for _, e := range charsetForms(s) {
			set.add(e)
		}
		for _, e := range htmlForms(s) {
			set.add(e)
		}
		jsU := unicodeEscape(jsonPlain, false)
		for _, src := range []string{jsonPlain, jsonHTML, s} {
			set.add(unicodeEscape(src, false))
			set.add(unicodeEscape(src, true))
		}
		set.add(goQuoteBody(strconv.Quote(s)))
		set.add(goQuoteBody(strconv.QuoteToASCII(s)))
		set.add(goQuoteBody(fmt.Sprintf("%+q", s)))
		set.add(hex.EncodeToString(v))
		set.add(strings.ToUpper(hex.EncodeToString(v)))
		// btoa(encodeURIComponent(v)) is how scripts base64 text that is not Latin-1.
		uriComponent := percentEncode(v, keepURIComponent, false)
		if uriComponent == s {
			uriComponent = ""
		}
		for _, src := range []string{s, jsonHTML, jsonPlain, jsU, uriComponent} {
			if src == "" {
				continue
			}
			for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
				b64 := []string{enc.EncodeToString([]byte(src)), enc.WithPadding(base64.NoPadding).EncodeToString([]byte(src))}
				for off := 0; off < 3; off++ {
					b64 = append(b64, base64Core([]byte(src), off, enc))
				}
				for _, e := range b64 {
					set.add(e)
					for _, p := range base64PercentForms(e) {
						set.add(p)
					}
				}
			}
		}
	}
	return set.list(len(v)), false
}

// Byte classes kept as-is by the percent-encoders browsers and JavaScript use. Every
// other byte becomes %XX.
func isAlnumByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func keepIn(extra string) func(byte) bool {
	return func(c byte) bool { return isAlnumByte(c) || strings.IndexByte(extra, c) >= 0 }
}

// keepPrintableExcept keeps printable ASCII (0x21–0x7E) except the given bytes: the
// WHATWG URL percent-encode sets are written that way.
func keepPrintableExcept(enc string) func(byte) bool {
	return func(c byte) bool { return c > 0x20 && c < 0x7f && strings.IndexByte(enc, c) < 0 }
}

var (
	keepUnreserved   = keepIn("-_~")                     // kept as-is by every URL position
	keepURIComponent = keepIn("-_.!~*'()")               // JS encodeURIComponent
	keepURI          = keepIn("-_.!~*'();/?:@&=+$,#")    // JS encodeURI
	keepForm         = keepIn("*-._")                    // application/x-www-form-urlencoded (space is '+')
	keepQuerySpecial = keepPrintableExcept("\"#<>'")     // URL query, http(s) URLs
	keepQuery        = keepPrintableExcept("\"#<>")      // URL query, other schemes
	keepPath         = keepPrintableExcept("\"#<>?^`{}") // URL path
	keepPathOld      = keepPrintableExcept("\"#<>?`{}")  // URL path, before '^' joined the set
	keepFragment     = keepPrintableExcept("\"<>`")      // URL fragment
	keepUserinfo     = keepPrintableExcept("\"#<>?^`{}/:;=@[\\]|")
)

// percentForms returns the percent-encodings of v that real software produces: Go's
// url.QueryEscape and url.PathEscape, every byte escaped, JavaScript's
// encodeURIComponent and encodeURI, HTML form encoding (which differs from
// QueryEscape on '*' and '~'), and the sets a browser applies when it serializes a
// URL's query, path, fragment and userinfo. All use upper-case hex; the caller adds
// the lower-case variants.
func percentForms(v []byte) []string {
	return []string{
		url.QueryEscape(string(v)),
		url.PathEscape(string(v)),
		percentAll(v),
		percentEncode(v, keepURIComponent, false),
		percentEncode(v, keepURI, false),
		percentEncode(v, keepForm, true),
		percentEncode(v, keepQuerySpecial, false),
		percentEncode(v, keepQuery, false),
		percentEncode(v, keepPath, false),
		percentEncode(v, keepPathOld, false),
		percentEncode(v, keepFragment, false),
		percentEncode(v, keepUserinfo, false),
	}
}

// nestedForms returns the encodings of a value that software stacks on one another: each
// percent-encoding percent-encoded again (a URL carried in another URL's query, a form field
// holding an encoded value), the JSON escaping escaped again (a JSON document carried in a JSON
// string), and the JSON escapings percent-encoded (JSON in a form field or a query). percent
// holds the value's percent-encodings, in both hex cases. A value none of these encoders changes
// has no forms of its own here.
func nestedForms(s, jsonPlain, jsonHTML string, percent []string) []string {
	set := newFormSet()
	for _, e := range percent {
		if strings.IndexByte(e, '%') < 0 {
			continue
		}
		for _, d := range percentForms([]byte(e)) {
			set.add(d)
			set.add(lowerPercentHex(d))
		}
	}
	for _, j := range []string{jsonPlain, jsonHTML} {
		if j == "" || j == s {
			continue
		}
		set.add(jsonEscape(j, false))
		set.add(jsonEscape(j, true))
		for _, e := range percentForms([]byte(j)) {
			set.add(e)
			set.add(lowerPercentHex(e))
		}
	}
	return set.out
}

// charsetForms returns a value as bytes of the other character encodings a page may send text
// in: UTF-16 in both byte orders (what a script's string is in memory, and what a binary message
// built from one holds) and, for a value with characters outside ASCII that all exist in
// windows-1252 (the encoding of pages that declare ISO-8859-1 or Latin-1), its windows-1252
// bytes and their percent-encodings, which is how a form on such a page sends it.
func charsetForms(s string) []string {
	var le, be []byte
	for _, u := range utf16.Encode([]rune(s)) {
		le = append(le, byte(u), byte(u>>8))
		be = append(be, byte(u>>8), byte(u))
	}
	out := []string{string(le), string(be)}
	if w, ok := windows1252(s); ok {
		out = append(out, string(w))
		for _, e := range percentForms(w) {
			out = append(out, e, lowerPercentHex(e))
		}
	}
	return out
}

// cp1252High maps the characters windows-1252 has in 0x80–0x9F to their bytes; 0xA0–0xFF are
// the same as in Unicode.
var cp1252High = map[rune]byte{
	0x20AC: 0x80, 0x201A: 0x82, 0x0192: 0x83, 0x201E: 0x84, 0x2026: 0x85, 0x2020: 0x86, 0x2021: 0x87,
	0x02C6: 0x88, 0x2030: 0x89, 0x0160: 0x8A, 0x2039: 0x8B, 0x0152: 0x8C, 0x017D: 0x8E,
	0x2018: 0x91, 0x2019: 0x92, 0x201C: 0x93, 0x201D: 0x94, 0x2022: 0x95, 0x2013: 0x96, 0x2014: 0x97,
	0x02DC: 0x98, 0x2122: 0x99, 0x0161: 0x9A, 0x203A: 0x9B, 0x0153: 0x9C, 0x017E: 0x9E, 0x0178: 0x9F,
}

// windows1252 encodes s in windows-1252. ok is false when s is all ASCII (the bytes would be the
// same) or holds a character the encoding lacks.
func windows1252(s string) (out []byte, ok bool) {
	for _, r := range s {
		switch {
		case r < 0x80:
			out = append(out, byte(r))
		case r >= 0xA0 && r <= 0xFF:
			out, ok = append(out, byte(r)), true
		default:
			b, has := cp1252High[r]
			if !has {
				return nil, false
			}
			out, ok = append(out, b), true
		}
	}
	return out, ok
}

func percentEncode(v []byte, keep func(byte) bool, spacePlus bool) string {
	const hexUpper = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(v) * 2)
	for _, c := range v {
		switch {
		case spacePlus && c == ' ':
			b.WriteByte('+')
		case keep(c):
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&15])
		}
	}
	return b.String()
}

// base64PercentForms returns b (a base64 form) as percent-encoders leave it: '+', '/'
// and '=' escaped (encodeURIComponent, URLSearchParams, url.QueryEscape) or only '/'
// escaped (url.PathEscape), in both hex cases. Every other base64 character, and
// every hex digit, is kept by all of them, so hex needs no forms of its own.
func base64PercentForms(b string) []string {
	if strings.IndexAny(b, "+/=") < 0 {
		return nil
	}
	all := strings.NewReplacer("+", "%2B", "/", "%2F", "=", "%3D").Replace(b)
	out := []string{all, lowerPercentHex(all)}
	if strings.IndexByte(b, '/') >= 0 {
		slash := strings.ReplaceAll(b, "/", "%2F")
		out = append(out, slash, lowerPercentHex(slash))
	}
	return out
}

// URL parser states a value can start in (http and https URLs).
const (
	inPath = iota
	inQuery
	inFragment
)

// urlParserForms returns what a browser's URL parser (WHATWG, special schemes) makes
// of the raw value when a page concatenates it into a URL's path, query or fragment:
// tabs and newlines are dropped, '\' in the path becomes '/', '?' and '#' start the
// query and fragment (each with its own percent-encode set; the path's with and
// without '^'), non-ASCII becomes UTF-8 %XX, and "." and ".." path segments (also
// spelt with %2e) are removed with the segment they pop. Path forms are taken in four
// contexts (the value starting a new segment or continuing one, ending one or not);
// each keeps only the value's own contribution. Since a request URL carries no
// fragment, the part before a '#' is a form too, and a value at the end of a URL is
// also taken with its trailing spaces and controls trimmed.
func urlParserForms(v []byte) []string {
	if !bytes.ContainsFunc(v, func(r rune) bool { return r > 0x7f || !keepUnreserved(byte(r)) }) {
		return nil // every position keeps the value as it is
	}
	s := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(string(v), "�"))
	if s == "" {
		return nil
	}
	set := newFormSet()
	for _, pathSet := range []string{"\"#<>?^`{}", "\"#<>?`{}"} {
		p := urlParser{path: keepPrintableExcept(pathSet)}
		for _, pre := range []string{"/", "/a"} {
			for _, suf := range []string{"/z", "z"} {
				full, noFrag := p.parse(inPath, pre+s+suf)
				set.add(trimContext(full, pre, suf))
				set.add(trimContext(noFrag, pre, suf))
			}
		}
	}
	p := urlParser{path: keepPath}
	for _, st := range []int{inQuery, inFragment} {
		full, noFrag := p.parse(st, s)
		set.add(full)
		set.add(noFrag)
		if t := strings.TrimRight(s, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x0b\x0c\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f "); t != s {
			full, _ := p.parse(st, t)
			set.add(full)
		}
	}
	return set.out
}

// trimContext removes the context parse added around the value: as much of pre as
// the output still starts with, and of suf as it still ends with. A dot segment can
// eat part of either; trimming less of a context only shortens the form.
func trimContext(out, pre, suf string) string {
	i := 0
	for i < len(pre) && i < len(out) && out[i] == pre[i] {
		i++
	}
	out = out[i:]
	j := 0
	for j < len(suf) && j < len(out) && out[len(out)-1-j] == suf[len(suf)-1-j] {
		j++
	}
	return out[:len(out)-j]
}

// urlParser is the part of the WHATWG URL parser after the host, for http(s) URLs.
type urlParser struct {
	path func(byte) bool // bytes the path keeps
}

// parse serializes in, starting in state st, and returns the serialization and the
// same without the fragment. in has no tabs or newlines; from inPath it starts with
// the path's leading '/'.
func (p urlParser) parse(st int, in string) (full, noFrag string) {
	start := st
	var segs []string
	var buf, query, frag strings.Builder
	hasQuery, hasFrag := false, false
	endSegment := func(sep bool) {
		b := buf.String()
		buf.Reset()
		switch {
		case isDoubleDot(b):
			if len(segs) > 0 {
				segs = segs[:len(segs)-1]
			}
			if !sep {
				segs = append(segs, "")
			}
		case isSingleDot(b):
			if !sep {
				segs = append(segs, "")
			}
		default:
			segs = append(segs, b)
		}
	}
	i := 0
	if st == inPath && i < len(in) && (in[i] == '/' || in[i] == '\\') {
		i++ // path start state
	}
	for ; i < len(in); i++ {
		c := in[i]
		switch st {
		case inPath:
			switch c {
			case '/', '\\':
				endSegment(true)
			case '?':
				endSegment(false)
				st, hasQuery = inQuery, true
			case '#':
				endSegment(false)
				st, hasFrag = inFragment, true
			default:
				percentByte(&buf, c, p.path)
			}
		case inQuery:
			if c == '#' {
				st, hasFrag = inFragment, true
				continue
			}
			percentByte(&query, c, keepQuerySpecial)
		default:
			percentByte(&frag, c, keepFragment)
		}
	}
	var out strings.Builder
	switch start {
	case inPath:
		if st == inPath {
			endSegment(false)
		}
		out.WriteString("/" + strings.Join(segs, "/"))
		if hasQuery {
			out.WriteString("?" + query.String())
		}
	case inQuery:
		out.WriteString(query.String())
	}
	noFrag = out.String()
	if hasFrag {
		out.WriteString("#")
	}
	out.WriteString(frag.String())
	return out.String(), noFrag
}

func percentByte(b *strings.Builder, c byte, keep func(byte) bool) {
	const hexUpper = "0123456789ABCDEF"
	if keep(c) {
		b.WriteByte(c)
		return
	}
	b.WriteByte('%')
	b.WriteByte(hexUpper[c>>4])
	b.WriteByte(hexUpper[c&15])
}

func isSingleDot(s string) bool { return s == "." || strings.EqualFold(s, "%2e") }

func isDoubleDot(s string) bool {
	switch strings.ToLower(s) {
	case "..", ".%2e", "%2e.", "%2e%2e":
		return true
	}
	return false
}

// htmlForms returns the HTML escapings of s: Go's html.EscapeString and its common
// spellings with named or hex entities, every special as a named entity, and what a
// browser's DOM serialization (innerHTML, outerHTML) produces for a text node (only
// & < > and no-break space) and for an attribute value (& " and no-break space,
// newer browsers also < >).
func htmlForms(s string) []string {
	he := html.EscapeString(s) // escapes <>&'" as &lt; &gt; &amp; &#39; &#34;
	alt := strings.NewReplacer("&#34;", "&quot;", "&#39;", "&#x27;").Replace(he)
	forms := []string{
		he,
		alt,
		strings.NewReplacer("&#39;", "&apos;").Replace(alt),
		htmlEscapeAll(s),
	}
	dom := []*strings.Replacer{
		strings.NewReplacer("&", "&amp;", "\u00a0", "&nbsp;", "<", "&lt;", ">", "&gt;"),                // text node
		strings.NewReplacer("&", "&amp;", "\u00a0", "&nbsp;", `"`, "&quot;"),                           // attribute
		strings.NewReplacer("&", "&amp;", "\u00a0", "&nbsp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;"), // attribute, newer
		strings.NewReplacer("&", "&amp;", "\u00a0", "&nbsp;", " ", "&nbsp;", "<", "&lt;", ">", "&gt;"), // text, spaces kept as nbsp
		strings.NewReplacer("&", "&amp;", "\u00a0", "&nbsp;", " ", "&nbsp;", `"`, "&quot;"),            // attribute, spaces kept as nbsp
		strings.NewReplacer("&", "&amp;", "\u00a0", "&nbsp;", " ", "&nbsp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;"),
	}
	hasSpace := strings.IndexByte(s, ' ') >= 0
	for i, r := range dom {
		if i >= 3 && !hasSpace {
			break
		}
		forms = append(forms, r.Replace(s))
	}
	return forms
}

type formSet struct {
	seen map[string]bool
	out  []string
}

func newFormSet() *formSet { return &formSet{seen: map[string]bool{}} }

func (f *formSet) add(s string) {
	if s == "" || f.seen[s] {
		return
	}
	f.seen[s] = true
	f.out = append(f.out, s)
}

// list returns the forms, dropping any shorter than the raw value's floor so an
// encoding can never produce a pattern that over-masks.
func (f *formSet) list(rawLen int) [][]byte {
	out := make([][]byte, 0, len(f.out))
	for _, s := range f.out {
		if len(s) < minSubstringRunes || len(s) < min(rawLen, minEncodedRunes) {
			continue
		}
		out = append(out, []byte(s))
	}
	return out
}

func jsonEscape(s string, escapeHTML bool) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(escapeHTML)
	if enc.Encode(s) != nil {
		return ""
	}
	out := bytes.TrimSuffix(b.Bytes(), []byte("\n"))
	if len(out) < 2 {
		return ""
	}
	return string(out[1 : len(out)-1])
}

func percentAll(v []byte) string {
	const hexUpper = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(v) * 3)
	for _, c := range v {
		b.WriteByte('%')
		b.WriteByte(hexUpper[c>>4])
		b.WriteByte(hexUpper[c&15])
	}
	return b.String()
}

// lowerPercentHex lower-cases the hex digits of %XX escapes only.
func lowerPercentHex(s string) string {
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			for j := i + 1; j <= i+2; j++ {
				if b[j] >= 'A' && b[j] <= 'F' {
					b[j] += 'a' - 'A'
				}
			}
			i += 2
		}
	}
	return string(b)
}

// htmlEscapeAll escapes the HTML specials as named entities: &quot; &apos; &lt; &gt; &amp;.
func htmlEscapeAll(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}

// unicodeEscape replaces every non-ASCII rune with \uXXXX (UTF-16, surrogate pairs
// above the BMP), as JSON encoders that escape non-ASCII do.
func unicodeEscape(s string, upper bool) string {
	format := "\\u%04x"
	if upper {
		format = "\\u%04X"
	}
	var b strings.Builder
	changed := false
	for _, r := range s {
		switch {
		case r < 0x80:
			b.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&b, format, 0xD800+(r>>10))
			fmt.Fprintf(&b, format, 0xDC00+(r&0x3FF))
			changed = true
		default:
			fmt.Fprintf(&b, format, r)
			changed = true
		}
	}
	if !changed {
		return ""
	}
	return b.String()
}

func goQuoteBody(q string) string {
	if len(q) < 2 {
		return ""
	}
	return q[1 : len(q)-1]
}

// base64Core returns the part of the base64 encoding of v that does not depend on
// the bytes around it, when v starts off bytes (0, 1 or 2) after a 3-byte boundary
// of a longer encoded stream. Characters that mix in bits of the neighbouring bytes,
// at either end, are dropped.
func base64Core(v []byte, off int, enc *base64.Encoding) string {
	buf := make([]byte, off+len(v))
	copy(buf[off:], v)
	full := enc.WithPadding(base64.NoPadding).EncodeToString(buf)
	startBits, endBits := off*8, (off+len(v))*8
	start := (startBits + 5) / 6 // first char made only of v's bits
	end := endBits / 6           // chars past this mix in the following bytes
	if end <= start || end > len(full) {
		return ""
	}
	return full[start:end]
}
