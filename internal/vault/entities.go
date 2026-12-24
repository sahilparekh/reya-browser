package vault

import (
	"bytes"
	"unicode"
	"unicode/utf8"
)

// hasCharRef reports whether b holds the start of a numeric character reference.
func hasCharRef(b []byte) bool { return bytes.Contains(b, []byte("&#")) }

// entityHits finds values written with HTML character references that the listed spellings
// (see htmlForms) do not cover: a numeric reference may carry any number of leading zeros, be
// decimal or hexadecimal in either case, stand for any character and lack its semicolon. The
// text is decoded once, references replaced by their characters, and looked through again; a
// value found across a decoded reference is reported at its place in b. Text with no "&#" is
// not looked at twice.
func (t *MaskTable) entityHits(b []byte) []Hit {
	if t.patterns == 0 || !hasCharRef(b) {
		return nil
	}
	dec, from, to := decodeCharRefs(b)
	if dec == nil {
		return nil
	}
	r := t.run(dec, 0, true, &sweep{}, true)
	var out []Hit
	for _, h := range r.hits {
		if h.Start >= h.End || h.End > len(dec) {
			continue
		}
		s, e := from[h.Start], to[h.End-1]
		if e-s == h.End-h.Start {
			continue // no reference inside: the plain pass found it
		}
		out = append(out, Hit{Name: h.Name, Start: s, End: e, Open: h.Open, Since: h.Since})
	}
	return out
}

var namedRefs = []struct {
	name string
	r    rune
}{{"amp;", '&'}, {"lt;", '<'}, {"gt;", '>'}, {"quot;", '"'}, {"apos;", '\''}, {"nbsp;", 0xa0}}

// decodeCharRefs returns b with its character references decoded, and for each decoded byte
// where its source starts (from) and ends (to) in b. It returns nil when b holds no numeric
// reference that decodes.
func decodeCharRefs(b []byte) (dec []byte, from, to []int) {
	dec = make([]byte, 0, len(b))
	from = make([]int, 0, len(b))
	to = make([]int, 0, len(b))
	found := false
	for i := 0; i < len(b); {
		if b[i] == '&' {
			if r, n, numeric := charRef(b[i:]); n > 0 {
				var buf [utf8.UTFMax]byte
				k := utf8.EncodeRune(buf[:], r)
				for j := 0; j < k; j++ {
					dec = append(dec, buf[j])
					from = append(from, i)
					to = append(to, i+n)
				}
				i += n
				found = found || numeric
				continue
			}
		}
		dec = append(dec, b[i])
		from = append(from, i)
		to = append(to, i+1)
		i++
	}
	if !found {
		return nil, nil, nil
	}
	return dec, from, to
}

// charRef decodes the character reference b starts with: the character, the bytes it takes and
// whether it is a numeric one. n is 0 when b does not start with a reference.
func charRef(b []byte) (r rune, n int, numeric bool) {
	if len(b) < 3 || b[0] != '&' {
		return 0, 0, false
	}
	if b[1] != '#' {
		for _, nr := range namedRefs {
			if len(b) > len(nr.name) && string(b[1:1+len(nr.name)]) == nr.name {
				return nr.r, 1 + len(nr.name), false
			}
		}
		return 0, 0, false
	}
	i, base := 2, 10
	if b[i] == 'x' || b[i] == 'X' {
		i, base = 3, 16
	}
	start, v := i, 0
	for ; i < len(b); i++ {
		c, d := b[i], -1
		switch {
		case c >= '0' && c <= '9':
			d = int(c - '0')
		case base == 16 && c >= 'a' && c <= 'f':
			d = int(c-'a') + 10
		case base == 16 && c >= 'A' && c <= 'F':
			d = int(c-'A') + 10
		}
		if d < 0 {
			break
		}
		if v = v*base + d; v > utf8.MaxRune {
			return 0, 0, false
		}
	}
	if i == start || v == 0 || !utf8.ValidRune(rune(v)) {
		return 0, 0, false
	}
	if i < len(b) && b[i] == ';' {
		i++
	}
	return rune(v), i, true
}

// WeakValue reports why a value is easy to guess, or "" when it is not plainly so: it is
// shorter than 12 characters, or is one lowercase word. The masking that hides a value where a
// page shows it answers whether a text holds the value, so a value an attacker can list is one
// the attacker can find (see docs/secrets.md); the text never repeats the value.
func WeakValue(v []byte) string {
	n := utf8.RuneCount(v)
	if n == 0 {
		return ""
	}
	digits, lower := true, true
	for _, c := range v {
		if c < '0' || c > '9' {
			digits = false
		}
		if c < 'a' || c > 'z' {
			lower = false
		}
	}
	switch {
	case digits && n < 12:
		return "it is fewer than 12 digits"
	case n < 12:
		return "it is shorter than 12 characters"
	case lower && n < 20:
		return "it is one lowercase word"
	}
	return ""
}

// Unguessable reports whether a value of the given kind is far too long and mixed to be found by
// listing candidates, however many calls that takes: 20 characters or more, letters and digits,
// at least ten different characters. It is stricter than an empty [WeakOf], which also passes a
// 12-character password a person chose. A user name or a TOTP seed never counts.
func Unguessable(kind Kind, value []byte) bool {
	switch kind {
	case KindUsername, KindTOTPSeed:
		return false
	case KindBasicAuth:
		_, p, err := splitBasicAuth(value)
		if err != nil {
			return false
		}
		value = p
	}
	letters, digits := false, false
	seen := map[rune]bool{}
	for _, c := range string(value) {
		letters = letters || unicode.IsLetter(c)
		digits = digits || unicode.IsDigit(c)
		seen[c] = true
	}
	return utf8.RuneCount(value) >= 20 && letters && digits && len(seen) >= 10
}

// WeakWarning is the one-line warning for a secret whose value WeakValue calls easy to guess.
func WeakWarning(name, why string) string {
	return "secret " + name + " is easy to guess (" + why + "): hiding it from an agent that guesses is not promised, and repeated right guesses lock it (see docs/secrets.md, Guessing)"
}
