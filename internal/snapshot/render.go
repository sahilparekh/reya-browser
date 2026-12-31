package snapshot

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Mode selects what a snapshot prints.
type Mode string

// Snapshot modes.
const (
	// Interactive prints elements with refs, headings, live regions,
	// dialogs and the named landmarks that hold refs.
	Interactive Mode = "interactive"
	// Full also prints text, images, list items and table rows.
	Full Mode = "full"
)

// Name and value lengths, in runes.
const (
	maxName  = 80
	maxValue = 60
	maxText  = 300
	maxHint  = 30
)

// LineKind marks lines the budget treats specially.
type LineKind uint8

// Line kinds.
const (
	KindLive    LineKind = 1 << iota // alert, status, log, dialog
	KindHeading                      // heading
	KindFocused                      // the focused element
	KindFrame                        // an iframe container
)

// Line is one printed line.
type Line struct {
	Depth int
	// Text is the line without indentation or the trailing colon.
	Text string
	// Ref is the line's ref number, 0 for none.
	Ref int
	// Parent is the index of the enclosing line, -1 at the top.
	Parent int
	VP     Viewport
	Kind   LineKind
	// Live is the index of the enclosing dialog or alert line (or the line
	// itself), -1 when none.
	Live int
	// Key identifies the line across snapshots, for diffs.
	Key string
	// HasKids is true when the next lines are this line's children.
	HasKids bool
}

// Snapshot is a rendered page: the full list of lines before any budget.
type Snapshot struct {
	Seq        int
	Mode       Mode
	URL, Title string
	Tab        string
	Lines      []Line
	// Refs lists the printed refs in order.
	Refs             []int
	ViewW, ViewH     float64
	ScrollY          float64
	ContentH         float64
	MainLoader       string
	nodeByRef        map[int]*Node
	hiddenRefs       int
	frameErrs        int
	interactiveTotal int
}

// Node returns the node a printed ref stands for.
func (s *Snapshot) Node(ref int) *Node { return s.nodeByRef[ref] }

// RenderOptions configures Render.
type RenderOptions struct {
	Mode Mode
	// URLs adds link targets (→ /path) to link lines.
	URLs bool
	// Scope renders only this node's subtree.
	Scope *Node
	// Seq is the snapshot's number; Tab labels the header.
	Seq int
	Tab string
}

// out is a line under construction.
type out struct {
	n       *Node
	role    string
	name    string
	ref     int
	flags   []string
	value   string
	url     string
	hint    string
	col     string // col:"<header>" for a control in a table cell
	holder  string // placeholder:"<text>" for a text field whose name does not say it
	options string // options:"A|B" for a native select
	suffix  string // "(host)" for frames
	text    string // preformatted text (full-mode text runs, rows)
	kind    LineKind
	kids    []*out
}

type renderer struct {
	o    RenderOptions
	reg  *Registry
	refs []*out
	base string // origin of the top document, for relative URLs
	// grids caches each table's layout (see table.go); nil when too large.
	grids map[*Node]*grid
}

