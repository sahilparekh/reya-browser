// Package markdown turns a web page's HTML into compact Markdown for AI
// agents to read.
//
// It is a small converter on golang.org/x/net/html. It finds the main content
// of the page (an article, the main element, or the densest block of prose)
// and falls back to the whole body when that finds too little. It renders
// headings, paragraphs, lists, block quotes, GFM tables (with size caps),
// fenced code blocks with language hints, links with absolute URLs (inline,
// as numbered references, or as plain text), images as their alt text, and
// short summaries of forms. Hidden content (hidden and aria-hidden elements,
// inline display:none, hidden inputs, scripts, styles, templates and embedded
// documents) is dropped. Form control values are never written out.
//
// Output is deterministic: the same input and options give the same bytes.
// A character budget cuts the output at a block boundary and appends a
// marker saying how much was left out.
package markdown

import (
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// LinkMode says how links are written.
type LinkMode int

const (
	// LinksInline writes [text](url).
	LinksInline LinkMode = iota
	// LinksReference writes [text][n] and lists "[n]: url" at the end, each
	// URL once. It saves tokens on pages that repeat long URLs.
	LinksReference
	// LinksNone writes the link text only.
	LinksNone
)

// Default limits.
const (
	DefaultMinReadableChars = 200
	DefaultMaxInputBytes    = 16 << 20
	DefaultMaxTableRows     = 500
	DefaultMaxTableCols     = 30
	DefaultMaxCellChars     = 300
)

// MaxURLChars is the longest URL written. A link with a longer URL keeps
// its text, followed by "[long URL omitted]"; an image keeps its alt text.
const MaxURLChars = 2048

// CharsPerToken is the rough number of characters in one model token. The
// budget helpers use it so token budgets and character budgets agree.
const CharsPerToken = 4

// Options configures a conversion. The zero value is usable: inline links,
// whole body, no budget.
type Options struct {
	// BaseURL resolves relative links and image sources. A <base href> in
	// the document is resolved against it and then used instead. Empty
	// leaves relative URLs as they are.
	BaseURL string
	// Readable extracts the main content (article, main, or the best
	// scoring block) and drops navigation, sidebars, footers, share bars
	// and similar boilerplate. When that yields fewer than MinReadableChars
	// characters, the whole body is used and Result.Readable is false.
	Readable bool
	// MinReadableChars is the fallback threshold (default 200).
	MinReadableChars int
	// LinkMode says how links are written (default LinksInline).
	LinkMode LinkMode
	// KeepFragmentLinks keeps links to anchors on the same page; by
	// default they are written as plain text.
	KeepFragmentLinks bool
	// ImageURLs writes images as ![alt](src) instead of ![alt]. data: URLs
	// are never written.
	ImageURLs bool
	// IncludeTitle starts the output with "# <title>" unless the content
	// already starts with that heading.
	IncludeTitle bool
	// MaxChars caps the output in characters (runes), marker included.
	// Zero means no cap. MaxTokens is used when MaxChars is zero.
	MaxChars int
	// MaxTokens caps the output at about MaxTokens*CharsPerToken
	// characters. Zero means no cap.
	MaxTokens int
	// MaxInputBytes caps the HTML read (default 16 MiB); the rest is
	// ignored and Result.InputTruncated is set.
	MaxInputBytes int
	// Table caps (defaults 500 rows, 30 columns, 300 characters a cell).
	MaxTableRows, MaxTableCols, MaxCellChars int
	// Mask, when set, rewrites every output block, link URL and the title
	// before the budget is applied (for example to replace secret values),
	// so the cut is measured on what is returned.
	Mask func(string) string
}

// Link is one link target.
type Link struct {
	Text string `json:"text"`
	URL  string `json:"url"`
	// Ref is the reference number in LinksReference output (Result.Links).
	Ref int `json:"ref,omitempty"`
}

// Result is the outcome of a conversion.
type Result struct {
	// Markdown is the output (plain text for Text).
	Markdown string
	// Title is the document title (<title>, og:title, or the first h1).
	Title string
	// Readable reports that main-content extraction was used; false means
	// the whole body was rendered.
	Readable bool
	// Truncated reports that the budget cut the output.
	Truncated bool
	// TotalChars is the length in characters of the whole output before
	// any cut; EmittedChars is the length of Markdown.
	TotalChars, EmittedChars int
	// Links lists the reference targets in LinksReference mode that appear
	// in Markdown, by number (Link.Ref).
	Links []Link
	// InputTruncated reports that the HTML was longer than MaxInputBytes.
	InputTruncated bool
	// Degraded reports that the HTML was nested too deeply to parse as is,
	// so deeply nested elements were flattened (or, at worst, only the
	// text was kept).
	Degraded bool
}

// Tokens estimates the tokens in the output.
func (r *Result) Tokens() int { return EstimateTokens(r.Markdown) }

// EstimateTokens estimates the model tokens in s (characters / 4,
// rounded up).
func EstimateTokens(s string) int {
	return (utf8.RuneCountInString(s) + CharsPerToken - 1) / CharsPerToken
}

// ErrBadBaseURL is returned when Options.BaseURL does not parse as an
// absolute URL.
var ErrBadBaseURL = errors.New("markdown: base URL is not an absolute URL")

// Convert renders an HTML document (or fragment) as Markdown.
func Convert(src string, o Options) (*Result, error) {
	return convert(src, o, false)
}

// Text renders an HTML document as plain text: the same content and
// structure as Convert (blocks, list markers, table rows) without Markdown
// syntax, links as their text only.
func Text(src string, o Options) (*Result, error) {
	return convert(src, o, true)
}

// ConvertNode renders a parsed document or element as Markdown. The tree is
// modified (hidden nodes are removed), so pass a tree you own.
func ConvertNode(n *html.Node, o Options) (*Result, error) {
	o, base, err := normalize(o)
	if err != nil {
		return nil, err
	}
	return run(n, o, base, false, &Result{}), nil
}

func convert(src string, o Options, plain bool) (*Result, error) {
	o, base, err := normalize(o)
	if err != nil {
		return nil, err
	}
	res := &Result{}
	if len(src) > o.MaxInputBytes {
		src = cutBytes(src, o.MaxInputBytes)
		res.InputTruncated = true
	}
	doc, degraded := parse(src)
	res.Degraded = degraded
	return run(doc, o, base, plain, res), nil
}

// Links returns the document's links: absolute (when a base URL is known),
// deduplicated by URL in document order, without javascript: links and,
// unless KeepFragmentLinks, without links to anchors on the same page.
// Hidden links are left out. Readable and the budget do not apply.
func Links(src string, o Options) ([]Link, error) {
	o, base, err := normalize(o)
	if err != nil {
		return nil, err
	}
	if len(src) > o.MaxInputBytes {
		src = cutBytes(src, o.MaxInputBytes)
	}
	doc, _ := parse(src)
	d := prepare(doc, base)
	r := newRenderer(o, d, nil, true)
	var out []Link
	seen := map[string]bool{}
	preorder(d.body, func(n *html.Node) bool {
		if n.Type != html.ElementNode || n.Data != "a" {
			return true
		}
		href, ok := r.href(n)
		if !ok || seen[href] {
			return false
		}
		text := r.linkText(n)
		if text == "" {
			text = href
		}
		seen[href] = true
		l := Link{Text: text, URL: href}
		if o.Mask != nil {
			l.Text, l.URL = o.Mask(l.Text), o.Mask(l.URL)
		}
		l.Text = clip(l.Text, 200) // after masking, which knows whole values only
		out = append(out, l)
		return false
	})
	return out, nil
}

func normalize(o Options) (Options, *url.URL, error) {
	if o.MinReadableChars <= 0 {
		o.MinReadableChars = DefaultMinReadableChars
	}
	if o.MaxInputBytes <= 0 {
		o.MaxInputBytes = DefaultMaxInputBytes
	}
	if o.MaxTableRows <= 0 {
		o.MaxTableRows = DefaultMaxTableRows
	}
	if o.MaxTableCols <= 0 {
		o.MaxTableCols = DefaultMaxTableCols
	}
	if o.MaxCellChars <= 0 {
		o.MaxCellChars = DefaultMaxCellChars
	}
	if o.MaxChars <= 0 && o.MaxTokens > 0 {
		o.MaxChars = o.MaxTokens * CharsPerToken
	}
	if o.LinkMode < LinksInline || o.LinkMode > LinksNone {
		o.LinkMode = LinksInline
	}
	var base *url.URL
	if s := strings.TrimSpace(o.BaseURL); s != "" {
		u, err := url.Parse(s)
		if err != nil || !u.IsAbs() {
			return o, nil, ErrBadBaseURL
		}
		base = u
	}
	return o, base, nil
}

// run renders a parsed tree.
func run(root *html.Node, o Options, base *url.URL, plain bool, res *Result) *Result {
	d := prepare(root, base)
	// Masked whole, then cut: the mask knows whole values only, and a value cut in two would
	// show its start.
	if o.Mask != nil {
		d.title = o.Mask(d.title)
	}
	d.title = clip(d.title, maxTitle)
	res.Title = d.title
	var blocks []block
	var links *linkTable
	if o.Readable {
		if roots, drop := readable(d); len(roots) > 0 {
			r := newRenderer(o, d, drop, plain)
			for _, n := range roots {
				r.flow.node(n, 0)
			}
			r.flow.flush()
			if contentChars(r.flow.blocks) >= o.MinReadableChars {
				blocks, links, res.Readable = r.flow.blocks, r.links, true
			}
		}
	}
	if !res.Readable {
		r := newRenderer(o, d, nil, plain)
		r.flow.node(d.body, 0)
		r.flow.flush()
		blocks, links = r.flow.blocks, r.links
	}
	if o.IncludeTitle && d.title != "" {
		blocks = withTitle(blocks, d.title, plain)
	}
	if o.Mask != nil {
		for i := range blocks {
			blocks[i].text = o.Mask(blocks[i].text)
		}
		for i := range links.urls {
			links.urls[i] = o.Mask(links.urls[i])
			links.texts[i] = o.Mask(links.texts[i])
		}
	}
	finish(res, blocks, links, o, plain)
	return res
}

// withTitle puts the title first unless the first block is a heading with
// the same text.
func withTitle(blocks []block, title string, plain bool) []block {
	ft := fold(title)
	for i := 0; i < len(blocks) && i < 3; i++ {
		if blocks[i].kind != kHeading {
			continue
		}
		h := fold(unescape(strings.TrimLeft(blocks[i].text, "# ")))
		if h != "" && (h == ft || strings.Contains(ft, h) || strings.Contains(h, ft)) {
			return blocks
		}
	}
	t := escapeText(title, false)
	if plain {
		t = title
	} else {
		t = "# " + t
	}
	return append([]block{{text: t, kind: kHeading}}, blocks...)
}

func fold(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// contentChars counts the non-space characters of rendered blocks, the
// measure for the readable fallback.
func contentChars(blocks []block) int {
	n := 0
	for _, b := range blocks {
		for _, r := range b.text {
			if r != ' ' && r != '\n' {
				n++
			}
		}
	}
	return n
}

// cutBytes shortens s to at most n bytes on a rune boundary.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// maxTitle is the longest title kept, in runes.
const maxTitle = 300

// clip shortens s to n runes, ending with "…" when cut. Text that may hold a secret is masked
// before it is cut (Options.Mask knows whole values only).
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:n-1]), " ") + "…"
}
