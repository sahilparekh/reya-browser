package page

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// A selector is a question about the page, and its answer (found, not found, how many) comes
// back unmasked. While a field holds a typed secret, script and raw reads are refused on every
// tab that can reach it (Options.ScriptGuard), but a page may still keep the secret where a
// selector can test it: React and similar libraries mirror what is typed into an input's value
// attribute, so css=#pw[value^="a"] asks whether the secret starts with "a", and the answers
// spell it out one character at a time. XPath can do the same with @value, contains(),
// starts-with(), substring() or string-length() on text or attributes.
//
// So while the guard is up, the selectors that reach a page are only those that name elements:
//
//   - CSS made of tag names, *, #id, .class, attribute names without a value ([data-testid]),
//     combinators, selector lists, :is() :where() :not() :has() of such selectors, the
//     :nth-*() forms with a plain an+b, and pseudo-classes about structure, focus, links and
//     form state that do not depend on what a field holds (see cssStates).
//   - No test of a part of an attribute's value (~=, |=, ^=, $=, *=) on any attribute, and no
//     test of a whole value (=) except on the attributes of markupAttrs. Those are the ones that
//     name a form's parts (id, name, type and the test id attributes); what frameworks bind to
//     input state is the value attribute, ARIA and other data attributes, never these. An equality
//     test can only guess a whole value, never a part of it, so even a page that copied a typed
//     secret into one of them would not let a selector read it one character at a time; selector
//     lists can still put many whole guesses in one question, which matters only for very short
//     values. Every other attribute is refused, since a page decides what it holds.
//   - No :placeholder-shown, :valid, :invalid, :user-valid, :user-invalid, :in-range,
//     :out-of-range, :autofill, :blank or :lang()/:dir(): they depend on a field's value
//     (emptiness, its fit to a pattern or a range the page sets) or on attribute values.
//   - No XPath: its expressions can compare anything the document holds.
//
// #id and .class compare an attribute with a whole token the agent wrote. They are kept, since
// they are how most elements are named, on the same terms as [name=…] above.
//
// The check is a small tokenizer, not a full CSS parser: anything it does not recognise is
// refused while the guard is up. Without the guard every selector works as before.
//
// Text targets (text=, role=…[name=…]) and text, title and URL waits are compared with the text
// as the agent is shown it, masked (see seenName and textPresent), so their answers tell no
// more than a snapshot does, guard or not.

// cssStates are the pseudo-classes without arguments a guarded selector may use.
var cssStates = map[string]bool{
	"first-child": true, "last-child": true, "only-child": true,
	"first-of-type": true, "last-of-type": true, "only-of-type": true,
	"root": true, "empty": true, "scope": true,
	"hover": true, "active": true, "focus": true, "focus-visible": true, "focus-within": true, "target": true,
	"link": true, "any-link": true, "visited": true,
	"enabled": true, "disabled": true, "checked": true, "indeterminate": true, "default": true,
	"required": true, "optional": true, "read-only": true, "read-write": true,
	"defined": true, "open": true, "modal": true, "popover-open": true,
}

// markupAttrs are the attributes a guarded selector may compare whole with a value ([name=x]).
var markupAttrs = map[string]bool{"id": true, "name": true, "type": true,
	"data-testid": true, "data-test": true, "data-qa": true, "data-cy": true}

// markupList names markupAttrs for a message.
const markupList = "id, name, type and data-testid (data-test, data-qa, data-cy)"

// cssNth are the functional pseudo-classes that take an+b.
var cssNth = map[string]bool{"nth-child": true, "nth-last-child": true, "nth-of-type": true, "nth-last-of-type": true}

// cssNested are the functional pseudo-classes that take a selector list.
var cssNested = map[string]bool{"is": true, "where": true, "not": true, "has": true, "matches": true, "-webkit-any": true}

// guardedQuery returns why a CSS selector or XPath could test what an element holds, or ""
// when it only names elements and may run while the guard is up.
func guardedQuery(sp spec) string {
	switch sp.kind {
	case kindXPath:
		return "is an XPath"
	case kindCSS:
		return cssUnsafe(sp.sel)
	}
	return ""
}

