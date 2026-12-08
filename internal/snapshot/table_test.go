package snapshot

import (
	"strings"
	"testing"
)

// reportRow is one row of an activity report: a policy link, the insured's
// name, and a "PDF" link in each document column that has a copy.
type reportRow struct {
	policy, insured string
	copies          []bool
}

// reportTable builds a table whose document columns all hold links named
// "PDF", so only the column tells them apart.
func reportTable(b *fakeTree, header *Node, data ...reportRow) *Node {
	groups := []*Node{b.n("rowgroup", "", header)}
	var body []*Node
	for _, d := range data {
		cs := []*Node{b.n("cell", d.policy, b.n("link", d.policy)), b.n("cell", d.insured, b.n("StaticText", d.insured))}
		for _, has := range d.copies {
			if has {
				cs = append(cs, b.n("cell", "PDF", b.n("link", "PDF")))
			} else {
				cs = append(cs, b.n("cell", ""))
			}
		}
		body = append(body, b.n("row", d.policy+" "+d.insured, cs...))
	}
	groups = append(groups, b.n("rowgroup", "", body...))
	return b.n("table", "", groups...)
}

func headerRow(b *fakeTree, labels ...string) *Node {
	var hs []*Node
	for _, l := range labels {
		hs = append(hs, b.n("columnheader", l, b.n("StaticText", l)))
	}
	return b.n("row", strings.Join(labels, " "), hs...)
}

var reportRows = []reportRow{
	{"23456", "Jane Roe", []bool{true, false}},
	{"34567", "Acme LLC", []bool{false, true}},
	{"12345", "John Doe", []bool{true, true}},
}

func renderMode(tr *Tree, mode Mode) string {
	reg := NewRegistry()
	reg.Observe(tr.Docs)
	return body(Render(tr, reg, RenderOptions{Seq: 1, Mode: mode}).Text(TextOptions{MaxTokens: 1 << 20, Viewport: ViewAll}).Text)
}

// A row with a single copy says which copy it is, in both modes.
func TestTableColumns(t *testing.T) {
	b := newFake()
	tr := b.build(reportTable(b, headerRow(b, "Policy No", "Insured", "Insured Copy", "Agent Copy"), reportRows...))

	full := renderMode(tr, Full)
	want := `row: Policy No | Insured | Insured Copy | Agent Copy
row: 23456 | Jane Roe | PDF |:
  link "23456" @e1 col:"Policy No"
  link "PDF" @e2 col:"Insured Copy"
row: 34567 | Acme LLC | | PDF:
  link "34567" @e3 col:"Policy No"
  link "PDF" @e4 col:"Agent Copy"
row: 12345 | John Doe | PDF | PDF:
  link "12345" @e5 col:"Policy No"
  link "PDF" @e6 col:"Insured Copy"
  link "PDF" @e7 col:"Agent Copy"
`
	if full != want {
		t.Errorf("full mode:\n%s\nwant:\n%s", full, want)
	}

	// Interactive mode prints no rows: alike controls name their row and
	// their column, others stay bare.
	inter := renderMode(tr, Interactive)
	want = `link "23456" @e1
link "PDF" @e2 in:"23456 Jane Roe" col:"Insured Copy"
link "34567" @e3
link "PDF" @e4 in:"34567 Acme LLC" col:"Agent Copy"
link "12345" @e5
link "PDF" @e6 col:"Insured Copy"
link "PDF" @e7 col:"Agent Copy"
`
	if inter != want {
		t.Errorf("interactive mode:\n%s\nwant:\n%s", inter, want)
	}
}

