package markdown

import (
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// maxRenderDepth bounds the renderer's recursion. Parsed documents are at
// most 512 deep; a hand-built tree passed to ConvertNode may be deeper, and
// below this depth only its text is kept.
const maxRenderDepth = 600

type kind uint8

const (
	kPara kind = iota
	kHeading
	kList
	kQuote
	kCode
	kTable
	kRule
	kForm
)

// block is one top-level piece of output; blocks are joined by blank lines.
type block struct {
	text   string
	kind   kind
	fence  string // closing fence of a code block
	maxRef int    // highest reference number used (LinksReference)
}

type renderer struct {
	o     Options
	d     *docInfo
	drop  map[*html.Node]bool
	plain bool
	links *linkTable
	flow  *flow
	nest  int // list, quote and definition nesting
}

// maxNest bounds nested lists and quotes: deeper ones are written without
// further indentation, so output stays linear in the input.
const maxNest = 12

type linkTable struct {
	urls  []string
	texts []string
	idx   map[string]int
}

// ref returns the number of u, adding it with text when new.
func (t *linkTable) ref(u, text string) int {
	if i, ok := t.idx[u]; ok {
		return i
	}
	t.urls = append(t.urls, u)
	t.texts = append(t.texts, text)
	t.idx[u] = len(t.urls)
	return len(t.urls)
}

func newRenderer(o Options, d *docInfo, drop map[*html.Node]bool, plain bool) *renderer {
	r := &renderer{o: o, d: d, drop: drop, plain: plain, links: &linkTable{idx: map[string]int{}}}
	r.flow = r.newFlow()
	return r
}

func (r *renderer) newFlow() *flow {
	return &flow{r: r, inl: r.newInline(inlNormal)}
}

func (r *renderer) dropped(n *html.Node) bool { return r.drop != nil && r.drop[n] }

// flow collects blocks; inline content gathers in a paragraph buffer.
type flow struct {
	r      *renderer
	blocks []block
	inl    *inline
}

func (f *flow) add(b block) {
	if strings.TrimSpace(b.text) != "" {
		f.blocks = append(f.blocks, b)
	}
}

// flush ends the current paragraph.
func (f *flow) flush() {
	text, _, ref := f.inl.done()
	f.inl = f.r.newInline(inlNormal)
	if text = paragraph(text, f.r.plain); text != "" {
		f.blocks = append(f.blocks, block{text: text, kind: kPara, maxRef: ref})
	}
}

func (f *flow) children(n *html.Node, depth int) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		f.node(c, depth+1)
	}
}

// node renders n in block context.
func (f *flow) node(n *html.Node, depth int) {
	r := f.r
	if r.dropped(n) {
		return
	}
	switch n.Type {
	case html.TextNode:
		f.inl.text(n.Data)
		return
	case html.DocumentNode:
		f.children(n, depth)
		return
	case html.ElementNode:
	default:
		return
	}
	if depth > maxRenderDepth {
		f.inl.text(textOf(n))
		return
	}
	if n.Namespace != "" {
		f.inl.node(n, depth)
		return
	}
	if r.nest >= maxNest {
		switch n.Data {
		case "ul", "ol", "menu", "dir", "li", "blockquote", "dl", "dd", "dt":
			f.flush()
			f.children(n, depth)
			f.flush()
			return
		}
	}
	switch n.Data {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		f.flush()
		s, ref := r.inlineText(n, inlHeading, depth)
		if s == "" {
			return
		}
		if !r.plain {
			s = strings.Repeat("#", int(n.Data[1]-'0')) + " " + s
		}
		f.add(block{text: s, kind: kHeading, maxRef: ref})
	case "ul", "ol", "menu", "dir":
		f.flush()
		s, ref := r.list(n, depth)
		f.add(block{text: s, kind: kList, maxRef: ref})
	case "li":
		f.flush()
		s, ref := r.item(n, "- ", depth)
		f.add(block{text: s, kind: kList, maxRef: ref})
	case "blockquote":
		f.flush()
		s, ref := r.sub(n, depth)
		if !r.plain {
			s = prefixLines(s, "> ", "> ")
		}
		f.add(block{text: s, kind: kQuote, maxRef: ref})
	case "pre", "listing", "xmp", "plaintext":
		f.flush()
		f.add(r.code(n))
	case "table":
		f.flush()
		r.table(f, n, depth)
	case "hr":
		f.flush()
		if !r.plain {
			f.add(block{text: "---", kind: kRule})
		}
	case "dl":
		f.flush()
		r.defList(f, n, depth)
	case "form":
		f.flush()
		if r.summarizeForm(n) {
			if s := r.formSummary(n); s != "" {
				f.add(block{text: s, kind: kForm})
			}
			return
		}
		f.children(n, depth)
		f.flush()
	case "br":
		f.inl.newline()
	case "a":
		// A link around whole blocks (an unclosed <a> carried through
		// the rest of a document, a link wrapping an article) keeps its
		// blocks; a card-sized one is written as one link.
		if r.d.block[n] && (r.d.textLen[n] > 300 || textBlocks(n, 3) >= 3) {
			f.flush()
			f.children(n, depth)
			f.flush()
			return
		}
		f.inl.node(n, depth)
	case "input", "select", "textarea", "button", "img", "code", "kbd", "samp", "tt",
		"em", "i", "cite", "dfn", "var", "strong", "b", "del", "s", "strike", "q", "math":
		f.inl.node(n, depth)
	case "caption", "legend", "summary", "figcaption", "dt", "dd":
		f.flush()
		f.children(n, depth)
		f.flush()
	default:
		if blockTags[n.Data] || r.d.block[n] {
			f.flush()
			f.children(n, depth)
			f.flush()
			return
		}
		f.inl.node(n, depth)
	}
}

