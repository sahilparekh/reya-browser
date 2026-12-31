package snapshot

import (
	"slices"
	"strconv"
	"strings"

	"github.com/chromedp/cdproto/accessibility"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/domsnapshot"
)

// CaptureStyles are the computed styles Capture asks DOMSnapshot for, in
// this order.
var CaptureStyles = []string{
	"display", "visibility", "opacity", "overflow-x", "overflow-y", "position",
	"border-left-width", "border-top-width", "padding-left", "padding-top", "cursor", "clip", "clip-path",
}

const (
	stDisplay = iota
	stVisibility
	stOpacity
	stOverflowX
	stOverflowY
	stPosition
	stBorderL
	stBorderT
	stPadL
	stPadT
	stCursor
	stClip
	stClipPath
)

// maxFrameDepth bounds how deep frames are stitched.
const maxFrameDepth = 4

// minArea is the smallest box (in square CSS pixels) a person can see.
const minArea = 4

// domDoc indexes one DOMSnapshot document.
type domDoc struct {
	sess     *RawSession
	strs     []string
	d        *domsnapshot.DocumentSnapshot
	frameID  string
	loaderID string
	url      string

	byBackend  map[int64]int
	layout     []int // node index → layout index, -1 when none
	children   [][]int
	clickable  map[int]bool
	contentDoc map[int]int
	inputValue map[int]string

	labelsFor map[string][]int // <label for=…> value → label nodes; built on first use
	widgets   []int            // widgets per subtree; built on first use

	ox, oy  float64 // viewport position of the document origin
	hidden  bool    // the frame's owner is not visible
	visMemo []int8  // 0 unknown, 1 visible, 2 hidden
}

func (dd *domDoc) str(i int64) string {
	if i < 0 || int(i) >= len(dd.strs) {
		return ""
	}
	return dd.strs[i]
}

func (dd *domDoc) style(li, k int) string {
	if li < 0 || li >= len(dd.d.Layout.Styles) {
		return ""
	}
	st := dd.d.Layout.Styles[li]
	if k >= len(st) {
		return ""
	}
	return dd.str(st[k])
}

func (dd *domDoc) styleNum(li, k int) float64 {
	v := strings.TrimSuffix(dd.style(li, k), "px")
	f, _ := strconv.ParseFloat(v, 64)
	return f
}

func (dd *domDoc) parent(ni int) int {
	p := dd.d.Nodes.ParentIndex
	if ni < 0 || ni >= len(p) {
		return -1
	}
	return int(p[ni])
}

func (dd *domDoc) nodeType(ni int) int64 {
	if ni < 0 || ni >= len(dd.d.Nodes.NodeType) {
		return 0
	}
	return dd.d.Nodes.NodeType[ni]
}

func (dd *domDoc) nodeName(ni int) string {
	if ni < 0 || ni >= len(dd.d.Nodes.NodeName) {
		return ""
	}
	return dd.str(int64(dd.d.Nodes.NodeName[ni]))
}

func (dd *domDoc) attrs(ni int) map[string]string {
	a := dd.d.Nodes.Attributes
	if ni < 0 || ni >= len(a) {
		return nil
	}
	var out map[string]string
	for i := 0; i+1 < len(a[ni]); i += 2 {
		k := strings.ToLower(dd.str(a[ni][i]))
		switch k {
		case "id", "name", "data-testid", "data-test", "data-qa", "data-test-id", "type", "maxlength",
			"autocomplete", "class", "aria-label", "placeholder", "aria-placeholder", "title", "src",
			"colspan", "aria-colspan", "rowspan", "aria-rowspan", // a table cell's spans, to find its column
			"hidden": // an option its list leaves out
			if out == nil {
				out = map[string]string{}
			}
			out[k] = dd.str(a[ni][i+1])
		}
	}
	return out
}

