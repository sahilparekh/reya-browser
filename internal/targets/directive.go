package targets

import "strings"

// A text directive is the part of an address's fragment from ":~:" on ("#:~:text=…"). It makes
// the browser look for the text in the page it loads (in what its text fields hold too), scroll
// to the first match and mark it. Scripts of the page never see the directive, but where the
// page ends up scrolled answers whether the text is there, so it is a question about the page
// that no masking sees. Only the tab's own page takes one; frames do not.

// directiveMark starts the directive inside a fragment.
const directiveMark = ":~:"

// HasTextDirective reports whether the address u carries a directive in its fragment.
func HasTextDirective(u string) bool {
	i := strings.IndexByte(u, '#')
	return i >= 0 && strings.Contains(u[i:], directiveMark)
}

// StripTextDirective returns u without the directive of its fragment: the rest of the fragment
// stays, and a fragment that was only a directive goes with it. An address without one is
// returned as it is.
func StripTextDirective(u string) string {
	i := strings.IndexByte(u, '#')
	if i < 0 {
		return u
	}
	j := strings.Index(u[i:], directiveMark)
	switch {
	case j < 0:
		return u
	case j == 1:
		return u[:i]
	}
	return u[:i+j]
}
