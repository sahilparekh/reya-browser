package markdown

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// docInfo is a parsed document with hidden content removed and the
// measurements the renderer and the content finder share.
type docInfo struct {
	body    *html.Node
	title   string
	base    *url.URL           // for resolving: <base href> or the page URL
	page    *url.URL           // the page URL, for spotting links to the page itself
	textLen map[*html.Node]int // visible characters below a node
	linkLen map[*html.Node]int // of which inside links
	block   map[*html.Node]bool
	ids     map[string]*html.Node
	labels  map[string]*html.Node // label[for] by id
}

// dropTags are never rendered.
var dropTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true, "svg": true, "canvas": true,
	"iframe": true, "frame": true, "frameset": true, "object": true, "embed": true, "applet": true,
	"audio": true, "video": true, "source": true, "track": true, "map": true, "area": true,
	"link": true, "meta": true, "base": true, "head": true, "title": true, "datalist": true,
	"param": true, "portal": true, "slot-fallback": true,
}

// prepare removes hidden nodes from root and measures what is left.
func prepare(root *html.Node, base *url.URL) *docInfo {
	d := &docInfo{
		textLen: map[*html.Node]int{}, linkLen: map[*html.Node]int{}, block: map[*html.Node]bool{},
		ids: map[string]*html.Node{}, labels: map[string]*html.Node{},
	}
	d.base, d.page = base, base
	d.title = findTitle(root)
	if b := findBase(root); b != "" {
		if u, err := url.Parse(strings.TrimSpace(b)); err == nil {
			if base != nil {
				u = base.ResolveReference(u)
			}
			// Only a web base: any other scheme would be lent to every
			// relative link.
			if u.IsAbs() && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
				d.base = u
			}
		}
	}
	d.body = findBody(root)

	// Hidden content.
	var gone []*html.Node
	preorder(d.body, func(n *html.Node) bool {
		if n != d.body && hidden(n) {
			gone = append(gone, n)
			return false
		}
		return true
	})
	for _, n := range gone {
		if n.Parent != nil {
			n.Parent.RemoveChild(n)
		}
	}
	d.measure()

	// aria-hidden, except on large parts of the page: sites mark the whole
	// page aria-hidden while a dialog is open, and the page is still shown.
	total := d.textLen[d.body]
	gone = gone[:0]
	preorder(d.body, func(n *html.Node) bool {
		if n.Type == html.ElementNode && n != d.body && strings.EqualFold(strings.TrimSpace(attrOf(n, "aria-hidden")), "true") {
			if l := d.textLen[n]; l < 300 || l*5 < total {
				gone = append(gone, n)
				return false
			}
		}
		return true
	})
	if len(gone) > 0 {
		for _, n := range gone {
			if n.Parent != nil {
				n.Parent.RemoveChild(n)
			}
		}
		clear(d.textLen)
		clear(d.linkLen)
		clear(d.block)
		d.measure()
	}
	preorder(d.body, func(n *html.Node) bool {
		if n.Type != html.ElementNode {
			return false
		}
		if id := attrOf(n, "id"); id != "" {
			if _, dup := d.ids[id]; !dup {
				d.ids[id] = n
			}
		}
		if n.Data == "label" {
			if f := attrOf(n, "for"); f != "" {
				if _, dup := d.labels[f]; !dup {
					d.labels[f] = n
				}
			}
		}
		return true
	})
	return d
}

// measure fills textLen, linkLen and block bottom-up.
func (d *docInfo) measure() {
	postorder(d.body, func(n *html.Node) {
		switch n.Type {
		case html.TextNode:
			d.textLen[n] = visibleLen(n.Data)
			return
		case html.ElementNode:
		default:
			return
		}
		t, l, b := 0, 0, blockTags[n.Data] && n.Namespace == ""
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			t += d.textLen[c]
			l += d.linkLen[c]
			b = b || d.block[c]
		}
		if n.Data == "a" {
			l = t
		}
		d.textLen[n], d.linkLen[n] = t, l
		if b {
			d.block[n] = true
		}
	})
}

// visibleLen counts s's characters with whitespace runs counted once.
func visibleLen(s string) int {
	n, sp := 0, true
	for _, r := range s {
		if isSpace(r) {
			if !sp {
				n++
				sp = true
			}
			continue
		}
		sp = false
		n++
	}
	return n
}

func isSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\f', 0xA0:
		return true
	}
	return false
}