// rawAttr returns one attribute of a node, whatever its name.
func (dd *domDoc) rawAttr(ni int, name string) (string, bool) {
	a := dd.d.Nodes.Attributes
	if ni < 0 || ni >= len(a) {
		return "", false
	}
	for i := 0; i+1 < len(a[ni]); i += 2 {
		if strings.EqualFold(dd.str(a[ni][i]), name) {
			return dd.str(a[ni][i+1]), true
		}
	}
	return "", false
}

// treeRoot returns the document or shadow root that holds a node.
func (dd *domDoc) treeRoot(ni int) int {
	for i := 0; ni >= 0 && i < 4096; i++ {
		if t := dd.nodeType(ni); t == 9 || t == 11 {
			return ni
		}
		p := dd.parent(ni)
		if p < 0 {
			return ni
		}
		ni = p
	}
	return ni
}

// setReadonly marks n, the node of the element ni, read-only when it is a field nobody can type in:
// a native one by its readonly attribute, on the types that have one, whatever aria-readonly says;
// any other by aria-readonly. The accessibility tree does not do for this: it leaves the state out
// for a combobox and for a search, number or date field, and for a native text box it goes by
// aria-readonly too.
func (dd *domDoc) setReadonly(ni int, n *Node) {
	switch n.Tag {
	case "INPUT", "TEXTAREA", "SELECT":
		n.Flags &^= FlagReadonly
		_, locked := dd.rawAttr(ni, "readonly")
		if locked && n.Tag != "SELECT" && (n.Tag != "INPUT" || !untypedInputs[dd.inputType(ni)]) {
			n.Flags |= FlagReadonly
		}
	default:
		if v, _ := dd.rawAttr(ni, "aria-readonly"); v == "true" && (n.Has(FlagEditable) || textRoles[n.Role]) {
			n.Flags |= FlagReadonly
		}
	}
}

// labelsOf returns the <label>s that operate the form control ni: those
// whose for= names its id in the same document or shadow root, then the one
// around it (unless that one names another control).
func (dd *domDoc) labelsOf(ni int) []int {
	var out []int
	id, _ := dd.rawAttr(ni, "id")
	if id != "" {
		if dd.labelsFor == nil {
			dd.labelsFor = map[string][]int{}
			for li := range dd.d.Nodes.ParentIndex {
				if dd.nodeName(li) != "LABEL" {
					continue
				}
				if f, ok := dd.rawAttr(li, "for"); ok && f != "" {
					dd.labelsFor[f] = append(dd.labelsFor[f], li)
				}
			}
		}
		root := dd.treeRoot(ni)
		for _, li := range dd.labelsFor[id] {
			if dd.treeRoot(li) == root {
				out = append(out, li)
			}
		}
	}
	for a := dd.parent(ni); a >= 0; a = dd.parent(a) {
		if t := dd.nodeType(a); t == 9 || t == 11 {
			break
		}
		if dd.nodeName(a) == "LABEL" {
			if f, _ := dd.rawAttr(a, "for"); f == "" {
				out = append(out, a)
			}
			break
		}
	}
	return out
}

func rareHas(d *domsnapshot.RareBooleanData, ni int) bool {
	return d != nil && slices.Contains(d.Index, int64(ni))
}

// rawRect returns a node's layout box in document coordinates.
func (dd *domDoc) rawRect(ni int) (Rect, bool) {
	if ni < 0 || ni >= len(dd.layout) {
		return Rect{}, false
	}
	li := dd.layout[ni]
	if li < 0 || li >= len(dd.d.Layout.Bounds) {
		return Rect{}, false
	}
	b := dd.d.Layout.Bounds[li]
	if len(b) < 4 {
		return Rect{}, false
	}
	return Rect{b[0], b[1], b[2], b[3]}, true
}

