// Package snapshot turns a page into compact text for agents: one line per
// interesting element, with stable @eN refs on the ones an agent can act on.
//
// The source is the browser's own accessibility tree (Accessibility.getFullAXTree
// per frame) joined with layout data (DOMSnapshot.captureSnapshot) on backend
// node ids. Neither runs script in the page. Cross-site frames are captured
// on their own sessions and stitched under their <iframe> elements; open and
// closed shadow roots are already flattened into the accessibility tree.
//
// The package is split into a capture step that talks to the browser
// (Capture, producing a Raw), a pure build step (Build, producing a Tree),
// and pure rendering, ref assignment, budgets, queries and diffs, so that
// everything after the capture can be tested without a browser.
package snapshot

import "strings"

// NodeKey identifies one DOM node in one document: the frame, the document
// loaded in it (a new navigation gets a new loader), and the node's backend
// id within that document's renderer.
type NodeKey struct {
	FrameID  string `json:"frame"`
	LoaderID string `json:"loader"`
	Backend  int64  `json:"backend"`
}

// IsZero reports whether the key names no node.
func (k NodeKey) IsZero() bool { return k.Backend == 0 }

// DocKey identifies one document: a frame and the loader of its document.
type DocKey struct {
	FrameID  string `json:"frame"`
	LoaderID string `json:"loader"`
}

// Doc returns the document part of the key.
func (k NodeKey) Doc() DocKey { return DocKey{k.FrameID, k.LoaderID} }

// Rect is an axis-aligned box in CSS pixels, relative to the top-level
// viewport.
type Rect struct {
	X, Y, W, H float64
}

// Area returns the rectangle's area.
func (r Rect) Area() float64 {
	if r.W <= 0 || r.H <= 0 {
		return 0
	}
	return r.W * r.H
}

// Viewport classes a node by where it is relative to the visible viewport.
type Viewport uint8

// Viewport classes.
const (
	InView Viewport = iota
	Above
	Below
	Side
)

// String returns the class name.
func (v Viewport) String() string {
	switch v {
	case Above:
		return "above"
	case Below:
		return "below"
	case Side:
		return "side"
	default:
		return "in"
	}
}

// Flag is a state bit of a node.
type Flag uint32

// Node states, printed as [flag] in the text.
const (
	FlagChecked Flag = 1 << iota
	FlagMixed
	FlagSelected
	FlagExpanded
	FlagCollapsed
	FlagDisabled
	FlagRequired
	FlagReadonly
	FlagInvalid
	FlagFocused
	FlagModal
	FlagHidden
	FlagPressed
	FlagMultiline
	FlagFocusable
	FlagEditable
)

var flagNames = []struct {
	f    Flag
	name string
}{
	{FlagChecked, "checked"}, {FlagMixed, "mixed"}, {FlagPressed, "pressed"}, {FlagSelected, "selected"},
	{FlagExpanded, "expanded"}, {FlagCollapsed, "collapsed"}, {FlagDisabled, "disabled"},
	{FlagRequired, "required"}, {FlagReadonly, "readonly"}, {FlagInvalid, "invalid"},
	{FlagFocused, "focused"}, {FlagModal, "modal"}, {FlagHidden, "hidden"},
}

// Node is one accessibility node, joined with its DOM and layout data.
type Node struct {
	// Role is the accessibility role ("button", "textbox", "heading",
	// "StaticText", "Iframe", …), with file inputs reported as "file-input".
	Role string
	// Name is the accessible name, Value the current value (text fields,
	// selects, sliders), URL a link's target.
	Name, Value, URL string
	// Level is a heading's level.
	Level int
	Flags Flag

	// Key identifies the DOM node; zero for nodes without one.
	Key NodeKey
	// SessionID is the CDP session the node's document was captured on.
	SessionID string

	// Rect is the node's box in top-level viewport coordinates; HasRect is
	// false when the layout data had no box for it.
	Rect    Rect
	HasRect bool
	// Visible is false for nodes a person cannot see (zero size, clipped,
	// transparent, off-canvas). Invisible nodes get no ref, except hidden
	// file inputs, which are kept and flagged.
	Visible bool
	VP      Viewport

	// StandIn is the element drawn in place of a hidden form control (its
	// label, or a box that takes its clicks), where the control is listed
	// and what a pointer must reach; zero for every other node.
	StandIn NodeKey

	// Interactive marks nodes that get a ref. Clickable marks those that get
	// it only because they listen for clicks.
	Interactive bool
	Clickable   bool
	// TextNamed marks a clickable node the page gives no name: Name is its
	// Text, whole, so that it is masked before it is shortened to be printed.
	TextNamed bool
	// Password marks a password field; its value is never printed.
	Password bool
	// ValueLen is the length of a password field's value (0 when empty);
	// only whether it is empty is ever printed.
	ValueLen int

	// Tag is the DOM element name (upper case), InputType an input's type,
	// and Attrs a few identifying attributes (id, name, data-testid, type),
	// a table cell's spans and hidden.
	Tag       string
	InputType string
	Attrs     map[string]string

	// Frame describes the frame an Iframe node holds.
	Frame *FrameInfo

	Parent   *Node
	Children []*Node
}