// Grouped headers give the lowest, most specific label; a header spanning
// both header rows still labels its own column.
func TestTableGroupedHeaders(t *testing.T) {
	b := newFake()
	policy := b.n("columnheader", "Policy No")
	policy.Attrs = map[string]string{"rowspan": "2"}
	docs := b.n("columnheader", "Documents")
	docs.Attrs = map[string]string{"colspan": "2"}
	insured := b.n("columnheader", "Insured")
	insured.Attrs = map[string]string{"rowspan": "2"}
	top := b.n("row", "Policy No Insured Documents", policy, insured, docs)
	lower := headerRow(b, "Insured Copy", "Agent Copy")
	tbl := reportTable(b, top, reportRows[1])
	// Both header rows go in the head.
	head := tbl.Children[0]
	head.Children = append(head.Children, lower)
	lower.Parent = head
	got := renderMode(b.build(tbl), Full)
	for _, w := range []string{`link "34567" @e1 col:"Policy No"`, `link "PDF" @e2 col:"Agent Copy"`} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q:\n%s", w, got)
		}
	}
}

// A cell spanning rows reserves its column in the rows below, which have one
// cell fewer and must still line up.
func TestTableRowspan(t *testing.T) {
	b := newFake()
	tbl := reportTable(b, headerRow(b, "Policy No", "Insured", "Insured Copy", "Agent Copy"), reportRows[2])
	first := tbl.Children[1].Children[0]
	first.Children[0].Attrs = map[string]string{"rowspan": "2"} // the policy cell covers the next row too
	next := b.n("row", "Jane Roe", b.n("cell", "Jane Roe", b.n("StaticText", "Jane Roe")), b.n("cell", ""),
		b.n("cell", "PDF", b.n("link", "PDF")))
	next.Parent = tbl.Children[1]
	tbl.Children[1].Children = append(tbl.Children[1].Children, next)
	got := renderMode(b.build(tbl), Full)
	if !strings.Contains(got, "row: Jane Roe | | PDF:\n  link \"PDF\" @e4 col:\"Agent Copy\"") {
		t.Errorf("the row below a rowspan is misaligned:\n%s", got)
	}
}

// With no header row, or a cell over columns with different headers, no
// column is given rather than a guess.
func TestTableNoColumnWhenUnsure(t *testing.T) {
	b := newFake()
	plain := reportTable(b, b.n("row", "23456 Jane Roe", b.n("cell", "23456"), b.n("cell", "Jane Roe")), reportRows[2])
	if got := renderMode(b.build(plain), Full); strings.Contains(got, "col:") {
		t.Errorf("a column without a header:\n%s", got)
	}

	b = newFake()
	tbl := reportTable(b, headerRow(b, "Policy No", "Insured", "Insured Copy", "Agent Copy"))
	both := b.n("cell", "PDF", b.n("link", "PDF"))
	both.Attrs = map[string]string{"colspan": "2"}
	row := b.n("row", "45678", b.n("cell", "45678", b.n("link", "45678")), b.n("cell", "Ann"), both)
	row.Parent = tbl.Children[1]
	tbl.Children[1].Children = append(tbl.Children[1].Children, row)
	if got := renderMode(b.build(tbl), Full); !strings.Contains(got, "link \"PDF\" @e2\n") {
		t.Errorf("a cell over two columns got one of them:\n%s", got)
	}
}