// sub renders n's children as their own blocks, joined by blank lines.
func (r *renderer) sub(n *html.Node, depth int) (string, int) {
	return r.subSep(n, depth, "\n\n")
}

// subSep renders n's children as their own blocks joined by sep. Blocks
// are joined, never rewritten, so blank lines inside code stay.
func (r *renderer) subSep(n *html.Node, depth int, sep string) (string, int) {
	r.nest++
	defer func() { r.nest-- }()
	saved := r.flow
	f := r.newFlow()
	r.flow = f
	f.children(n, depth)
	f.flush()
	r.flow = saved
	return joinBlocksSep(f.blocks, sep)
}

// subOne renders n itself as blocks, joined by blank lines.
func (r *renderer) subOne(n *html.Node, depth int) (string, int) {
	r.nest++
	defer func() { r.nest-- }()
	saved := r.flow
	f := r.newFlow()
	r.flow = f
	f.node(n, depth)
	f.flush()
	r.flow = saved
	return joinBlocks(f.blocks)
}

func joinBlocks(bs []block) (string, int) { return joinBlocksSep(bs, "\n\n") }

func joinBlocksSep(bs []block, sep string) (string, int) {
	var parts []string
	ref := 0
	for _, b := range bs {
		parts = append(parts, b.text)
		ref = max(ref, b.maxRef)
	}
	return strings.Join(parts, sep), ref
}

// prefixLines puts first before the first line and rest before the others
// (blank lines get rest without trailing spaces).
func prefixLines(s, first, rest string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		p := rest
		if i == 0 {
			p = first
		}
		if l == "" {
			lines[i] = strings.TrimRight(p, " ")
		} else {
			lines[i] = p + l
		}
	}
	return strings.Join(lines, "\n")
}

