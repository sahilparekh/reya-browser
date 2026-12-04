package snapshot

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzReviewTextBudget(f *testing.F) {
	f.Add(50, 500, 0, "")
	f.Add(400, 40, 1, "number 4")
	f.Add(5, 1, 2, "/num.*7/i")
	f.Add(300, 3000, 0, "(")
	f.Fuzz(func(t *testing.T, n, max, vp int, q string) {
		if n < 0 || n > 600 {
			return
		}
		tr := bigTree(n)
		reg := NewRegistry()
		reg.Observe(tr.Docs)
		s := Render(tr, reg, RenderOptions{Seq: 1, Tab: "t1"})
		views := []ViewportFilter{ViewAuto, ViewVisible, ViewAll}
		if vp < 0 {
			vp = -vp
		}
		got := s.Text(TextOptions{MaxTokens: max, Viewport: views[vp%3], Query: q})
		if !utf8.ValidString(got.Text) {
			t.Fatal("invalid utf8")
		}
		if got.Tokens != EstimateTokens(got.Text) {
			t.Fatal("token mismatch")
		}
		if strings.Contains(got.Text, "\x00") {
			t.Fatal("nul")
		}
		if q == "" && got.Omitted.Total() > 0 && !strings.Contains(got.Text, "max_tokens=") {
			t.Fatalf("refs omitted, no footer:\n%s", got.Text)
		}
		if q == "" && max >= 300 && got.Tokens > max {
			t.Fatalf("over budget: %d > %d", got.Tokens, max)
		}
	})
}
