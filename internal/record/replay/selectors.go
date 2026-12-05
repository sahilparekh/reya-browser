package replay

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The CSS paths and XPaths in a locator bundle are built by the recorder from masked values, in a
// small fixed shape (see the page engine's bundle). A script file may have been edited, so before
// a selector reaches a page it must have exactly that shape: no pseudo-classes other than
// :nth-of-type, no attribute other than the ones the recorder uses, no XPath function other than
// normalize-space and concat. Anything else is refused, which keeps a page from being handed a
// selector that costs it more than a plain lookup.

const (
	maxSelector  = 2000
	maxCSSSteps  = 8
	maxXPathPart = 8
)

var cssAttrs = []string{"data-testid", "data-test", "data-qa", "data-cy", "name", "aria-label", "type"}

// CheckCSS reports whether css has the shape of a recorded CSS path.
func CheckCSS(css string) error {
	if css == "" || len(css) > maxSelector {
		return errors.New("is empty or too long")
	}
	steps := 0
	p := &scanner{s: css}
	for {
		if err := p.cssStep(); err != nil {
			return err
		}
		steps++
		if steps > maxCSSSteps {
			return errors.New("has too many steps")
		}
		if p.done() {
			return nil
		}
		if !p.take(" > ") {
			return errors.New("is not a recorded CSS path (steps are joined by \" > \")")
		}
	}
}

// CheckXPath reports whether x has the shape of a recorded XPath.
func CheckXPath(x string) error {
	if x == "" || len(x) > maxSelector {
		return errors.New("is empty or too long")
	}
	p := &scanner{s: x}
	switch {
	case p.take("//*[@"):
		attr := p.ident()
		if attr != "id" && !contains(testAttrs, attr) {
			return errors.New("matches an attribute the recorder does not use")
		}
		if !p.take("=") {
			return errNotXPath
		}
		if err := p.xquote(); err != nil {
			return err
		}
		if !p.take("]") {
			return errNotXPath
		}
		if p.done() {
			return nil
		}
		// //*[@id=…]/tag[n]/…: a path under an anchor.
		if attr != "id" || !p.take("/") {
			return errNotXPath
		}
		return p.xpathParts()
	case p.take("//"):
		save := p.i
		if tag := p.ident(); tagRE.MatchString(tag) && p.take("[") {
			switch {
			case p.take("@name="):
				if err := p.xquote(); err != nil {
					return err
				}
				if p.take("]") && p.done() {
					return nil
				}
				return errNotXPath
			case p.take("normalize-space()="):
				if err := p.xquote(); err != nil {
					return err
				}
				if p.take("]") && p.done() {
					return nil
				}
				return errNotXPath
			}
		}
		p.i = save
		return p.xpathParts()
	case p.take("/"):
		return p.xpathParts()
	}
	return errNotXPath
}

var errNotXPath = errors.New("is not a recorded XPath")

type scanner struct {
	s string
	i int
}

func (p *scanner) done() bool { return p.i >= len(p.s) }

func (p *scanner) take(t string) bool {
	if strings.HasPrefix(p.s[p.i:], t) {
		p.i += len(t)
		return true
	}
	return false
}

func (p *scanner) peek() byte {
	if p.done() {
		return 0
	}
	return p.s[p.i]
}

// ident reads [a-z0-9-]* (element and attribute names as the recorder writes them).
func (p *scanner) ident() string {
	start := p.i
	for !p.done() {
		c := p.s[p.i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			p.i++
			continue
		}
		break
	}
	return p.s[start:p.i]
}

func (p *scanner) number() bool {
	start := p.i
	for !p.done() && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
	}
	n := p.i - start
	return n > 0 && n <= 6 && p.s[start] != '0'
}

// cssStep reads one step: *, #id, tag[attr="v"], or tag[type="v"]:nth-of-type(n).
func (p *scanner) cssStep() error {
	switch {
	case p.take("*"):
		return nil
	case p.take("#"):
		return p.cssIdent()
	}
	tag := p.ident()
	if !tagRE.MatchString(tag) {
		return errors.New("is not a recorded CSS path (a step starts with an element name)")
	}
	if p.take("[") {
		attr := p.ident()
		if !contains(cssAttrs, attr) {
			return errors.New("matches an attribute the recorder does not use")
		}
		if !p.take("=") {
			return errors.New("is not a recorded CSS path")
		}
		if err := p.cssQuoted(); err != nil {
			return err
		}
		if !p.take("]") {
			return errors.New("is not a recorded CSS path")
		}
		if attr != "type" {
			return nil
		}
	}
	if p.take(":nth-of-type(") {
		if !p.number() || !p.take(")") {
			return errors.New("has a bad :nth-of-type")
		}
	}
	return nil
}

