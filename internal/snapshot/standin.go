package snapshot

import (
	"strconv"
	"strings"
)

// Sites restyle form controls by hiding the real one (display: none, visibility, opacity, one
// clipped pixel) and drawing something in its place. The browser's accessibility tree then has
// no control there, or one nobody can see. What a person uses is what is drawn: the stand-in.
//
// A hidden native control is listed where its stand-in is, with its own role, name, state and
// value. The stand-in is found from what the page is, never from names or classes:
//
//   - a visible <label> of the control, which the browser itself forwards clicks from;
//   - the visible element that holds this control and no other widget and takes clicks (it
//     listens for them, or shows the pointer cursor), or such an element beside the control
//     in the first visible element around it;
//   - the control itself, when it is transparent but lies over what that element shows: it
//     receives the clicks there.
//
// A hidden control with no stand-in stays out: nobody can see it, and it may be a trap for
// programs. So does one whose holder has another widget: that is the one the page offers.

// controlKind is what a native control needs of its stand-in.
type controlKind uint8

const (
	notControl    controlKind = iota
	toggleControl             // a click on its label operates it: checkbox, radio, file
	buttonControl             // the same, but only a label stands for it: a button that is hidden is usually meant to be
	valueControl              // a label only focuses it: text, dates, sliders, selects
)

func (dd *domDoc) controlKind(ni int) controlKind {
	switch dd.nodeName(ni) {
	case "SELECT", "TEXTAREA":
		return valueControl
	case "BUTTON":
		return buttonControl
	case "INPUT":
		switch dd.inputType(ni) {
		case "hidden":
			return notControl
		case "checkbox", "radio", "file":
			return toggleControl
		case "button", "submit", "reset", "image":
			return buttonControl
		}
		return valueControl
	}
	return notControl
}

func (dd *domDoc) inputType(ni int) string {
	t, _ := dd.rawAttr(ni, "type")
	if t = strings.ToLower(strings.TrimSpace(t)); t == "" {
		return "text"
	}
	return t
}

// isWidget reports an element that is something to operate by its own markup.
func (dd *domDoc) isWidget(ni int) bool {
	if dd.nodeType(ni) != 1 {
		return false
	}
	if dd.controlKind(ni) != notControl {
		return true
	}
	switch dd.nodeName(ni) {
	case "SUMMARY", "IFRAME":
		return true
	case "A":
		if _, ok := dd.rawAttr(ni, "href"); ok {
			return true
		}
	}
	if v, ok := dd.rawAttr(ni, "contenteditable"); ok && !strings.EqualFold(v, "false") {
		return true
	}
	role, _ := dd.rawAttr(ni, "role")
	return interactiveRoles[strings.ToLower(strings.TrimSpace(role))]
}

// widgetsIn counts the widgets in a subtree, its root included.
func (dd *domDoc) widgetsIn(ni int) int {
	if dd.widgets == nil {
		n := len(dd.layout)
		dd.widgets = make([]int, n)
		for i := n - 1; i >= 0; i-- { // children come after their parents
			if dd.isWidget(i) {
				dd.widgets[i]++
			}
			if p := dd.parent(i); p >= 0 && p < i {
				dd.widgets[p] += dd.widgets[i]
			}
		}
	}
	return dd.widgets[ni]
}

// shown reports an element with a box of its own that a person can see.
func (dd *domDoc) shown(ni int) bool {
	if dd.nodeType(ni) != 1 || dd.layout[ni] < 0 {
		return false
	}
	v, r, ok := dd.visible(ni)
	return v && ok && r.Area() >= minArea
}

// cutAway reports an element whose own clip or clip-path leaves nothing of its box.
func (dd *domDoc) cutAway(ni int) bool {
	li := dd.layout[ni]
	return li >= 0 && (emptyClip(dd.style(li, stClip)) || emptyClip(dd.style(li, stClipPath)))
}

