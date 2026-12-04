package snapshot

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func textTree(n int) *Tree {
	b := newFake()
	var kids []*Node
	kids = append(kids, b.n("button", "Go"))
	for i := 0; i < n; i++ {
		kids = append(kids, b.n("paragraph", "", b.n("StaticText", fmt.Sprintf("Paragraph %d of the article body with some words", i))))
	}
	return b.build(b.n("main", "", kids...))
}

// TestReviewFullModeTruncationHasNoFooter guards a fixed bug: in full mode most lines are
// text without refs. When the budget drops them the output is truncated
// but carries no footer and no hint, so the agent cannot tell.
func TestReviewFullModeTruncationHasNoFooter(t *testing.T) {
	tr := textTree(2000)
	reg := NewRegistry()
	reg.Observe(tr.Docs)
	s := Render(tr, reg, RenderOptions{Mode: Full, Seq: 1, Tab: "t1"})
	got := s.Text(TextOptions{MaxTokens: 500})
	if !got.Truncated {
		t.Fatal("expected truncation")
	}
	last := strings.TrimRight(got.Text, "\n")
	last = last[strings.LastIndex(last, "\n")+1:]
	if !strings.Contains(last, "omitted") && !strings.Contains(last, "more") && !strings.Contains(last, "…") && !strings.Contains(last, "↓") {
		t.Fatalf("truncated full-mode text ends without any omitted-lines footer; last line: %q", last)
	}
}

// Properties that hold: no line is cut in half, and when refs are omitted
// the footer is present, whatever the budget.
func TestReviewBudgetNeverCutsLines(t *testing.T) {
	tr := bigTree(300)
	reg := NewRegistry()
	reg.Observe(tr.Docs)
	s := Render(tr, reg, RenderOptions{Seq: 1, Tab: "t1"})
	full := map[string]bool{}
	for _, l := range strings.Split(s.Text(TextOptions{MaxTokens: 1 << 20, Viewport: ViewAll}).Text, "\n") {
		full[l] = true
	}
	for _, max := range []int{40, 60, 80, 100, 150, 200, 333, 500, 1000, 3000} {
		for _, vp := range []ViewportFilter{ViewAuto, ViewVisible, ViewAll} {
			got := s.Text(TextOptions{MaxTokens: max, Viewport: vp})
			if !utf8.ValidString(got.Text) {
				t.Fatalf("max=%d invalid utf8", max)
			}
			lines := strings.Split(strings.TrimRight(got.Text, "\n"), "\n")
			for _, l := range lines[1:] {
				if !full[l] && !strings.Contains(l, "refs") && !strings.Contains(l, "more") {
					// header-less lines must be whole lines of the full text
					if !full[l+":"] && !full[strings.TrimSuffix(l, ":")] {
						t.Errorf("max=%d vp=%s: partial line %q", max, vp, l)
					}
				}
			}
			if got.Omitted.Total() > 0 && !strings.Contains(lines[len(lines)-1], "max_tokens=") {
				t.Errorf("max=%d vp=%s: refs omitted but last line is %q", max, vp, lines[len(lines)-1])
			}
			if got.Tokens != EstimateTokens(got.Text) {
				t.Errorf("token count mismatch")
			}
		}
	}
}

func TestReviewRefsNeverReused(t *testing.T) {
	reg := NewRegistry()
	b := newFake()
	t1 := b.build(b.n("button", "A"), b.n("button", "B"))
	reg.Observe(t1.Docs)
	s1 := Render(t1, reg, RenderOptions{Seq: 1})
	// New document in the same frame: refs must keep growing.
	b2 := newFake()
	b2.loader = "L2"
	t2 := b2.build(b2.n("button", "A"), b2.n("button", "B"))
	reg.Observe(t2.Docs)
	s2 := Render(t2, reg, RenderOptions{Seq: 2})
	seen := map[int]bool{}
	for _, r := range s1.Refs {
		seen[r] = true
	}
	for _, r := range s2.Refs {
		if seen[r] {
			t.Errorf("ref %d reused across documents", r)
		}
	}
}
