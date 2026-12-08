package snapshot

import (
	"regexp"
	"strconv"
	"strings"
)

// Disambiguation hints. When several refs share a role and name ("Add to
// cart" on every product card), or a control has no name, its line gets a
// short hint: the label of the nearest container that holds only that one
// control (in:"Blue mug"), else an identifying attribute (id:, name:,
// testid:), else an icon class. A control in a table cell also gets its
// column (col:"Agent Copy"): when alike controls share a name, and in full
// mode always, since that mode prints each row's text on a line of its own
// and the column is what links a control to it (see table.go).

// hints computes hints for the refs of one render and records uniqueness in
// the registry.
func (r *renderer) hints() {
	groups := map[string][]*out{}
	var order []string
	for _, o := range r.refs {
		k := o.role + "\x00" + o.name
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], o)
	}
	for _, k := range order {
		g := groups[k]
		if len(g) == 1 && g[0].name != "" {
			continue
		}
		count := map[*Node]int{}
		for _, o := range g {
			for a := o.n.Parent; a != nil; a = a.Parent {
				count[a]++
			}
		}
		for _, o := range g {
			var from *Node
			o.hint, from = inHint(o.n, count, len(g) > 1)
			if from != nil && from.Role == "row" && r.o.Mode == Full {
				// Full mode prints the row's text on the line just above.
				o.hint = ""
			}
			if o.hint == "" {
				o.hint = attrHint(o.n)
			}
		}
		if len(g) > 1 {
			seen := map[string]int{}
			for _, o := range g {
				seen[o.hint]++
			}
			for _, o := range g {
				if seen[o.hint] > 1 {
					if h := attrHint(o.n); h != "" {
						o.hint = h
					}
				}
			}
			for _, o := range g {
				o.col = r.colHint(o)
			}
		}
	}
	if r.o.Mode == Full {
		for _, o := range r.refs {
			if o.col == "" {
				o.col = r.colHint(o)
			}
		}
	}
	final := map[string]int{}
	for _, o := range r.refs {
		final[o.role+"\x00"+o.name+"\x00"+o.hints()]++
	}
	for _, o := range r.refs {
		r.reg.SetHint(o.ref, o.hints(), r.controlColumn(o.n), final[o.role+"\x00"+o.name+"\x00"+o.hints()] == 1)
	}
}

// colHint returns col:"<header>" for a control in a table cell, "" when its
// column is unknown or says no more than its own name.
func (r *renderer) colHint(o *out) string {
	col := r.controlColumn(o.n)
	if col == "" || strings.EqualFold(col, o.name) {
		return ""
	}
	return "col:" + strconv.Quote(col)
}

// hints returns a line's hints as printed: the container or attribute hint,
// then the column.
func (o *out) hints() string {
	switch {
	case o.hint == "":
		return o.col
	case o.col == "":
		return o.hint
	}
	return o.hint + " " + o.col
}

// labelRoles are containers whose own accessible name is a good label.
var labelRoles = map[string]bool{
	"listitem": true, "row": true, "article": true, "region": true, "group": true, "dialog": true,
	"alertdialog": true, "form": true, "navigation": true, "complementary": true, "tabpanel": true,
	"listbox": true, "menu": true, "toolbar": true, "section": true, "cell": true, "gridcell": true,
}

// inHint returns in:"<label>" from the nearest ancestor that holds no other
// member of the group (when shared is true) and has a label, and that
// ancestor. A label that only repeats the control's own name (the cell around
// a "PDF" link, named "PDF" from its content) tells nothing apart and is passed
// over for the next container up.
func inHint(n *Node, count map[*Node]int, shared bool) (string, *Node) {
	own := nameText(n.Name, maxHint)
	depth := 0
	for a := n.Parent; a != nil && depth < 10; a = a.Parent {
		depth++
		if a.Role == "Iframe" || a.Role == "RootWebArea" {
			return "", nil
		}
		if shared && count[a] > 1 {
			return "", nil
		}
		if l := ancestorLabel(a, n); l != "" && !strings.EqualFold(l, own) {
			return "in:" + strconv.Quote(l), a
		}
		if !shared && depth >= 4 {
			return "", nil
		}
	}
	return "", nil
}

// ancestorLabel returns a's name when it is a labelled container, else the
// first heading or text inside a that is not part of n.
func ancestorLabel(a, n *Node) string {
	if a.Name != "" && labelRoles[a.Role] {
		return cleanText(a.Name, maxHint)
	}
	own := nameText(n.Name, maxName)
	var found string
	var walk func(x *Node) bool
	walk = func(x *Node) bool {
		if x == n {
			return false
		}
		if x.Visible && (x.Role == "heading" || x.Role == "StaticText") {
			t := cleanText(x.Name, maxHint)
			if t == "" && x.Role == "heading" {
				t = subtreeText(x, maxHint)
			}
			if t != "" && t != own && !strings.EqualFold(t, own) {
				found = t
				return true
			}
		}
		for _, c := range x.Children {
			if walk(c) {
				return true
			}
		}
		return false
	}
	// Headings first, then any text.
	if h := firstHeading(a, n); h != "" {
		return h
	}
	walk(a)
	return found
}

func firstHeading(a, n *Node) string {
	var found string
	var walk func(x *Node) bool
	walk = func(x *Node) bool {
		if x == n {
			return false
		}
		if x.Role == "heading" && x.Visible {
			t := cleanText(x.Name, maxHint)
			if t == "" {
				t = subtreeText(x, maxHint)
			}
			if t != "" {
				found = t
				return true
			}
		}
		for _, c := range x.Children {
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(a)
	return found
}

var (
	digitsRE = regexp.MustCompile(`\d`)
	hexRE    = regexp.MustCompile(`^[0-9a-fA-F_-]{8,}$`)
	iconRE   = regexp.MustCompile(`(?i)^(?:fa-[a-z0-9-]+|icon-[a-z0-9-]+|[a-z0-9-]+-icon|bi-[a-z0-9-]+|material-icons?|glyphicon-[a-z0-9-]+)$`)
)

// generated reports whether an attribute value looks machine-made (mixed
// digits and letters, or a hash) and is therefore unstable.
func generated(v string) bool {
	if v == "" || len(v) > 40 {
		return true
	}
	if hexRE.MatchString(v) && digitsRE.MatchString(v) {
		return true
	}
	return len(digitsRE.FindAllString(v, -1)) >= 3
}

// attrHint returns id:"…", name:"…" or testid:"…" from stable attributes,
// else icon:"…" from an icon class.
func attrHint(n *Node) string {
	for _, a := range []struct{ attr, label string }{
		{"data-testid", "testid"}, {"data-test", "testid"}, {"data-qa", "testid"}, {"data-test-id", "testid"},
		{"id", "id"}, {"name", "name"},
	} {
		if v := n.Attrs[a.attr]; v != "" && !generated(v) {
			return a.label + ":" + strconv.Quote(cleanText(v, maxHint))
		}
	}
	for _, c := range strings.Fields(n.Attrs["class"]) {
		if iconRE.MatchString(c) {
			return "icon:" + strconv.Quote(c)
		}
	}
	return ""
}
