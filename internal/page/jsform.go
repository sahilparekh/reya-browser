package page

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// topLevelReturn reports whether src has a return statement of its own: one outside every
// function in it (a return inside a plain block, such as an if, counts). It is what tells a
// statement list from an expression: an immediately invoked function has a return too, but that
// one is the function's.
//
// It reads tokens, not grammar: strings, templates, comments and regular expressions are
// skipped, and a brace opens a function body when it follows "=>" or the parameter list of a
// function or method. Source it misreads is run in the wrong form, which is a syntax error
// or a missing value, never another script.
func topLevelReturn(src string) bool {
	type open struct {
		c    byte
		fn   bool // '{' of a function body; '(' of a parameter list
		tmpl bool // '{' of a template's ${
	}
	var (
		stack []open
		funcs int    // function bodies open
		prev  string // the last token: a word, or one punctuation character ("=>" is one)
		param bool   // the last ')' closed a parameter list
	)
	push := func(tok string) { prev = tok }
	// template skips template text from i up to its closing backquote or next ${.
	template := func(i int) int {
		for i < len(src) {
			switch {
			case src[i] == '\\':
				i += 2
				continue
			case src[i] == '`':
				push("`")
				return i + 1
			case strings.HasPrefix(src[i:], "${"):
				stack = append(stack, open{c: '{', tmpl: true})
				push("{")
				return i + 2
			}
			i++
		}
		return i
	}
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case strings.HasPrefix(src[i:], "//"):
			n := strings.IndexByte(src[i:], '\n')
			if n < 0 {
				return false
			}
			i += n
		case strings.HasPrefix(src[i:], "/*"):
			n := strings.Index(src[i+2:], "*/")
			if n < 0 {
				return false
			}
			i += n + 4
		case c == '"' || c == '\'':
			for i++; i < len(src) && src[i] != c; i++ {
				if src[i] == '\\' {
					i++
				}
			}
			i++
			push("'")
		case c == '`':
			i = template(i + 1)
		case c == '/' && regexpAfter(prev):
			class := false
			for i++; i < len(src) && src[i] != '\n' && (class || src[i] != '/'); i++ {
				switch src[i] {
				case '\\':
					i++
				case '[':
					class = true
				case ']':
					class = false
				}
			}
			i++
			push("'")
		case strings.HasPrefix(src[i:], "=>"):
			push("=>")
			i += 2
		case c == '(':
			// function (, function name(, name( … the last is a call unless a brace follows.
			fn := prev == "function" || prev == "*" || isWord(prev) && !controlWord[prev] || prev == "]" || prev == "'"
			stack = append(stack, open{c: c, fn: fn})
			push("(")
			i++
		case c == '{':
			fn := prev == "=>" || prev == ")" && param
			if fn {
				funcs++
			}
			stack = append(stack, open{c: c, fn: fn})
			push("{")
			i++
		case c == '[':
			stack = append(stack, open{c: c})
			push("[")
			i++
		case c == ')' || c == '}' || c == ']':
			var o open
			if n := len(stack); n > 0 {
				o, stack = stack[n-1], stack[:n-1]
			}
			i++
			if o.tmpl {
				i = template(i)
				continue
			}
			if c == '}' && o.fn {
				funcs--
			}
			param = c == ')' && o.fn
			push(string(c))
		default:
			r, n := utf8.DecodeRuneInString(src[i:])
			if unicode.IsSpace(r) {
				i += n
				continue
			}
			if !wordRune(r) {
				push(src[i : i+n])
				i += n
				continue
			}
			j := i
			for j < len(src) {
				r, n := utf8.DecodeRuneInString(src[j:])
				if !wordRune(r) {
					break
				}
				j += n
			}
			w := src[i:j]
			// Not a property (a.return) or a key ({return: 1}).
			if w == "return" && funcs == 0 && prev != "." && !strings.HasPrefix(strings.TrimSpace(src[j:]), ":") {
				return true
			}
			if prev == "." {
				w = "." + w // a member name is no keyword: a.if(x)
			}
			push(w)
			i = j
		}
	}
	return false
}

// controlWord are the words whose parentheses are followed by a plain block.
var controlWord = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "with": true, "await": true}

func wordRune(r rune) bool {
	return r == '$' || r == '_' || r == '#' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isWord(tok string) bool {
	r, _ := utf8.DecodeLastRuneInString(tok)
	return tok != "" && wordRune(r)
}

// regexpAfter reports whether a slash after the token prev starts a regular expression rather
// than a division.
func regexpAfter(prev string) bool {
	switch prev {
	case "return", "typeof", "case", "in", "of", "delete", "void", "throw", "new", "else", "do", "await", "yield":
		return true
	case ")", "]", "}", "'", "`":
		return false
	}
	return !isWord(prev)
}
