package markdown

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

var reRef = regexp.MustCompile(`\]\[(\d+)\]`)

// finish joins the blocks, applies the budget and fills res.
func finish(res *Result, blocks []block, links *linkTable, o Options, plain bool) {
	refs := !plain && o.LinkMode == LinksReference
	// The reference list holds exactly the numbers that appear in the text.
	refsIn := func(s string, set map[int]bool) {
		if !refs || !strings.Contains(s, "][") {
			return
		}
		for _, m := range reRef.FindAllStringSubmatch(s, -1) {
			if v, err := strconv.Atoi(m[1]); err == nil && v >= 1 && v <= len(links.urls) {
				set[v] = true
			}
		}
	}
	defLen := func(i int) int { return 2 + len(strconv.Itoa(i)) + 3 + runes(links.urls[i-1]) }
	defs := func(set map[int]bool) string {
		if len(set) == 0 {
			return ""
		}
		nums := make([]int, 0, len(set))
		for i := range set {
			nums = append(nums, i)
		}
		slices.Sort(nums)
		var b strings.Builder
		b.WriteString("\n")
		for _, i := range nums {
			b.WriteString("\n[" + strconv.Itoa(i) + "]: " + links.urls[i-1])
		}
		return b.String()
	}
	all := map[int]bool{}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		parts = append(parts, b.text)
		refsIn(b.text, all)
	}
	full := strings.ToValidUTF8(strings.Join(parts, "\n\n")+defs(all), "\uFFFD")
	res.TotalChars = utf8.RuneCountInString(full)
	if o.MaxChars <= 0 || res.TotalChars <= o.MaxChars {
		res.Markdown = full
		res.EmittedChars = res.TotalChars
		res.Links = refList(links, all)
		return
	}

	// Over budget: whole blocks while they fit, then part of the next one.
	// A block that does not fit is tried again with its links written as
	// plain text (a long URL or reference must not take the whole budget),
	// and a cut never falls inside link or code markup.
	res.Truncated = true
	marker := func(left int) string {
		return fmt.Sprintf("[… truncated: %d more characters not shown]", left)
	}
	budget := o.MaxChars - utf8.RuneCountInString(marker(res.TotalChars)) - 2
	if budget <= 0 {
		res.Markdown = clip(marker(res.TotalChars), max(o.MaxChars, 1))
		res.EmittedChars = utf8.RuneCountInString(res.Markdown)
		return
	}
	var out []string
	used := 0
	set := map[int]bool{}
	defsUsed := 0 // length of defs(set)
	// cost is the length s adds, its new references included.
	cost := func(s string) (int, map[int]bool) {
		add := map[int]bool{}
		refsIn(s, add)
		n := runes(s)
		if len(out) > 0 {
			n += 2
		}
		grow := 0
		for i := range add {
			if !set[i] {
				grow += defLen(i)
			}
		}
		if defsUsed == 0 && grow > 0 {
			grow++ // the blank line before the list
		}
		return n + grow, add
	}
	take := func(s string, add map[int]bool, c int) {
		out = append(out, s)
		for i := range add {
			set[i] = true
		}
		used += c
		defsUsed = runes(defs(set))
	}
	for _, b := range blocks {
		if c, add := cost(b.text); used+c <= budget {
			take(b.text, add, c)
			continue
		}
		cand := b
		if b.kind != kCode {
			cand.text = stripLinks(b.text)
			if c, add := cost(cand.text); cand.text != b.text && used+c <= budget {
				take(cand.text, add, c)
				continue
			}
		}
		room := budget - used
		if len(out) > 0 {
			room -= 2
		}
		if room >= 80 || len(out) == 0 && room > 0 {
			if part := cutBlock(cand, room); part != "" {
				if c, add := cost(part); used+c <= budget {
					take(part, add, c)
				}
			}
		}
		break
	}
	body := strings.Join(out, "\n\n")
	left := max(res.TotalChars-utf8.RuneCountInString(body), 0)
	text := marker(left)
	if body != "" {
		text = body + "\n\n" + text
	}
	res.Markdown = strings.ToValidUTF8(text+defs(set), "\uFFFD")
	res.EmittedChars = utf8.RuneCountInString(res.Markdown)
	res.Links = refList(links, set)
}

func runes(s string) int { return utf8.RuneCountInString(s) }

func refList(t *linkTable, set map[int]bool) []Link {
	if len(set) == 0 {
		return nil
	}
	nums := make([]int, 0, len(set))
	for i := range set {
		nums = append(nums, i)
	}
	slices.Sort(nums)
	out := make([]Link, 0, len(nums))
	for _, i := range nums {
		out = append(out, Link{Text: unescape(t.texts[i-1]), URL: t.urls[i-1], Ref: i})
	}
	return out
}

