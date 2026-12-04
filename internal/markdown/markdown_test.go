package markdown

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

const base = "https://site.test/section/page.html"

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustConvert(t *testing.T, src string, o Options) *Result {
	t.Helper()
	r, err := Convert(src, o)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(r.Markdown) {
		t.Fatal("output is not valid UTF-8")
	}
	return r
}

func contains(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q\n---\n%s", w, out)
		}
	}
}

func lacks(t *testing.T, out string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(out, b) {
			t.Errorf("output contains %q\n---\n%s", b, out)
		}
	}
}

// TestGolden compares every fixture's output, readable and whole, with the
// stored file. Run with -update to rewrite them after a deliberate change.
func TestGolden(t *testing.T) {
	files, err := filepath.Glob("testdata/*.html")
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".html")
		src := fixture(t, filepath.Base(f))
		for _, mode := range []struct {
			suffix string
			o      Options
		}{
			{".readable.md", Options{BaseURL: base, Readable: true, IncludeTitle: true}},
			{".full.md", Options{BaseURL: base, IncludeTitle: true}},
		} {
			t.Run(name+mode.suffix, func(t *testing.T) {
				got := mustConvert(t, src, mode.o).Markdown + "\n"
				path := filepath.Join("testdata", "golden", name+mode.suffix)
				if *update {
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
						t.Fatal(err)
					}
					return
				}
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("%v (run go test -update to create it)", err)
				}
				if got != string(want) {
					t.Errorf("output differs from %s:\n--- got\n%s\n--- want\n%s", path, got, want)
				}
			})
		}
	}
}

func TestArticleReadable(t *testing.T) {
	r := mustConvert(t, fixture(t, "article.html"), Options{BaseURL: base, Readable: true, IncludeTitle: true})
	if !r.Readable {
		t.Fatal("readable extraction fell back to the whole body")
	}
	contains(t, r.Markdown,
		"# City council approves new bike lanes",
		"The city council voted 7 to 2 on Tuesday night",
		"## What changes for drivers",
		"- Mill Road: one-way lanes on both sides",
		"> “This is the single biggest change",
		"[council website](https://site.test/council/reports/2026-bike-lanes.pdf)",
		"![Cyclists on the new lane on Harbour Street]",
		"**4.2 million**",
	)
	lacks(t, r.Markdown,
		"Riverside Daily", // the title's site suffix is not repeated
		"We use cookies", "Skip to content", "Most read", "Flooding warning", "morning briefing",
		"All rights reserved", "Privacy policy", "Advertisement", "Buy one get one free",
		"Share on Social", "About time", "Nobody has explained", "ICONSPRITE", "hidden by inline style",
		"tracker", "dataLayer", "someone@example.test", "Pilot lane results published",
	)
	if strings.Count(r.Markdown, "# City council approves new bike lanes") != 1 {
		t.Errorf("title repeated:\n%s", r.Markdown)
	}
}

func TestArticleWholeBody(t *testing.T) {
	r := mustConvert(t, fixture(t, "article.html"), Options{BaseURL: base})
	if r.Readable {
		t.Fatal("Readable reported without being asked")
	}
	contains(t, r.Markdown, "Most read", "[Privacy policy](https://site.test/privacy)", "[form: Search the site (search), submit “Go”]")
	// Hidden content is gone in every mode.
	lacks(t, r.Markdown, "ICONSPRITE", "hidden by inline style", "tracker", "dataLayer", "someone@example.test")
}

func TestDocsCodeAndTables(t *testing.T) {
	r := mustConvert(t, fixture(t, "docs.html"), Options{BaseURL: base, Readable: true})
	contains(t, r.Markdown,
		"```go\nclient := widget.NewClient(",
		"```shell\nexport WIDGET_TIMEOUT=30s",
		"```js\nconst client",
		"`${client.name}`",
		"```\nplain preformatted text\n    with indentation kept\n```",
		"| `MaxRetries` | 3 | How many times a request is retried. |",
		`retried \| including`,
		// <base href> wins over the page URL.
		"[WithProxy](https://docs.widget.test/v2/api/client.html#WithProxy)",
	)
	lacks(t, r.Markdown, "Installation", "Edit this page", "CC BY 4.0", "← Quickstart")
}