// list renders a ul/ol.
func (r *renderer) list(n *html.Node, depth int) (string, int) {
	ordered := n.Data == "ol"
	num, step := 1, 1
	if ordered {
		var count int
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if isTag(c, "li") && !r.dropped(c) {
				count++
			}
		}
		if _, rev := getAttr(n, "reversed"); rev {
			num, step = count, -1
		}
		if s, err := strconv.Atoi(strings.TrimSpace(attrOf(n, "start"))); err == nil && s > -1e9 && s < 1e9 {
			num = s
		}
	}
	var items []string
	ref := 0
	add := func(s string, rf int) {
		if strings.TrimSpace(s) != "" {
			items = append(items, s)
			ref = max(ref, rf)
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if r.dropped(c) {
			continue
		}
		switch {
		case isTag(c, "li"):
			marker := "- "
			if ordered {
				if v, err := strconv.Atoi(strings.TrimSpace(attrOf(c, "value"))); err == nil && v > -1e9 && v < 1e9 {
					num = v
				}
				marker = strconv.Itoa(num) + ". "
				num += step
			}
			add(r.item(c, marker, depth+1))
		case c.Type == html.ElementNode:
			// Stray content (a nested list without li, a div): render it as
			// an item of its own.
			s, rf := r.subOne(c, depth+1)
			if isTag(c, "ul") || isTag(c, "ol") {
				s = prefixLines(s, "  ", "  ")
				if strings.TrimSpace(s) != "" {
					items = append(items, s)
					ref = max(ref, rf)
				}
				continue
			}
			add(prefixLines(s, "- ", "  "), rf)
		case c.Type == html.TextNode:
			if t := collapse(c.Data); t != "" {
				add("- "+escapeText(cleanRunes(t), r.plain), 0)
			}
		}
	}
	return strings.Join(items, "\n"), ref
}

// item renders a list item with its marker; continuation lines are
// indented to the marker's width.
func (r *renderer) item(n *html.Node, marker string, depth int) (string, int) {
	s, ref := r.subSep(n, depth, "\n")
	if strings.TrimSpace(s) == "" {
		return "", 0
	}
	return prefixLines(s, marker, strings.Repeat(" ", utf8.RuneCountInString(marker))), ref
}

// defList renders dt as a bold line and dd as ": definition".
func (r *renderer) defList(f *flow, n *html.Node, depth int) {
	var lines []string
	ref := 0
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if r.dropped(c) || c.Type != html.ElementNode {
			continue
		}
		switch c.Data {
		case "dt":
			s, rf := r.inlineText(c, inlHeading, depth+1)
			if s == "" {
				continue
			}
			if !r.plain {
				s = "**" + s + "**"
			}
			lines = append(lines, s)
			ref = max(ref, rf)
		case "dd":
			s, rf := r.subSep(c, depth+1, "\n")
			if strings.TrimSpace(s) == "" {
				continue
			}
			lines = append(lines, prefixLines(s, ": ", "  "))
			ref = max(ref, rf)
		case "div": // <dl><div><dt/><dd/></div></dl>
			if r.nest >= maxNest {
				if s, rf := r.inlineText(c, inlHeading, depth+1); s != "" {
					lines = append(lines, s)
					ref = max(ref, rf)
				}
				continue
			}
			r.nest++
			sub := r.newFlow()
			saved := r.flow
			r.flow = sub
			r.defList(sub, c, depth+1)
			r.flow = saved
			r.nest--
			s, rf := joinBlocks(sub.blocks)
			if s != "" {
				lines = append(lines, s)
				ref = max(ref, rf)
			}
		}
	}
	f.add(block{text: strings.Join(lines, "\n"), kind: kList, maxRef: ref})
}

// code renders a preformatted block as a fenced code block.
func (r *renderer) code(n *html.Node) block {
	var b strings.Builder
	preorder(n, func(c *html.Node) bool {
		if r.dropped(c) {
			return false
		}
		switch c.Type {
		case html.TextNode:
			b.WriteString(c.Data)
		case html.ElementNode:
			if c.Data == "br" {
				b.WriteByte('\n')
			}
			// Line-number gutters of syntax highlighters.
			if c != n && gutter(c) {
				return false
			}
		}
		return true
	})
	text := strings.ReplaceAll(cleanRunes(b.String()), "\r\n", "\n")
	text = strings.Trim(r.m(text), "\n")
	if strings.TrimSpace(text) == "" {
		return block{}
	}
	if r.plain {
		return block{text: text, kind: kCode}
	}
	fence := strings.Repeat("`", max(3, longestRun(text, '`')+1))
	return block{text: fence + codeLang(n) + "\n" + text + "\n" + fence, kind: kCode, fence: fence}
}

func gutter(n *html.Node) bool {
	c := " " + strings.ToLower(attrOf(n, "class")) + " "
	return strings.Contains(c, " gutter ") || strings.Contains(c, "line-numbers-rows") || strings.Contains(c, " linenos ") ||
		strings.Contains(c, " lineno ") || strings.Contains(c, " linenodiv ")
}