// hidden reports whether n is never rendered.
func hidden(n *html.Node) bool {
	switch n.Type {
	case html.CommentNode, html.DoctypeNode, html.RawNode:
		return true
	case html.ElementNode:
	default:
		return false
	}
	if n.Namespace != "" {
		// SVG and MathML: keep math as text, drop drawings.
		return n.Namespace == "svg" && n.Data == "svg"
	}
	if dropTags[n.Data] {
		// Declarative shadow roots are rendered content.
		if n.Data == "template" {
			if _, ok := getAttr(n, "shadowrootmode"); ok {
				return false
			}
			if _, ok := getAttr(n, "shadowroot"); ok {
				return false
			}
		}
		return true
	}
	if v, ok := getAttr(n, "hidden"); ok && !strings.EqualFold(strings.TrimSpace(v), "until-found") {
		return true
	}
	switch n.Data {
	case "input":
		if strings.EqualFold(strings.TrimSpace(attrOf(n, "type")), "hidden") {
			return true
		}
	case "dialog":
		if _, open := getAttr(n, "open"); !open {
			return true
		}
	}
	if s, ok := getAttr(n, "style"); ok && styleHidden(s) {
		return true
	}
	return false
}

// styleHidden reports whether an inline style hides the element.
func styleHidden(s string) bool {
	if !strings.ContainsAny(s, "dvDV") {
		return false
	}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	for _, decl := range strings.Split(b.String(), ";") {
		k, v, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		v = strings.TrimSuffix(v, "!important")
		switch k {
		case "display":
			if v == "none" {
				return true
			}
		case "visibility":
			if v == "hidden" || v == "collapse" {
				return true
			}
		case "content-visibility":
			if v == "hidden" {
				return true
			}
		}
	}
	return false
}

func findBody(root *html.Node) *html.Node {
	var body, htmlEl *html.Node
	preorder(root, func(n *html.Node) bool {
		if body != nil {
			return false
		}
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.Body, atom.Frameset:
				body = n
				return false
			case atom.Html:
				if htmlEl == nil {
					htmlEl = n
				}
			}
		}
		return true
	})
	if body != nil {
		return body
	}
	if htmlEl != nil {
		return htmlEl
	}
	return root
}

func findTitle(root *html.Node) string {
	var title, og, h1 string
	preorder(root, func(n *html.Node) bool {
		if n.Type != html.ElementNode {
			return true
		}
		switch n.Data {
		case "title":
			if title == "" && n.Namespace == "" {
				title = collapse(textOf(n))
			}
			return false
		case "meta":
			if og == "" && (attrOf(n, "property") == "og:title" || attrOf(n, "name") == "og:title") {
				og = collapse(attrOf(n, "content"))
			}
		case "h1":
			if h1 == "" && !hidden(n) {
				h1 = collapse(textOf(n))
			}
		case "svg", "script", "style", "template":
			return false
		}
		return true
	})
	// Not shortened here: run masks the title whole, then cuts it (see maxTitle).
	for _, t := range []string{title, og, h1} {
		if t != "" {
			return cleanRunes(t)
		}
	}
	return ""
}

func findBase(root *html.Node) string {
	var href string
	preorder(root, func(n *html.Node) bool {
		if href != "" {
			return false
		}
		if isTag(n, "base") {
			href = attrOf(n, "href")
		}
		return true
	})
	return href
}

// textOf returns the raw text below n.
func textOf(n *html.Node) string {
	var b strings.Builder
	preorder(n, func(c *html.Node) bool {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
		return c.Type == html.ElementNode || c.Type == html.DocumentNode
	})
	return b.String()
}

// collapse folds whitespace runs to single spaces and trims.
func collapse(s string) string {
	return strings.Join(strings.FieldsFunc(s, isSpace), " ")
}

// cleanRunes drops invisible and control characters that only add noise
// or hide text: zero-width spaces, soft hyphens, byte-order marks, bidi
// controls and C0/C1 controls. Zero-width joiners stay (scripts and emoji
// need them). Invalid UTF-8 becomes U+FFFD.
func cleanRunes(s string) string {
	clean := true
	for i, r := range s {
		if dropRune(r) || (r == utf8.RuneError && !strings.HasPrefix(s[i:], "�")) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i, r := range s {
		if r == utf8.RuneError && !strings.HasPrefix(s[i:], "�") {
			b.WriteRune(utf8.RuneError)
			continue
		}
		if !dropRune(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func dropRune(r rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return false
	case r < 0x20, r >= 0x7F && r < 0xA0:
		return true
	}
	switch r {
	case 0x00AD, 0x200B, 0x2060, 0xFEFF, 0x180E, // soft hyphen, zero-width space, word joiner, BOM, Mongolian vowel separator
		0x200E, 0x200F, 0x061C, // LRM, RLM, ALM
		0x202A, 0x202B, 0x202C, 0x202D, 0x202E, // embeddings and overrides
		0x2066, 0x2067, 0x2068, 0x2069: // isolates
		return true
	}
	return false
}