func TestCodeFenceLongerThanContent(t *testing.T) {
	src := "<pre><code class=\"language-md\">Use ```go fences``` and ````four````.</code></pre>"
	r := mustConvert(t, src, Options{})
	if !strings.HasPrefix(r.Markdown, "`````md\n") || !strings.HasSuffix(r.Markdown, "\n`````") {
		t.Fatalf("fence not longer than the backtick runs inside:\n%s", r.Markdown)
	}
	r = mustConvert(t, "<p>Run <code>a `b` c</code> and <code>`x</code></p>", Options{})
	contains(t, r.Markdown, "``a `b` c``", "`` `x ``")
}

func TestCodeLanguageHints(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{`<pre class="lang-python">x = 1</pre>`, "```python\n"},
		{`<div class="highlight highlight-source-rust"><pre>fn main() {}</pre></div>`, "```rust\n"},
		{`<pre class="brush: ruby; gutter: false">puts 1</pre>`, "```ruby\n"},
		{`<pre data-lang="sql">select 1</pre>`, "```sql\n"},
		{`<div class="sourceCode haskell"><pre>main = pure ()</pre></div>`, "```haskell\n"},
		{`<pre><code class="hljs language-c++">int x;</code></pre>`, "```c++\n"},
		{`<pre><code class="language-<script>">x</code></pre>`, "```\n"},
		{`<pre class="highlight"><code>plain</code></pre>`, "```\n"},
	} {
		r := mustConvert(t, tc.src, Options{})
		if !strings.HasPrefix(r.Markdown, tc.want) {
			t.Errorf("%s:\n%s\nwant prefix %q", tc.src, r.Markdown, tc.want)
		}
	}
	// Line-number gutters are not code.
	r := mustConvert(t, `<pre><span class="gutter">1
2</span>a := 1
b := 2</pre>`, Options{})
	lacks(t, r.Markdown, "1\n2")
}

func TestTables(t *testing.T) {
	r := mustConvert(t, fixture(t, "tables.html"), Options{BaseURL: base})
	contains(t, r.Markdown,
		"**Revenue by region**",
		"| Region | H1 Q1 | H1 Q2 | H2 Q3 | H2 Q4 |\n| --- | --- | --- | --- | --- |",
		"| South | 98 | 101 | 99 | 120 |\n| South | 97 | 100 | 98 | 119 |",             // rowspan carried
		"| West *(new)* | not reported | not reported | not reported | not reported |", // colspan repeated
		"| Total | 315 | 336 | 337 | 390 |",                                            // tfoot last
		"| Name | Office | Phone |",                                                    // first row promoted
		"This page uses a table for layout. The paragraph",                             // layout table as text
		"Second layout column with its own text.",
		"| Kettle | Red, £30; Blue, £32 |", // nested table flattened
		"Only one column here\n\nAnd another row",
	)
	lacks(t, r.Markdown, "| This page uses", "| Only one column")
}

func TestTableCaps(t *testing.T) {
	var b strings.Builder
	b.WriteString("<table><tr>")
	for c := 0; c < 40; c++ {
		b.WriteString("<th>h" + itoa(c) + "</th>")
	}
	b.WriteString("</tr>")
	for i := 0; i < 50; i++ {
		b.WriteString("<tr>")
		for c := 0; c < 40; c++ {
			b.WriteString("<td>" + strings.Repeat("x", 20) + "</td>")
		}
		b.WriteString("</tr>")
	}
	b.WriteString("</table>")
	r := mustConvert(t, b.String(), Options{MaxTableRows: 10, MaxTableCols: 5, MaxCellChars: 8})
	lines := strings.Split(r.Markdown, "\n")
	if got := strings.Count(lines[0], "|"); got != 6 {
		t.Errorf("header has %d pipes, want 6 (5 columns): %s", got, lines[0])
	}
	contains(t, r.Markdown, "| xxxxxxx… |", "[… table cut: 40 more rows, 35 more columns not shown]")
	if n := strings.Count(r.Markdown, "\n| xxx"); n != 10 {
		t.Errorf("%d body rows, want 10", n)
	}
	// Huge spans are clamped.
	r = mustConvert(t, `<table><tr><th colspan="99999">a</th><th>b</th></tr><tr><td rowspan="999999">c</td><td>d</td></tr></table>`, Options{MaxTableCols: 4})
	if strings.Count(strings.Split(r.Markdown, "\n")[0], "|") != 5 {
		t.Errorf("colspan not clamped:\n%s", r.Markdown)
	}
}