func newDomDoc(sess *RawSession, snap *domsnapshot.CaptureSnapshotResult, i int) *domDoc {
	d := snap.Documents[i]
	dd := &domDoc{sess: sess, strs: snap.Strings, d: d}
	if d.Nodes == nil {
		d.Nodes = &domsnapshot.NodeTreeSnapshot{}
	}
	if d.Layout == nil {
		d.Layout = &domsnapshot.LayoutTreeSnapshot{}
	}
	dd.frameID = dd.str(int64(d.FrameID))
	dd.url = dd.str(int64(d.DocumentURL))
	n := len(d.Nodes.BackendNodeID)
	dd.byBackend = make(map[int64]int, n)
	for ni, b := range d.Nodes.BackendNodeID {
		dd.byBackend[int64(b)] = ni
	}
	dd.layout = make([]int, n)
	for i := range dd.layout {
		dd.layout[i] = -1
	}
	for li, ni := range d.Layout.NodeIndex {
		if int(ni) < n {
			dd.layout[ni] = li
		}
	}
	dd.children = make([][]int, n)
	for ni, p := range d.Nodes.ParentIndex {
		if p >= 0 && int(p) < n {
			dd.children[p] = append(dd.children[p], ni)
		}
	}
	dd.clickable = map[int]bool{}
	if c := d.Nodes.IsClickable; c != nil {
		for _, ni := range c.Index {
			dd.clickable[int(ni)] = true
		}
	}
	dd.contentDoc = map[int]int{}
	if c := d.Nodes.ContentDocumentIndex; c != nil {
		for k, ni := range c.Index {
			if k < len(c.Value) {
				dd.contentDoc[int(ni)] = int(c.Value[k])
			}
		}
	}
	dd.inputValue = map[int]string{}
	if v := d.Nodes.InputValue; v != nil {
		for k, ni := range v.Index {
			if k < len(v.Value) {
				dd.inputValue[int(ni)] = dd.str(int64(v.Value[k]))
			}
		}
	}
	if v := d.Nodes.TextValue; v != nil {
		for k, ni := range v.Index {
			if k < len(v.Value) {
				dd.inputValue[int(ni)] = dd.str(int64(v.Value[k]))
			}
		}
	}
	dd.visMemo = make([]int8, n)
	return dd
}

// opacityZero reports whether the node or an ancestor is fully transparent.
func (dd *domDoc) opacityZero(ni int) bool {
	for x := ni; x >= 0; x = dd.parent(x) {
		if li := dd.layout[x]; li >= 0 {
			if o := dd.style(li, stOpacity); o != "" {
				if f, err := strconv.ParseFloat(o, 64); err == nil && f <= 0.001 {
					return true
				}
			}
		}
	}
	return false
}

// clipped intersects r (document coordinates) with the boxes of ancestors
// that clip their overflow, following CSS containing blocks for absolutely
// and fixed positioned elements.
func (dd *domDoc) clipped(ni int, r Rect) Rect {
	pos := ""
	if li := dd.layout[ni]; li >= 0 {
		pos = dd.style(li, stPosition)
	}
	if pos == "fixed" {
		return r
	}
	skipUntilPositioned := pos == "absolute"
	for x := dd.parent(ni); x >= 0; x = dd.parent(x) {
		li := dd.layout[x]
		if li < 0 {
			continue
		}
		xpos := dd.style(li, stPosition)
		if skipUntilPositioned {
			if xpos == "" || xpos == "static" {
				continue
			}
			skipUntilPositioned = false
		}
		ox, oy := dd.style(li, stOverflowX), dd.style(li, stOverflowY)
		box, ok := dd.rawRect(x)
		if ok {
			clipX := ox == "hidden" || ox == "clip" || ((ox == "scroll" || ox == "auto") && box.W < 2)
			clipY := oy == "hidden" || oy == "clip" || ((oy == "scroll" || oy == "auto") && box.H < 2)
			if clipX {
				x0, x1 := max(r.X, box.X), min(r.X+r.W, box.X+box.W)
				r.X, r.W = x0, x1-x0
			}
			if clipY {
				y0, y1 := max(r.Y, box.Y), min(r.Y+r.H, box.Y+box.H)
				r.Y, r.H = y0, y1-y0
			}
		}
		if xpos == "fixed" {
			break
		}
		if xpos == "absolute" {
			skipUntilPositioned = true
		}
	}
	return r
}

