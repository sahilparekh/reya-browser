package markdown

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// table renders a table: a GFM table for data, or its cells as plain
// blocks for a layout table.
func (r *renderer) table(f *flow, n *html.Node, depth int) {
	var caption *html.Node
	var rows, foot [][]*html.Node
	var headRows int
	hasTH := false
	addRows := func(sec *html.Node, dst *[][]*html.Node, head bool) {
		for tr := sec.FirstChild; tr != nil; tr = tr.NextSibling {
			if !isTag(tr, "tr") || r.dropped(tr) {
				continue
			}
			var cells []*html.Node
			for c := tr.FirstChild; c != nil; c = c.NextSibling {
				if (isTag(c, "td") || isTag(c, "th")) && !r.dropped(c) {
					cells = append(cells, c)
					hasTH = hasTH || c.Data == "th"
				}
			}
			if len(cells) > 0 {
				*dst = append(*dst, cells)
				if head {
					headRows++
				}
			}
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if r.dropped(c) || c.Type != html.ElementNode {
			continue
		}
		switch c.Data {
		case "caption":
			if caption == nil {
				caption = c
			}
		case "thead":
			if len(rows) == headRows { // a thead after body rows is body
				addRows(c, &rows, true)
			} else {
				addRows(c, &rows, false)
			}
		case "tbody":
			addRows(c, &rows, false)
		case "tfoot":
			addRows(c, &foot, false)
		}
	}
	addRows(n, &rows, false) // tr directly in table (hand-built trees)
	rows = append(rows, foot...)
	if len(rows) == 0 {
		if caption != nil {
			f.node(caption, depth+1)
			f.flush()
		}
		return
	}

	cols := 0
	nested := false
	long := false
	for _, row := range rows {
		w := 0
		for _, c := range row {
			w += span(c, "colspan", r.o.MaxTableCols)
			if r.d.textLen[c] > 400 {
				long = true
			}
			preorder(c, func(x *html.Node) bool {
				if x != c && isTag(x, "table") && !r.dropped(x) {
					nested = true
				}
				return !nested
			})
		}
		cols = max(cols, w)
	}
	role := strings.ToLower(strings.TrimSpace(attrOf(n, "role")))
	layout := role == "presentation" || role == "none" || cols <= 1 || nested && !hasTH && headRows == 0 ||
		(!hasTH && headRows == 0 && (len(rows) == 1 || long))
	if layout {
		if caption != nil {
			f.node(caption, depth+1)
			f.flush()
		}
		for _, row := range rows {
			for _, c := range row {
				f.children(c, depth+1)
				f.flush()
			}
		}
		return
	}

	// Header: thead rows, else a first row of th cells, else the first row.
	if headRows == 0 {
		headRows = 1
	}
	headRows = min(headRows, len(rows))

	maxRef := 0
	cellText := func(c *html.Node) string {
		s, ref := r.inlineText(c, inlCell, depth+1)
		maxRef = max(maxRef, ref)
		s = clip(s, r.o.MaxCellChars)
		if !r.plain {
			s = strings.ReplaceAll(s, "|", `\|`)
		}
		return s
	}

	// Grid with colspan repeated and rowspan carried down.
	width := min(cols, r.o.MaxTableCols)
	type carry struct {
		left int
		text string
	}
	carries := make([]carry, width)
	limit := headRows + r.o.MaxTableRows
	var grid [][]string
	for i, row := range rows {
		if i >= limit {
			break
		}
		line := make([]string, width)
		col := 0
		next := func() {
			for col < width && carries[col].left > 0 {
				line[col] = carries[col].text
				carries[col].left--
				col++
			}
		}
		for _, c := range row {
			next()
			if col >= width {
				break
			}
			t := cellText(c)
			cs := span(c, "colspan", width)
			rs := span(c, "rowspan", 1000)
			for k := 0; k < cs && col < width; k++ {
				line[col] = t
				if rs > 1 {
					carries[col] = carry{rs - 1, t}
				}
				col++
			}
		}
		next()
		grid = append(grid, line)
	}
	var lines []string
	emit := func(cells []string) {
		if r.plain {
			lines = append(lines, strings.TrimSpace(strings.Join(cells, " | ")))
			return
		}
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
	}
	// Several header rows are merged into one, cell by cell.
	head := make([]string, width)
	for _, line := range grid[:headRows] {
		for i, s := range line {
			if s != "" && s != head[i] {
				head[i] = strings.TrimSpace(head[i] + " " + s)
			}
		}
	}
	emit(head)
	if !r.plain {
		sepCells := make([]string, width)
		for i := range sepCells {
			sepCells[i] = "---"
		}
		lines = append(lines, "| "+strings.Join(sepCells, " | ")+" |")
	}
	bodyRows := 0
	for _, line := range grid[headRows:] {
		if strings.Join(line, "") == "" {
			continue
		}
		emit(line)
		bodyRows++
	}
	if bodyRows == 0 && strings.Join(head, "") == "" {
		return
	}
	if caption != nil {
		if s, ref := r.inlineText(caption, inlHeading, depth+1); s != "" {
			if !r.plain {
				s = "**" + s + "**"
			}
			f.add(block{text: s, kind: kPara, maxRef: ref})
		}
	}
	f.add(block{text: strings.Join(lines, "\n"), kind: kTable, maxRef: maxRef})
	var notes []string
	if more := len(rows) - limit; more > 0 {
		notes = append(notes, fmt.Sprintf("%d more rows", more))
	}
	if cols > width {
		notes = append(notes, fmt.Sprintf("%d more columns", cols-width))
	}
	if len(notes) > 0 {
		f.add(block{text: "[… table cut: " + strings.Join(notes, ", ") + " not shown]", kind: kPara})
	}
}

// span reads a colspan/rowspan attribute, clamped to 1..limit.
func span(n *html.Node, key string, limit int) int {
	v, err := strconv.Atoi(strings.TrimSpace(attrOf(n, key)))
	if err != nil || v < 1 {
		return 1
	}
	return min(v, max(limit, 1))
}