func TestFormsNeverLeakValues(t *testing.T) {
	secrets := []string{"hunter2", "SECRET-VALUE", "alice@example.test", "HIDDEN-TOKEN", "abc123", "914273",
		"TEXTAREA-SECRET", "QUERY-VALUE", "tok_9f8e7d6c5b4a", "TR3-M", "csrf", "authenticity"}
	for _, f := range []string{"login.html", "product.html", "article.html"} {
		src := fixture(t, f)
		for _, o := range []Options{
			{BaseURL: base}, {BaseURL: base, Readable: true}, {LinkMode: LinksReference}, {LinkMode: LinksNone},
		} {
			r := mustConvert(t, src, o)
			lacks(t, r.Markdown, secrets...)
			tx, _ := Text(src, o)
			lacks(t, tx.Markdown, secrets...)
		}
		links, _ := Links(src, Options{BaseURL: base})
		for _, l := range links {
			lacks(t, l.Text+" "+l.URL, secrets...)
		}
	}
	r := mustConvert(t, fixture(t, "login.html"), Options{BaseURL: base})
	contains(t, r.Markdown,
		"[form “Sign in”: Email address* (email), Password* (password), Remember me (checkbox), "+
			"Sign-in method (radio: Password, One-time code), 6-digit code (text), Note (textarea), submit “Sign in”; "+
			"links: [Forgot password?](https://site.test/password/reset)]",
		"[Site search (search)] [button “Find”]",
	)
	p := mustConvert(t, fixture(t, "product.html"), Options{BaseURL: base})
	contains(t, p.Markdown, "[form: Size (select: Choose a size, UK 7, UK 8, UK 9, UK 10, +2 more), Quantity (number), submit “Add to basket”]")
}

func TestFormWrappingThePageIsContent(t *testing.T) {
	para := "<p>" + strings.Repeat("Real page content inside a form element. ", 10) + "</p>"
	r := mustConvert(t, `<form><h1>Page</h1>`+para+`<input name="q" value="SECRETQ"><button>Go</button></form>`, Options{})
	contains(t, r.Markdown, "# Page", "Real page content", "[q (text)]", "[submit “Go”]")
	lacks(t, r.Markdown, "SECRETQ", "[form")
}

func TestHiddenContent(t *testing.T) {
	src := `<body>
<p>visible one</p>
<p hidden>HIDDEN-ATTR</p>
<p hidden="until-found">FINDABLE</p>
<div aria-hidden="true">ARIA-HIDDEN</div>
<div style="display:none">DISPLAY-NONE</div>
<div style="color:red; visibility : hidden">VIS-HIDDEN</div>
<div style="content-visibility:hidden">CV-HIDDEN</div>
<script>SCRIPT</script><style>.x{}</style><noscript>NOSCRIPT</noscript>
<template><p>TEMPLATE</p></template>
<template shadowrootmode="open"><p>SHADOW-CONTENT</p></template>
<svg><text>SVG-TEXT</text></svg>
<iframe srcdoc="<p>IFRAME</p>">IFRAME-FALLBACK</iframe>
<object>OBJECT-FALLBACK</object><video>VIDEO-FALLBACK</video>
<dialog>CLOSED-DIALOG</dialog><dialog open>OPEN-DIALOG</dialog>
<input type="hidden" value="HIDDEN-INPUT">
<!-- COMMENT -->
<details><summary>More</summary><p>DETAILS-BODY</p></details>
</body>`
	for _, plain := range []bool{false, true} {
		r, _ := convert(src, Options{}, plain)
		contains(t, r.Markdown, "visible one", "FINDABLE", "SHADOW-CONTENT", "OPEN-DIALOG", "More", "DETAILS-BODY")
		lacks(t, r.Markdown, "HIDDEN-ATTR", "ARIA-HIDDEN", "DISPLAY-NONE", "VIS-HIDDEN", "CV-HIDDEN", "SCRIPT",
			"NOSCRIPT", "TEMPLATE", "SVG-TEXT", "IFRAME", "OBJECT-FALLBACK", "VIDEO-FALLBACK", "CLOSED-DIALOG",
			"HIDDEN-INPUT", "COMMENT", ".x{}")
	}
}

