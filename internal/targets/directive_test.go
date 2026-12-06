package targets

import "testing"

func TestTextDirective(t *testing.T) {
	cases := []struct{ in, out string }{
		{"https://app.test/a", "https://app.test/a"},
		{"https://app.test/a#part", "https://app.test/a#part"},
		{"https://app.test/a#:~:text=word", "https://app.test/a"},
		{"https://app.test/a?q=1#:~:text=one,two&text=three", "https://app.test/a?q=1"},
		{"https://app.test/a#part:~:text=word", "https://app.test/a#part"},
		{"https://app.test/a?x=:~:text=word", "https://app.test/a?x=:~:text=word"},
		{"https://app.test/a#", "https://app.test/a#"},
		{"https://app.test/a#:~:", "https://app.test/a"},
		{"https://app.test/a#x#:~:text=w", "https://app.test/a#x#"},
	}
	for _, c := range cases {
		if got := StripTextDirective(c.in); got != c.out {
			t.Errorf("StripTextDirective(%q) = %q, want %q", c.in, got, c.out)
		}
		if got, want := HasTextDirective(c.in), c.in != c.out; got != want {
			t.Errorf("HasTextDirective(%q) = %v, want %v", c.in, got, want)
		}
		if HasTextDirective(c.out) {
			t.Errorf("%q still has a directive after stripping", c.out)
		}
	}
}