// hasVisibleBoxBelow reports whether some descendant element has a visible
// box (for zero-size wrappers around visible content).
func (dd *domDoc) hasVisibleBoxBelow(ni int, depth int) bool {
	if depth > 6 {
		return false
	}
	for _, c := range dd.children[ni] {
		if dd.nodeType(c) != 1 {
			continue
		}
		if r, ok := dd.rawRect(c); ok && r.Area() >= minArea {
			if v, _, _ := dd.visible(c); v {
				return true
			}
		}
		if dd.hasVisibleBoxBelow(c, depth+1) {
			return true
		}
	}
	return false
}

// visible decides whether a DOM node can be seen, and returns its box in
// viewport coordinates when it has one.
func (dd *domDoc) visible(ni int) (vis bool, r Rect, hasRect bool) {
	if ni < 0 || ni >= len(dd.layout) {
		return true, Rect{}, false
	}
	if dd.hidden {
		return false, Rect{}, false
	}
	raw, ok := dd.rawRect(ni)
	if ok {
		r = Rect{raw.X + dd.ox, raw.Y + dd.oy, raw.W, raw.H}
		hasRect = true
	}
	switch dd.visMemo[ni] {
	case 1:
		return true, r, hasRect
	case 2:
		return false, r, hasRect
	}
	v := dd.computeVisible(ni, raw, ok)
	if v {
		dd.visMemo[ni] = 1
	} else {
		dd.visMemo[ni] = 2
	}
	return v, r, hasRect
}

func (dd *domDoc) computeVisible(ni int, raw Rect, hasRect bool) bool {
	if dd.nodeType(ni) != 1 {
		// Text and other nodes follow their element.
		p := dd.parent(ni)
		if p < 0 {
			return true
		}
		v, _, _ := dd.visible(p)
		return v
	}
	li := dd.layout[ni]
	if li < 0 {
		// No box (display: contents, or content of a closed <select>):
		// visible if the parent is.
		p := dd.parent(ni)
		if p < 0 {
			return true
		}
		v, _, _ := dd.visible(p)
		return v
	}
	if vis := dd.style(li, stVisibility); vis == "hidden" || vis == "collapse" {
		return false
	}
	if dd.style(li, stDisplay) == "none" {
		return false
	}
	if dd.opacityZero(ni) {
		return false
	}
	if !hasRect {
		return true
	}
	if raw.X+raw.W <= 0 || raw.Y+raw.H <= 0 {
		return false // off-canvas: nothing can scroll to negative coordinates
	}
	small := raw.W < 2 || raw.H < 2 || raw.Area() < minArea
	if small {
		return dd.hasVisibleBoxBelow(ni, 0)
	}
	c := dd.clipped(ni, raw)
	if c.W < 2 || c.H < 2 || c.Area() < minArea {
		return false
	}
	return true
}

// session holds the documents of one RawSession during a build.
type sessionDocs struct {
	raw     *RawSession
	docs    []*domDoc
	byFrame map[string]*domDoc
	loader  map[string]RawFrame
	ax      map[string]map[string]*accessibility.Node // frame → AX node id → node
	axRoot  map[string]string                         // frame → root AX node id
}