// FrameInfo describes a child frame.
type FrameInfo struct {
	FrameID   string
	LoaderID  string
	URL       string
	SessionID string
	// Err says why the frame's content is missing ("timeout", "not
	// captured", …); empty when it was captured.
	Err string
	// CrossSite is true for a frame captured on its own session.
	CrossSite bool
}

// Has reports whether all bits of f are set.
func (n *Node) Has(f Flag) bool { return n.Flags&f == f }

// Doc describes one captured document.
type Doc struct {
	FrameID   string
	LoaderID  string
	ParentID  string
	URL       string
	SessionID string
	// Backends holds the backend ids of every DOM node in the document, to
	// tell a removed node from one that is merely not printed.
	Backends map[int64]bool
}

// Tree is a built page model.
type Tree struct {
	Root *Node
	// URL and Title are the top-level document's.
	URL, Title string
	// Viewport size and scroll position of the top-level document, and the
	// size of its content.
	ViewW, ViewH       float64
	ScrollX, ScrollY   float64
	ContentW, ContentH float64
	// MainLoader is the loader of the top-level document.
	MainLoader string
	// Docs lists every captured document.
	Docs []Doc
}

// Find returns the first node (depth first) for which match is true.
func (t *Tree) Find(match func(*Node) bool) *Node {
	var walk func(n *Node) *Node
	walk = func(n *Node) *Node {
		if n == nil {
			return nil
		}
		if match(n) {
			return n
		}
		for _, c := range n.Children {
			if f := walk(c); f != nil {
				return f
			}
		}
		return nil
	}
	return walk(t.Root)
}

