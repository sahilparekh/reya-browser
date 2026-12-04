package markdown

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// When a document is nested too deeply to parse, the fallback parse drops
// start tags; the raw text of scripts and styles and the content of hidden
// elements must not arrive as visible text.
func TestReviewDegradedParseLeaksHiddenContent(t *testing.T) {
	src := strings.Repeat("<div>", 600) +
		"<script>SCRIPTLEAK()</script><style>STYLELEAK{}</style><div hidden>HIDDENLEAK</div>visible"
	r := mustConvert(t, src, Options{})
	if !r.Degraded {
		t.Fatal("expected the degraded parse")
	}
	lacks(t, r.Markdown, "SCRIPTLEAK", "STYLELEAK", "HIDDENLEAK")
}

// A <base href> with a non-web scheme must not make relative links resolve
// to javascript: or data: URLs, which are refused when written directly.
func TestReviewBaseHrefWithScriptScheme(t *testing.T) {
	for _, b := range []string{"javascript:x", "data:text/html,x"} {
		r := mustConvert(t, `<base href="`+b+`"><a href="y">z</a><img alt="i" src="q">`,
			Options{BaseURL: "https://a.test/", ImageURLs: true})
		lacks(t, r.Markdown, "javascript:", "data:")
	}
}

// Blank lines inside a code block that sits in a list item are kept, so
// the code is what the page showed.
func TestReviewCodeInListLosesBlankLines(t *testing.T) {
	r := mustConvert(t, "<ul><li><pre>a\n\nb\n\n\nc</pre></li></ul>", Options{})
	contains(t, r.Markdown, "  a\n\n  b\n\n\n  c")
}

// A secret that contains Markdown punctuation is written escaped; the Mask
// must still find it (it runs on the plain text).
func TestReviewMaskMissesEscapedSecret(t *testing.T) {
	secret := "p_ss*w[rd]`x"
	mask := func(s string) string { return strings.ReplaceAll(s, secret, "XXX") }
	r := mustConvert(t, "<p>pw: "+secret+" end</p>", Options{Mask: mask})
	lacks(t, r.Markdown, "p_ss", "w\\[rd")
	tx, _ := Text("<p>pw: "+secret+" end</p>", Options{Mask: mask})
	lacks(t, tx.Markdown, secret) // plain text is not escaped: this part holds
}

// A secret split by inline elements would be written with emphasis
// markers inside it; the Mask must still find it.
func TestReviewMaskMissesSecretSplitByMarkup(t *testing.T) {
	mask := func(s string) string { return strings.ReplaceAll(s, "SECRET123", "***") }
	r := mustConvert(t, "<p>S<b>E</b>CRET123 and SEC<em>RET</em>123</p>", Options{Mask: mask})
	lacks(t, r.Markdown, "S**E**CRET", "SEC*RET*123")
}

// A backslash at the end of a text node must not escape the first
// character of the Markdown that follows (a link or emphasis marker).
func TestReviewTrailingBackslashEatsFollowingMarkup(t *testing.T) {
	r := mustConvert(t, `<p>b\<a href="/x">l</a> and a\<b>x</b></p>`, Options{BaseURL: "https://a.test/"})
	for _, bad := range []string{`b\[l](`, `a\**x**`} {
		lacks(t, r.Markdown, bad)
	}
}

// Lines of a paragraph that look like a table header and delimiter row
// are escaped, so page text cannot forge a table.
func TestReviewPipeLinesForgeTable(t *testing.T) {
	r := mustConvert(t, `<p>| a | b |<br>| --- | --- |<br>| 1 | 2 |</p>`, Options{})
	lacks(t, r.Markdown, "\n| --- | --- |")
}

// One very long link must not use the whole budget, be cut inside its URL
// or lose the text after it.
func TestReviewHugeURLStarvesBudget(t *testing.T) {
	huge := "https://x.test/" + strings.Repeat("a", 100000)
	r := mustConvert(t, `<p>before <a href="`+huge+`">link</a> after</p><p>second paragraph</p>`,
		Options{MaxChars: 500})
	contains(t, r.Markdown, "after")
}