// emptyClip reports a computed clip or clip-path that shows nothing: rect() with no width or
// height, or inset() from opposite sides that meet.
func emptyClip(v string) bool {
	fn, args, ok := strings.Cut(strings.TrimSuffix(strings.TrimSpace(v), ")"), "(")
	if !ok || fn != "rect" && fn != "inset" {
		return false
	}
	args, _, _ = strings.Cut(args, " round ")
	var side []float64
	unit := "px"
	if fn == "inset" {
		unit = "%"
	}
	for _, a := range strings.FieldsFunc(args, func(r rune) bool { return r == ' ' || r == ',' }) {
		f, err := strconv.ParseFloat(strings.TrimSuffix(a, unit), 64)
		if err != nil {
			return false // auto, or a unit that needs the box's size
		}
		side = append(side, f)
	}
	if fn == "rect" { // top, right, bottom, left edges
		return len(side) == 4 && (side[1] <= side[3] || side[2] <= side[0])
	}
	switch len(side) { // like margin: missing sides repeat the opposite one
	case 1:
		side = append(side, side[0], side[0], side[0])
	case 2:
		side = append(side, side[0], side[1])
	case 3:
		side = append(side, side[1])
	case 4:
	default:
		return false
	}
	return side[0]+side[2] >= 100 || side[1]+side[3] >= 100
}

// takesClicks reports an element the page shows to be clickable.
func (dd *domDoc) takesClicks(ni int) bool {
	return dd.clickable[ni] || dd.style(dd.layout[ni], stCursor) == "pointer"
}

// text joins the text under ni, leaving out the subtree of skip and what is no text of the
// page (scripts, the content of fields). With drawn set only text that can be seen counts.
func (dd *domDoc) text(ni, skip int, drawn bool) string {
	var b strings.Builder
	var walk func(x, depth int)
	walk = func(x, depth int) {
		if x == skip || depth > 200 || b.Len() > 2000 {
			return
		}
		if dd.nodeType(x) == 3 {
			if v := dd.d.Nodes.NodeValue; x < len(v) && (!drawn || dd.layout[x] >= 0) {
				if s := strings.TrimSpace(dd.str(int64(v[x]))); s != "" {
					if vis, _, _ := dd.visible(x); vis || !drawn {
						b.WriteString(s + " ")
					}
				}
			}
			return
		}
		switch dd.nodeName(x) {
		case "SCRIPT", "STYLE", "NOSCRIPT", "TEMPLATE", "TEXTAREA", "SELECT":
			if x != ni {
				return
			}
		}
		for _, c := range dd.children[x] {
			walk(c, depth+1)
		}
	}
	walk(ni, 0)
	return strings.Join(strings.Fields(b.String()), " ")
}

// standIn is where a hidden control is listed: el is the element that stands in for it (the
// control itself when it lies transparent over what is drawn), and area the element whose text
// the control's name may repeat.
type standIn struct{ el, area int }

// standInOf finds the stand-in of the hidden control ni.
func (dd *domDoc) standInOf(ni int) (standIn, bool) {
	kind := dd.controlKind(ni)
	label := -1
	for _, li := range dd.labelsOf(ni) {
		if dd.shown(li) {
			label = li
			break
		}
	}
	if kind != valueControl && label >= 0 {
		return standIn{label, label}, true
	}
	if kind == buttonControl {
		return standIn{}, false
	}
	first := true // no visible element met yet
	for x := dd.parent(ni); x >= 0; x = dd.parent(x) {
		if t := dd.nodeType(x); t == 9 {
			break
		} else if t != 1 {
			continue // a shadow root: go on to its host
		}
		if name := dd.nodeName(x); name == "BODY" || name == "HTML" {
			break
		}
		if dd.widgetsIn(x) > dd.widgetsIn(ni) {
			if first {
				return standIn{}, false // the page offers something else here
			}
			break
		}
		if !dd.shown(x) {
			if dd.text(x, ni, false) != "" {
				return standIn{}, false // a part of the page that is hidden with all it says
			}
			continue
		}
		if dd.takesClicks(x) {
			return standIn{x, x}, true
		}
		if first {
			if s := dd.shownClickable(x, ni); s >= 0 {
				return standIn{s, x}, true
			}
			if dd.liesOver(ni, x) {
				return standIn{ni, x}, true
			}
			first = false
		}
	}
	if label >= 0 {
		return standIn{label, label}, true
	}
	return standIn{}, false
}