// cssUnsafe returns why a CSS selector could test what an element holds, or "".
func cssUnsafe(sel string) string {
	if len(sel) > 4096 {
		return "is too long to check"
	}
	c := &cssScan{s: sel}
	if why := c.list(false); why != "" {
		return why
	}
	c.ws()
	if !c.done() {
		return "has " + c.what() + ", which this check does not take"
	}
	return ""
}

type cssScan struct {
	s     string
	i     int
	depth int
}

func (c *cssScan) done() bool { return c.i >= len(c.s) }

func (c *cssScan) peek() byte {
	if c.done() {
		return 0
	}
	return c.s[c.i]
}

// what names the character at the scan position, for a message.
func (c *cssScan) what() string {
	r, _ := utf8.DecodeRuneInString(c.s[c.i:])
	return "“" + string(r) + "”"
}

func (c *cssScan) ws() bool {
	start := c.i
	for !c.done() && strings.IndexByte(" \t\n\r\f", c.s[c.i]) >= 0 {
		c.i++
	}
	return c.i > start
}

// list reads a selector list; relative allows a leading combinator (inside :has()).
func (c *cssScan) list(relative bool) string {
	for {
		c.ws()
		if why := c.complex(relative); why != "" {
			return why
		}
		c.ws()
		if c.peek() != ',' {
			return ""
		}
		c.i++
	}
}

// complex reads compound selectors joined by combinators.
func (c *cssScan) complex(relative bool) string {
	if relative && strings.IndexByte(">+~", c.peek()) >= 0 {
		c.i++
		c.ws()
	}
	if why := c.compound(); why != "" {
		return why
	}
	for {
		sp := c.ws()
		switch b := c.peek(); {
		case b == '>' || b == '+' || b == '~':
			c.i++
			c.ws()
		case !sp || b == 0 || b == ',' || b == ')':
			return ""
		}
		if why := c.compound(); why != "" {
			return why
		}
	}
}

// compound reads a type or * and the ids, classes, attribute names and pseudo-classes after it.
func (c *cssScan) compound() string {
	n := 0
	if c.peek() == '*' {
		c.i++
		n++
	} else if c.identStart() {
		c.ident()
		n++
	}
	for {
		switch c.peek() {
		case '|':
			return "names a namespace, which this check does not take"
		case '#', '.':
			c.i++
			if !c.identStart() {
				return "has an id or class without a name"
			}
			c.ident()
		case '[':
			c.i++
			c.ws()
			if !c.identStart() {
				return "has an attribute selector this check does not take"
			}
			attr := strings.ToLower(c.ident())
			c.ws()
			if c.peek() == '=' && markupAttrs[attr] {
				c.i++
				c.ws()
				if !c.attrValue() {
					return "has an attribute value this check does not take"
				}
				c.ws()
			}
			if c.peek() != ']' {
				return "tests the value of an attribute other than " + markupList + " (or tests a part of one)"
			}
			c.i++
		case ':':
			c.i++
			if c.peek() == ':' {
				return "has a pseudo-element"
			}
			if why := c.pseudo(); why != "" {
				return why
			}
		default:
			if n == 0 {
				if c.done() {
					return "is empty"
				}
				return "has " + c.what() + ", which this check does not take"
			}
			return ""
		}
		n++
	}
}

// pseudo reads a pseudo-class after its colon.
func (c *cssScan) pseudo() string {
	if !c.identStart() {
		return "has a pseudo-class without a name"
	}
	name := strings.ToLower(c.ident())
	if c.peek() != '(' {
		if cssStates[name] {
			return ""
		}
		return "uses :" + name + ", which can depend on what a field holds or is not known to this check"
	}
	c.i++
	switch {
	case cssNested[name]:
		if c.depth >= 8 {
			return "nests too deep"
		}
		c.depth++
		why := c.list(name == "has")
		c.depth--
		if why != "" {
			return why
		}
	case cssNth[name]:
		start := c.i
		for !c.done() && c.s[c.i] != ')' {
			c.i++
		}
		arg := strings.ToLower(strings.TrimSpace(c.s[start:c.i]))
		if arg != "odd" && arg != "even" && strings.Trim(arg, "0123456789n+- \t") != "" {
			return "uses :" + name + "() with more than an+b"
		}
	default:
		return "uses :" + name + "(), which can test attribute values or is not known to this check"
	}
	c.ws()
	if c.peek() != ')' {
		return "has an unclosed :" + name + "("
	}
	c.i++
	return ""
}

