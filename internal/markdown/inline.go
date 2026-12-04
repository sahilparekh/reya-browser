package markdown

import (
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

type inlMode uint8

const (
	inlNormal    inlMode = iota // a paragraph
	inlHeading                  // one line (headings, terms)
	inlCell                     // one line, table cell
	inlPlainLink                // one line, no markup (link text for Links)
)

// inline builds the text of one paragraph (or heading, cell, link text):
// whitespace collapsed, Markdown escaped, markup added around inline
// elements. Next to the Markdown it keeps the run's plain text (what the
// page shows, without markup or escapes), so Options.Mask can look for a
// value across element boundaries and Markdown escapes.
type inline struct {
	r       *renderer
	mode    inlMode
	b       strings.Builder // Markdown
	p       strings.Builder // plain text
	pending bool            // whitespace seen since the last content
	lead    bool            // whitespace seen before any content
	started bool
	lastSep bool
	inLink  bool
	maxRef  int
	nest    int // nested markup (emphasis, links) around this run
}

// maxInlineNest bounds nested emphasis: deeper markup is written as plain
// text, so nested elements cost no repeated copying.
const maxInlineNest = 16

func (r *renderer) newInline(m inlMode) *inline { return &inline{r: r, mode: m} }

func (in *inline) plain() bool { return in.r.plain || in.mode == inlPlainLink }

func (in *inline) oneLine() bool { return in.mode != inlNormal }

func (in *inline) space() {
	if in.started {
		in.pending = true
	} else {
		in.lead = true
	}
}

// put appends md (Markdown) and its plain-text form after any pending
// space.
func (in *inline) put(md, pl string) {
	if md == "" && pl == "" {
		return
	}
	if in.pending && in.started {
		in.b.WriteByte(' ')
		in.p.WriteByte(' ')
	}
	in.pending = false
	in.b.WriteString(md)
	in.p.WriteString(pl)
	in.started = true
	in.lastSep = false
}

// sep appends a separator (such as "; " between list items in a cell),
// once, and never at the start.
func (in *inline) sep(s string) {
	if !in.started || in.lastSep {
		return
	}
	in.b.WriteString(s)
	in.p.WriteString(s)
	in.pending = false
	in.lastSep = true
}

// text appends page text.
func (in *inline) text(s string) {
	if s == "" {
		return
	}
	s = cleanRunes(s)
	fields := strings.FieldsFunc(s, isSpace)
	if len(fields) == 0 {
		if s != "" {
			in.space()
		}
		return
	}
	if isSpace(firstRune(s)) {
		in.space()
	}
	t := strings.Join(fields, " ")
	md := t
	if !in.plain() {
		md = escapeText(t, false)
	}
	in.put(md, t)
	if isSpace(lastRune(s)) {
		in.space()
	}
}

func firstRune(s string) rune {
	for _, r := range s {
		return r
	}
	return 0
}

func lastRune(s string) rune {
	r := []rune(s[max(0, len(s)-4):])
	if len(r) == 0 {
		return 0
	}
	return r[len(r)-1]
}

func (in *inline) newline() {
	if in.oneLine() {
		in.space()
		return
	}
	in.b.WriteByte('\n')
	in.p.WriteByte('\n')
	in.pending = false
	in.started = true
	in.lastSep = false
}

// done returns the Markdown, the plain text and the highest reference
// number used. With Options.Mask set, the mask runs on the plain text;
// when it changes anything, the run is written from the masked plain text
// (its links and emphasis are lost, its value is not shown).
func (in *inline) done() (string, string, int) {
	md, pl := in.b.String(), in.p.String()
	if in.oneLine() {
		md = strings.TrimSpace(strings.Join(strings.Fields(md), " "))
		pl = strings.TrimSpace(strings.Join(strings.Fields(pl), " "))
	}
	ref := in.maxRef
	if mask := in.r.o.Mask; mask != nil && pl != "" {
		if m := mask(pl); m != pl {
			pl, md, ref = m, m, 0
			if !in.plain() {
				md = escapeText(m, false)
			}
		}
	}
	return md, pl, ref
}

func (in *inline) children(n *html.Node, depth int) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		in.node(c, depth+1)
	}
}

// wrap renders n's children and puts open/close around them.
func (in *inline) wrap(n *html.Node, depth int, open, close string) {
	if in.nest >= maxInlineNest {
		in.children(n, depth)
		return
	}
	sub := in.r.newInline(in.mode)
	sub.nest = in.nest + 1
	sub.inLink = in.inLink
	sub.children(n, depth)
	s, pl, ref := sub.done()
	in.maxRef = max(in.maxRef, ref)
	if sub.lead {
		in.space()
	}
	if s, pl = strings.TrimSpace(s), strings.TrimSpace(pl); s != "" {
		if in.plain() {
			in.put(s, pl)
		} else {
			in.put(open+s+close, pl)
		}
	}
	if sub.pending {
		in.space()
	}
}

