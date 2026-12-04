package snapshot

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

// EstimateTokens estimates the tokens of text for a typical LLM tokenizer:
// one token per 3.8 bytes of ASCII, and one token per non-ASCII character
// (CJK and symbols mostly take a token each, often more). One estimator is
// used for every budget.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	return int(math.Ceil(float64(units(s)) / bytesPerToken))
}

// bytesPerToken is the ASCII bytes one token holds; units counts a text in
// those bytes, a non-ASCII character counting as a whole token.
const bytesPerToken = 3.8

func units(s string) float64 {
	u := 0.0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c < 0x80:
			u++
		case c >= 0xC0: // the first byte of a multi-byte character
			u += bytesPerToken
		}
	}
	return u
}

// DefaultMaxTokens is the budget when none is given.
const DefaultMaxTokens = 3000

// ViewportFilter selects lines by position.
type ViewportFilter string

// Viewport filters.
const (
	// ViewAuto prints everything that fits the budget, the visible viewport first.
	ViewAuto ViewportFilter = "auto"
	// ViewVisible prints only what is in the viewport.
	ViewVisible ViewportFilter = "visible"
	// ViewAll prints everything visible on the page (still within the budget).
	ViewAll ViewportFilter = "all"
)

// TextOptions configures Snapshot.Text.
type TextOptions struct {
	MaxTokens int
	Viewport  ViewportFilter
	// Query keeps only lines that contain it (case-insensitive), or match
	// it when written as /regex/ or /regex/i, plus their ancestors.
	Query string
	// NoHeader leaves out the two header lines.
	NoHeader bool
}

// Omitted counts refs (and lines) left out of a text.
type Omitted struct {
	Above int `json:"above,omitempty"`
	Below int `json:"below,omitempty"`
	Side  int `json:"side,omitempty"`
	// Lines counts every line left out, with or without a ref.
	Lines int `json:"lines,omitempty"`
}

// Total returns the number of refs left out.
func (o Omitted) Total() int { return o.Above + o.Below + o.Side }

// Text is a snapshot rendered within a budget.
type Text struct {
	Text      string
	Tokens    int
	Truncated bool
	Omitted   Omitted
	// Refs counts the refs in the text.
	Refs int
	// Matches counts lines matching the query.
	Matches int
}

// Text renders the snapshot within a token budget. When the whole snapshot
// does not fit, it keeps, in order: lines in the viewport, dialogs and
// alerts (head and tail when they are long themselves), the focused element
// and headings, then lines below the viewport nearest first, then lines
// above. Ancestors of kept lines are always kept. A footer counts what was
// left out and says how to see it.
func (s *Snapshot) Text(o TextOptions) Text {
	if o.MaxTokens <= 0 {
		o.MaxTokens = DefaultMaxTokens
	}
	if o.Viewport == "" {
		o.Viewport = ViewAuto
	}
	header := ""
	if !o.NoHeader {
		header = s.Header()
	}
	n := len(s.Lines)
	keep := make([]bool, n)
	candidate := make([]bool, n)
	matches := 0
	switch {
	case o.Query != "":
		match := queryMatcher(o.Query)
		for i, l := range s.Lines {
			if match(l.Text) {
				candidate[i] = true
				matches++
			}
		}
	case o.Viewport == ViewVisible:
		for i, l := range s.Lines {
			candidate[i] = l.VP == InView
		}
	default:
		for i := range s.Lines {
			candidate[i] = true
		}
	}

	cost := make([]float64, n)
	for i, l := range s.Lines {
		cost[i] = float64(l.Depth*2+2) + units(l.Text)
	}
	budgetBytes := float64(o.MaxTokens)*bytesPerToken - units(header) - 200 // room for the footer
	used := 0.0
	full := true
	// addWith keeps line i and its ancestors if they fit.
	addWith := func(i int) bool {
		need := 0.0
		for x := i; x >= 0 && !keep[x]; x = s.Lines[x].Parent {
			need += cost[x]
		}
		if used+need > budgetBytes {
			full = false
			return false
		}
		for x := i; x >= 0 && !keep[x]; x = s.Lines[x].Parent {
			keep[x] = true
		}
		used += need
		return true
	}

	total := 0.0
	for i := range s.Lines {
		if candidate[i] {
			total += cost[i]
		}
	}
	if total <= budgetBytes {
		for i := range s.Lines {
			if candidate[i] {
				addWith(i)
			}
		}
	} else {
		full = false
		order := s.priority(candidate)
		for _, i := range order {
			addWith(i)
		}
	}

	var b strings.Builder
	b.WriteString(header)
	refs := 0
	var om Omitted
	for i, l := range s.Lines {
		if keep[i] {
			l.HasKids = l.HasKids && i+1 < n && keep[i+1] && s.Lines[i+1].Parent == i
			if !l.HasKids && s.Lines[i].HasKids {
				// Some children were kept further down; keep the colon.
				for j := i + 1; j < n && s.Lines[j].Depth > l.Depth; j++ {
					if keep[j] {
						l.HasKids = true
						break
					}
				}
			}
			writeLine(&b, l, "")
			if l.Ref > 0 {
				refs++
			}
			continue
		}
		if o.Query != "" && !candidate[i] {
			continue
		}
		om.Lines++
		if l.Ref == 0 {
			continue
		}
		switch l.VP {
		case Above:
			om.Above++
		case Side:
			om.Side++
		default:
			om.Below++
		}
	}
	truncated := !full || om.Total() > 0 || om.Lines > 0
	if o.Query != "" {
		if matches == 0 {
			fmt.Fprintf(&b, "(no line matches %q)\n", o.Query)
		} else if !full {
			fmt.Fprintf(&b, "… more matches than fit; narrow the query or raise max_tokens\n")
		}
	} else if om.Total() > 0 || om.Lines > 0 {
		b.WriteString(footer(om, s, o))
	}
	text := b.String()
	return Text{Text: text, Tokens: EstimateTokens(text), Truncated: truncated, Omitted: om, Refs: refs, Matches: matches}
}

