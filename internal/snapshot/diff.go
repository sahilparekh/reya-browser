package snapshot

import (
	"fmt"
	"strings"
)

// DiffResult is the change between two snapshots of the same document.
type DiffResult struct {
	Text      string
	Tokens    int
	Added     int
	Changed   int
	Removed   int
	Truncated bool
}

// Empty reports whether nothing changed.
func (d DiffResult) Empty() bool { return d.Added+d.Changed+d.Removed == 0 }

// Diff compares cur with prev line by line, matching lines by ref (or, for
// lines without one, by their role and name under the same parent). Added
// lines are marked "+", changed ones "~" (shown as they are now), removed
// ones "-" (shown as they were). Unchanged ancestors of a changed line are
// printed without a marker, for context. maxTokens bounds the text (0 means
// DefaultMaxTokens).
func Diff(prev, cur *Snapshot, maxTokens int) DiffResult {
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}
	old := make(map[string]int, len(prev.Lines))
	for i, l := range prev.Lines {
		old[l.Key] = i
	}
	seen := make(map[string]bool, len(cur.Lines))
	var res DiffResult
	var body []string
	printed := make([]bool, len(cur.Lines))
	var context func(i int)
	context = func(i int) {
		if i < 0 || printed[i] {
			return
		}
		context(cur.Lines[i].Parent)
		printed[i] = true
		body = append(body, "  "+indent(cur.Lines[i].Depth)+cur.Lines[i].Text+":")
	}
	for i, l := range cur.Lines {
		seen[l.Key] = true
		j, ok := old[l.Key]
		var mark string
		switch {
		case !ok:
			mark = "+ "
			res.Added++
		case prev.Lines[j].Text != l.Text:
			mark = "~ "
			res.Changed++
		default:
			continue
		}
		context(l.Parent)
		printed[i] = true
		body = append(body, mark+indent(l.Depth)+l.Text)
	}
	for _, l := range prev.Lines {
		if !seen[l.Key] {
			// A removed container whose children were removed too is
			// printed once, with its children folded into it.
			if l.Parent >= 0 && !seen[prev.Lines[l.Parent].Key] {
				res.Removed++
				continue
			}
			res.Removed++
			body = append(body, "- "+indent(l.Depth)+l.Text)
		}
	}
	head := fmt.Sprintf("# diff vs snap %d · +%d ~%d -%d · %d refs\n", prev.Seq, res.Added, res.Changed, res.Removed, len(cur.Refs))
	if res.Empty() {
		res.Text = head + "(no changes)\n"
		res.Tokens = EstimateTokens(res.Text)
		return res
	}
	var b strings.Builder
	b.WriteString(head)
	budget := float64(maxTokens)*bytesPerToken - units(head) - 80
	used := 0.0
	for i, line := range body {
		used += units(line) + 1
		if used > budget {
			fmt.Fprintf(&b, "… %d more changed lines; take a snapshot to see the whole page\n", len(body)-i)
			res.Truncated = true
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	res.Text = b.String()
	res.Tokens = EstimateTokens(res.Text)
	return res
}

func indent(depth int) string { return strings.Repeat("  ", depth) }

// Signature returns a fingerprint of the interactive structure with digits
// folded, so that two snapshots that differ only in counters or times
// compare equal (used to spot toggles clicked over and over).
func (s *Snapshot) Signature() string {
	var b strings.Builder
	for _, l := range s.Lines {
		for _, r := range l.Text {
			if r >= '0' && r <= '9' {
				r = '#'
			}
			b.WriteRune(r)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
