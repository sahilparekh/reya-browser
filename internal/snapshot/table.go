package snapshot

import "strconv"

// Table columns. Controls in a table are often alike ("PDF" in every row,
// under both "Insured Copy" and "Agent Copy"), and what tells them apart is the
// column they sit in. The table is laid out the way a browser lays it out
// (each cell takes the next free column, and colspan and rowspan reserve the
// columns and rows a cell covers), and each column is labelled by the lowest
// header cell over it, so grouped headers ("Documents" over "Insured Copy" and
// "Agent Copy") give the specific one. When the layout leaves doubt (no header
// over the column, a cell over columns with different headers, a table too
// large to lay out) no column is given: a missing label leaves the agent the
// row's text to go by, a wrong one would send it to the wrong control.

// cellRoles are the roles of a table row's cells.
var cellRoles = map[string]bool{"cell": true, "gridcell": true, "columnheader": true, "rowheader": true}

// tableRoles are the roles of a table.
var tableRoles = map[string]bool{"table": true, "grid": true, "treegrid": true}

// Bounds on what a page can make the layout do.
const (
	maxSpan      = 1000  // browsers clamp colspan to 1000
	maxGridSlots = 50000 // grid slots laid out per table before giving up
)

// grid is a table's layout: each cell's first column and how many it covers,
// and each column's header label.
type grid struct {
	at, cols map[*Node]int
	heads    []string
}

// wrapper reports whether a node only wraps others (a div between a row and
// its cells in an ARIA grid).
func wrapper(n *Node) bool {
	return n.Role == "generic" || n.Role == "none" || n.Role == "presentation"
}

// spanAttr returns a cell's span from the first of attrs that holds a
// positive number, else 1.
func spanAttr(c *Node, attrs ...string) int {
	for _, k := range attrs {
		if v, err := strconv.Atoi(c.Attrs[k]); err == nil && v > 0 {
			return min(v, maxSpan)
		}
	}
	return 1
}

// cells returns a row's cells in order, looking through wrappers.
func cells(row *Node) []*Node {
	var out []*Node
	var walk func(x *Node)
	walk = func(x *Node) {
		for _, c := range x.Children {
			switch {
			case cellRoles[c.Role]:
				out = append(out, c)
			case wrapper(c):
				walk(c)
			}
		}
	}
	walk(row)
	return out
}

// rows returns a table's rows in order, without the rows of tables nested in
// its cells.
func rows(t *Node) []*Node {
	var out []*Node
	var walk func(x *Node)
	walk = func(x *Node) {
		for _, c := range x.Children {
			switch {
			case c.Role == "row":
				out = append(out, c)
			case c.Role == "rowgroup" || wrapper(c):
				walk(c)
			}
		}
	}
	walk(t)
	return out
}

// rowOf returns the row that holds cell c, nil when there is none.
func rowOf(c *Node) *Node {
	for a := c.Parent; a != nil; a = a.Parent {
		if a.Role == "row" {
			return a
		}
		if !wrapper(a) {
			return nil
		}
	}
	return nil
}

// tableOf returns the table that holds row r, nil when there is none.
func tableOf(r *Node) *Node {
	for a := r.Parent; a != nil; a = a.Parent {
		if tableRoles[a.Role] {
			return a
		}
		if a.Role != "rowgroup" && !wrapper(a) {
			return nil
		}
	}
	return nil
}

// layout lays out table t, nil when it is too large to.
func layout(t *Node) *grid {
	rs := rows(t)
	g := &grid{at: map[*Node]int{}, cols: map[*Node]int{}}
	taken := make([]map[int]bool, len(rs)) // columns held by cells from rows above
	slots := 0
	header := true // still in the header rows at the top
	for i, row := range rs {
		cs := cells(row)
		if header {
			header = false
			for _, c := range cs {
				if c.Role == "columnheader" {
					header = true
					break
				}
			}
		}
		col := 0
		for _, c := range cs {
			for taken[i][col] {
				col++
			}
			w := spanAttr(c, "colspan", "aria-colspan")
			h := min(spanAttr(c, "rowspan", "aria-rowspan"), len(rs)-i)
			if slots += w * h; slots > maxGridSlots {
				return nil
			}
			g.at[c], g.cols[c] = col, w
			for dr := 1; dr < h; dr++ {
				if taken[i+dr] == nil {
					taken[i+dr] = map[int]bool{}
				}
				for dc := range w {
					taken[i+dr][col+dc] = true
				}
			}
			if header && c.Role == "columnheader" {
				if need := col + w; need > len(g.heads) {
					g.heads = append(g.heads, make([]string, need-len(g.heads))...)
				}
				// A lower header row is more specific than the one above it.
				label := cleanText(subtreeOrName(c, maxHint), maxHint)
				for dc := range w {
					if label != "" {
						g.heads[col+dc] = label
					}
				}
			}
			col += w
		}
	}
	return g
}

// column returns the header of the column that data cell c sits in, or ""
// when c is not a data cell of a table with a header over its column, or its
// column cannot be told for certain.
func (r *renderer) column(c *Node) string {
	if c.Role != "cell" && c.Role != "gridcell" {
		return ""
	}
	row := rowOf(c)
	if row == nil {
		return ""
	}
	t := tableOf(row)
	if t == nil {
		return ""
	}
	g, ok := r.grids[t]
	if !ok {
		g = layout(t)
		if r.grids == nil {
			r.grids = map[*Node]*grid{}
		}
		r.grids[t] = g
	}
	if g == nil {
		return ""
	}
	at, ok := g.at[c]
	if !ok || at >= len(g.heads) {
		return ""
	}
	label := g.heads[at]
	// A cell over several columns has a column only when they share a header.
	for dc := 1; dc < g.cols[c]; dc++ {
		if at+dc >= len(g.heads) || g.heads[at+dc] != label {
			return ""
		}
	}
	return label
}

// ColumnFinder returns a function that gives the header of the table column
// a control sits in, "" when it is not in one or the column is not certain.
// Table layouts are cached across its calls, so use one per tree.
func ColumnFinder() func(*Node) string {
	r := &renderer{}
	return r.controlColumn
}

// controlColumn returns the column of the table cell that holds control n
// (or that n is), "" when n is not in one.
func (r *renderer) controlColumn(n *Node) string {
	for a := n; a != nil; a = a.Parent {
		switch {
		case a.Role == "cell" || a.Role == "gridcell":
			return r.column(a)
		case a.Role == "row" || tableRoles[a.Role] || a.Role == "Iframe" || a.Role == "RootWebArea":
			return ""
		}
	}
	return ""
}