// shownClickable returns the first element under x, outside skip, that is seen and takes clicks.
func (dd *domDoc) shownClickable(x, skip int) int {
	for _, c := range dd.children[x] {
		if c == skip {
			continue
		}
		if dd.shown(c) && dd.takesClicks(c) {
			return c
		}
		if s := dd.shownClickable(c, skip); s >= 0 {
			return s
		}
	}
	return -1
}

// liesOver reports whether the control ni is only transparent and covers something seen in x.
func (dd *domDoc) liesOver(ni, x int) bool {
	li := dd.layout[ni]
	if li < 0 || dd.style(li, stVisibility) != "visible" || !dd.opacityZero(ni) {
		return false
	}
	r, ok := dd.rawRect(ni)
	if !ok {
		return false
	}
	if r = dd.clipped(ni, r); r.W < 2 || r.H < 2 || r.Area() < minArea {
		return false
	}
	var over func(n int) bool
	over = func(n int) bool {
		for _, c := range dd.children[n] {
			if c == ni {
				continue
			}
			if q, ok := dd.rawRect(c); ok && q.Area() >= minArea && (dd.nodeType(c) == 3 || dd.shown(c)) {
				w := min(r.X+r.W, q.X+q.W) - max(r.X, q.X)
				h := min(r.Y+r.H, q.Y+q.H) - max(r.Y, q.Y)
				if v, _, _ := dd.visible(c); v && w > 0 && h > 0 && 2*w*h >= min(q.Area(), r.Area()) {
					return true
				}
			}
			if over(c) {
				return true
			}
		}
		return false
	}
	return over(x)
}

// treeDoc is a captured document with the session it came from.
type treeDoc struct {
	sd *sessionDocs
	dd *domDoc
}

// listHidden gives every hidden control of the captured documents that has a stand-in its place
// in the tree: a node the browser reported is shown where the stand-in is, and one it left out
// is added.
func (b *builder) listHidden(root *Node) {
	byKey := map[NodeKey]*Node{}
	var index func(n *Node)
	index = func(n *Node) {
		if !n.Key.IsZero() {
			if _, dup := byKey[n.Key]; !dup {
				byKey[n.Key] = n
			}
		}
		for _, c := range n.Children {
			index(c)
		}
	}
	index(root)
	type place struct {
		standIn
		name string
	}
	areas := map[NodeKey][]place{} // by the key of the area element
	docs := map[string]*domDoc{}
	for _, td := range b.docs {
		dd := td.dd
		if dd.hidden {
			continue
		}
		docs[dd.frameID+"\x00"+dd.loaderID] = dd
		for ni := range dd.layout {
			if dd.controlKind(ni) == notControl {
				continue
			}
			key := dd.key(ni)
			n := byKey[key]
			cut := dd.cutAway(ni)
			if n != nil && cut && n.Role != "file-input" {
				n.Visible, n.Interactive = false, false
			}
			if n != nil && (n.Visible && dd.layout[ni] >= 0 || n.Role == "file-input") {
				continue // seen as it is (a hidden file input is always listed)
			}
			if n == nil && dd.shown(ni) && !cut {
				continue // in plain sight, and left out by the page (aria-hidden)
			}
			s, ok := dd.standInOf(ni)
			if !ok {
				continue
			}
			added := n == nil
			if added {
				if n = dd.controlNode(ni, key, td.sd.raw.SessionID); !insertNode(byKey, dd, ni, n) {
					continue
				}
				byKey[key] = n
			}
			_, n.Rect, n.HasRect = dd.visible(s.el)
			n.Visible, n.VP = true, classify(n.Rect, b.tree.ViewW, b.tree.ViewH)
			if s.el != ni {
				n.StandIn = dd.key(s.el)
			}
			if n.Name == "" {
				if n.Name = dd.text(s.el, ni, true); n.Name == "" {
					n.Name = dd.text(s.area, ni, true)
				}
			}
			classifyInteractive(n)
			if s.el == ni {
				s.el = -1 // laid over: nothing else is drawn for it to be listed twice
			}
			areas[dd.key(s.area)] = append(areas[dd.key(s.area)], place{s, strings.Join(strings.Fields(n.Name), " ")})
		}
	}
	if len(areas) == 0 {
		return
	}
	// The stand-in is not listed a second time as something clickable, nor is text the
	// control's name already says.
	said := func(n *Node, text string) bool {
		dd := docs[n.Key.FrameID+"\x00"+n.Key.LoaderID]
		if dd == nil {
			return false
		}
		ni, ok := dd.byBackend[n.Key.Backend]
		if !ok {
			return false
		}
		text = strings.Join(strings.Fields(text), " ")
		for x := ni; x >= 0; x = dd.parent(x) {
			for _, p := range areas[dd.key(x)] {
				if p.el == ni || strings.Contains(p.name, text) {
					return true
				}
			}
		}
		return false
	}
	var tidy func(n *Node)
	tidy = func(n *Node) {
		if n.Interactive && n.StandIn.IsZero() && said(n, "\x00") {
			n.Interactive = false // the stand-in itself, focusable or a bare <a>
		}
		if n.Clickable && said(n, subtreeText(n, 400)) {
			n.Clickable = false
		}
		for _, c := range n.Children {
			if c.Role == "StaticText" {
				if c.Visible && said(c, c.Name) {
					c.Visible = false
				}
				continue
			}
			tidy(c)
		}
	}
	tidy(root)
}

