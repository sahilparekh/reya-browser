package network

import (
	"regexp"
	"strings"
)

// URLMatcher matches URLs against a substring, a glob or a regular
// expression, chosen from the pattern's form:
//
//   - "/…/" is an RE2 regular expression, unanchored;
//   - a pattern containing *, ? or { is a glob: ** matches anything, *
//     anything except "/", ? one character except "/", {a,b} either
//     alternative. A glob must match the whole URL, with or without its
//     scheme ("app.test/api/*" works as well as "https://app.test/api/*").
//     A leading single * matches across slashes, so "*.csv" finds any URL
//     ending in .csv;
//   - anything else is a case-sensitive substring.
type URLMatcher struct {
	pattern string
	sub     string
	re      *regexp.Regexp
	glob    bool
}

// maxPatternLen bounds patterns so a hostile one cannot make compilation
// expensive.
const maxPatternLen = 4096

// CompileURL compiles pattern. The empty pattern matches everything.
func CompileURL(pattern string) (*URLMatcher, error) {
	m := &URLMatcher{pattern: pattern}
	if len(pattern) > maxPatternLen {
		return nil, badFilter("url pattern is %d bytes long; the limit is %d", len(pattern), maxPatternLen)
	}
	switch {
	case pattern == "":
		return m, nil
	case len(pattern) >= 2 && strings.HasPrefix(pattern, "/") && strings.HasSuffix(pattern, "/"):
		re, err := regexp.Compile(pattern[1 : len(pattern)-1])
		if err != nil {
			return nil, badFilter("url regex %s does not compile: %v", pattern, err)
		}
		m.re = re
	case strings.ContainsAny(pattern, "*?{"):
		expr, err := globToRegexp(pattern)
		if err != nil {
			return nil, err
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, badFilter("url glob %s does not compile: %v", pattern, err)
		}
		m.re, m.glob = re, true
	default:
		m.sub = pattern
	}
	return m, nil
}

// String returns the pattern.
func (m *URLMatcher) String() string { return m.pattern }

// Empty reports whether the matcher matches everything.
func (m *URLMatcher) Empty() bool { return m == nil || m.pattern == "" }

// IsRegexp reports whether the pattern is a /regex/.
func (m *URLMatcher) IsRegexp() bool { return m != nil && m.re != nil && !m.glob }

// Match reports whether u matches.
func (m *URLMatcher) Match(u string) bool {
	switch {
	case m == nil || m.pattern == "":
		return true
	case m.sub != "":
		return strings.Contains(u, m.sub)
	case m.glob:
		if m.re.MatchString(u) {
			return true
		}
		if _, rest, ok := strings.Cut(u, "://"); ok {
			return m.re.MatchString(rest)
		}
		return false
	default:
		return m.re.MatchString(u)
	}
}

// globToRegexp turns a glob into an anchored RE2 expression.
func globToRegexp(g string) (string, error) {
	var b strings.Builder
	b.WriteString("^")
	depth := 0
	if strings.HasPrefix(g, "*") && !strings.HasPrefix(g, "**") {
		b.WriteString(".*")
		g = g[1:]
	}
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch c {
		case '*':
			if i+1 < len(g) && g[i+1] == '*' {
				b.WriteString(".*")
				for i+1 < len(g) && g[i+1] == '*' {
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '{':
			depth++
			if depth > 8 {
				return "", badFilter("url glob nests {…} more than 8 deep")
			}
			b.WriteString("(?:")
		case '}':
			if depth == 0 {
				return "", badFilter("url glob has an unmatched }")
			}
			depth--
			b.WriteString(")")
		case ',':
			if depth > 0 {
				b.WriteString("|")
			} else {
				b.WriteString(",")
			}
		case '\\':
			if i+1 < len(g) {
				i++
				b.WriteString(regexp.QuoteMeta(g[i : i+1]))
			} else {
				b.WriteString(`\\`)
			}
		default:
			b.WriteString(regexp.QuoteMeta(g[i : i+1]))
		}
	}
	if depth != 0 {
		return "", badFilter("url glob has an unclosed {")
	}
	b.WriteString("$")
	return b.String(), nil
}

// browserPattern returns a Fetch.RequestPattern urlPattern (wildcards * and
// ?, backslash escapes) that matches at least every URL m matches. The
// browser-side pattern only narrows which requests pause; the Go-side matcher
// decides.
func (m *URLMatcher) browserPattern() string {
	switch {
	case m == nil || m.pattern == "":
		return "*"
	case m.sub != "":
		return "*" + escapeBrowserPattern(m.sub) + "*"
	case m.glob:
		var b strings.Builder
		b.WriteByte('*') // the glob may match without the scheme
		inAlt := 0
		for i := 0; i < len(m.pattern); i++ {
			c := m.pattern[i]
			switch {
			case c == '{':
				if inAlt == 0 {
					b.WriteByte('*')
				}
				inAlt++
			case c == '}':
				inAlt--
			case inAlt > 0:
			case c == '*':
				b.WriteByte('*')
			case c == '?':
				b.WriteByte('?')
			case c == '\\' && i+1 < len(m.pattern):
				i++
				b.WriteString(escapeBrowserPattern(m.pattern[i : i+1]))
			default:
				b.WriteString(escapeBrowserPattern(string(c)))
			}
		}
		return collapseStars(b.String())
	default:
		return "*"
	}
}

func escapeBrowserPattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`)
	return r.Replace(s)
}

// collapseStars merges runs of unescaped wildcard stars.
func collapseStars(s string) string {
	var b strings.Builder
	star := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			b.WriteByte(c)
			b.WriteByte(s[i+1])
			i++
			star = false
			continue
		}
		if c == '*' {
			if star {
				continue
			}
			star = true
		} else {
			star = false
		}
		b.WriteByte(c)
	}
	return b.String()
}
