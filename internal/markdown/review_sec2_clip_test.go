package markdown

import (
	"strings"
	"testing"
)

const sec2Secret = "Rev1ew-Host-Secret-Value-4821"

// sec2Mask stands in for the service's masker, which the read tool passes as Options.Mask: it
// hides whole values, and only whole values.
func sec2Mask(s string) string { return strings.ReplaceAll(s, sec2Secret, "[secret:APP_PASS]") }

// The read tool converts a page with the masker in Options.Mask, and the masker recognises only
// whole values, so text must be masked before it is shortened. The page title (or the first
// heading standing in for it) is cut to 300 characters: were it cut first and masked afterwards, a
// value that straddles the cut would lose its tail, no longer be recognised, and show its start in
// the "# title" line. Where the cut falls is set by the text before the value (a title that echoes a
// search term, a name, a page number), so the length of the start shown can be chosen.
func TestReviewReadTitleClippedBeforeMasking(t *testing.T) {
	pad := strings.Repeat("x", 290) // the cut keeps 299 characters and an ellipsis: 9 of the value
	for name, doc := range map[string]string{
		"title":   `<!doctype html><html><head><title>` + pad + sec2Secret + `</title></head><body><p>body</p></body></html>`,
		"heading": `<!doctype html><html><body><h1>` + pad + sec2Secret + `</h1><p>body</p></body></html>`,
	} {
		res, err := Convert(doc, Options{Mask: sec2Mask, IncludeTitle: true})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Markdown, sec2Secret[:9]) {
			line, _, _ := strings.Cut(res.Markdown, "\n")
			t.Errorf("%s: the read output shows the first 9 characters of a stored value: …%s",
				name, line[max(0, len(line)-30):])
		}
	}
}