func (dd *domDoc) key(ni int) NodeKey {
	return NodeKey{FrameID: dd.frameID, LoaderID: dd.loaderID, Backend: int64(dd.d.Nodes.BackendNodeID[ni])}
}

// insertNode puts n, the node of element ni, in document order under the nearest ancestor of ni
// the tree has.
func insertNode(byKey map[NodeKey]*Node, dd *domDoc, ni int, n *Node) bool {
	for x := dd.parent(ni); x >= 0; x = dd.parent(x) {
		p := byKey[dd.key(x)]
		if p == nil {
			continue
		}
		at := len(p.Children)
		for i, c := range p.Children {
			if ci, ok := dd.byBackend[c.Key.Backend]; ok && c.Key.FrameID == dd.frameID && ci > ni {
				at = i
				break
			}
		}
		n.Parent = p
		p.Children = append(p.Children, nil)
		copy(p.Children[at+1:], p.Children[at:])
		p.Children[at] = n
		return true
	}
	return false
}

// inputRoles are the roles the browser gives native inputs, by type (a text box otherwise).
var inputRoles = map[string]string{"checkbox": "checkbox", "radio": "radio", "file": "file-input", "range": "slider",
	"number": "spinbutton", "search": "searchbox", "date": "Date", "month": "Date", "week": "Date",
	"datetime-local": "DateTime", "time": "InputTime", "color": "ColorWell",
	"button": "button", "submit": "button", "reset": "button", "image": "button"}