// Render turns a tree into lines, minting refs through reg. It applies no
// budget; see Snapshot.Text.
func Render(t *Tree, reg *Registry, o RenderOptions) *Snapshot {
	if o.Mode == "" {
		o.Mode = Interactive
	}
	r := &renderer{o: o, reg: reg}
	if u, err := url.Parse(t.URL); err == nil {
		r.base = u.Scheme + "://" + u.Host
	}
	root := t.Root
	if o.Scope != nil {
		root = o.Scope
	}
	var top []*out
	if o.Scope != nil {
		top = r.emit(root)
	} else if root != nil {
		top = r.children(root)
	}
	r.hints()
	s := &Snapshot{Seq: o.Seq, Mode: o.Mode, URL: t.URL, Title: t.Title, Tab: o.Tab, ViewW: t.ViewW, ViewH: t.ViewH,
		ScrollY: t.ScrollY, ContentH: t.ContentH, MainLoader: t.MainLoader, nodeByRef: map[int]*Node{}}
	keys := map[string]int{}
	var flatten func(list []*out, depth, parent, live int, parentKey string)
	flatten = func(list []*out, depth, parent, live int, parentKey string) {
		for _, x := range list {
			ln := Line{Depth: depth, Text: x.format(), Ref: x.ref, Parent: parent, VP: x.n.VP, Kind: x.kind,
				Live: live, HasKids: len(x.kids) > 0}
			if x.ref > 0 {
				ln.Key = RefLabel(x.ref)
				s.Refs = append(s.Refs, x.ref)
				s.nodeByRef[x.ref] = x.n
			} else {
				base := parentKey + "/" + x.role + ":" + x.name
				keys[base]++
				ln.Key = base + "#" + strconv.Itoa(keys[base])
			}
			idx := len(s.Lines)
			if x.kind&KindLive != 0 && ln.Live < 0 {
				ln.Live = idx
			}
			s.Lines = append(s.Lines, ln)
			flatten(x.kids, depth+1, idx, ln.Live, ln.Key)
		}
	}
	flatten(top, 0, -1, -1, "")
	return s
}

func (r *renderer) children(n *Node) []*out {
	var outs []*out
	var text []string
	flushText := func() {
		if len(text) == 0 {
			return
		}
		joined := cleanText(strings.Join(text, " "), maxText)
		if joined != "" {
			outs = append(outs, &out{n: n, role: "text", text: "text: " + joined, name: joined})
		}
		text = text[:0]
	}
	for _, c := range n.Children {
		if r.o.Mode == Full && c.Role == "StaticText" && c.Visible {
			text = append(text, c.Name)
			continue
		}
		flushText()
		outs = append(outs, r.emit(c)...)
	}
	flushText()
	return outs
}

// emit returns the lines for n's subtree: one line holding its children, or
// the children themselves when n is not worth a line.
func (r *renderer) emit(n *Node) []*out {
	role := n.Role
	switch role {
	case "InlineTextBox", "LineBreak", "ListMarker":
		return nil
	case "StaticText":
		return nil // printed through names, or merged by children() in full mode
	}
	if n.Interactive && (n.Visible || role == "file-input") {
		o := r.line(n)
		o.ref = r.reg.Assign(n, r.o.Seq)
		r.refs = append(r.refs, o)
		if n.Has(FlagFocused) {
			o.kind |= KindFocused
		}
		if n.Clickable {
			r.clickable(o)
			return []*out{o}
		}
		if !leafRoles[displayRole(n)] {
			o.kids = r.children(n)
		}
		if len(o.kids) == 0 {
			r.choices(o)
		}
		return []*out{o}
	}
	kids := r.children(n)
	if !n.Visible && role != "Iframe" {
		return kids
	}
	switch {
	case role == "heading":
		o := r.line(n)
		o.heading()
		o.kids = keepRefs(kids)
		return []*out{o}
	case liveRoles[role]:
		o := r.line(n)
		o.kind |= KindLive
		// Messages must be readable even in interactive mode, where text
		// is otherwise not printed.
		if o.name == "" && (role == "alert" || role == "status" || role == "log" || !hasRefs(kids)) {
			o.name = subtreeText(n, maxName)
			kids = keepRefs(kids) // the text is in the name now
		}
		o.kids = kids
		return []*out{o}
	case role == "Iframe":
		if len(kids) == 0 && (n.Frame == nil || n.Frame.Err == "") {
			return nil
		}
		o := r.line(n)
		o.kind |= KindFrame
		o.suffix = frameSuffix(n.Frame)
		o.kids = kids
		return []*out{o}
	case landmarkRoles[role]:
		if len(kids) > 0 && (n.Name != "" || role == "main") && (hasRefs(kids) || r.o.Mode == Full) {
			o := r.line(n)
			o.kids = kids
			return []*out{o}
		}
		return kids
	}
	if r.o.Mode == Full {
		switch role {
		case "img", "image":
			if n.Name != "" {
				return []*out{r.line(n)}
			}
			return kids
		case "listitem":
			if len(kids) == 0 {
				return nil
			}
			o := r.line(n)
			if len(kids) == 1 && kids[0].role == "text" {
				o.text = "listitem: " + kids[0].name
				return []*out{o}
			}
			o.kids = kids
			return []*out{o}
		case "row":
			// Every row prints its cells in order, empty ones included, so
			// which column a control or a blank sits in stays readable. A
			// row's controls are listed under it, each with its column; its
			// text lines would only repeat the row's, unless the row line had
			// to shorten a cell: then they stay, so full mode loses no text.
			text, cut := rowText(n)
			o := r.line(n)
			o.text = "row: " + text
			if cut {
				o.kids = kids
			} else {
				o.kids = keepRefs(kids)
			}
			return []*out{o}
		case "table", "list", "article", "figure", "group", "tabpanel":
			if n.Name != "" && len(kids) > 0 {
				o := r.line(n)
				o.kids = kids
				return []*out{o}
			}
		}
	}
	return kids
}

