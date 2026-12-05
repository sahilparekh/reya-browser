package page

import (
	"encoding/json"
	"strings"
	"testing"
)

const bundleSecret = "Zq9-Shown-Api-Key-55120"

// bundleMask is no stronger than the agent channel's masker for a secret that was never typed:
// the value whole, and a start of six characters or more cut short before "…".
func bundleMask(s string) string {
	s = strings.ReplaceAll(s, bundleSecret, "[secret:KEY]")
	for n := len(bundleSecret) - 1; n >= 6; n-- {
		s = strings.ReplaceAll(s, bundleSecret[:n]+"…", "[secret:KEY…]")
	}
	return s
}

// The bundle masks every value whole before it normalises and cuts it, and builds no selector
// from a value the masker changed.
func TestBundleMasksBeforeCutting(t *testing.T) {
	text := "API key " + strings.Repeat("k", 59) + "  \n " + bundleSecret + " more"
	raw := &rawLocators{Tag: "button", Text: text, AriaLabel: "Copy " + bundleSecret,
		TestID: &attrValue{Attr: "data-testid", Value: bundleSecret},
		// A value the page cut at its own limit: the cut is marked, so a start of it is hidden too.
		Placeholder: strings.Repeat("p", 10) + bundleSecret[:12] + "…",
		CSS:         []cssStep{{Tag: "div", ID: "main"}, {Tag: "button", Test: &attrValue{Attr: "data-testid", Value: bundleSecret}}},
		CSSUnique:   true,
		XPath:       &rawXPath{Kind: "testid", Attr: "data-testid", Value: bundleSecret, Unique: true},
		Shadow:      []hostStep{{Tag: "x-card", ID: bundleSecret}},
		Frame:       &rawFrame{URL: "https://app.test/?k=" + bundleSecret, ID: bundleSecret, Title: "Pay"},
		BBox:        []float64{0, 0, 1, 1}}
	b := ResolvedTarget{raw: raw}.Bundle(bundleMask)
	out := string(b)
	for n := 6; n <= len(bundleSecret); n++ {
		if strings.Contains(out, bundleSecret[:n]) || strings.Contains(out, bundleSecret[len(bundleSecret)-n:]) {
			t.Fatalf("the bundle holds part of the secret (%d characters): %s", n, out)
		}
	}
	var got struct {
		Text   string          `json:"text"`
		CSS    string          `json:"css"`
		XPath  string          `json:"xpath"`
		Unique map[string]bool `json:"unique"`
		Shadow []string        `json:"shadow"`
		Frame  []map[string]string
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.CSS != "#main > button" || got.Unique["css"] || got.XPath != "" || got.Shadow[0] != "x-card" ||
		got.Frame[0]["css"] != `iframe[title="Pay"]` {
		t.Fatalf("selectors: %s", out)
	}
	if !strings.HasPrefix(got.Text, "API key kkk") || !strings.HasSuffix(got.Text, "…") || strings.Contains(got.Text, "  ") {
		t.Fatalf("text %q", got.Text)
	}
	if (ResolvedTarget{}).Bundle(bundleMask) != nil {
		t.Fatal("a bundle without page data")
	}
}

func TestSelectorQuoting(t *testing.T) {
	for in, want := range map[string]string{"main": "main", "1a": `\31 a`, "a b": `a\ b`, "-": `\-`, "x.y": `x\.y`} {
		if got := cssEscape(in); got != want {
			t.Errorf("cssEscape(%q) = %q, want %q", in, got, want)
		}
	}
	if got := cssQuote(`a"b\c`); got != `"a\"b\\c"` {
		t.Errorf("cssQuote = %s", got)
	}
	if got := xpathQuote(`it's "x"`); got != `concat('it',"'",'s "x"')` {
		t.Errorf("xpathQuote = %s", got)
	}
}