func newSessionDocs(raw *RawSession, ox, oy float64, hidden bool) *sessionDocs {
	sd := &sessionDocs{raw: raw, byFrame: map[string]*domDoc{}, loader: map[string]RawFrame{},
		ax: map[string]map[string]*accessibility.Node{}, axRoot: map[string]string{}}
	for _, f := range raw.Frames {
		sd.loader[f.ID] = f
	}
	if raw.DOM != nil {
		for i := range raw.DOM.Documents {
			dd := newDomDoc(raw, raw.DOM, i)
			if f, ok := sd.loader[dd.frameID]; ok {
				dd.loaderID = f.LoaderID
			}
			sd.docs = append(sd.docs, dd)
			if _, dup := sd.byFrame[dd.frameID]; !dup {
				sd.byFrame[dd.frameID] = dd
			}
		}
	}
	for frame, nodes := range raw.AX {
		m := make(map[string]*accessibility.Node, len(nodes))
		for _, n := range nodes {
			if n == nil {
				continue
			}
			m[string(n.NodeID)] = n
			if n.ParentID == "" {
				if _, ok := sd.axRoot[frame]; !ok {
					sd.axRoot[frame] = string(n.NodeID)
				}
			}
		}
		sd.ax[frame] = m
	}
	// Offsets: the session's main document sits at (ox, oy) before its own
	// scroll; same-process child documents sit in their <iframe>'s content box.
	if len(sd.docs) > 0 {
		root := sd.docs[0]
		root.ox, root.oy = ox-root.d.ScrollOffsetX, oy-root.d.ScrollOffsetY
		root.hidden = hidden
		sd.placeChildren(root, 0)
	}
	return sd
}

func (sd *sessionDocs) placeChildren(dd *domDoc, depth int) {
	if depth > maxFrameDepth {
		return
	}
	for ni, ci := range dd.contentDoc {
		if ci <= 0 || ci >= len(sd.docs) {
			continue
		}
		child := sd.docs[ci]
		cx, cy, vis := dd.contentOrigin(ni)
		child.ox, child.oy = cx-child.d.ScrollOffsetX, cy-child.d.ScrollOffsetY
		child.hidden = !vis
		sd.placeChildren(child, depth+1)
	}
}

// contentOrigin returns the viewport position of an <iframe>'s content box
// and whether the frame element is visible.
func (dd *domDoc) contentOrigin(ni int) (x, y float64, vis bool) {
	v, r, ok := dd.visible(ni)
	if !ok {
		return dd.ox, dd.oy, v
	}
	li := dd.layout[ni]
	return r.X + dd.styleNum(li, stBorderL) + dd.styleNum(li, stPadL),
		r.Y + dd.styleNum(li, stBorderT) + dd.styleNum(li, stPadT), v
}

// builder turns a Raw into a Tree.
type builder struct {
	raw  *Raw
	tree *Tree
	docs []treeDoc // every document captured
}

// Build joins the accessibility trees and layout data of a capture into a
// Tree. It runs no browser calls.
func Build(raw *Raw) *Tree {
	t := &Tree{ViewW: raw.ViewW, ViewH: raw.ViewH, ScrollX: raw.ScrollX, ScrollY: raw.ScrollY}
	b := &builder{raw: raw, tree: t}
	if raw.Root == nil {
		t.Root = &Node{Role: "RootWebArea", Visible: true}
		return t
	}
	sd := newSessionDocs(raw.Root, 0, 0, false)
	mainFrame := raw.Root.TargetID
	if len(sd.docs) > 0 && sd.docs[0].frameID != "" {
		mainFrame = sd.docs[0].frameID
		d := sd.docs[0].d
		t.ContentW, t.ContentH = d.ContentWidth, d.ContentHeight
		t.Title = sd.docs[0].str(int64(d.Title))
		t.URL = sd.docs[0].url
	}
	if f, ok := sd.loader[mainFrame]; ok {
		t.MainLoader = f.LoaderID
		if t.URL == "" {
			t.URL = f.URL
		}
	}
	b.addDocs(sd)
	root := b.frameRoot(sd, mainFrame, nil, 0)
	if root == nil {
		root = &Node{Role: "RootWebArea", Visible: true}
	}
	t.Root = root
	b.listHidden(root)
	markClickables(root)
	return t
}