// In reference mode a reference list too long for the budget must not
// leave nothing but the truncation marker.
func TestReviewHugeURLEmptiesReferenceOutput(t *testing.T) {
	huge := "https://x.test/" + strings.Repeat("a", 100000)
	r := mustConvert(t, `<p>before <a href="`+huge+`">link</a> after</p>`,
		Options{MaxChars: 500, LinkMode: LinksReference})
	contains(t, r.Markdown, "before")
}

// Nothing that must stay hidden may reach the output.
func TestReviewHiddenContentNeverLeaks(t *testing.T) {
	src := `<title>T</title><body>
<!-- COMMENT --><script>SCRIPT</script><style>.x{}STYLE</style><template>TEMPLATE</template><noscript>NOSCRIPT</noscript>
<div hidden>HIDDENATTR</div><div style="display : none !important">DISPLAYNONE</div><div style="VISIBILITY:Hidden">VISHIDDEN</div>
<div style="content-visibility:hidden">CVHIDDEN</div><dialog>CLOSEDDIALOG</dialog><svg><text>SVGTEXT</text></svg>
<iframe>IFRAME</iframe><object>OBJECT</object><video>VIDEO</video><datalist><option>DATALIST</option></datalist>
<form><input type="password" value="PWVALUE"><input value="TEXTVALUE" name="q"><input type="HIDDEN" value="HIDDENVALUE">
<textarea>TEXTAREACONTENT</textarea><select><option selected>SELECTEDOPT</option></select></form>
<p>shown <span hidden>SPANHIDDEN</span> text<!-- INLINECOMMENT --></p>
<pre>code<!-- PRECOMMENT --><script>PRESCRIPT</script></pre>
<table><tr><th>h<tr><td>c<td hidden>CELLHIDDEN</table>
<p title="TITLEATTR" data-x="DATAATTR">p</p></body>`
	for _, o := range []Options{{}, {Readable: true}, {LinkMode: LinksReference}} {
		for _, plain := range []bool{false, true} {
			r, err := convert(src, o, plain)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range []string{"COMMENT", "SCRIPT", "STYLE", "TEMPLATE", "NOSCRIPT", "HIDDENATTR", "DISPLAYNONE",
				"VISHIDDEN", "CVHIDDEN", "CLOSEDDIALOG", "SVGTEXT", "IFRAME", "OBJECT", "VIDEO", "DATALIST", "PWVALUE",
				"TEXTVALUE", "HIDDENVALUE", "TEXTAREACONTENT", "SPANHIDDEN", "CELLHIDDEN", "TITLEATTR", "DATAATTR"} {
				if strings.Contains(r.Markdown, w) {
					t.Errorf("options %+v plain=%v: output contains %q\n%s", o, plain, w, r.Markdown)
				}
			}
		}
	}
}

// Links with a script or data scheme, however written, are never emitted;
// the same holds for image sources.
func TestReviewDangerousURLsRefused(t *testing.T) {
	for _, h := range []string{
		"javascript:alert(1)", " JAVASCRIPT:1", "java&#9;script:1", "java\nscript:1", "&#x6a;avascript:1",
		"jav&Tab;ascript:1", "\x01javascript:1", "data:text/html,x", "DATA:text/html;base64,AAAA", "vbscript:x", "blob:https://a/b",
	} {
		r := mustConvert(t, `<a href="`+h+`">t</a><img alt="i" src="`+h+`">`,
			Options{BaseURL: "https://a.test/d/p", ImageURLs: true})
		lacks(t, strings.ToLower(r.Markdown), "javascript", "data:", "vbscript", "blob:")
		ls, _ := Links(`<a href="`+h+`">t</a>`, Options{BaseURL: "https://a.test/"})
		if len(ls) != 0 {
			t.Errorf("Links returned %v for %q", ls, h)
		}
	}
}

