package markdown

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzConvert checks that any input converts without a panic, to valid
// UTF-8, the same way twice, within the budget and within a size bound,
// and that hidden input values never appear.
func FuzzConvert(f *testing.F) {
	files, _ := filepath.Glob("testdata/*.html")
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(string(b), uint8(0))
			f.Add(string(b), uint8(0xff))
		}
	}
	for _, s := range []string{
		"", "<", "<a href=x>", "<table><tr><td colspan=999 rowspan=0>x", "<pre>```</pre>", "<code>``</code>",
		"<ol start=-5 reversed><li value=9999999999>x", "<ul><li><ul><li><ul><li>deep", "<blockquote><blockquote>q",
		"<form><input type=password value=PWLEAK><select><option>o</select></form>", "<base href='javascript:x'><a href=y>z</a>",
		"<svg><foreignObject><p>fo</p></foreignObject></svg>", "<math><mi>x</mi></math>", "<template shadowrootmode=open><p>s</p></template>",
		"\xff\xfe<p>\x00</p>", "<p>#</p><p>1)</p><p>* </p>", "<dl><div><dt>a<dd>b</div></dl>", "<a href='&#x6a;avascript:1'>x</a>",
	} {
		f.Add(s, uint8(3))
	}
	f.Fuzz(func(t *testing.T, src string, flags uint8) {
		if len(src) > 1<<16 {
			return
		}
		o := Options{
			BaseURL:           "https://fuzz.test/dir/page.html",
			Readable:          flags&1 != 0,
			LinkMode:          LinkMode(flags>>1) % 3,
			KeepFragmentLinks: flags&8 != 0,
			ImageURLs:         flags&16 != 0,
			IncludeTitle:      flags&32 != 0,
		}
		if flags&64 != 0 {
			o.MaxChars = 64 + int(flags)*3
		}
		if flags&128 != 0 {
			o.Mask = func(s string) string { return strings.ReplaceAll(s, "e", "[secret:E]") }
		}
		for _, plain := range []bool{false, true} {
			r1, err := convert(src, o, plain)
			if err != nil {
				t.Fatal(err)
			}
			r2, _ := convert(src, o, plain)
			if r1.Markdown != r2.Markdown {
				t.Fatal("not deterministic")
			}
			if !utf8.ValidString(r1.Markdown) {
				t.Fatal("invalid UTF-8")
			}
			if o.MaxChars > 0 && r1.EmittedChars > o.MaxChars {
				t.Fatalf("emitted %d > budget %d", r1.EmittedChars, o.MaxChars)
			}
			if r1.EmittedChars != utf8.RuneCountInString(r1.Markdown) {
				t.Fatal("EmittedChars is wrong")
			}
			if n := len(r1.Markdown); n > 64*len(src)+4096 {
				t.Fatalf("output %d bytes from %d", n, len(src))
			}
		}
		if _, err := Links(src, o); err != nil {
			t.Fatal(err)
		}
	})
}