// heading marks the line of a heading, with its level.
func (o *out) heading() {
	o.kind |= KindHeading
	if o.n.Level > 0 {
		o.flags = append([]string{"h" + strconv.Itoa(o.n.Level)}, o.flags...)
	}
}

// clickable completes the line of an element that has a ref only because it
// listens for clicks. One with a role to keep holds what it held without the
// ref; any other is one line. Text that the line already says is not repeated
// under it, and full mode prints the text that the line had to shorten.
func (r *renderer) clickable(o *out) {
	n := o.n
	said := says(o.name, n.Text())
	if !Structural(n) {
		if r.o.Mode == Full && !said {
			o.kids = r.children(n)
		}
		return
	}
	switch {
	case n.Role == "heading":
		o.heading()
	case liveRoles[n.Role]:
		o.kind |= KindLive
	case n.Role == "row" && r.o.Mode == Full:
		text, cut := rowText(n)
		o.text = "row " + RefLabel(o.ref) + ": " + text
		if !cut {
			return
		}
		said = false
	}
	for _, k := range r.children(n) {
		if !said || k.role != "text" {
			o.kids = append(o.kids, k)
		}
	}
}

// says reports whether a printed name holds all of text, however it is spaced.
func says(name, text string) bool {
	tight := func(s string) string { return strings.Join(strings.Fields(s), "") }
	return strings.Contains(tight(name), tight(text))
}

// How much of a select's options its own line prints: their number, and the
// runes of one and of all.
const (
	maxOptions     = 15
	maxOption      = 60
	maxOptionsText = 200
)

