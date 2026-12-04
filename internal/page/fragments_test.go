package page

import (
	"math/rand/v2"
	"strings"
	"testing"
)

func TestFragmentSetMasksStartsAndEnds(t *testing.T) {
	const v = "Qx7-Lm4-Rt9-Wz2-Kp5-Vb8!"
	f := NewFragmentSet()
	f.Add("s1", "", v)
	for _, c := range []struct{ in, want string }{
		{"ends in: " + v[len(v)-6:], "ends in: [secret]"},
		{"ends in: " + v[len(v)-4:] + ".", "ends in: [secret]."},
		{"typed " + v[:5] + " so far", "typed [secret] so far"},
		{"whole " + v + " here", "whole [secret] here"},
		{"check?v=" + v[:9] + "&v=" + v[:10], "check?v=[secret]&v=[secret]"},
		{"middle " + v[5:15] + " only", "middle " + v[5:15] + " only"}, // neither a start nor an end
		{"short " + v[:3] + " and " + v[len(v)-3:], "short " + v[:3] + " and " + v[len(v)-3:]},
		{"encoded " + "Qx7-Lm4-Rt9-Wz2-Kp5-Vb8%21", "encoded [secret]"},
		{"", ""},
	} {
		if got := f.Mask(c.in); got != c.want {
			t.Errorf("Mask(%q) = %q; want %q", c.in, got, c.want)
		}
	}
	if !f.Contains("x"+v[len(v)-4:]) || f.Contains("nothing here") {
		t.Error("Contains")
	}
	f.Drop("s1")
	if got := f.Mask(v); got != v || !f.Empty() {
		t.Errorf("after Drop: %q", got)
	}
}

func TestFragmentSetWholeCharacters(t *testing.T) {
	f := NewFragmentSet()
	f.Add("", "", "abcdé€xyz")
	// The text has the first bytes of "é" but another character: the match ends before it.
	got := f.Mask("abcdè")
	if got != "[secret]è" {
		t.Errorf("got %q", got)
	}
	if got := f.Mask("€xyz!"); got != "[secret]!" {
		t.Errorf("got %q", got)
	}
}

// BenchmarkFragmentSetMask1MB masks a 1 MB text with five 40-character secrets typed.
func BenchmarkFragmentSetMask1MB(b *testing.B) {
	r := rand.New(rand.NewPCG(1, 2))
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_!"
	rnd := func(n int) string {
		var s strings.Builder
		for range n {
			s.WriteByte(letters[r.IntN(len(letters))])
		}
		return s.String()
	}
	f := NewFragmentSet()
	var secrets []string
	for range 5 {
		s := rnd(40)
		secrets = append(secrets, s)
		f.Add("s", "", s)
	}
	var text strings.Builder
	for text.Len() < 1<<20 {
		text.WriteString(rnd(200))
		text.WriteString(" ")
		text.WriteString(secrets[r.IntN(5)][:10]) // a few starts in the text
		text.WriteString(" ")
	}
	in := text.String()
	b.SetBytes(int64(len(in)))
	b.ResetTimer()
	for range b.N {
		_ = f.Mask(in)
	}
}

func TestFragmentSetLabels(t *testing.T) {
	f := NewFragmentSet()
	f.Add("s1", "PW", "Qx7-Lm4-Rt9")
	for _, c := range []struct{ in, want string }{
		{"a Qx7-Lm4-Rt9 b", "a [secret:PW] b"},
		{"typed Qx7-L", "typed [secret:PW…]"},
		{"ends in -Rt9", "ends in [secret:…PW]"},
	} {
		if got := f.Mask(c.in); got != c.want {
			t.Errorf("Mask(%q) = %q; want %q", c.in, got, c.want)
		}
	}
}