// unescape removes the backslashes escapeText added.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isPunct(s[i+1]) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// cutBlock returns the longest prefix of b, on line boundaries, that fits
// in room characters and is still well formed: a code block keeps its
// closing fence, a table its header.
func cutBlock(b block, room int) string {
	lines := strings.Split(b.text, "\n")
	switch b.kind {
	case kCode:
		if b.fence == "" {
			break
		}
		closeLen := 1 + runes(b.fence)
		used := runes(lines[0])
		n := 1
		for n < len(lines)-1 && used+1+runes(lines[n])+closeLen <= room {
			used += 1 + runes(lines[n])
			n++
		}
		if n == 1 {
			return ""
		}
		return strings.Join(lines[:n], "\n") + "\n" + b.fence
	case kTable:
		used := 0
		n := 0
		for n < len(lines) && used+runes(lines[n])+1 <= room {
			used += runes(lines[n]) + 1
			n++
		}
		if n <= 2 {
			return ""
		}
		return strings.Join(lines[:n], "\n")
	case kRule, kForm, kHeading:
		return ""
	}
	used, n := 0, 0
	for n < len(lines) {
		l := runes(lines[n])
		if n > 0 {
			l++
		}
		if used+l > room {
			break
		}
		used += l
		n++
	}
	if n > 0 {
		return strings.Join(lines[:n], "\n")
	}
	// One long line: cut at a space outside link, image and code markup.
	if room < 2 {
		return ""
	}
	cut := safeCut(lines[0], room-1)
	if cut == "" {
		return ""
	}
	return cut + "…"
}

// safeCut returns the longest prefix of line, at most n runes, that ends at
// a space outside brackets and code spans (or, failing that, before the
// first bracket or code span), without a dangling escape.
func safeCut(line string, n int) string {
	best := -1 // byte offset of the best cut
	depth, code, count := 0, 0, 0
	firstMarkup := -1
	closed := false // the previous character was an unescaped ']'
	for i := 0; i < len(line); {
		if count >= n {
			break
		}
		c := line[i]
		wasClosed := closed
		closed = false
		switch {
		case code > 0:
			if c == '`' {
				j := i
				for j < len(line) && line[j] == '`' {
					j++
				}
				if j-i == code {
					code = 0
				}
				count += j - i
				i = j
				continue
			}
		case c == '\\' && i+1 < len(line):
			count += 2
			i += 2
			continue
		case c == '`':
			j := i
			for j < len(line) && line[j] == '`' {
				j++
			}
			if firstMarkup < 0 {
				firstMarkup = i
			}
			code = j - i
			count += j - i
			i = j
			continue
		case c == '[':
			if firstMarkup < 0 {
				firstMarkup = i
			}
			depth++
		case c == ']':
			if depth > 0 {
				depth--
			}
			closed = true
		case c == '(' && wasClosed:
			depth++ // a link target, closed by ')'
		case c == ')' && depth > 0:
			depth--
		case c == ' ' && depth == 0:
			best = i
		}
		_, size := utf8.DecodeRuneInString(line[i:])
		i += size
		count++
	}
	if count < n && depth == 0 && code == 0 {
		return line // fits whole (not reached for an over-long line)
	}
	if best < 0 && firstMarkup > 0 {
		best = firstMarkup
	}
	if best <= 0 {
		// No markup and no space: a hard cut on a rune boundary.
		if firstMarkup == 0 {
			return ""
		}
		r := []rune(line)
		return strings.TrimRight(string(r[:min(len(r), n)]), "\\")
	}
	return strings.TrimRight(line[:best], " ")
}

// stripLinks writes the links of rendered Markdown as their text:
// [text](url) and [text][n] become text, ![alt](src) becomes ![alt]. Code
// spans and escaped characters are left alone.
func stripLinks(s string) string {
	if !strings.Contains(s, "](") && !strings.Contains(s, "][") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			b.WriteString(s[i : i+2])
			i += 2
			continue
		case c == '`':
			j := i
			for j < len(s) && s[j] == '`' {
				j++
			}
			fence := s[i:j]
			end := strings.Index(s[j:], fence)
			if end < 0 {
				b.WriteString(fence)
				i = j
				continue
			}
			b.WriteString(s[i : j+end+len(fence)])
			i = j + end + len(fence)
			continue
		case c == '[':
			close := closingBracket(s, i+1)
			if close < 0 {
				break
			}
			image := i > 0 && s[i-1] == '!' && (i < 2 || s[i-2] != '\\')
			text := s[i+1 : close]
			rest := s[close+1:]
			if strings.HasPrefix(rest, "(") {
				if e := strings.IndexByte(rest, ')'); e >= 0 && !strings.ContainsAny(rest[:e], " \n") {
					if image {
						b.WriteString("[" + text + "]")
					} else {
						b.WriteString(text)
					}
					i = close + 1 + e + 1
					continue
				}
			}
			if strings.HasPrefix(rest, "[") {
				e := 1
				for e < len(rest) && rest[e] >= '0' && rest[e] <= '9' {
					e++
				}
				if e > 1 && e < len(rest) && rest[e] == ']' {
					b.WriteString(text)
					i = close + 1 + e + 1
					continue
				}
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// closingBracket returns the index of the unescaped ']' that closes a
// bracket opened before from, or -1.
func closingBracket(s string, from int) int {
	for i := from; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '[', '\n':
			return -1
		case ']':
			return i
		}
	}
	return -1
}