// attrValue reads an attribute selector's value: a quoted string or an identifier.
func (c *cssScan) attrValue() bool {
	q := c.peek()
	if q != '"' && q != '\'' {
		if !c.identStart() {
			return false
		}
		c.ident()
		return true
	}
	for c.i++; !c.done(); c.i++ {
		switch c.s[c.i] {
		case '\\':
			c.i++
		case '\n':
			return false
		case q:
			c.i++
			return true
		}
	}
	return false
}

// identStart reports whether an identifier starts here (a letter, _, -, non-ASCII or an escape).
func (c *cssScan) identStart() bool {
	if c.done() {
		return false
	}
	b := c.s[c.i]
	return b == '_' || b == '-' || b == '\\' || b >= 0x80 || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// ident reads an identifier with its escapes and returns it as written.
func (c *cssScan) ident() string {
	start := c.i
	for !c.done() {
		b := c.s[c.i]
		switch {
		case b == '\\':
			c.i++
			if c.done() {
				return c.s[start:c.i]
			}
			if isHexDigit(c.s[c.i]) {
				// Up to six hex digits, and one white space character that ends them.
				for k := 0; k < 6 && !c.done() && isHexDigit(c.s[c.i]); k++ {
					c.i++
				}
				if !c.done() && strings.IndexByte(" \t\n\r\f", c.s[c.i]) >= 0 {
					c.i++
				}
				continue
			}
			_, size := utf8.DecodeRuneInString(c.s[c.i:])
			c.i += size
		case b == '_' || b == '-' || b >= 0x80 || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9':
			c.i++
		default:
			return c.s[start:c.i]
		}
	}
	return c.s[start:c.i]
}

// checkQuery refuses a selector that could test what an element holds while the evaluate guard
// is up for this tab. The guard is asked only for such selectors.
func (p *Page) checkQuery(ctx context.Context, sp spec) error {
	why := guardedQuery(sp)
	if why == "" || p.o.ScriptGuard == nil {
		return nil
	}
	gerr := p.o.ScriptGuard(ctx)
	if gerr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return queryRefused(why, gerr)
}

// queryRefused is the refusal of a selector under the evaluate guard: the code and the reason
// of the guard, and how to name the element instead.
func queryRefused(why string, gerr error) *action.Error {
	reason := action.AsError(gerr).Message
	return action.New(vault.CodeEvaluateBlocked,
		"the target "+why+", and "+reason+"; selectors that can test what an element holds (attribute values, value-dependent states, XPath) are refused there too, since whether they match could spell out the secret",
		`Target the element by its ref from a snapshot (@e12), by role and name (role=textbox[name="Password"]) or text=, or with CSS of tag names, #id, .class, attribute names, and whole values of id, name, type or data-testid (input#pw, button[type=submit], [data-testid="login"]); or submit the form or navigate away first.`)
}

// seenName is an accessible name as the agent is shown it: masked, then cleaned.
func (p *Page) seenName(name string) string { return snapshot.CleanName(p.Mask(name)) }

// mayHoldLabel reports whether text could hold a mask label ([secret…], [redacted…]), which only
// the masked form of a name can match.
func mayHoldLabel(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "secret") || strings.Contains(l, "redacted")
}

// nameMatch compares an agent's text with an accessible name as the agent is shown it (masked),
// so that the answer tells nothing a snapshot does not. cmp gets both sides lower-cased and
// cleaned. Masking only replaces text with labels, so a name whose unmasked form does not match
// cannot match masked either, unless want holds a label: only then, or when the unmasked name
// matches, is the name masked.
func (p *Page) nameMatch(raw, want string, cmp func(got, want string) bool) bool {
	want = strings.ToLower(want)
	if !mayHoldLabel(want) && !cmp(strings.ToLower(snapshot.CleanName(raw)), want) {
		return false
	}
	return cmp(strings.ToLower(p.seenName(raw)), want)
}

// foldText folds text as the page scripts do for text conditions: white space runs become one
// space, and case is ignored.
func foldText(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}