// Page text cannot forge headings, quotes, lists, fences, links or
// references at the start of a line or inside a line.
func TestReviewNoStructureFromText(t *testing.T) {
	src := "<p>a<br># head<br>&gt; quote<br>- item<br>+ plus<br>1. one<br>2) two<br>```<br>~~~<br>===<br>---<br>    indented<br>[x](http://evil.test)<br>![i](http://evil.test/i.png)<br>[1]: http://evil.test<br>&lt;http://evil.test&gt;<br>&lt;b&gt;bold&lt;/b&gt;</p>"
	for _, lm := range []LinkMode{LinksInline, LinksReference} {
		r := mustConvert(t, src, Options{LinkMode: lm})
		for _, line := range strings.Split(r.Markdown, "\n") {
			switch {
			case strings.HasPrefix(line, "#"), strings.HasPrefix(line, ">"), strings.HasPrefix(line, "- "),
				strings.HasPrefix(line, "+ "), strings.HasPrefix(line, "1. "), strings.HasPrefix(line, "2) "),
				strings.HasPrefix(line, "```"), strings.HasPrefix(line, "~~~"), strings.HasPrefix(line, "==="),
				strings.HasPrefix(line, "---"), strings.HasPrefix(line, "[1]:"), strings.HasPrefix(line, "    "):
				t.Errorf("line %q is read as structure\n%s", line, r.Markdown)
			}
		}
		lacks(t, strings.ReplaceAll(r.Markdown, `\<`, ""), "[x](", "![i](", "<http", "<b>")
	}
	// Image alt text and titles cannot close the bracket either.
	r := mustConvert(t, `<title>t *x* [y](z)</title><p><img alt="a](http://evil) [b" src="/i.png"></p>`,
		Options{IncludeTitle: true, ImageURLs: true, BaseURL: "https://a.test/"})
	lacks(t, strings.ReplaceAll(r.Markdown, `\]`, ""), "](http://evil)", "[y](z)")
}

// A code block's fence is longer than any run of backticks inside, and an
// inline code span survives backticks at its ends.
func TestReviewFencesHold(t *testing.T) {
	for _, run := range []string{"`", "``", "```", "````", "`````````"} {
		r := mustConvert(t, "<pre>x\n"+run+"\ny</pre><p>after</p>", Options{})
		lines := strings.Split(r.Markdown, "\n")
		open := lines[0]
		if len(open) <= len(run) || strings.Trim(open, "`") != "" {
			t.Errorf("run %q: opening fence %q", run, open)
		}
		if lines[len(lines)-3] != open {
			t.Errorf("run %q: closing fence %q\n%s", run, lines[len(lines)-3], r.Markdown)
		}
	}
	r := mustConvert(t, "<p><code>`a`</code> <code>``</code> <code>a`b</code></p>", Options{})
	contains(t, r.Markdown, "`` `a` ``", "``` `` ```", "``a`b``")
}

// Whitespace in pre is kept except for the leading and trailing blank lines.
func TestReviewPreWhitespace(t *testing.T) {
	r := mustConvert(t, "<pre>\n\n  a\t b  \n\n   c\n\n</pre>", Options{})
	if r.Markdown != "```\n  a\t b  \n\n   c\n```" {
		t.Errorf("got %q", r.Markdown)
	}
}

// Pipes, spans and nesting in tables do not break the grid.
func TestReviewTableEdges(t *testing.T) {
	r := mustConvert(t, `<table><tr><th>A|B<th>C
<tr><td rowspan=2>x<td>1<tr><td>2
<tr><td colspan=2>wide<tr><td><table><tr><td>in1<td>in2</table><td><code>a|b</code></table>`, Options{})
	contains(t, r.Markdown, `| A\|B | C |`, "| x | 1 |", "| x | 2 |", "| wide | wide |", "| in1, in2 |", "`a\\|b`")
	for _, line := range strings.Split(r.Markdown, "\n") {
		if !strings.HasPrefix(line, "| ") || !strings.HasSuffix(line, " |") {
			t.Errorf("not a table row: %q", line)
		}
		if n := strings.Count(strings.ReplaceAll(line, `\|`, ""), "|"); n != 3 {
			t.Errorf("row %q has %d separators", line, n)
		}
	}
	// A rowspan of 0, a negative or absurd span and span text are bounded.
	r = mustConvert(t, `<table><tr><th>a<th>b<tr><td rowspan=-3 colspan=99999999999999>x<td>y</table>`, Options{})
	if strings.Count(strings.Split(r.Markdown, "\n")[0], "|") > 3*DefaultMaxTableCols+2 {
		t.Errorf("colspan not capped: %s", r.Markdown)
	}
}