// cssIdent reads an identifier as CSS.escape writes it.
func (p *scanner) cssIdent() error {
	n := 0
	for !p.done() {
		c := p.s[p.i]
		switch {
		case c == '\\':
			p.i++
			if p.done() {
				return errors.New("has a bad escape")
			}
			if isHex(p.s[p.i]) {
				k := 0
				for !p.done() && isHex(p.s[p.i]) && k < 6 {
					p.i++
					k++
				}
				if !p.take(" ") {
					return errors.New("has a bad escape")
				}
			} else {
				r, size := utf8.DecodeRuneInString(p.s[p.i:])
				if r == '\n' || r == utf8.RuneError {
					return errors.New("has a bad escape")
				}
				p.i += size
			}
		case c >= 0x80:
			r, size := utf8.DecodeRuneInString(p.s[p.i:])
			if r == utf8.RuneError {
				return errors.New("is not UTF-8")
			}
			p.i += size
		case c == '-' || c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			p.i++
		default:
			if n == 0 {
				return errors.New("has an empty id")
			}
			return nil
		}
		n++
	}
	if n == 0 {
		return errors.New("has an empty id")
	}
	return nil
}

// cssQuoted reads a double-quoted value as the recorder writes it.
func (p *scanner) cssQuoted() error {
	if !p.take(`"`) {
		return errors.New("has an unquoted value")
	}
	for !p.done() {
		c := p.s[p.i]
		switch c {
		case '"':
			p.i++
			return nil
		case '\\':
			p.i++
			switch {
			case p.take(`\`), p.take(`"`), p.take("a "):
			default:
				return errors.New("has a bad escape")
			}
		case '\n':
			return errors.New("has a line break in a value")
		default:
			p.i++
		}
	}
	return errors.New("has an unterminated value")
}

// xquote reads an XPath string: '…', "…", or concat('…',"'",'…').
func (p *scanner) xquote() error {
	if p.take("concat(") {
		parts := 0
		for {
			if err := p.xstring(); err != nil {
				return err
			}
			parts++
			if parts > 200 {
				return errors.New("has too many parts")
			}
			if p.take(")") {
				return nil
			}
			if !p.take(",") {
				return errNotXPath
			}
		}
	}
	return p.xstring()
}

func (p *scanner) xstring() error {
	q := p.peek()
	if q != '\'' && q != '"' {
		return errNotXPath
	}
	p.i++
	j := strings.IndexByte(p.s[p.i:], q)
	if j < 0 {
		return errors.New("has an unterminated string")
	}
	p.i += j + 1
	return nil
}

// xpathParts reads tag[n](/tag[n])* up to the end.
func (p *scanner) xpathParts() error {
	for k := 0; ; k++ {
		if k >= maxXPathPart {
			return errors.New("has too many steps")
		}
		if tag := p.ident(); !tagRE.MatchString(tag) {
			return errNotXPath
		}
		if !p.take("[") || !p.number() || !p.take("]") {
			return errNotXPath
		}
		if p.done() {
			return nil
		}
		if !p.take("/") {
			return errNotXPath
		}
	}
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var roleSelector = regexp.MustCompile(`^[A-Za-z][A-Za-z-]{0,63}(\[name="[^"\n]{0,500}"\])?$`)

// CheckSelector reports whether s is a selector a script may give for an element: text=…,
// role=… (with an optional [name="…"]), or a CSS path or XPath (with or without its css= or
// xpath= prefix) of the recorder's shape.
func CheckSelector(s string) error {
	t := strings.TrimSpace(s)
	low := strings.ToLower(t)
	switch {
	case t == "" || len(t) > maxSelector || strings.ContainsAny(t, "\n\x00"):
		return errors.New("is empty, too long or on several lines")
	case strings.HasPrefix(low, "text="):
		if strings.TrimSpace(t[5:]) == "" {
			return errors.New("has no text")
		}
		return nil
	case strings.HasPrefix(low, "role="):
		if !roleSelector.MatchString(strings.TrimSpace(t[5:])) {
			return errors.New(`is not a role selector such as role=button[name="Save"]`)
		}
		return nil
	case strings.HasPrefix(low, "xpath="):
		return CheckXPath(strings.TrimSpace(t[6:]))
	case strings.HasPrefix(t, "/"):
		return CheckXPath(t)
	case strings.HasPrefix(low, "css="):
		return CheckCSS(strings.TrimSpace(t[4:]))
	}
	return CheckCSS(t)
}