func (b *builder) addDocs(sd *sessionDocs) {
	for _, dd := range sd.docs {
		b.docs = append(b.docs, treeDoc{sd, dd})
		backends := make(map[int64]bool, len(dd.byBackend))
		for k := range dd.byBackend {
			backends[k] = true
		}
		f := sd.loader[dd.frameID]
		b.tree.Docs = append(b.tree.Docs, Doc{FrameID: dd.frameID, LoaderID: dd.loaderID, ParentID: f.ParentID,
			URL: dd.url, SessionID: sd.raw.SessionID, Backends: backends})
	}
}

// frameRoot builds the node tree of one frame's document.
func (b *builder) frameRoot(sd *sessionDocs, frame string, parent *Node, depth int) *Node {
	rootID, ok := sd.axRoot[frame]
	if !ok {
		return nil
	}
	nodes := sd.ax[frame]
	dd := sd.byFrame[frame]
	var out []*Node
	b.walk(sd, dd, frame, nodes, rootID, parent, &out, depth, 0)
	if len(out) == 0 {
		return nil
	}
	return out[0]
}

func axString(v *accessibility.Value) string {
	if v == nil || len(v.Value) == 0 {
		return ""
	}
	var s string
	if err := jsonv2.Unmarshal(v.Value, &s); err == nil {
		return s
	}
	return strings.Trim(string(v.Value), `"`)
}

func (b *builder) walk(sd *sessionDocs, dd *domDoc, frame string, nodes map[string]*accessibility.Node,
	id string, parent *Node, out *[]*Node, depth, level int) {
	if level > 400 {
		return
	}
	ax := nodes[id]
	if ax == nil {
		return
	}
	role := axString(ax.Role)
	if role == "InlineTextBox" {
		return
	}
	if ax.Ignored {
		for _, c := range ax.ChildIDs {
			b.walk(sd, dd, frame, nodes, string(c), parent, out, depth, level+1)
		}
		return
	}
	n := &Node{Role: role, Name: axString(ax.Name), Value: axString(ax.Value), Parent: parent, Visible: true,
		SessionID: sd.raw.SessionID}
	for _, p := range ax.Properties {
		if p == nil {
			continue
		}
		v := axString(p.Value)
		switch string(p.Name) {
		case "checked":
			if v == "true" {
				n.Flags |= FlagChecked
			} else if v == "mixed" {
				n.Flags |= FlagMixed
			}
		case "pressed":
			if v == "true" {
				n.Flags |= FlagPressed
			} else if v == "mixed" {
				n.Flags |= FlagMixed
			}
		case "selected":
			if v == "true" {
				n.Flags |= FlagSelected
			}
		case "expanded":
			if v == "true" {
				n.Flags |= FlagExpanded
			} else if v == "false" {
				n.Flags |= FlagCollapsed
			}
		case "disabled":
			if v == "true" {
				n.Flags |= FlagDisabled
			}
		case "required":
			if v == "true" {
				n.Flags |= FlagRequired
			}
		case "readonly":
			if v == "true" {
				n.Flags |= FlagReadonly
			}
		case "invalid":
			if v != "" && v != "false" {
				n.Flags |= FlagInvalid
			}
		case "focused":
			if v == "true" {
				n.Flags |= FlagFocused
			}
		case "modal":
			if v == "true" {
				n.Flags |= FlagModal
			}
		case "focusable":
			if v == "true" {
				n.Flags |= FlagFocusable
			}
		case "editable":
			if v != "" {
				n.Flags |= FlagEditable
			}
		case "multiline":
			if v == "true" {
				n.Flags |= FlagMultiline
			}
		case "level":
			n.Level, _ = strconv.Atoi(v)
		case "url":
			n.URL = v
		case "valuetext":
			if v != "" {
				n.Value = v
			}
		}
	}

	backend := int64(ax.BackendDOMNodeID)
	ni := -1
	if dd != nil && backend > 0 {
		if i, ok := dd.byBackend[backend]; ok {
			ni = i
		}
	}
	if backend > 0 && dd != nil {
		n.Key = NodeKey{FrameID: frame, LoaderID: dd.loaderID, Backend: backend}
	}
	if ni >= 0 {
		n.Tag = dd.nodeName(ni)
		n.Attrs = dd.attrs(ni)
		n.Visible, n.Rect, n.HasRect = dd.visible(ni)
		if n.Tag == "INPUT" {
			n.InputType = strings.ToLower(n.Attrs["type"])
			if n.InputType == "" {
				n.InputType = "text"
			}
			switch n.InputType {
			case "password":
				n.Password = true
				n.ValueLen = len([]rune(dd.inputValue[ni]))
				n.Value = ""
			case "file":
				n.Role = "file-input"
				n.Value = ""
			}
		}
		dd.setReadonly(ni, n)
		if dd.clickable[ni] {
			n.Clickable = true // provisional: confirmed by markClickables
		}
	}
	if !n.HasRect && parent != nil {
		n.VP = parent.VP
		if !parent.Visible {
			n.Visible = false
		}
	} else if n.HasRect {
		n.VP = classify(n.Rect, b.tree.ViewW, b.tree.ViewH)
	}

	if role == "Iframe" {
		b.attachFrame(sd, dd, ni, n, depth)
	}
	*out = append(*out, n)
	var kids []*Node
	for _, c := range ax.ChildIDs {
		b.walk(sd, dd, frame, nodes, string(c), n, &kids, depth, level+1)
	}
	if role == "Iframe" {
		n.Children = append(kids, n.Children...)
	} else {
		n.Children = kids
	}
	if n.Tag == "SELECT" && len(optionsIn(n)) == 0 {
		dd.addOptions(ni, n)
	}
	classifyInteractive(n)
}

