package page

import (
	"encoding/base64"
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
		{"check?v=" + v[:9] + "&v=" + v[:10], "check?v=[secret]"}, // a start hides the rest of its word
		{`{"v":"` + v[:9] + `","w":"` + v[:10] + `"}`, `{"v":"[secret]","w":"[secret]"}`},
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
	// The text has the first bytes of "é" but another character: it is not taken for the whole
	// value, and the label ends at a character boundary (the end of the word).
	got := f.Mask("abcdè next")
	if got != "[secret] next" {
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

// Labels the maskers wrote are left whole, even when a value starts or ends like them; text a
// page shaped like a label around a piece of the value is masked as usual.
func TestFragmentSetLabelsLeftWhole(t *testing.T) {
	f := NewFragmentSet()
	f.Add("s1", "PW", "secret:TOKEN-77x")
	f.Add("s1", "AB", "redacted]-Zq9")
	for _, in := range []string{
		"a [secret:TOKEN] b", "a [secret:TOKEN…] b", "a [secret:…TOKEN] b", "a [secret] b",
		"[secret:TOKEN]", "x=[redacted]", "x=[redacted] y=[secret:PW…]",
	} {
		if got := f.Mask(in); got != in {
			t.Errorf("Mask(%q) = %q", in, got)
		}
	}
	for _, in := range []string{
		"[secret:TOKEN-77]", // not a name: shaped by a page
		"[secret secret:TOKEN-7]",
		"[secret:TOKEN-77",
		"[redacted]-Zq",
	} {
		if got := f.Mask(in); got == in {
			t.Errorf("Mask(%q) left it as it is", in)
		}
	}
	if got := f.Mask("title [secret:TOKEN"); got == "title [secret:TOKEN" {
		t.Errorf("Mask left a start shaped like a cut label: %q", got)
	}
}

// The labels must not tell how far a text agrees with a typed secret beyond its first or last
// four characters: an agent that can put text in front of the masker (a page it wrote, a script
// result) would otherwise learn the value one character at a time, by asking whether the label
// swallowed its guess of the next character.
func TestFragmentSetLabelsDoNotFollowTheValue(t *testing.T) {
	const v = "Qx7-Lm4-Rt9-Wz2-Kp5-Vb8!"
	f := NewFragmentSet()
	f.Add("s1", "PW", v)
	shape := func(masked, guess string) string { return strings.ReplaceAll(masked, guess, "<guess>") }
	// Starts: a right and a wrong guess of the next characters are masked alike, whatever
	// follows the guess.
	for n := MinFragment; n < len(v)-1; n++ {
		right, wrong := v[:n+1], v[:n]+"~"
		for _, after := range []string{"", "|", " tail", "\"", "\n", "zz zz"} {
			a, b := f.Mask("x "+right+after), f.Mask("x "+wrong+after)
			if shape(a, right) != shape(b, wrong) {
				t.Fatalf("start of %d: %q and %q are told apart: %q, %q", n, right+after, wrong+after, a, b)
			}
			if strings.Contains(a, v[:MinFragment]) || strings.Contains(b, v[:MinFragment]) {
				t.Fatalf("start of %d left in clear: %q, %q", n, a, b)
			}
		}
	}
	// Ends, the same from the other side.
	for n := MinFragment; n < len(v)-1; n++ {
		right, wrong := v[len(v)-n-1:], "~"+v[len(v)-n:]
		for _, before := range []string{"", "|", "head ", "\"", "zz zz"} {
			a, b := f.Mask(before+right+" x"), f.Mask(before+wrong+" x")
			if shape(a, right) != shape(b, wrong) {
				t.Fatalf("end of %d: %q and %q are told apart: %q, %q", n, before+right, before+wrong, a, b)
			}
		}
	}
	// The same through an encoded spelling: the base64 of a start.
	enc := base64.StdEncoding.EncodeToString
	for n := 8; n < len(v)-3; n++ {
		right, wrong := enc([]byte(v[:n])), enc([]byte(v[:n-1]+"~"))
		a, b := f.Mask("x "+right+" y"), f.Mask("x "+wrong+" y")
		if want := "x [secret:PW…] y"; a != want || b != want {
			t.Fatalf("base64 start of %d told apart: %q, %q", n, a, b)
		}
	}
}