func footer(om Omitted, s *Snapshot, o TextOptions) string {
	var parts []string
	if om.Above > 0 {
		parts = append(parts, fmt.Sprintf("↑ %d refs above", om.Above))
	}
	if om.Below > 0 {
		parts = append(parts, fmt.Sprintf("↓ %d more refs below", om.Below))
	}
	if om.Side > 0 {
		parts = append(parts, fmt.Sprintf("↔ %d off to the side", om.Side))
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("… %d more lines omitted", om.Lines))
	} else if extra := om.Lines - om.Total(); extra > 0 {
		parts = append(parts, fmt.Sprintf("%d more lines without refs", extra))
	}
	all := 0.0
	for _, l := range s.Lines {
		all += float64(l.Depth*2+2) + units(l.Text)
	}
	suggest := int(math.Ceil((all+400)/bytesPerToken/1000)) * 1000
	if suggest <= o.MaxTokens {
		suggest = o.MaxTokens * 2
	}
	return fmt.Sprintf("%s (scroll, snapshot viewport=\"all\" max_tokens=%d, or snapshot query=\"…\")\n",
		strings.Join(parts, " / "), suggest)
}

// priority orders candidate lines for a truncated snapshot.
func (s *Snapshot) priority(candidate []bool) []int {
	n := len(s.Lines)
	var order []int
	seen := make([]bool, n)
	push := func(i int) {
		if i >= 0 && i < n && candidate[i] && !seen[i] {
			seen[i] = true
			order = append(order, i)
		}
	}
	firstIn, lastIn := -1, -1
	for i, l := range s.Lines {
		if l.VP == InView {
			push(i)
			if firstIn < 0 {
				firstIn = i
			}
			lastIn = i
		}
	}
	// Dialogs and alerts: head first, then the last 20% (their Submit/Done
	// buttons usually come last), then the middle.
	groups := map[int][]int{}
	var roots []int
	for i, l := range s.Lines {
		if l.Live >= 0 {
			if _, ok := groups[l.Live]; !ok {
				roots = append(roots, l.Live)
			}
			groups[l.Live] = append(groups[l.Live], i)
		}
	}
	for _, r := range roots {
		g := groups[r]
		tail := len(g) / 5
		head := len(g) - tail
		for _, i := range g[:min(head, 10)] {
			push(i)
		}
		for _, i := range g[len(g)-tail:] {
			push(i)
		}
		for _, i := range g {
			push(i)
		}
	}
	for i, l := range s.Lines {
		if l.Kind&KindFocused != 0 {
			push(i)
		}
	}
	for i, l := range s.Lines {
		if l.Kind&KindHeading != 0 {
			push(i)
		}
	}
	if firstIn < 0 {
		// Nothing in view: start from the top (or from the scroll position).
		firstIn, lastIn = 0, -1
		for i, l := range s.Lines {
			if l.VP != Above {
				firstIn, lastIn = i, i-1
				break
			}
		}
	}
	for i := lastIn + 1; i < n; i++ {
		push(i)
	}
	for i := firstIn - 1; i >= 0; i-- {
		push(i)
	}
	for i := range s.Lines {
		push(i)
	}
	return order
}

// queryMatcher returns a predicate for a query: /re/ or /re/i is a regular
// expression, anything else a case-insensitive substring.
func queryMatcher(q string) func(string) bool {
	if len(q) >= 2 && strings.HasPrefix(q, "/") {
		body, flags := q[1:], ""
		if i := strings.LastIndex(body, "/"); i >= 0 {
			body, flags = body[:i], body[i+1:]
			pat := body
			if strings.Contains(flags, "i") {
				pat = "(?i)" + pat
			}
			if re, err := regexp.Compile(pat); err == nil {
				return re.MatchString
			}
		}
	}
	low := strings.ToLower(q)
	return func(s string) bool { return strings.Contains(strings.ToLower(s), low) }
}