func longestRun(s string, c byte) int {
	best, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			cur++
			best = max(best, cur)
		} else {
			cur = 0
		}
	}
	return best
}

// codeLang finds a language hint on a pre, its code child or its wrapper.
func codeLang(pre *html.Node) string {
	cands := []*html.Node{pre}
	for c := pre.FirstChild; c != nil; c = c.NextSibling {
		if isTag(c, "code") {
			cands = append(cands, c)
			break
		}
	}
	if p := pre.Parent; p != nil && p.Type == html.ElementNode {
		cands = append(cands, p)
		if gp := p.Parent; gp != nil && gp.Type == html.ElementNode {
			cands = append(cands, gp)
		}
	}
	for _, n := range cands {
		for _, k := range []string{"data-lang", "data-language", "lang"} {
			if v := attrOf(n, k); v != "" && k != "lang" {
				if l := langToken(v); l != "" {
					return l
				}
			}
		}
		class := attrOf(n, "class")
		if i := strings.Index(class, "brush:"); i >= 0 {
			v := strings.TrimSpace(class[i+6:])
			v, _, _ = strings.Cut(v, ";")
			if f := strings.Fields(v); len(f) > 0 {
				if l := langToken(f[0]); l != "" {
					return l
				}
			}
		}
		for _, c := range strings.Fields(class) {
			lc := strings.ToLower(c)
			for _, p := range []string{"language-", "lang-", "highlight-source-", "highlight-", "sourcecode-", "hljs-", "code-"} {
				if strings.HasPrefix(lc, p) && len(lc) > len(p) {
					if l := langToken(lc[len(p):]); l != "" && l != "text" && l != "none" && l != "plaintext" {
						return l
					}
				}
			}
		}
		if hasClass(n, "sourceCode") {
			for _, c := range strings.Fields(class) {
				if c != "sourceCode" {
					if l := langToken(c); l != "" {
						return l
					}
				}
			}
		}
	}
	return ""
}

func hasClass(n *html.Node, c string) bool {
	for _, f := range strings.Fields(attrOf(n, "class")) {
		if f == c {
			return true
		}
	}
	return false
}

// langToken keeps a safe info-string word.
func langToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > 20 {
		return ""
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '#' || c == '-' || c == '_' || c == '.') {
			return ""
		}
	}
	if s == "hljs" || s == "highlight" || s == "nohighlight" || s == "code" || s == "notranslate" {
		return ""
	}
	return s
}

// href returns the resolved target of a link, or false when it has none
// worth writing.
func (r *renderer) href(n *html.Node) (string, bool) {
	raw, ok := getAttr(n, "href")
	if !ok {
		return "", false
	}
	return r.resolve(raw, !r.o.KeepFragmentLinks)
}

// resolve makes raw absolute. It refuses script and data URLs and, when
// noFragment is set, links to an anchor on the page itself.
func (r *renderer) resolve(raw string, noFragment bool) (string, bool) {
	raw = r.m(strings.Map(func(c rune) rune {
		if c == '\t' || c == '\n' || c == '\r' {
			return -1
		}
		return c
	}, strings.TrimFunc(raw, func(c rune) bool { return c <= ' ' })))
	if raw == "" {
		return "", false
	}
	if raw[0] == '#' && noFragment {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if r.d.base != nil {
		u = r.d.base.ResolveReference(u)
		if p := r.d.page; noFragment && u.Fragment != "" && p != nil &&
			u.Scheme == p.Scheme && u.Host == p.Host && u.Path == p.Path && u.RawQuery == p.RawQuery {
			return "", false
		}
	}
	// The scheme is checked on the resolved URL: a <base href> could
	// otherwise lend its scheme to every relative link.
	if badScheme(u.Scheme) {
		return "", false
	}
	return r.m(cleanURL(r.m(u.String()))), true
}

// badScheme reports schemes whose links are never written.
func badScheme(s string) bool {
	switch strings.ToLower(s) {
	case "javascript", "vbscript", "data", "blob", "about", "file", "filesystem", "view-source":
		return true
	}
	return false
}

// m applies Options.Mask.
func (r *renderer) m(s string) string {
	if r.o.Mask == nil || s == "" {
		return s
	}
	return r.o.Mask(s)
}

// cleanURL encodes the characters that would end a Markdown link early.
func cleanURL(s string) string {
	if !strings.ContainsAny(s, " ()<>`\"\\") && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ':
			b.WriteString("%20")
		case '(':
			b.WriteString("%28")
		case ')':
			b.WriteString("%29")
		case '<':
			b.WriteString("%3C")
		case '>':
			b.WriteString("%3E")
		case '`':
			b.WriteString("%60")
		case '"':
			b.WriteString("%22")
		case '\\':
			b.WriteString("%5C")
		default:
			b.WriteByte(c)
		}
	}
	return strings.ToValidUTF8(b.String(), "%EF%BF%BD")
}