// choices prints the options of a native select. The browser draws their list
// outside the page, so they take no clicks and get no refs: they are chosen by
// text, with fill. They go on the select's own line, shortened when they are
// long or many; a snapshot scoped to the select lists each on a line, whole.
// A select whose value is hidden does not say what it may be.
func (r *renderer) choices(o *out) {
	if o.n.Tag != "SELECT" || o.n.Password {
		return
	}
	var list []*Node
	for _, c := range optionsIn(o.n) {
		if cleanText(c.Name, 0) != "" {
			list = append(list, c)
		}
	}
	off := func(c *Node) bool { return c.Has(FlagDisabled) && !o.n.Has(FlagDisabled) }
	if r.o.Scope == o.n {
		for _, c := range list {
			k := &out{n: c, role: "option", name: cleanText(c.Name, maxText)}
			if c.Has(FlagSelected) {
				k.flags = append(k.flags, "selected")
			}
			if off(c) {
				k.flags = append(k.flags, "disabled")
			}
			o.kids = append(o.kids, k)
		}
		return
	}
	var parts []string
	size, short := 0, false
	for _, c := range list {
		whole := cleanText(c.Name, 0)
		part := cleanText(whole, maxOption)
		size += len([]rune(part)) + 1
		if len(parts) == maxOptions || size > maxOptionsText {
			break
		}
		short = short || part != whole
		if off(c) {
			part += " [disabled]"
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return
	}
	o.options = "options:" + strconv.Quote(strings.Join(parts, "|"))
	what := ""
	if len(parts) < len(list) {
		what = fmt.Sprintf("%d of %d", len(parts), len(list))
	} else if short {
		what = "shortened"
	}
	if what != "" {
		o.options += " (" + what + "; snapshot scope=" + RefLabel(o.ref) + " for all)"
	}
}

// optionsIn returns the options under a select, in order, without those marked
// hidden: the browser reports them, but its list does not show them.
func optionsIn(n *Node) []*Node {
	var list []*Node
	for _, c := range n.Children {
		if _, hidden := c.Attrs["hidden"]; hidden {
			continue
		}
		if c.Role == "option" || c.Role == "MenuListOption" {
			list = append(list, c)
		} else {
			list = append(list, optionsIn(c)...)
		}
	}
	return list
}

// keepRefs drops non-ref lines (headings print their own name).
func keepRefs(kids []*out) []*out {
	var k []*out
	for _, x := range kids {
		if x.ref > 0 || hasRefs(x.kids) {
			k = append(k, x)
		}
	}
	return k
}

func hasRefs(list []*out) bool {
	for _, x := range list {
		if x.ref > 0 || hasRefs(x.kids) {
			return true
		}
	}
	return false
}

// maxCell is how much of a cell a row line prints.
const maxCell = 40

// rowText returns a row's cells joined in order, and whether any text was
// shortened to fit. Cells are found through wrappers, as columns are (see
// cells in table.go); a row with no cells joins its children.
func rowText(n *Node) (string, bool) {
	cs := cells(n)
	if len(cs) == 0 {
		cs = n.Children
	}
	var parts []string
	cut := false
	for _, c := range cs {
		whole := subtreeOrName(c, maxText+1)
		part := cleanText(whole, maxCell)
		cut = cut || part != whole
		parts = append(parts, part)
	}
	joined := cleanText(strings.Join(parts, " | "), 0)
	text := cleanText(joined, maxText)
	return text, cut || text != joined
}

func subtreeOrName(n *Node, max int) string {
	if n.Name != "" {
		return nameText(n.Name, max)
	}
	return subtreeText(n, max)
}

// FramePending reports whether a frame's missing content is likely to
// arrive: the frame is still attaching or loading, or was too slow to read.
func FramePending(err string) bool {
	switch err {
	case "not loaded", "still loading", "timeout", "empty", "not captured":
		return true
	}
	return false
}

func frameSuffix(f *FrameInfo) string {
	if f == nil {
		return ""
	}
	host := ""
	if u, err := url.Parse(f.URL); err == nil {
		host = u.Host
	}
	if f.Err != "" && FramePending(f.Err) {
		// Say plainly that the content is missing for now, not for good.
		if host != "" {
			return "(" + host + ", frame not ready: " + f.Err + "; snapshot again to see it)"
		}
		return "(frame not ready: " + f.Err + "; snapshot again to see it)"
	}
	switch {
	case f.Err != "" && host != "":
		return "(" + host + ", not captured: " + f.Err + ")"
	case f.Err != "":
		return "(not captured: " + f.Err + ")"
	case host != "":
		return "(" + host + ")"
	}
	return ""
}

// line builds the line for a node from its role, name, states and value.
func (r *renderer) line(n *Node) *out {
	o := &out{n: n, role: displayRole(n), name: nameText(n.Name, maxName)}
	for _, f := range flagNames {
		if n.Flags&f.f != 0 {
			o.flags = append(o.flags, f.name)
		}
	}
	switch {
	case n.Password:
		if n.ValueLen > 0 {
			o.value = MaskedValue // fixed width: the length is not revealed
		}
	case n.Has(FlagEditable) && n.Value == "" && n.Interactive && !interactiveRoles[n.Role]:
		o.value = cleanText(subtreeText(n, maxValue+1), maxValue)
	case n.Value != "" && n.Role != "link" && n.Role != "button" && n.Value != n.Name:
		o.value = cleanText(n.Value, maxValue)
	}
	if r.o.URLs && n.Role == "link" && n.URL != "" {
		o.url = r.shortURL(n.URL)
	}
	if h := placeholder(n); h != "" && !strings.EqualFold(h, nameText(n.Name, 0)) {
		o.holder = "placeholder:" + strconv.Quote(cleanText(h, maxName))
	}
	return o
}

// placeholder returns what a text field shows while it is empty, whole, "" for any other element.
func placeholder(n *Node) string {
	switch n.Tag {
	case "INPUT":
		switch n.InputType {
		case "date", "month", "week", "time", "datetime-local":
			return "" // they show their format instead
		}
		if untypedInputs[n.InputType] {
			return ""
		}
	case "TEXTAREA":
	case "SELECT":
		return ""
	default:
		if !n.Has(FlagEditable) && !textRoles[n.Role] {
			return ""
		}
	}
	for _, k := range PlaceholderAttrs {
		if h := nameText(n.Attrs[k], 0); h != "" {
			return h
		}
	}
	return ""
}

func (r *renderer) shortURL(u string) string {
	if r.base != "" && strings.HasPrefix(u, r.base+"/") {
		return strings.TrimPrefix(u, r.base)
	}
	if r.base != "" && u == r.base {
		return "/"
	}
	return u
}

func (o *out) format() string {
	if o.text != "" {
		return o.text
	}
	var b strings.Builder
	b.WriteString(o.role)
	if o.name != "" {
		b.WriteString(" ")
		b.WriteString(strconv.Quote(o.name))
	}
	if o.ref > 0 {
		b.WriteString(" ")
		b.WriteString(RefLabel(o.ref))
	}
	if len(o.flags) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(o.flags, ", "))
		b.WriteString("]")
	}
	if o.value != "" {
		b.WriteString(" = ")
		b.WriteString(strconv.Quote(o.value))
	}
	if o.url != "" {
		b.WriteString(" → ")
		b.WriteString(o.url)
	}
	if h := o.hints(); h != "" {
		b.WriteString(" ")
		b.WriteString(h)
	}
	if o.holder != "" {
		b.WriteString(" ")
		b.WriteString(o.holder)
	}
	if o.options != "" {
		b.WriteString(" ")
		b.WriteString(o.options)
	}
	if o.suffix != "" {
		b.WriteString(" ")
		b.WriteString(o.suffix)
	}
	return b.String()
}