// attachFrame stitches a child frame's tree under its <iframe> node.
func (b *builder) attachFrame(sd *sessionDocs, dd *domDoc, ni int, n *Node, depth int) {
	if depth >= maxFrameDepth {
		n.Frame = &FrameInfo{Err: "too deep"}
		return
	}
	// Same-process frame: its document is in this session's snapshot.
	if dd != nil && ni >= 0 {
		if ci, ok := dd.contentDoc[ni]; ok && ci > 0 && ci < len(sd.docs) {
			child := sd.docs[ci]
			n.Frame = &FrameInfo{FrameID: child.frameID, LoaderID: child.loaderID, URL: child.url, SessionID: sd.raw.SessionID}
			if _, ok := sd.axRoot[child.frameID]; !ok {
				n.Frame.Err = "not captured"
				if e := sd.raw.AXErr[child.frameID]; e != "" {
					n.Frame.Err = e
				}
				return
			}
			if r := b.frameRoot(sd, child.frameID, n, depth+1); r != nil {
				n.Children = append(n.Children, r.Children...)
				for _, c := range r.Children {
					c.Parent = n
				}
			}
			if len(n.Children) == 0 && frameLoading(n) {
				n.Frame.Err = "still loading"
			}
			return
		}
	}
	// Cross-site frame: captured on its own session.
	for _, ch := range sd.raw.Children {
		if ch == nil || int64(ch.OwnerBackend) != n.Key.Backend || n.Key.Backend == 0 {
			continue
		}
		n.Frame = &FrameInfo{FrameID: ch.FrameID, URL: ch.URL, CrossSite: true, Err: ch.Err}
		if ch.Session == nil {
			if n.Frame.Err == "" {
				n.Frame.Err = "not captured"
			}
			return
		}
		n.Frame.SessionID = ch.Session.SessionID
		x, y, vis := 0.0, 0.0, n.Visible
		if dd != nil && ni >= 0 {
			x, y, vis = dd.contentOrigin(ni)
		}
		csd := newSessionDocs(ch.Session, x, y, !vis)
		b.addDocs(csd)
		frame := ch.FrameID
		if len(csd.docs) > 0 && csd.docs[0].frameID != "" {
			frame = csd.docs[0].frameID
		}
		if f, ok := csd.loader[frame]; ok {
			n.Frame.LoaderID = f.LoaderID
			if f.URL != "" {
				n.Frame.URL = f.URL
			}
		}
		if r := b.frameRoot(csd, frame, n, depth+1); r != nil {
			n.Children = append(n.Children, r.Children...)
			for _, c := range r.Children {
				c.Parent = n
			}
			if len(n.Children) == 0 && n.Frame.Err == "" && frameLoading(n) {
				n.Frame.Err = "still loading"
			}
		} else if n.Frame.Err == "" {
			n.Frame.Err = "empty"
		}
		return
	}
	if n.Frame == nil {
		n.Frame = &FrameInfo{Err: "not loaded"}
	}
}

