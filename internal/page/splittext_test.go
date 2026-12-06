package page

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

func splitTree(names ...string) *snapshot.Tree {
	root := &snapshot.Node{Role: "RootWebArea"}
	for _, n := range names {
		root.Children = append(root.Children, &snapshot.Node{Role: "StaticText", Name: n})
	}
	return &snapshot.Tree{Root: root}
}

func shownNames(t *snapshot.Tree) []string {
	var out []string
	t.Walk(func(n *snapshot.Node) {
		if n.Role == "StaticText" {
			out = append(out, n.Name)
		}
	})
	return out
}

// The text waits compare against is the text the snapshot shows: for a code drawn one digit per
// box, no run of its digits, spaced or not, can be matched, and the label can.
func TestShownTextHidesSplitCode(t *testing.T) {
	const code = "73104429"
	clean := func(s string) string { return strings.ReplaceAll(s, code, "[secret:PIN]") }
	names := []string{"Code"}
	for _, c := range code {
		names = append(names, string(c))
	}
	names = append(names, "Resend")
	tr := splitTree(names...)
	hideSplitText(tr, clean)
	shown := strings.Join(shownNames(tr), "|")
	if strings.Contains(shown, "731") || strings.Count(shown, "|7|") > 0 {
		t.Fatalf("the snapshot shows the code: %s", shown)
	}
	for i := 0; i < len(code); i++ {
		for j := i + 2; j <= len(code); j++ {
			run := code[i:j]
			for _, want := range []string{run, strings.Join(strings.Split(run, ""), " "), "code " + strings.Join(strings.Split(run, ""), " ")} {
				if shownTextContains(tr, foldText(want)) {
					t.Errorf("the text waits compare against shows %q of the code the snapshot hides (%s)", want, shown)
				}
			}
		}
	}
	if !shownTextContains(tr, foldText("Code [secret:PIN] Resend")) {
		t.Errorf("the masked text does not read as the snapshot shows it: %s", shown)
	}
}

// The masked join is spread over the nodes it covers: short text nodes before and after a split
// value keep their text, and read in order the nodes show exactly the masked join.
func TestSplitTextHidesOnlyWhatTheMaskCovers(t *testing.T) {
	const code = "8812"
	clean := func(s string) string { return strings.ReplaceAll(s, code, "[secret:PIN]") }
	tr := splitTree("a", "b", "c", "8", "81", "2", "x", "y")
	hideSplitText(tr, clean)
	got := shownNames(tr)
	want := []string{"a", "b", "c", "[secret:PIN]", "", "", "x", "y"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("names = %q, want %q", got, want)
	}
	// A node partly inside the value shows its outside part with the label.
	tr = splitTree("q", "z8", "81", "2w", "k")
	hideSplitText(tr, clean)
	got = shownNames(tr)
	want = []string{"q", "z[secret:PIN]w", "", "", "k"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("names = %q, want %q", got, want)
	}
	// Spaced pieces are joined without their white space when only that shows the value.
	tr = splitTree("8 ", "8", " 1", "2")
	hideSplitText(tr, clean)
	if j := strings.Join(shownNames(tr), ""); strings.ContainsAny(j, "128") || !strings.Contains(j, "[secret:PIN]") {
		t.Fatalf("names = %q", shownNames(tr))
	}
}