// The budget holds for every size and mode, never splits a rune and keeps
// code fences balanced, with reference links, masking and a title.
func TestReviewBudgetSweep(t *testing.T) {
	src := `<title>Some title</title><h1>Heading</h1><p>` + strings.Repeat("word ", 40) + `<a href="/a/very/long/path/one">one</a>
<a href="/two">two é</a> ` + strings.Repeat("ünï ", 30) + `</p><ul><li>a <a href="/three">three</a><li>b</ul>
<pre>line1
line2
line3
line4 ` + "```" + `</pre>
<table><tr><th>h1<th>h2<tr><td>1<td><a href="/four">four</a><tr><td>2<td>x<tr><td>3<td>y</table>
<p>tail <a href="/five">five</a> 😀😀😀</p>`
	for _, lm := range []LinkMode{LinksInline, LinksReference, LinksNone} {
		for _, rd := range []bool{false, true} {
			for _, plain := range []bool{false, true} {
				for n := 1; n <= 450; n++ {
					o := Options{BaseURL: base, LinkMode: lm, Readable: rd, MaxChars: n, IncludeTitle: true, ImageURLs: true,
						Mask: func(s string) string { return strings.ReplaceAll(s, "word", "w") }}
					r, _ := convert(src, o, plain)
					if got := utf8.RuneCountInString(r.Markdown); got > n || got != r.EmittedChars || !utf8.ValidString(r.Markdown) {
						t.Fatalf("mode %v readable=%v plain=%v max=%d: %d chars, emitted %d, valid=%v\n%s",
							lm, rd, plain, n, got, r.EmittedChars, utf8.ValidString(r.Markdown), r.Markdown)
					}
					if !plain && strings.Count(r.Markdown, "\n```")%2 == 1 {
						t.Fatalf("max=%d: unbalanced fence\n%s", n, r.Markdown)
					}
				}
			}
		}
	}
}

// Mask runs on what is returned: the secret is gone before the cut, even
// when the cut falls inside it, and Links and Title are masked as well.
func TestReviewMaskAndTruncation(t *testing.T) {
	secret := "SECRET123"
	mask := func(s string) string { return strings.ReplaceAll(s, secret, "***") }
	src := `<title>` + secret + ` title</title><p>` + strings.Repeat("filler ", 30) + secret + ` tail</p>
<p><a href="/` + secret + `">` + secret + `</a> <img alt="` + secret + `" src="/a"></p>`
	for n := 20; n < 400; n += 3 {
		for _, lm := range []LinkMode{LinksInline, LinksReference} {
			r := mustConvert(t, src, Options{Mask: mask, MaxChars: n, LinkMode: lm, BaseURL: "https://a.test/", IncludeTitle: true, ImageURLs: true})
			if strings.Contains(r.Markdown, secret) || strings.Contains(r.Title, secret) {
				t.Fatalf("max=%d: secret in %q / %q", n, r.Markdown, r.Title)
			}
			for _, l := range r.Links {
				if strings.Contains(l.URL+l.Text, secret) {
					t.Fatalf("secret in link %v", l)
				}
			}
		}
	}
	ls, _ := Links(src, Options{Mask: mask, BaseURL: "https://a.test/"})
	for _, l := range ls {
		if strings.Contains(l.URL+l.Text, secret) {
			t.Fatalf("secret in Links result %v", l)
		}
	}
	// Soft hyphens, zero-width characters and entities inside the secret do
	// not defeat it, because they are normalised before the mask runs.
	r := mustConvert(t, "<p>SEC&shy;RET&#49;23 SE&#67;RET123 SEC<!-- c -->RET123 SECRET&#x31;23 SE​CRET123</p>", Options{Mask: mask})
	lacks(t, r.Markdown, secret)
}

