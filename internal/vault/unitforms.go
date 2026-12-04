package vault

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Spellings are the ways a value is spelt in the outputs a masker sees, for
// matching pieces of it (a start or an end) as well as the whole: the same
// encodings valueForms masks the whole value in, taken one character at a
// time.
type Spellings struct {
	// Units holds one entry per spelling that encodes each character on its
	// own (raw, JSON, HTML entities, \u escapes, Go quoting, upper and lower
	// case, percent-encodings in both hex cases, hex): Units[i][j] is how the
	// j-th character of the value is spelt in spelling i. The spellings are
	// distinct.
	Units [][]string
	// Texts are the texts whose base64 encodings are spellings too: the value
	// and its JSON escapings (base64 does not encode characters one by one).
	Texts []string
}

// SpellingsOf returns the spellings of v.
func SpellingsOf(v string) Spellings {
	runes := []rune(v)
	var sp Spellings
	seen := map[string]bool{}
	add := func(enc func(r rune) string) {
		units := make([]string, len(runes))
		for i, r := range runes {
			units[i] = enc(r)
			if units[i] == "" {
				return
			}
		}
		key := strings.Join(units, "\x00")
		if seen[key] {
			return
		}
		seen[key] = true
		sp.Units = append(sp.Units, units)
	}
	raw := func(r rune) string { return string(r) }
	jsonHTML := func(r rune) string { return jsonEscape(string(r), true) }
	jsonPlain := func(r rune) string { return jsonEscape(string(r), false) }
	add(raw)
	add(jsonHTML)
	add(jsonPlain)
	add(func(r rune) string { return strings.ToLower(string(r)) })
	add(func(r rune) string { return strings.ToUpper(string(r)) })
	for _, keep := range []func(byte) bool{nil, keepURIComponent, keepURI, keepQuerySpecial, keepQuery, keepPath, keepPathOld, keepFragment, keepUserinfo} {
		for _, lower := range []bool{false, true} {
			add(func(r rune) string {
				var e string
				if keep == nil {
					e = percentAll([]byte(string(r)))
				} else {
					e = percentEncode([]byte(string(r)), keep, false)
				}
				if lower {
					e = lowerPercentHex(e)
				}
				return e
			})
		}
	}
	for _, lower := range []bool{false, true} {
		for _, f := range []func(string) string{url.QueryEscape, url.PathEscape, func(s string) string { return percentEncode([]byte(s), keepForm, true) }} {
			add(func(r rune) string {
				e := f(string(r))
				if lower {
					e = lowerPercentHex(e)
				}
				return e
			})
		}
	}
	html := []func(string) string{
		func(s string) string { return htmlForms(s)[0] },
		func(s string) string { return htmlForms(s)[1] },
		func(s string) string { return htmlForms(s)[2] },
		htmlEscapeAll,
		strings.NewReplacer("&", "&amp;", " ", "&nbsp;", "<", "&lt;", ">", "&gt;").Replace,
		strings.NewReplacer("&", "&amp;", " ", "&nbsp;", `"`, "&quot;").Replace,
		strings.NewReplacer("&", "&amp;", " ", "&nbsp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;").Replace,
		strings.NewReplacer("&", "&amp;", " ", "&nbsp;", " ", "&nbsp;", "<", "&lt;", ">", "&gt;").Replace,
		strings.NewReplacer("&", "&amp;", " ", "&nbsp;", " ", "&nbsp;", `"`, "&quot;").Replace,
	}
	for _, h := range html {
		add(func(r rune) string { return h(string(r)) })
	}
	for _, src := range []func(rune) string{raw, jsonPlain, jsonHTML} {
		for _, upper := range []bool{false, true} {
			add(func(r rune) string {
				e := src(r)
				if u := unicodeEscape(e, upper); u != "" {
					return u
				}
				return e
			})
		}
	}
	add(func(r rune) string { return goQuoteBody(strconv.Quote(string(r))) })
	add(func(r rune) string { return goQuoteBody(strconv.QuoteToASCII(string(r))) })
	add(func(r rune) string { return goQuoteBody(fmt.Sprintf("%+q", string(r))) })
	add(func(r rune) string { return hex.EncodeToString([]byte(string(r))) })
	add(func(r rune) string { return strings.ToUpper(hex.EncodeToString([]byte(string(r)))) })
	texts := map[string]bool{}
	for _, t := range []string{v, jsonEscape(v, true), jsonEscape(v, false)} {
		if t != "" && !texts[t] {
			texts[t] = true
			sp.Texts = append(sp.Texts, t)
		}
	}
	return sp
}