// A control named like its column gets no column label, and a container
// label that only repeats the control's own name is passed over.
func TestTableNoRedundantLabels(t *testing.T) {
	b := newFake()
	tbl := b.n("table", "",
		headerRow(b, "Name", "Edit"),
		b.n("row", "Ana Edit", b.n("cell", "Ana", b.n("StaticText", "Ana")), b.n("cell", "Edit", b.n("button", "Edit"))),
		b.n("row", "Ben Edit", b.n("cell", "Ben", b.n("StaticText", "Ben")), b.n("cell", "Edit", b.n("button", "Edit"))),
	)
	got := renderMode(b.build(tbl), Interactive)
	want := "button \"Edit\" @e1 in:\"Ana Edit\"\nbutton \"Edit\" @e2 in:\"Ben Edit\"\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A table that would take too long to lay out gets no columns.
func TestTableTooLarge(t *testing.T) {
	b := newFake()
	h := b.n("columnheader", "All")
	h.Attrs = map[string]string{"colspan": "1000"}
	var data []*Node
	for range 60 {
		c := b.n("cell", "x", b.n("link", "x"))
		c.Attrs = map[string]string{"colspan": "1000"}
		data = append(data, b.n("row", "x", c))
	}
	tbl := b.n("table", "", append([]*Node{b.n("row", "All", h)}, data...)...)
	if got := renderMode(b.build(tbl), Full); strings.Contains(got, "col:") {
		t.Errorf("an oversized table was laid out:\n%s", got[:min(len(got), 400)])
	}
}

// Full mode prints all text: a row whose line had to shorten a cell keeps
// the cell's own text under it, and a row that fits prints only its controls.
func TestTableRowKeepsLongText(t *testing.T) {
	b := newFake()
	long := strings.TrimSpace(strings.Repeat("Covers water damage from burst pipes. ", 4))
	tbl := b.n("table", "",
		headerRow(b, "Description", "Action"),
		b.n("row", long+" Edit", b.n("cell", long, b.n("StaticText", long)), b.n("cell", "Edit", b.n("button", "Edit"))),
		b.n("row", "Short Edit", b.n("cell", "Short", b.n("StaticText", "Short")), b.n("cell", "Edit", b.n("button", "Edit"))),
		b.n("row", "Notes "+long, b.n("cell", "Notes", b.n("StaticText", "Notes")), b.n("cell", "", b.n("StaticText", "Note: "+long))),
	)
	got := renderMode(b.build(tbl), Full)
	if !strings.Contains(got, "\n  text: "+long) || !strings.Contains(got, "Note: "+long) {
		t.Errorf("full mode lost a long cell's text:\n%s", got)
	}
	if !strings.Contains(got, "row: Short | Edit:\n  button \"Edit\" @e2 col:\"Action\"\n") {
		t.Errorf("a row that fits should print only its controls under it:\n%s", got)
	}
}

// An ARIA grid with wrappers between a row and its cells prints each cell in
// its place, as its columns are found.
func TestTableRowThroughWrappers(t *testing.T) {
	b := newFake()
	cell := func(kids ...*Node) *Node { return b.n("gridcell", "", kids...) }
	row := func(name string, cs ...*Node) *Node { return b.n("row", name, b.n("generic", "", cs...)) }
	grid := b.n("grid", "Claims",
		row("Claim Photo Report", b.n("columnheader", "Claim", b.n("StaticText", "Claim")),
			b.n("columnheader", "Photo", b.n("StaticText", "Photo")), b.n("columnheader", "Report", b.n("StaticText", "Report"))),
		row("C-2 View", cell(b.n("StaticText", "C-2")), cell(), cell(b.n("button", "View", b.n("StaticText", "View")))),
	)
	got := renderMode(b.build(grid), Full)
	if !strings.Contains(got, "row: C-2 | | View:\n  button \"View\" @e1 col:\"Report\"") {
		t.Errorf("the row is not printed cell by cell:\n%s", got)
	}
}

// The registry keeps each ref's column, so a rebind can insist on it.
func TestTableColumnRecorded(t *testing.T) {
	b := newFake()
	tr := b.build(reportTable(b, headerRow(b, "Policy No", "Insured", "Insured Copy", "Agent Copy"), reportRows[2]))
	for _, mode := range []Mode{Interactive, Full} {
		reg := NewRegistry()
		reg.Observe(tr.Docs)
		Render(tr, reg, RenderOptions{Seq: 1, Mode: mode})
		for ref, want := range map[int]string{1: "Policy No", 2: "Insured Copy", 3: "Agent Copy"} {
			e, _ := reg.Lookup(ref)
			if e.Column != want || (ref > 1 && !e.Unique) {
				t.Errorf("mode %v @e%d: column %q unique %v, want %q and unique", mode, ref, e.Column, e.Unique, want)
			}
		}
	}
	col := ColumnFinder()
	tr.Walk(func(n *Node) {
		if n.Role == "link" && n.Name == "PDF" && col(n) == "" {
			t.Errorf("ColumnFinder found no column for a PDF link")
		}
	})
}