// Invalid UTF-8 and odd characters in any position give valid output.
func TestReviewInvalidUTF8(t *testing.T) {
	bad := "\xff\xfe\xc3(\xe2\x82"
	src := `<title>` + bad + `</title><h1>` + bad + `</h1><p>` + bad + `<a href="/x` + bad + `" title="` + bad + `">` + bad + `</a>
<img alt="` + bad + `" src="/i` + bad + `"><code>` + bad + `</code></p><pre>` + bad + `</pre>
<table><tr><th>` + bad + `<tr><td>` + bad + `</table><form><input name="` + bad + `" placeholder="` + bad + `"><button>` + bad + `</button></form>
<ul><li>` + bad + `</ul><dl><dt>` + bad + `<dd>` + bad + `</dl>`
	for _, lm := range []LinkMode{LinksInline, LinksReference, LinksNone} {
		for _, n := range []int{0, 37, 200} {
			for _, plain := range []bool{false, true} {
				r, _ := convert(src, Options{BaseURL: "https://a.test/" + bad, LinkMode: lm, MaxChars: n, IncludeTitle: true, ImageURLs: true}, plain)
				if !utf8.ValidString(r.Markdown) || !utf8.ValidString(r.Title) {
					t.Fatalf("invalid UTF-8 (mode %v, max %d, plain %v): %q", lm, n, plain, r.Markdown)
				}
				for _, l := range r.Links {
					if !utf8.ValidString(l.URL) || !utf8.ValidString(l.Text) {
						t.Fatalf("invalid UTF-8 in link %+q", []string{l.Text, l.URL})
					}
				}
			}
		}
	}
	ls, _ := Links(src, Options{BaseURL: "https://a.test/"})
	for _, l := range ls {
		if !utf8.ValidString(l.URL) || !utf8.ValidString(l.Text) {
			t.Fatalf("invalid UTF-8 in Links result %+q", []string{l.Text, l.URL})
		}
	}
}

// Hostile shapes run in bounded time. The bound is generous; a quadratic
// pass over these inputs would take far longer.
func TestReviewHostileShapesAreFast(t *testing.T) {
	shapes := map[string]string{
		"open anchors":      strings.Repeat(`<a href=x><div>t `, 20000),
		"open bold":         strings.Repeat(`<b><div>t `, 20000),
		"nested tables":     strings.Repeat(`<table><tr><td>`, 450) + strings.Repeat("<table><tr><td>x</td></tr></table>", 3000),
		"open lists":        strings.Repeat(`<ul><li>t`, 20000),
		"open quotes":       strings.Repeat(`<blockquote>t`, 20000),
		"aria-hidden":       strings.Repeat(`<div aria-hidden=true>text text text `, 500) + strings.Repeat("<p>x</p>", 20000),
		"readable wrappers": strings.Repeat(`<div class=content><p>aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, b, c, d`, 5000),
		"open emphasis":     strings.Repeat(`<span><em>x `, 20000),
		"degraded":          strings.Repeat("<div>", 3000) + strings.Repeat("text <p>", 20000),
		"span bomb":         "<table><tr><th>a<th>b" + strings.Repeat("<tr><td rowspan=1000>x<td colspan=1000>y", 20000) + "</table>",
		"many links":        strings.Repeat(`<a href="/p?i=1">a</a> `, 30000),
		"huge cells":        "<table><tr><th>a<tr><td>" + strings.Repeat("word ", 200000) + "</table>",
		"forms":             strings.Repeat(`<form><input name=a><select><option>1<option>2</select></form>`, 5000),
	}
	for name, src := range shapes {
		for _, o := range []Options{{}, {Readable: true, LinkMode: LinksReference, MaxChars: 5000}} {
			start := time.Now()
			r, err := Convert(src, o)
			if err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); d > 20*time.Second { // generous: the race detector on a busy shared runner is slow
				t.Errorf("%s (readable=%v) took %v", name, o.Readable, d)
			}
			if !utf8.ValidString(r.Markdown) {
				t.Errorf("%s: invalid UTF-8", name)
			}
		}
	}
}