// inlineText renders n's children as one inline run.
func (r *renderer) inlineText(n *html.Node, m inlMode, depth int) (string, int) {
	in := r.newInline(m)
	in.children(n, depth)
	md, _, ref := in.done()
	return md, ref
}

func (in *inline) node(n *html.Node, depth int) {
	r := in.r
	if r.dropped(n) {
		return
	}
	switch n.Type {
	case html.TextNode:
		in.text(n.Data)
		return
	case html.ElementNode:
	default:
		return
	}
	if depth > maxRenderDepth {
		in.text(textOf(n))
		return
	}
	if n.Namespace != "" {
		if n.Namespace == "math" && n.Data == "math" {
			if alt := collapse(attrOf(n, "alttext")); alt != "" {
				in.text(" " + alt + " ")
				return
			}
		}
		in.children(n, depth)
		return
	}
	switch n.Data {
	case "br":
		in.newline()
	case "wbr":
	case "img":
		alt := r.m(cleanRunes(collapse(attrOf(n, "alt"))))
		if alt == "" {
			return
		}
		switch {
		case in.inLink:
			in.text(alt)
		case in.plain():
			in.put("[image: "+alt+"]", alt)
		default:
			s := "![" + escapeText(alt, false) + "]"
			if r.o.ImageURLs {
				if src, ok := r.resolve(attrOf(n, "src"), false); ok && len(src) <= MaxURLChars {
					s += "(" + src + ")"
				}
			}
			in.space()
			in.put(s, alt)
			in.space()
		}
	case "a":
		in.link(n, depth)
	case "code", "kbd", "samp", "tt":
		var b strings.Builder
		preorder(n, func(c *html.Node) bool {
			if r.dropped(c) {
				return false
			}
			if c.Type == html.TextNode {
				b.WriteString(c.Data)
			}
			return true
		})
		raw := b.String()
		s := collapse(cleanRunes(raw))
		if s == "" {
			if raw != "" {
				in.space()
			}
			return
		}
		if isSpace(firstRune(raw)) {
			in.space()
		}
		if in.plain() {
			in.put(s, s)
		} else {
			fence := strings.Repeat("`", longestRun(s, '`')+1)
			md := s
			if s[0] == '`' || s[len(s)-1] == '`' {
				md = " " + s + " "
			}
			in.put(fence+md+fence, s)
		}
		if isSpace(lastRune(raw)) {
			in.space()
		}
	case "em", "i", "cite", "dfn", "var":
		in.wrap(n, depth, "*", "*")
	case "strong", "b":
		in.wrap(n, depth, "**", "**")
	case "del", "s", "strike":
		in.wrap(n, depth, "~~", "~~")
	case "q":
		in.wrap(n, depth, "“", "”")
	case "input", "select", "textarea", "button":
		if in.mode == inlPlainLink || in.inLink {
			if n.Data == "button" {
				in.children(n, depth)
			}
			return
		}
		if s := r.controlInline(n); s != "" {
			in.put(s, unescape(s[1:len(s)-1]))
		}
	case "li":
		in.sep("; ")
		in.space()
		in.children(n, depth)
		in.space()
	case "tr":
		in.sep("; ")
		in.children(n, depth)
	case "td", "th":
		in.sep(", ")
		in.children(n, depth)
		in.space()
	case "hr":
		in.space()
	default:
		if blockTags[n.Data] {
			in.space()
			in.children(n, depth)
			in.space()
			return
		}
		in.children(n, depth)
	}
}

// link renders an a element.
func (in *inline) link(n *html.Node, depth int) {
	r := in.r
	if in.inLink {
		in.children(n, depth)
		return
	}
	sub := r.newInline(in.mode)
	if sub.mode == inlNormal {
		sub.mode = inlHeading // link text is one line
	}
	sub.inLink = true
	sub.nest = in.nest + 1
	sub.children(n, depth)
	text, pl, _ := sub.done()
	if sub.lead {
		in.space()
	}
	if text == "" {
		for _, k := range []string{"aria-label", "title"} {
			if v := r.m(cleanRunes(collapse(attrOf(n, k)))); v != "" {
				text, pl = v, v
				if !in.plain() {
					text = escapeText(v, false)
				}
				break
			}
		}
	}
	if text != "" {
		href, ok := r.href(n)
		switch {
		case !ok || in.plain() || r.o.LinkMode == LinksNone:
			in.put(text, pl)
		case len(href) > MaxURLChars:
			// A URL this long would use the budget on its own; the text
			// stays and says the link was left out.
			in.put(text+" [long URL omitted]", pl)
		case r.o.LinkMode == LinksReference:
			i := r.links.ref(href, text)
			in.maxRef = max(in.maxRef, i)
			in.put("["+text+"]["+strconv.Itoa(i)+"]", pl)
		default:
			in.put("["+text+"]("+href+")", pl)
		}
	}
	if sub.pending {
		in.space()
	}
}