// controlNode builds the node of a native control the browser left out of the accessibility
// tree, from its markup and its live state.
func (dd *domDoc) controlNode(ni int, key NodeKey, session string) *Node {
	n := &Node{Key: key, SessionID: session, Tag: dd.nodeName(ni), Attrs: dd.attrs(ni), Role: "textbox", Value: dd.inputValue[ni]}
	has := func(name string) bool { _, ok := dd.rawAttr(ni, name); return ok }
	switch n.Tag {
	case "INPUT":
		n.InputType = dd.inputType(ni)
		if r := inputRoles[n.InputType]; r != "" {
			n.Role = r
		}
		switch n.InputType {
		case "checkbox", "radio":
			n.Value = ""
			if rareHas(dd.d.Nodes.InputChecked, ni) {
				n.Flags |= FlagChecked
			}
		case "password":
			n.Password, n.ValueLen, n.Value = true, len([]rune(n.Value)), ""
		case "file":
			n.Value = ""
		}
	case "BUTTON":
		n.Role = "button"
	case "SELECT":
		n.Role, n.Value = "combobox", ""
		if size, _ := dd.rawAttr(ni, "size"); has("multiple") || size != "" && size != "0" && size != "1" {
			n.Role = "listbox"
		}
		var chosen []string
		var walk func(x int)
		walk = func(x int) {
			for _, c := range dd.children[x] {
				if dd.nodeName(c) == "OPTION" && rareHas(dd.d.Nodes.OptionSelected, c) {
					chosen = append(chosen, dd.text(c, -1, false))
				}
				walk(c)
			}
		}
		walk(ni)
		n.Value = strings.Join(chosen, ", ")
		dd.addOptions(ni, n)
	}
	if role, _ := dd.rawAttr(ni, "role"); interactiveRoles[strings.ToLower(role)] {
		n.Role = strings.ToLower(role)
	}
	for name, f := range map[string]Flag{"disabled": FlagDisabled, "required": FlagRequired, "readonly": FlagReadonly} {
		if has(name) {
			n.Flags |= f
		}
	}
	for x := dd.parent(ni); x >= 0; x = dd.parent(x) {
		if _, off := dd.rawAttr(x, "disabled"); off && dd.nodeName(x) == "FIELDSET" {
			n.Flags |= FlagDisabled
		}
	}
	n.Name = dd.controlName(ni)
	return n
}

// addOptions gives n, the node of the select ni, its options from the markup, for a select whose
// options the accessibility tree does not hold. They are listed with the select (see choices in
// render.go) and are nothing to act on themselves.
func (dd *domDoc) addOptions(ni int, n *Node) {
	var walk func(x int, off bool)
	walk = func(x int, off bool) {
		for _, c := range dd.children[x] {
			if _, hidden := dd.rawAttr(c, "hidden"); hidden {
				continue
			}
			_, own := dd.rawAttr(c, "disabled")
			if dd.nodeName(c) != "OPTION" {
				walk(c, off || own)
				continue
			}
			o := &Node{Role: "option", Key: dd.key(c), SessionID: n.SessionID, Tag: "OPTION", Attrs: dd.attrs(c), Parent: n, VP: n.VP}
			if o.Name, _ = dd.rawAttr(c, "label"); o.Name == "" {
				o.Name = dd.text(c, -1, false)
			}
			if off || own {
				o.Flags |= FlagDisabled
			}
			if rareHas(dd.d.Nodes.OptionSelected, c) {
				o.Flags |= FlagSelected
			}
			n.Children = append(n.Children, o)
		}
	}
	walk(ni, false)
}

// controlName is the accessible name of a control, from what names one in markup.
func (dd *domDoc) controlName(ni int) string {
	if ids, _ := dd.rawAttr(ni, "aria-labelledby"); ids != "" {
		var parts []string
		root := dd.treeRoot(ni)
		for _, id := range strings.Fields(ids) {
			for x := range dd.layout {
				if v, _ := dd.rawAttr(x, "id"); v == id && dd.treeRoot(x) == root {
					parts = append(parts, dd.text(x, ni, false))
					break
				}
			}
		}
		if s := strings.TrimSpace(strings.Join(parts, " ")); s != "" {
			return s
		}
	}
	if s, _ := dd.rawAttr(ni, "aria-label"); strings.TrimSpace(s) != "" {
		return s
	}
	var parts []string
	for _, li := range dd.labelsOf(ni) {
		if s := dd.text(li, ni, false); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	if dd.nodeName(ni) == "BUTTON" {
		return dd.text(ni, -1, false)
	}
	for _, a := range []string{"title", "placeholder"} {
		if s, _ := dd.rawAttr(ni, a); strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