// Format renders lines with indentation; a line with children ends in ":".
func Format(lines []Line) string {
	var b strings.Builder
	for _, l := range lines {
		writeLine(&b, l, "")
	}
	return b.String()
}

func writeLine(b *strings.Builder, l Line, prefix string) {
	b.WriteString(prefix)
	for i := 0; i < l.Depth; i++ {
		b.WriteString("  ")
	}
	b.WriteString(l.Text)
	if l.HasKids {
		b.WriteByte(':')
	}
	b.WriteByte('\n')
}

// Header returns the two header lines of a snapshot.
func (s *Snapshot) Header() string {
	var b strings.Builder
	title := cleanText(s.Title, 80)
	fmt.Fprintf(&b, "# %s · %s", title, s.URL)
	if s.Tab != "" {
		fmt.Fprintf(&b, " · %s", s.Tab)
	}
	fmt.Fprintf(&b, " · snap %d · %s\n", s.Seq, s.Mode)
	where := "top"
	switch {
	case s.ContentH <= s.ViewH+1:
		where = "all"
	case s.ScrollY+s.ViewH >= s.ContentH-1:
		where = "bottom"
	case s.ScrollY > 0:
		where = "middle"
	}
	fmt.Fprintf(&b, "# viewport %d×%d · scroll %d/%d (%s) · %d refs\n", int(s.ViewW), int(s.ViewH),
		int(s.ScrollY), int(max(0, s.ContentH-s.ViewH)), where, len(s.Refs))
	return b.String()
}