func TestAriaHiddenWholePageKept(t *testing.T) {
	// A modal marks the page behind it aria-hidden; the page is still shown.
	page := strings.Repeat("<p>Main page paragraph with enough words to matter.</p>", 20)
	r := mustConvert(t, `<div aria-hidden="true">`+page+`</div><div role="dialog">Cookie choices</div>`, Options{})
	contains(t, r.Markdown, "Main page paragraph")
}

func TestLinkModes(t *testing.T) {
	src := `<base href="/docs/"><p>See <a href="a.html">alpha</a>, <a href="https://other.test/b?x=1&amp;y=(2)">beta page</a>,
<a href="a.html">alpha again</a>, <a href="javascript:alert(1)">script</a>, <a href="#top">top</a>,
<a href="page.html#sec">same page anchor</a>, <a href="data:text/html,x">data</a>, <a href="mailto:x@y.test">mail</a>,
<a href=" /spaced path ">spaced</a>, <a href="/empty"></a><a href="/icon" aria-label="Settings"><svg></svg></a>.</p>`
	inl := mustConvert(t, src, Options{BaseURL: "https://site.test/docs/page.html"})
	contains(t, inl.Markdown,
		"[alpha](https://site.test/docs/a.html)",
		"[beta page](https://other.test/b?x=1&y=%282%29)",
		"[alpha again](https://site.test/docs/a.html)",
		" script,", " top,", " same page anchor,", " data,",
		"[mail](mailto:x@y.test)",
		"[spaced](https://site.test/spaced%20path)",
		"[Settings](https://site.test/icon)",
	)
	lacks(t, inl.Markdown, "javascript:", "#top", "data:text", "/empty")

	keep := mustConvert(t, src, Options{BaseURL: "https://site.test/docs/page.html", KeepFragmentLinks: true})
	contains(t, keep.Markdown, "[top](https://site.test/docs/#top)", "[same page anchor](https://site.test/docs/page.html#sec)")

	ref := mustConvert(t, src, Options{BaseURL: "https://site.test/docs/page.html", LinkMode: LinksReference})
	contains(t, ref.Markdown, "[alpha][1]", "[beta page][2]", "[alpha again][1]",
		"\n\n[1]: https://site.test/docs/a.html\n[2]: https://other.test/b?x=1&y=%282%29\n[3]: mailto:x@y.test",
		" same page anchor,")
	if len(ref.Links) != 5 || ref.Links[0].URL != "https://site.test/docs/a.html" || ref.Links[0].Text != "alpha" {
		t.Errorf("Links = %+v", ref.Links)
	}

	none := mustConvert(t, src, Options{BaseURL: "https://site.test/docs/page.html", LinkMode: LinksNone})
	lacks(t, none.Markdown, "](", "https://")
	contains(t, none.Markdown, "See alpha, beta page, alpha again")

	// Without a base URL relative links stay relative.
	rel := mustConvert(t, `<p><a href="x/y.html">rel</a></p>`, Options{})
	contains(t, rel.Markdown, "[rel](x/y.html)")
}

func TestLinksHelper(t *testing.T) {
	links, err := Links(fixture(t, "forum.html"), Options{BaseURL: base})
	if err != nil {
		t.Fatal(err)
	}
	if len(links) == 0 || links[0].URL != "https://site.test/" || links[0].Text != "Tinkerers" {
		t.Fatalf("first link %+v", links)
	}
	seen := map[string]bool{}
	for _, l := range links {
		if seen[l.URL] {
			t.Errorf("duplicate %s", l.URL)
		}
		seen[l.URL] = true
		if !strings.HasPrefix(l.URL, "https://") {
			t.Errorf("not absolute: %s", l.URL)
		}
	}
	if !seen["https://site.test/item/3"] || !seen["https://example.test/sqlite-faster"] {
		t.Errorf("links missing: %v", links)
	}
}