// Relative and odd links resolve against the base the way a browser does.
func TestReviewURLResolution(t *testing.T) {
	o := Options{BaseURL: "https://a.test/d/p?q=1#f", KeepFragmentLinks: true}
	r := mustConvert(t, `<a href="x">1</a> <a href="../y">2</a> <a href="/z">3</a> <a href="//b.test/w">4</a> <a href="?k=2">5</a>
<a href="#s">6</a> <a href="mailto:a@b.c">7</a> <a href="/a b(c)">8</a> <a href="  /trim  ">9</a>`, o)
	contains(t, r.Markdown, "[1](https://a.test/d/x)", "[2](https://a.test/y)", "[3](https://a.test/z)", "[4](https://b.test/w)",
		"[5](https://a.test/d/p?k=2)", "[6](https://a.test/d/p?q=1#s)", "[7](mailto:a@b.c)", "[8](https://a.test/a%20b%28c%29)", "[9](https://a.test/trim)")
	// A <base href> is resolved against the page URL.
	r = mustConvert(t, `<base href="/other/"><a href="x">1</a>`, Options{BaseURL: "https://a.test/d/p"})
	contains(t, r.Markdown, "[1](https://a.test/other/x)")
	// Links to the page itself are dropped unless asked for.
	r = mustConvert(t, `<a href="#s">s</a> <a href="p#s">t</a> <a href="p?q=1#s">u</a>`, Options{BaseURL: "https://a.test/d/p?q=1"})
	contains(t, r.Markdown, "s [t](https://a.test/d/p#s) u") // only the link with the same query is the page itself
}

// Form values and other raw text below the depth cap stay out as well.
func TestReviewDegradedParseKeepsValuesOut(t *testing.T) {
	src := strings.Repeat("<div>", 600) + `<textarea>TAVALUE</textarea><select><option>OPTVAL</option></select>` +
		`<noembed>NOEMBED</noembed><div aria-hidden="true">ARIAH</div><div style="display:none">DISPNONE</div>` +
		`<iframe>IFRAMETXT</iframe><svg><text>SVGT</text></svg>shown`
	for _, plain := range []bool{false, true} {
		r, _ := convert(src, Options{}, plain)
		if !r.Degraded {
			t.Fatal("expected the degraded parse")
		}
		lacks(t, r.Markdown, "TAVALUE", "OPTVAL", "NOEMBED", "ARIAH", "DISPNONE", "IFRAMETXT", "SVGT")
		contains(t, r.Markdown, "shown")
	}
	// The text-only fallback skips the same content.
	doc := textDoc(`<p>a</p><script>S1</script><div hidden>H1</div><textarea>T1</textarea><span aria-hidden=true>A1</span><p>b</p>`)
	r, _ := ConvertNode(doc, Options{})
	lacks(t, r.Markdown, "S1", "H1", "T1", "A1")
	contains(t, r.Markdown, "a", "b")
}