// linkText is the visible text of a link, or its label.
func (r *renderer) linkText(n *html.Node) string {
	s, _ := r.inlineText(n, inlPlainLink, 0)
	if s == "" {
		for _, k := range []string{"aria-label", "title"} {
			if v := collapse(attrOf(n, k)); v != "" {
				return cleanRunes(v)
			}
		}
	}
	return s
}

// paragraph tidies a paragraph: trims lines, drops repeated blank lines and
// escapes line starts that Markdown would read as structure.
func paragraph(s string, plain bool) string {
	lines := strings.Split(s, "\n")
	out := lines[:0]
	blank := false
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			if len(out) > 0 {
				blank = true
			}
			continue
		}
		if blank {
			out = append(out, "")
			blank = false
		}
		if !plain {
			l = escapeLineStart(l)
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// escapeLineStart escapes a line that would start a heading, quote, list
// or rule.
func escapeLineStart(l string) string {
	// A GFM table needs a delimiter row (---|---); page text must not
	// make one.
	if strings.Contains(l, "|") && strings.Contains(l, "-") && strings.Trim(l, "-:| \t") == "" {
		return `\` + l
	}
	switch l[0] {
	case '|':
		return `\` + l
	case '#', '>', '=':
		return `\` + l
	case '-', '+', '*':
		if len(l) == 1 || l[1] == ' ' || strings.Trim(l, "-=*_ ") == "" {
			return `\` + l
		}
	case '_':
		if strings.Trim(l, "_ ") == "" {
			return `\` + l
		}
	}
	if l[0] >= '0' && l[0] <= '9' {
		i := 0
		for i < len(l) && i < 9 && l[i] >= '0' && l[i] <= '9' {
			i++
		}
		if i < len(l) && (l[i] == '.' || l[i] == ')') && (i+1 == len(l) || l[i+1] == ' ') {
			return l[:i] + `\` + l[i:]
		}
	}
	return l
}

// escapeText escapes Markdown syntax in text.
func escapeText(s string, plain bool) string {
	if plain || !strings.ContainsAny(s, "\\*_`[]<~|") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		var next, prev byte
		if i+1 < len(s) {
			next = s[i+1]
		}
		if i > 0 {
			prev = s[i-1]
		}
		switch c {
		case '\\':
			b.WriteByte('\\') // always, so it cannot escape the markup after it
		case '*', '`':
			b.WriteByte('\\')
		case '_':
			if !isWord(prev) || !isWord(next) {
				b.WriteByte('\\')
			}
		case '[', ']':
			b.WriteByte('\\')
		case '<':
			if next == '/' || next == '!' || next == '?' || next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z' {
				b.WriteByte('\\')
			}
		case '~':
			if next == '~' || prev == '~' {
				b.WriteByte('\\')
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isPunct(c byte) bool {
	return c > ' ' && c < 0x7F && !isWord(c)
}

func isWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// textBlocks counts, up to limit, the block elements below n that hold
// text of their own.
func textBlocks(n *html.Node, limit int) int {
	count := 0
	preorder(n, func(c *html.Node) bool {
		if count >= limit {
			return false
		}
		if c != n && c.Type == html.ElementNode && blockTags[c.Data] {
			for t := c.FirstChild; t != nil; t = t.NextSibling {
				if t.Type == html.TextNode && strings.TrimSpace(t.Data) != "" {
					count++
					break
				}
			}
		}
		return true
	})
	return count
}