func TestImages(t *testing.T) {
	src := `<p><img src="/a.png" alt="A chart"><img src="data:image/png;base64,AAAA" alt="inline"><img src="/n.png">
<a href="/home"><img src="/logo.png" alt="Home page"></a></p>`
	r := mustConvert(t, src, Options{BaseURL: base})
	contains(t, r.Markdown, "![A chart] ![inline]", "[Home page](https://site.test/home)")
	lacks(t, r.Markdown, "base64", "n.png")
	r = mustConvert(t, src, Options{BaseURL: base, ImageURLs: true})
	contains(t, r.Markdown, "![A chart](https://site.test/a.png)", "![inline]")
	lacks(t, r.Markdown, "data:")
	tx, _ := Text(src, Options{})
	contains(t, tx.Markdown, "[image: A chart]")
}

func TestListsAndQuotes(t *testing.T) {
	src := `<ol start="3"><li>three</li><li>four<ul><li>nested <b>bold</b></li><li><p>para one</p><p>para two</p></li></ul></li>
<li value="10">ten</li><li>eleven</li></ol>
<ol reversed><li>c</li><li>b</li><li>a</li></ol>
<blockquote><p>quoted</p><blockquote><p>deeper</p></blockquote></blockquote>
<dl><dt>Term</dt><dd>Definition</dd></dl>`
	r := mustConvert(t, src, Options{})
	contains(t, r.Markdown,
		"3. three\n4. four\n   - nested **bold**\n   - para one\n     para two\n10. ten\n11. eleven",
		"3. c\n2. b\n1. a",
		"> quoted\n>\n> > deeper",
		"**Term**\n: Definition",
	)
}