// frameLoading reports whether an <iframe> still shows its initial empty
// document while its src points elsewhere.
func frameLoading(n *Node) bool {
	src := n.Attrs["src"]
	if n.Frame == nil || src == "" || strings.HasPrefix(src, "about:") || strings.HasPrefix(src, "javascript:") {
		return false
	}
	return n.Frame.URL == "" || n.Frame.URL == "about:blank"
}

func classify(r Rect, vw, vh float64) Viewport {
	if vw <= 0 || vh <= 0 {
		return InView
	}
	switch {
	case r.Y+r.H <= 0:
		return Above
	case r.Y >= vh:
		return Below
	case r.X+r.W <= 0 || r.X >= vw:
		return Side
	}
	return InView
}

// classifyInteractive decides whether a node gets a ref.
func classifyInteractive(n *Node) {
	role := n.Role
	vis := n.Visible
	switch {
	case role == "file-input":
		n.Interactive = true
		if !vis {
			n.Flags |= FlagHidden
		}
		n.Clickable = false
		return
	case !vis:
		n.Interactive = false
	case interactiveRoles[role]:
		n.Interactive = true
	case role == "gridcell" && n.Has(FlagFocusable):
		n.Interactive = true
	case n.Has(FlagEditable) && n.Has(FlagFocusable):
		n.Interactive = true
	case n.Has(FlagFocusable) && genericRoles[role]:
		n.Interactive = true
	}
	if n.Interactive {
		n.Clickable = false
	}
}

// markClickables keeps the click-listener mark only on elements with no
// interactive ancestor or descendant, and names them from their text.
func markClickables(root *Node) {
	var walk func(n *Node, underInteractive bool) bool // returns: subtree has interactive
	walk = func(n *Node, under bool) bool {
		has := false
		for _, c := range n.Children {
			if walk(c, under || n.Interactive) {
				has = true
			}
		}
		if n.Clickable {
			ok := !under && !has && !n.Interactive && n.Visible && !unclickableRoles[n.Role] &&
				n.Tag != "BODY" && n.Tag != "HTML" && n.Tag != "LABEL"
			n.Clickable = ok
			if ok {
				n.Interactive = true
				if n.Name == "" {
					n.Name, n.TextNamed = n.Text(), true
				}
			}
		}
		return has || n.Interactive
	}
	walk(root, false)
}

// Text joins the text under a node, whole.
func (n *Node) Text() string { return subtreeText(n, 0) }

// subtreeText joins the text of a subtree, up to max runes (0 for all of it).
func subtreeText(n *Node, max int) string {
	var b strings.Builder
	var walk func(x *Node)
	walk = func(x *Node) {
		if max > 0 && b.Len() > max*4 {
			return
		}
		if x.Role == "StaticText" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(x.Name)
			return
		}
		for _, c := range x.Children {
			walk(c)
		}
	}
	walk(n)
	return cleanText(b.String(), max)
}