// Walk calls fn for every node, depth first, parents before children.
func (t *Tree) Walk(fn func(*Node)) {
	var walk func(n *Node)
	walk = func(n *Node) {
		if n == nil {
			return
		}
		fn(n)
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(t.Root)
}

// Doc returns the captured document with key k.
func (t *Tree) Doc(k DocKey) *Doc {
	for i := range t.Docs {
		if t.Docs[i].FrameID == k.FrameID && t.Docs[i].LoaderID == k.LoaderID {
			return &t.Docs[i]
		}
	}
	return nil
}

// FrameDoc returns the captured document currently in frame id.
func (t *Tree) FrameDoc(frameID string) *Doc {
	for i := range t.Docs {
		if t.Docs[i].FrameID == frameID {
			return &t.Docs[i]
		}
	}
	return nil
}

// interactiveRoles get a ref whenever they are visible.
var interactiveRoles = map[string]bool{
	"button": true, "link": true, "textbox": true, "searchbox": true, "combobox": true,
	"listbox": true, "option": true, "checkbox": true, "radio": true, "switch": true,
	"slider": true, "spinbutton": true, "tab": true, "menuitem": true, "menuitemcheckbox": true,
	"menuitemradio": true, "treeitem": true, "DisclosureTriangle": true, "ColorWell": true,
	"Date": true, "DateTime": true, "InputTime": true, "file-input": true, "MenuListOption": true,
}

// textRoles are the roles of elements that take text.
var textRoles = map[string]bool{"textbox": true, "searchbox": true, "combobox": true, "spinbutton": true}

// untypedInputs are the types of <input> nobody types in: readonly and placeholder mean nothing there.
var untypedInputs = map[string]bool{
	"checkbox": true, "radio": true, "range": true, "color": true, "file": true, "hidden": true,
	"button": true, "submit": true, "reset": true, "image": true,
}

// PlaceholderAttrs are the attributes that hold a field's placeholder, the first with text counts.
var PlaceholderAttrs = []string{"placeholder", "aria-placeholder"}

// genericRoles are roles that say nothing on their own.
var genericRoles = map[string]bool{
	"generic": true, "none": true, "presentation": true, "GenericContainer": true, "group": true,
	"Section": true, "paragraph": true, "Div": true, "img": true, "image": true, "listitem": true,
	"StaticText": true, "Abbr": true, "emphasis": true, "strong": true,
}

// structureRoles are roles that a click listener does not replace: the element
// keeps its role and what it holds, and gets a ref beside them. Any other
// element that listens for clicks is printed as "clickable", with its text.
// Landmarks and live regions are kept too (see Structural).
var structureRoles = map[string]bool{
	"heading": true, "row": true, "cell": true, "gridcell": true, "columnheader": true, "rowheader": true,
	"table": true, "grid": true, "treegrid": true, "rowgroup": true, "LayoutTable": true, "list": true,
	"article": true, "tabpanel": true, "menu": true, "menubar": true, "toolbar": true, "tablist": true, "tree": true,
}

// unclickableRoles never get a ref for a click listener: a document, a frame
// (a click in it goes to the page it shows), a label (its control is listed),
// and parts of text.
var unclickableRoles = map[string]bool{
	"RootWebArea": true, "WebArea": true, "Iframe": true, "LabelText": true, "LineBreak": true, "ListMarker": true,
}

// Structural reports an element that has a ref only for its click listener
// and is printed with its own role and content. A click on a text inside it
// belongs on that text: the listener may serve the whole of a table.
func Structural(n *Node) bool {
	return n.Clickable && (structureRoles[n.Role] || landmarkRoles[n.Role] || liveRoles[n.Role])
}

// leafRoles are interactive roles whose descendants are never printed: their
// name already says what they contain.
var leafRoles = map[string]bool{
	"button": true, "link": true, "textbox": true, "searchbox": true, "combobox": true,
	"checkbox": true, "radio": true, "switch": true, "slider": true, "spinbutton": true,
	"option": true, "MenuListOption": true, "menuitem": true, "menuitemcheckbox": true, "menuitemradio": true,
	"tab": true, "file-input": true, "clickable": true, "Date": true, "DateTime": true, "InputTime": true,
	"ColorWell": true,
}

// landmarkRoles print as containers when they hold refs.
var landmarkRoles = map[string]bool{
	"main": true, "navigation": true, "banner": true, "contentinfo": true, "complementary": true,
	"region": true, "search": true, "form": true,
}

// liveRoles are always printed with their text: agents must see messages
// such as "Invalid password".
var liveRoles = map[string]bool{
	"alert": true, "status": true, "log": true, "dialog": true, "alertdialog": true,
}

// displayRole returns the role as printed.
func displayRole(n *Node) string {
	switch {
	case n.Clickable && !Structural(n):
		return "clickable"
	case n.Clickable && n.Role == "LayoutTable":
		return "table"
	case n.Role == "MenuListOption":
		return "option"
	case n.Role == "Iframe":
		return "iframe"
	case n.Role == "DisclosureTriangle":
		return "disclosure"
	case n.Role == "ColorWell":
		return "colorpicker"
	case n.Role == "Date" || n.Role == "DateTime" || n.Role == "InputTime":
		return "datefield"
	case n.Role == "image":
		return "img"
	case n.Has(FlagEditable) && !interactiveRoles[n.Role]:
		return "textbox"
	}
	return n.Role
}

// cleanText collapses whitespace, drops zero-width characters and clips to
// max runes (with an ellipsis).
func cleanText(s string, max int) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff', '\u00ad':
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v' || r == '\u00a0' {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	out := b.String()
	if max > 0 {
		if r := []rune(out); len(r) > max {
			out = string(r[:max-1]) + "…"
		}
	}
	return out
}

// nameText cleans an accessible name. Chrome repeats some names of its
// own controls ("Day Day" for a date field part); an exact repetition is
// printed once.
func nameText(s string, max int) string {
	c := cleanText(s, 0)
	if w := strings.Fields(c); len(w)%2 == 0 && len(w) > 0 {
		half := len(w) / 2
		if strings.Join(w[:half], " ") == strings.Join(w[half:], " ") {
			c = strings.Join(w[:half], " ")
		}
	}
	return cleanText(c, max)
}

// DisplayRole returns the role a node is printed with ("clickable" for
// click-listening elements with no role to keep, "option", "iframe", …).
func DisplayRole(n *Node) string { return displayRole(n) }

// CleanName normalizes a name the way snapshot lines print it.
func CleanName(s string) string { return nameText(s, maxName) }

// MaskedValue is printed for a password or secret field that has a value,
// whatever its length.
const MaskedValue = "••••••"