func TestEscaping(t *testing.T) {
	src := `<p># not heading</p><p>- not list</p><p>1. not ordered</p><p>&gt; not quote</p><p>---</p>
<p>a *star* _under_ snake_case [brackets](x) ` + "`tick`" + ` &lt;b&gt; ~~strike~~ back\slash \* C:\dir</p>`
	r := mustConvert(t, src, Options{})
	contains(t, r.Markdown, `\# not heading`, `\- not list`, `1\. not ordered`, `\> not quote`, `\---`,
		`a \*star\* \_under\_ snake_case \[brackets\](x) \`+"`tick\\`"+` \<b> \~\~strike\~\~ back\\slash \\\* C:\\dir`)
	tx, _ := Text(src, Options{})
	contains(t, tx.Markdown, "# not heading", "a *star* _under_ snake_case [brackets](x) `tick` <b> ~~strike~~")
}

func TestTextHasNoMarkup(t *testing.T) {
	r, err := Text(fixture(t, "docs.html"), Options{BaseURL: base, Readable: true})
	if err != nil {
		t.Fatal(err)
	}
	lacks(t, r.Markdown, "```", "](", "## ", "| --- |", "**")
	contains(t, r.Markdown, "Configuring the HTTP client", "MaxRetries | 3 | How many times", "client := widget.NewClient(")
}

func TestReadableFallsBack(t *testing.T) {
	r := mustConvert(t, `<nav><a href="/">Home</a></nav><p>Short page.</p><footer>foot</footer>`, Options{Readable: true})
	if r.Readable {
		t.Error("a short page should fall back to the whole body")
	}
	contains(t, r.Markdown, "Short page.", "Home", "foot")
	if r := mustConvert(t, fixture(t, "forum.html"), Options{BaseURL: base, Readable: true}); !r.Readable ||
		!strings.Contains(r.Markdown, "Rust in the kernel") || !strings.Contains(r.Markdown, "SQLite is faster") {
		t.Errorf("listing page lost stories:\n%s", r.Markdown)
	}
	if r := mustConvert(t, fixture(t, "product.html"), Options{BaseURL: base, Readable: true}); !strings.Contains(r.Markdown, "£89.00") ||
		!strings.Contains(r.Markdown, "Narrow fit") || strings.Contains(r.Markdown, "Free delivery") {
		t.Errorf("product page:\n%s", r.Markdown)
	}
}

func TestRTLAndInvisibleCharacters(t *testing.T) {
	r := mustConvert(t, fixture(t, "rtl.html"), Options{BaseURL: base, Readable: true, IncludeTitle: true})
	contains(t, r.Markdown, "# مرحبا بالعالم", "هذه فقرة باللغة العربية", "זהו משפט בעברית", "Chrome",
		"abcשלוםdef", "zerowidth", "softhyphen", "BOMhere",
		"کتاب\u200cها", "👩\u200d💻", // joiners stay
		"[صفحة أخرى](https://site.test/ar/page)")
	for _, c := range []string{"\u200e", "\u200f", "\u202b", "\u202c", "\u2067", "\u2069", "\u200b", "\u00ad", "\ufeff"} {
		if strings.Contains(r.Markdown, c) {
			t.Errorf("output keeps invisible %U", []rune(c)[0])
		}
	}
}

func TestMalformed(t *testing.T) {
	r := mustConvert(t, fixture(t, "malformed.html"), Options{BaseURL: base})
	contains(t, r.Markdown, "Unclosed paragraph one", "Unclosed paragraph **bold *bold-italic*** *italic?* two",
		"- item [three](https://site.test/x)", "| cell 1 | cell 2 |\n| --- | --- |\n| cell 3 | cell 4 |",
		"Entities: \\<tag> &amp; © spaced out © 😀", "x=2", "CDATA outside foreign content: end.",
		"Control chars: abc", "Trailing text without closing tags")
	lacks(t, r.Markdown, "INJECTED", "TEMPLATE CONTENT", "HIDDEN ATTR", "INVISIBLE", "DISPLAY NONE", "SVG TEXT", "\x07", "\x1b")
}

func TestBudget(t *testing.T) {
	src := fixture(t, "article.html")
	full := mustConvert(t, src, Options{BaseURL: base})
	for _, max := range []int{120, 300, 700, 1500, 3000} {
		r := mustConvert(t, src, Options{BaseURL: base, MaxChars: max})
		if !r.Truncated || r.TotalChars != full.TotalChars {
			t.Fatalf("max %d: truncated=%v total=%d (full %d)", max, r.Truncated, r.TotalChars, full.TotalChars)
		}
		if r.EmittedChars > max || r.EmittedChars != utf8.RuneCountInString(r.Markdown) {
			t.Fatalf("max %d: emitted %d (len %d)", max, r.EmittedChars, utf8.RuneCountInString(r.Markdown))
		}
		if !regexp.MustCompile(`\[… truncated: \d+ more characters not shown\]$`).MatchString(r.Markdown) {
			t.Fatalf("max %d: no marker at the end:\n%s", max, r.Markdown)
		}
		body := strings.TrimSuffix(r.Markdown[:strings.LastIndex(r.Markdown, "[… truncated")], "\n\n")
		if body != "" && !strings.HasPrefix(full.Markdown, body) && !strings.HasSuffix(body, "…") {
			// A cut block ends on a whole line of the full output (its
			// links may be written as text to fit).
			lines := strings.Split(body, "\n")
			if !strings.Contains(stripLinks(full.Markdown), stripLinks(lines[len(lines)-1])+"\n") {
				t.Errorf("max %d: cut mid-line:\n%s", max, body)
			}
		}
	}
	// Token budget = 4 characters a token.
	r := mustConvert(t, src, Options{BaseURL: base, MaxTokens: 100})
	if !r.Truncated || r.EmittedChars > 400 || r.Tokens() > 100 {
		t.Errorf("MaxTokens 100: emitted %d chars, %d tokens", r.EmittedChars, r.Tokens())
	}
	// No cut needed.
	r = mustConvert(t, src, Options{BaseURL: base, MaxChars: full.TotalChars})
	if r.Truncated || r.Markdown != full.Markdown {
		t.Error("an exact budget cut the output")
	}
	// A budget smaller than the marker still gives something bounded.
	r = mustConvert(t, src, Options{MaxChars: 5})
	if r.EmittedChars > 5 || !r.Truncated {
		t.Errorf("tiny budget: %q", r.Markdown)
	}
}

func TestBudgetKeepsBlocksWellFormed(t *testing.T) {
	code := "<pre class=\"language-go\">" + strings.Repeat("fmt.Println(\"line\")\n", 200) + "</pre>"
	r := mustConvert(t, code, Options{MaxChars: 500})
	if !strings.HasPrefix(r.Markdown, "```go\n") || strings.Count(r.Markdown, "```") != 2 {
		t.Fatalf("code block not closed:\n%s", r.Markdown)
	}
	var tb strings.Builder
	tb.WriteString("<table><tr><th>k</th><th>v</th></tr>")
	for i := 0; i < 300; i++ {
		tb.WriteString("<tr><td>key" + itoa(i) + "</td><td>value</td></tr>")
	}
	tb.WriteString("</table>")
	r = mustConvert(t, tb.String(), Options{MaxChars: 400})
	if !strings.HasPrefix(r.Markdown, "| k | v |\n| --- | --- |\n| key0 | value |") {
		t.Fatalf("table header lost:\n%s", r.Markdown)
	}
	// References: only the emitted ones are listed.
	var lb strings.Builder
	for i := 0; i < 200; i++ {
		lb.WriteString(`<p>Paragraph with <a href="/l` + itoa(i) + `">link ` + itoa(i) + `</a> and some more words.</p>`)
	}
	r = mustConvert(t, lb.String(), Options{BaseURL: base, LinkMode: LinksReference, MaxChars: 800})
	last := 0
	for _, m := range reRef.FindAllStringSubmatch(r.Markdown, -1) {
		last = max(last, atoiT(t, m[1]))
	}
	if last == 0 || len(r.Links) != last || !strings.HasSuffix(r.Markdown, "["+itoa(last)+"]: https://site.test/l"+itoa(last-1)) {
		t.Fatalf("refs %d, links %d:\n%s", last, len(r.Links), r.Markdown)
	}
	if r.EmittedChars > 800 {
		t.Fatalf("emitted %d > 800", r.EmittedChars)
	}
	// One huge paragraph is cut at a word.
	r = mustConvert(t, "<p>"+strings.Repeat("word ", 1000)+"</p>", Options{MaxChars: 300})
	if !strings.Contains(r.Markdown, "word…") || r.EmittedChars > 300 {
		t.Fatalf("long paragraph cut:\n%s", r.Markdown)
	}
}

func TestDeterministic(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.html")
	for _, f := range files {
		src := fixture(t, filepath.Base(f))
		for _, o := range []Options{{BaseURL: base, Readable: true, LinkMode: LinksReference, IncludeTitle: true}, {MaxChars: 500}} {
			want := mustConvert(t, src, o).Markdown
			var wg sync.WaitGroup
			outs := make([]string, 8)
			for i := range outs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r, _ := Convert(src, o)
					outs[i] = r.Markdown
				}()
			}
			wg.Wait()
			for _, got := range outs {
				if got != want {
					t.Fatalf("%s: output differs between runs", f)
				}
			}
		}
	}
}