// The mask sees each run's plain text: across a link boundary, in a title,
// in alt text, in a URL (before it is encoded) and in Links. A table cell
// boundary does not join cells.
func TestReviewMaskPlainTextEverywhere(t *testing.T) {
	const secret = "p_ss*w[rd]`x9"
	mask := func(s string) string { return strings.ReplaceAll(s, secret, "MASKED") }
	src := `<title>t ` + secret + `</title><body>
<p>a p_ss*w<a href="/x">[rd]` + "`" + `x9</a> b</p>
<p><img alt="` + secret + `" src="/i.png"> <a href="/q?k=` + secret + `">go</a></p>
<table><tr><th>k<th>v<tr><td>p_ss*w<td>[rd]` + "`" + `x9</table>
<h2>h ` + secret + `</h2><ul><li>li ` + secret + `</ul><pre>code ` + secret + `</pre>
<form><label for=f>` + secret + `</label><input id=f><button>` + secret + `</button></form></body>`
	for _, lm := range []LinkMode{LinksInline, LinksReference, LinksNone} {
		for _, plain := range []bool{false, true} {
			r, _ := convert(src, Options{Mask: mask, LinkMode: lm, BaseURL: "https://a.test/", IncludeTitle: true, ImageURLs: true}, plain)
			for _, line := range strings.Split(r.Markdown, "\n") {
				if strings.Contains(line, " | ") && strings.HasPrefix(strings.TrimLeft(line, "| "), "p_ss") {
					continue // the table row, whose cells each hold part of it
				}
				for _, frag := range []string{"p_ss", "w[rd", `w\[rd`, "rd%5D", "x9"} {
					if strings.Contains(line, frag) {
						t.Errorf("mode %v plain=%v: %q in\n%s", lm, plain, frag, r.Markdown)
					}
				}
			}
			if strings.Contains(r.Title, "p_ss") {
				t.Errorf("title %q", r.Title)
			}
			for _, l := range r.Links {
				if strings.Contains(l.URL+l.Text, "p_ss") || strings.Contains(l.URL, "%5Brd") {
					t.Errorf("link %+v", l)
				}
			}
		}
	}
	// The cells stay apart: neither holds the whole value.
	r := mustConvert(t, src, Options{Mask: mask})
	contains(t, r.Markdown, `| p_ss\*w | \[rd\]`+"\\`"+`x9 |`)
	ls, _ := Links(src, Options{Mask: mask, BaseURL: "https://a.test/"})
	for _, l := range ls {
		if strings.Contains(l.URL+l.Text, "p_ss") || strings.Contains(l.URL, "%5Brd") || strings.Contains(l.URL, "[rd") {
			t.Errorf("Links: %+v", l)
		}
	}
}

// A long URL under the cap, too long for the budget, does not starve the
// output: the block is written with its link as text, in both link modes,
// and a cut never falls inside link markup.
func TestReviewLongURLBelowCap(t *testing.T) {
	long := "https://x.test/" + strings.Repeat("b", 1500)
	for _, lm := range []LinkMode{LinksInline, LinksReference} {
		r := mustConvert(t, `<p>before <a href="`+long+`">link text</a> after</p><p>second paragraph</p>`,
			Options{MaxChars: 500, LinkMode: lm})
		contains(t, r.Markdown, "before link text after", "second paragraph")
		if r.EmittedChars > 500 {
			t.Errorf("emitted %d", r.EmittedChars)
		}
	}
	var b strings.Builder
	for i := 0; i < 60; i++ {
		b.WriteString(`word <a href="/l` + itoa(i) + `">link number ` + itoa(i) + `</a> <code>a b c</code> `)
	}
	for n := 100; n < 1500; n += 37 {
		r := mustConvert(t, "<p>"+b.String()+"</p>", Options{MaxChars: n, BaseURL: "https://a.test/"})
		body := r.Markdown[:strings.LastIndex(r.Markdown, "[… truncated")]
		if s := stripLinks(body); strings.Count(s, "[")-strings.Count(s, `\[`) != 0 || strings.Count(s, "`")%2 != 0 {
			t.Fatalf("max %d: cut inside markup:\n%s", n, body)
		}
	}
	// URLs over the cap are never written; the text stays.
	r := mustConvert(t, `<p><a href="https://x.test/`+strings.Repeat("c", MaxURLChars)+`">kept text</a>
<img alt="pic" src="https://x.test/`+strings.Repeat("d", MaxURLChars)+`"></p>`, Options{ImageURLs: true})
	contains(t, r.Markdown, "kept text [long URL omitted]", "![pic]")
	lacks(t, r.Markdown, "ccccc", "ddddd")
}