func TestHugePage(t *testing.T) {
	if testing.Short() {
		t.Skip("large input")
	}
	var b strings.Builder
	b.WriteString("<html><head><title>Huge</title></head><body><nav><a href=/>home</a></nav><article>")
	for b.Len() < 5<<20 {
		b.WriteString(`<h2>Section</h2><p>Lorem ipsum dolor sit amet, <a href="/x">consectetur</a> adipiscing elit, sed do <b>eiusmod</b> tempor.</p>`)
		b.WriteString(`<ul><li>one</li><li>two</li></ul><table><tr><th>a</th><th>b</th></tr><tr><td>1</td><td>2</td></tr></table>`)
	}
	b.WriteString("</article></body></html>")
	r := mustConvert(t, b.String(), Options{BaseURL: base, Readable: true, MaxTokens: 4000, LinkMode: LinksReference})
	if !r.Truncated || r.EmittedChars > 16000 || r.TotalChars < 1<<20 || !r.Readable {
		t.Fatalf("truncated=%v emitted=%d total=%d readable=%v", r.Truncated, r.EmittedChars, r.TotalChars, r.Readable)
	}
	if len(r.Links) != 1 {
		t.Errorf("one deduplicated link expected, got %d", len(r.Links))
	}
	// Input cap.
	r = mustConvert(t, b.String(), Options{MaxInputBytes: 1 << 20})
	if !r.InputTruncated {
		t.Error("InputTruncated not set")
	}
}

func TestNestingBombs(t *testing.T) {
	if testing.Short() {
		t.Skip("large input")
	}
	const depth = 100000
	for name, open := range map[string][2]string{
		"div":        {"<div>", "</div>"},
		"span":       {"<span>", "</span>"},
		"list":       {"<ul><li>", "</li></ul>"},
		"quote":      {"<blockquote>", "</blockquote>"},
		"bold":       {"<b>", "</b>"},
		"table":      {"<table><tr><td>", "</td></tr></table>"},
		"unclosed-i": {"<i>x", ""},
		"anchor":     {"<a href=/x>", "</a>"},
	} {
		t.Run(name, func(t *testing.T) {
			src := strings.Repeat(open[0], depth) + "<p>DEEP TEXT</p>" + strings.Repeat(open[1], depth) + "<p>AFTER</p>"
			r := mustConvert(t, src, Options{Readable: true})
			if !strings.Contains(r.Markdown, "DEEP TEXT") || !strings.Contains(r.Markdown, "AFTER") {
				t.Fatalf("text lost (degraded=%v): %.300q", r.Degraded, r.Markdown)
			}
			if len(r.Markdown) > 2<<20 {
				t.Fatalf("output %d bytes", len(r.Markdown))
			}
		})
	}
	// A hand-built tree deeper than any parser allows.
	root := deepTree(depth)
	r, err := ConvertNode(root, Options{})
	if err != nil || !strings.Contains(r.Markdown, "BOTTOM") {
		t.Fatalf("ConvertNode deep tree: %v %.200q", err, r.Markdown)
	}
}

func TestBadBaseURL(t *testing.T) {
	if _, err := Convert("<p>x</p>", Options{BaseURL: "/relative"}); err != ErrBadBaseURL {
		t.Fatalf("err = %v", err)
	}
	if _, err := Convert("<p>x</p>", Options{BaseURL: "http://[::1"}); err != ErrBadBaseURL {
		t.Fatalf("err = %v", err)
	}
}

func TestEmptyAndOdd(t *testing.T) {
	for _, src := range []string{"", "   ", "<html></html>", "<frameset><frame src=x></frameset>", "\x00\xff\xfe", "<p>\x00</p>", "<<<>>>", "<!DOCTYPE html><title>T</title>"} {
		r := mustConvert(t, src, Options{Readable: true, IncludeTitle: true, MaxChars: 50})
		if r.EmittedChars > 50 {
			t.Errorf("%q: %q", src, r.Markdown)
		}
	}
	r := mustConvert(t, "<!DOCTYPE html><title>Only title</title>", Options{IncludeTitle: true})
	if r.Markdown != "# Only title" || r.Title != "Only title" {
		t.Errorf("got %q / %q", r.Markdown, r.Title)
	}
}

func TestEstimateTokens(t *testing.T) {
	for s, want := range map[string]int{"": 0, "a": 1, "abcd": 1, "abcde": 2, "ééééé": 2} {
		if got := EstimateTokens(s); got != want {
			t.Errorf("EstimateTokens(%q) = %d, want %d", s, got, want)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func atoiT(t *testing.T, s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			t.Fatalf("not a number: %q", s)
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func TestMaskBeforeBudget(t *testing.T) {
	src := `<p>Token: sk-SECRETVALUE and <a href="https://x.test/?k=sk-SECRETVALUE">link</a></p>` +
		strings.Repeat("<p>filler paragraph text</p>", 50)
	mask := func(s string) string { return strings.ReplaceAll(s, "sk-SECRETVALUE", "[secret:KEY]") }
	for _, mode := range []LinkMode{LinksInline, LinksReference} {
		r := mustConvert(t, src, Options{Mask: mask, LinkMode: mode, MaxChars: 300})
		lacks(t, r.Markdown, "SECRETVALUE")
		// The paragraph's plain text held the value, so it is written from
		// the masked plain text, escaped like any page text.
		contains(t, r.Markdown, `Token: \[secret:KEY\]`)
		if r.EmittedChars > 300 {
			t.Errorf("emitted %d", r.EmittedChars)
		}
		for _, l := range r.Links {
			lacks(t, l.URL, "SECRETVALUE")
		}
	}
	links, _ := Links(src, Options{Mask: mask})
	if len(links) != 1 || strings.Contains(links[0].URL, "SECRETVALUE") {
		t.Errorf("Links = %+v", links)
	}
}
