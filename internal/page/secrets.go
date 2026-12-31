package page

import (
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// minScrub is the shortest secret scrubbed from text by value. Shorter ones
// would erase ordinary characters everywhere; fields they were typed into
// are still masked by node.
const minScrub = 3

// rememberSecret keeps a typed secret for the page's lifetime (in memory
// only) so that it is scrubbed from everything returned to the agent,
// whichever node shows it later. kind is the Segment.Kind it was typed with.
func (p *Page) rememberSecret(value, name, kind string) {
	if value == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if kind == SecretCode {
		p.secretCodes[value] = true
	}
	if old, ok := p.secretVals[value]; ok {
		if old == "" && name != "" {
			p.secretVals[value] = name
		}
		return
	}
	p.secretVals[value] = name
	p.secretOrder = append(p.secretOrder, value)
	// Longest first, so a secret that contains another is replaced whole.
	sort.SliceStable(p.secretOrder, func(i, j int) bool { return len(p.secretOrder[i]) > len(p.secretOrder[j]) })
}

// scrub replaces every known secret in s. Only whole values are replaced: nothing here looks
// for part of one, so no output depends on how a text begins or ends.
func (p *Page) scrub(s string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.scrubLocked(nil, s)
}

// scrubLocked replaces the whole secrets typed in this page in text read from the documents
// at from (none: the page the tab shows). A value is replaced only where its secret may be
// shown as a label (ownLocked).
func (p *Page) scrubLocked(from []string, s string) string {
	if s == "" {
		return s
	}
	for _, v := range p.secretOrder {
		if len(v) < minScrub || !strings.Contains(s, v) || !p.ownLocked(from, v) {
			continue
		}
		label := "[secret]"
		if n := p.secretVals[v]; n != "" {
			label = "[secret:" + n + "]"
		}
		s = strings.ReplaceAll(s, v, label)
	}
	return s
}

// ownLocked reports whether the typed value v is replaced by its label in text read from the
// documents at from: always for a one-time code and for a value typed under no name, and
// otherwise where Options.OwnFrom says so.
func (p *Page) ownLocked(from []string, v string) bool {
	name := p.secretVals[v]
	if p.o.OwnFrom == nil || name == "" || p.secretCodes[v] {
		return true
	}
	return p.o.OwnFrom(from, name)
}

// showLocked is everything the page hides in a text read from the documents at from (none:
// the page the tab shows). The output masker reads the text first, as the page has it: it
// judges a value by the place it was found in, which it could not do for one already
// replaced. Then the values typed in this page are replaced where they may be (scrubLocked).
func (p *Page) showLocked(from []string, s string) string {
	if s == "" {
		return s
	}
	return p.scrubLocked(from, p.maskFromLocked(from, s))
}

func containsAny(s string, vals []string) bool {
	for _, v := range vals {
		if s != "" && strings.Contains(s, v) {
			return true
		}
	}
	return false
}

// holdsLocked reports whether s contains a secret typed in this page that is replaced by its
// label in text read from the documents at from (ownLocked).
func (p *Page) holdsLocked(from []string, s string) bool {
	if s == "" {
		return false
	}
	for _, v := range p.secretOrder {
		if strings.Contains(s, v) && p.ownLocked(from, v) {
			return true
		}
	}
	return false
}

// hasSecret reports whether s contains a known secret.
func (p *Page) hasSecret(s string) bool {
	if s == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return containsAny(s, p.secretOrder)
}

// secretField reports whether a secret was typed into the field.
func (p *Page) secretField(k snapshot.NodeKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.secrets[k]
}

// scrubTree removes known secrets from a captured tree: a node whose value
// holds one is masked like a password, and every other text (names, link
// targets, attributes, the title) has them replaced. The output masker runs
// on every text here, while it is still whole: the renderer shortens long
// names, values and titles afterwards, and a value cut in two there could no
// longer be recognised.
//
// locked says the tab is under the secret rules (fieldlock.go): then every field (an input, a
// text area, an editable element) holding text the tool did not leave there is shown like a
// password too, since the page may have put the secret in it, as it was or re-rendered, copied,
// reformatted, restored or shown again. A field that is hidden is hidden whole (hideField): the
// text nodes inside it are emptied, so that nothing that reads the tree (a text wait, text=, a
// row's or a label's text) finds what the line does not show, and its text is taken out of the
// names the browser computed from it (hiddenNames).
func (p *Page) scrubTree(t *snapshot.Tree, locked bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mask := p.o.Mask
	if mask == nil && !locked && len(p.secrets) == 0 && len(p.secretOrder) == 0 {
		return
	}
	// Every text is masked with the address of the document it was read from, as the capture
	// read it (docPlaces): a frame of another site is that site's to write.
	at := docPlaces(t)
	clean := p.showLocked
	// A value typed in this page hides the field or the element that holds it where the value
	// would be replaced by its label; elsewhere what holds it is left to the masker, like any
	// other text of that place.
	contains := p.holdsLocked
	// Fields first, on the text as the page has it: which are hidden, and what they held.
	var hidden []hiddenField
	inside := map[*snapshot.Node]bool{} // nodes inside a field already looked at
	t.Walk(func(n *snapshot.Node) {
		if inside[n] {
			return
		}
		text, rich, field := fieldText(n)
		if !field {
			// An element that is not a field but has a value (a select, a slider), or that a
			// secret was typed through (the wrapper of a field): its value is not printed.
			if !n.Password && (p.secrets[n.Key] || contains(at(n), n.Value)) {
				n.Password = true
				n.ValueLen = len(n.Value)
				if n.ValueLen == 0 && p.secrets[n.Key] {
					n.ValueLen = 1
				}
				n.Value = ""
			}
			return
		}
		hide := n.Password || p.secrets[n.Key] || contains(at(n), text)
		if !hide && locked && strings.TrimSpace(text) != "" {
			known, ok := p.sd.clean[n.Key]
			hide = !ok || !sameText(known, text, rich)
		}
		if !hide {
			return
		}
		if !n.Password {
			n.Password = true
			n.ValueLen = max(len(text), 1) // only whether it is empty is ever printed
		}
		n.Value = ""
		for _, c := range n.Children {
			markInside(c, inside)
		}
		hideField(n)
		hidden = append(hidden, hiddenField{n: n, text: text})
	})
	hiddenNames(t, hidden)
	top := at(t.Root)
	t.Title, t.URL = clean(top, t.Title), clean(top, t.URL)
	t.Walk(func(n *snapshot.Node) {
		from := at(n)
		n.Name, n.Value, n.URL = clean(from, n.Name), clean(from, n.Value), clean(from, n.URL)
		for k, v := range n.Attrs {
			n.Attrs[k] = clean(from, v)
		}
		if n.Frame != nil {
			// The address a frame shows is the frame's own as much as its owner's.
			if ownAddress(n.Frame.URL) {
				from = append(slices.Clone(from), n.Frame.URL)
			}
			n.Frame.URL = clean(from, n.Frame.URL)
		}
	})
	// A clickable element with no name of its own is named by its text: where a value in pieces
	// is hidden in that text, the name is made again from what the text shows now.
	texts := map[*snapshot.Node]string{}
	t.Walk(func(n *snapshot.Node) {
		if n.TextNamed {
			texts[n] = n.Text()
		}
	})
	hideSplitTextFrom(t, at, clean)
	for n, was := range texts {
		if text := n.Text(); text != was {
			n.Name = clean(at(n), text)
		}
	}
}

// maskFromLocked is the output masker for text read from the documents at from (see
// Options.MaskFrom); with no address it is Options.Mask.
func (p *Page) maskFromLocked(from []string, s string) string {
	if len(from) > 0 && p.o.MaskFrom != nil {
		return p.o.MaskFrom(from, s)
	}
	if p.o.Mask != nil {
		return p.o.Mask(s)
	}
	return s
}

// unknownFrom is the address of a document that is not the tab's own page and whose place
// cannot be told.
const unknownFrom = "unknown:"

// aboveFrom marks, among the addresses a text is masked with, one the text was not read from:
// that of a document which holds the frame it was read in, at any depth. Such a document can
// send the frame anywhere, so what the frame shows may be its words (see Options.MaskFrom).
const aboveFrom = "above:"

// MaskFrom is Mask for text read from the documents at from (see Options.MaskFrom): origins
// or addresses, as ReadRawFrom tells them. A first one that is empty, or names no site, stands
// for the page the tab shows.
func (p *Page) MaskFrom(from []string, s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	var at []string
	for i, f := range from {
		rest, above := strings.CutPrefix(f, aboveFrom)
		switch {
		case above && !ownAddress(rest):
			f = aboveFrom + unknownFrom
		case above, ownAddress(f), f == unknownFrom:
		case i == 0 && len(from) > 1:
			f = "" // the page the tab shows, with documents above it
		default:
			continue
		}
		if !slices.Contains(at, f) {
			at = append(at, f)
		}
	}
	if len(at) == 1 && at[0] == "" {
		at = nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.showLocked(at, s)
}

// maskAt is Mask for the address and the title of a page, read together: at is that address.
// They are judged by it, not by the page the tab shows when they are masked, which may be the
// next one already. An address that names no site stands for the page the tab shows.
func (p *Page) maskAt(at, s string) string {
	if ownAddress(at) {
		return p.MaskFrom([]string{at}, s)
	}
	return p.Mask(s)
}

// maskStarted is Mask for text written by a page of the tab while an action ran, when which
// page is not told (the address a window was opened with): started is the address the tab
// showed when the action began. The text is judged by that page and by the one the tab shows
// now, so that neither a page that wrote it and left, nor one that arrived after it was
// written, decides alone.
func (p *Page) maskStarted(started, s string) string {
	if ownAddress(started) {
		return p.MaskFrom([]string{"", started}, s)
	}
	return p.Mask(s)
}

// maskUnknown is Mask for text read from a document that is not the tab's own page and whose
// place cannot be told.
func (p *Page) maskUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.showLocked([]string{unknownFrom}, s)
}

// ownAddress reports whether an address names the site its document comes from: an http(s)
// address with a host. An empty or inline document (about:blank, about:srcdoc, data:) is
// written by the documents around it.
func ownAddress(u string) bool {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil || pu.Host == "" {
		return false
	}
	switch strings.ToLower(pu.Scheme) {
	case "http", "https":
		return true
	}
	return false
}

// docPlaces returns, for the nodes of a captured tree, the addresses their text is judged by:
// that of the node's own document, as the capture read it together with the text, and then,
// marked as above it (aboveFrom), those of the documents that hold its frame, up to the page.
// A document with no address of its own counts with the document of the frame it is in. For
// a document of the tab's own page that leaves none, the answer is no address (the page the
// tab shows); for one inside a frame of another site, the address as it is, which names no
// site.
func docPlaces(t *snapshot.Tree) func(*snapshot.Node) []string {
	byKey := make(map[snapshot.DocKey]*snapshot.Doc, len(t.Docs))
	byFrame := make(map[string]*snapshot.Doc, len(t.Docs))
	root := ""
	for i := range t.Docs {
		d := &t.Docs[i]
		byKey[snapshot.DocKey{FrameID: d.FrameID, LoaderID: d.LoaderID}] = d
		byFrame[d.FrameID] = d
		if i == 0 {
			root = d.SessionID
		}
	}
	memo := map[*snapshot.Doc][]string{}
	of := func(d *snapshot.Doc) []string {
		if v, ok := memo[d]; ok {
			return v
		}
		var out []string
		x := d
		whole := false // the chain was followed up to the page
		for range 64 {
			if x == nil {
				break
			}
			if ownAddress(x.URL) {
				if len(out) == 0 {
					out = []string{x.URL}
				} else if v := aboveFrom + x.URL; !slices.Contains(out, v) {
					out = append(out, v)
				}
			}
			if x.ParentID == "" {
				// A page with no address of its own, above a document that has one: who
				// wrote that page is not told here.
				whole = ownAddress(x.URL) || len(out) == 0 || x == d
				break
			}
			x = byFrame[x.ParentID]
		}
		switch {
		case len(out) == 0 && d.SessionID != root:
			out = []string{unknownFrom}
		case len(out) > 0 && !whole:
			out = append(out, aboveFrom+unknownFrom)
		}
		memo[d] = out
		return out
	}
	return func(n *snapshot.Node) []string {
		for x := n; x != nil; x = x.Parent {
			if d := byKey[x.Key.Doc()]; d != nil {
				return of(d)
			}
		}
		return nil
	}
}

// hiddenField is a field scrubTree hid, with the text it held.
type hiddenField struct {
	n    *snapshot.Node
	text string
}

// textField reports a node that holds text a person types: a text input, a text area, or an
// element with a text field's role.
func textField(n *snapshot.Node) bool {
	switch n.Tag {
	case "TEXTAREA":
		return true
	case "INPUT":
		switch strings.ToLower(n.InputType) {
		case "checkbox", "radio", "button", "submit", "reset", "file", "image", "range", "color", "hidden":
			return false
		}
		return true
	case "SELECT":
		return false
	}
	switch n.Role {
	case "textbox", "searchbox", "combobox", "spinbutton":
		return true
	}
	return false
}

// fieldText returns the text a field holds: its value, or, for an editable element that has
// none, the text nodes inside it. rich says the node is not an input or a text area, so its text
// is compared with white space left out (line breaks are elements there). field is false for a
// node that is not a field: neither a text field (textField) nor the outermost editable element
// of an editable region.
func fieldText(n *snapshot.Node) (text string, rich, field bool) {
	editableRoot := n.Has(snapshot.FlagEditable) && (n.Parent == nil || !n.Parent.Has(snapshot.FlagEditable))
	if !textField(n) && !editableRoot {
		return "", false, false
	}
	rich = n.Tag != "INPUT" && n.Tag != "TEXTAREA"
	if n.Value != "" || !rich {
		return n.Value, rich, true
	}
	if !n.Has(snapshot.FlagEditable) && n.Role != "textbox" && n.Role != "searchbox" {
		// A widget with a combo box's or a spin button's role that takes no text and reports
		// no value: what it shows is page text (the option chosen from a list).
		return "", rich, true
	}
	var b strings.Builder
	var walk func(x *snapshot.Node)
	walk = func(x *snapshot.Node) {
		if x.Role == "StaticText" {
			b.WriteString(x.Name)
			b.WriteByte(' ')
			return
		}
		for _, c := range x.Children {
			walk(c)
		}
	}
	for _, c := range n.Children {
		walk(c)
	}
	return strings.TrimSpace(b.String()), rich, true
}

func markInside(n *snapshot.Node, set map[*snapshot.Node]bool) {
	set[n] = true
	for _, c := range n.Children {
		markInside(c, set)
	}
}

// sameText reports whether a field's text is the text the tool left in it. In an editable
// element white space is left out: line breaks are elements there, and the two texts are read
// in different ways.
func sameText(known, text string, rich bool) bool {
	if !rich {
		return known == text
	}
	strip := func(s string) string { return strings.Join(strings.Fields(s), "") }
	return strip(known) == strip(text)
}

// hideField empties everything inside a hidden field: the text nodes that repeat its value, and
// the names and values of the elements an editable element holds.
func hideField(n *snapshot.Node) {
	for _, c := range n.Children {
		c.Name, c.Value, c.URL = "", "", ""
		hideField(c)
	}
}

// Shortest texts of a hidden field (in characters) that are taken out of names: anywhere in the
// names of the field and of the elements around it, and, for a longer text, in the name of any
// element. A shorter text is taken out of the names around it where it stands as a word.
const (
	hiddenNear = 4
	hiddenAny  = 8
)

// hiddenNames takes the text of hidden fields out of the names the browser computed from them.
// The accessible name of an element can include what a field inside it holds (a label around a
// field, a table cell or a row, an element named by aria-labelledby), and so can a title, an
// aria-label or a placeholder a page copies the value into. The names are still as the page has
// them here, so the field's text is looked for as it is, and with its white space folded as a
// name has it.
// Text nodes are left alone: page text is masked by the masker's own rules.
func hiddenNames(t *snapshot.Tree, hidden []hiddenField) {
	var any []string
	for _, h := range hidden {
		forms := []string{strings.TrimSpace(h.text)}
		if f := strings.Join(strings.Fields(h.text), " "); f != forms[0] {
			forms = append(forms, f)
		}
		for _, x := range forms {
			n := utf8.RuneCountInString(x)
			if n == 0 {
				continue
			}
			cut := func(s string) string {
				if n >= hiddenNear {
					return strings.ReplaceAll(s, x, snapshot.MaskedValue)
				}
				return replaceWord(s, x, snapshot.MaskedValue)
			}
			h.n.Name = cut(h.n.Name)
			for k, v := range h.n.Attrs {
				h.n.Attrs[k] = cut(v)
			}
			for a := h.n.Parent; a != nil; a = a.Parent {
				a.Name, a.Value = cut(a.Name), cut(a.Value)
			}
			if n >= hiddenAny {
				any = append(any, x)
			}
		}
	}
	if len(any) == 0 {
		return
	}
	sort.SliceStable(any, func(i, j int) bool { return len(any[i]) > len(any[j]) })
	t.Walk(func(n *snapshot.Node) {
		if n.Role == "StaticText" {
			return
		}
		for _, x := range any {
			n.Name = strings.ReplaceAll(n.Name, x, snapshot.MaskedValue)
			for _, k := range snapshot.PlaceholderAttrs {
				if v := n.Attrs[k]; strings.Contains(v, x) {
					n.Attrs[k] = strings.ReplaceAll(v, x, snapshot.MaskedValue)
				}
			}
		}
	})
}

// replaceWord replaces x in s where it stands alone: not next to a letter or a digit.
func replaceWord(s, x, with string) string {
	if x == "" || !strings.Contains(s, x) {
		return s
	}
	wordRune := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	var b strings.Builder
	for i := 0; i < len(s); {
		j := strings.Index(s[i:], x)
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		end := j + len(x)
		before, _ := utf8.DecodeLastRuneInString(s[:j])
		after, _ := utf8.DecodeRuneInString(s[end:])
		if (j == 0 || !wordRune(before)) && (end == len(s) || !wordRune(after)) {
			b.WriteString(s[i:j])
			b.WriteString(with)
		} else {
			b.WriteString(s[i:end])
		}
		i = end
	}
	return b.String()
}

// splitPiece is the longest text node (in runes) hideSplitText joins with its neighbours with
// white space left out.
const splitPiece = 4

// hideSplitText hides a value a page shows split across text nodes: a one-time code drawn one
// digit per slot (the usual code-input widget lays a transparent input over a row of boxes), a
// card or key number previewed in groups, a long token with <wbr> or a span between its parts
// so that the browser may break the line. No text node holds the value, so masking them one by
// one shows it. Consecutive text nodes, in document order, are joined and masked whole, as read
// and screenshots do with the text of an element: when the join hides more than its pieces do,
// the nodes show the masked join (see spreadMasked). Runs of nodes of a few characters each are
// also joined with their white space left out (a code shown as "1 2 3 4"). This is the masker's
// ordinary rule applied to the joined text (whole values only), so it tells nothing the masker
// does not tell about any other text.
//
// Every comparison of an agent's text with page text (text=, a role's name, wait for text) is
// made against a tree this has run on, so it sees what a snapshot shows (shownTextContains).
func hideSplitText(t *snapshot.Tree, clean func(string) string) {
	hideSplitTextFrom(t, func(*snapshot.Node) []string { return nil }, func(_ []string, s string) string { return clean(s) })
}

// hideSplitTextFrom is hideSplitText with a masker that is told where a text was read from:
// at gives the addresses for a node (docPlaces), and a run is masked with those of all its
// nodes.
func hideSplitTextFrom(t *snapshot.Tree, at func(*snapshot.Node) []string, clean func(from []string, s string) string) {
	joinRuns(t, at, clean, splitPiece, true)
	joinRuns(t, at, clean, 0, false)
}

// runPlaces returns the addresses of the documents a run's nodes are in. A node with none
// stands for the page the tab shows, which is told as an empty address when the run has
// others.
func runPlaces(run []*snapshot.Node, at func(*snapshot.Node) []string) []string {
	var out []string
	page := false
	for _, n := range run {
		from := at(n)
		if len(from) == 0 {
			page = true
			continue
		}
		for _, f := range from {
			if !slices.Contains(out, f) {
				out = append(out, f)
			}
		}
	}
	if page && len(out) > 0 {
		out = append(out, "")
	}
	return out
}

// Bounds of one joined run: its nodes, its bytes, and the nodes the next run starts with again,
// so that a value across the cut is still seen whole.
const (
	runNodes   = 256
	runBytes   = 1 << 20
	runOverlap = 32
)

// joinRuns walks the tree's text nodes and hides each run of consecutive ones (see hideRun). A
// node that is empty, already shows a label or, with piece > 0, is longer than piece runes ends
// the run.
func joinRuns(t *snapshot.Tree, at func(*snapshot.Node) []string, clean func(from []string, s string) string, piece int, bare bool) {
	var run []*snapshot.Node
	size := 0
	flush := func(keep int) {
		if len(run) >= 2 {
			from := runPlaces(run, at)
			hideRun(run, func(s string) string { return clean(from, s) }, bare)
		}
		if keep > 0 && len(run) > keep {
			run = append(run[:0], run[len(run)-keep:]...)
			size = 0
			for _, n := range run {
				size += len(n.Name)
			}
			return
		}
		run, size = run[:0], 0
	}
	t.Walk(func(n *snapshot.Node) {
		if n.Role != "StaticText" {
			return
		}
		s := strings.TrimSpace(n.Name)
		if s == "" || (piece > 0 && utf8.RuneCountInString(s) > piece) || strings.Contains(s, "[secret") {
			flush(0)
			return
		}
		if piece > 0 {
			if len(run) < runNodes {
				run = append(run, n)
			}
			return
		}
		if len(run) >= runNodes || size+len(n.Name) > runBytes {
			flush(runOverlap)
			if size+len(n.Name) > runBytes {
				flush(0)
			}
		}
		run = append(run, n)
		size += len(n.Name)
	})
	flush(0)
}

// hideRun masks one run of text nodes whole when that hides more than masking each did: the
// nodes as they are and, with bare, with their white space left out.
func hideRun(run []*snapshot.Node, clean func(string) string, bare bool) {
	raw := make([]string, len(run))
	stripped := make([]string, len(run))
	labels := 0
	for i, n := range run {
		raw[i] = n.Name
		stripped[i] = strings.Join(strings.Fields(n.Name), "")
		labels += strings.Count(clean(n.Name), "[secret")
	}
	forms := [][]string{raw}
	if bare {
		forms = append(forms, stripped)
	}
	for _, pieces := range forms {
		joined := strings.Join(pieces, "")
		m := clean(joined)
		if m == joined || strings.Count(m, "[secret") <= labels {
			continue
		}
		spreadMasked(run, pieces, joined, m)
		return
	}
}

// spreadMasked shows m, the masked form of joined (the run's pieces put together), over the run's
// nodes. Nodes wholly before or after the part masking changed keep their text; the first node
// that part touches shows it, masked, and the other nodes it touches show nothing. Read in order,
// the nodes show exactly m: what the masker shows of the joined text, and no more, but a value
// found in a long run no longer hides the run's other nodes.
func spreadMasked(run []*snapshot.Node, pieces []string, joined, m string) {
	pre := 0
	for pre < len(joined) && pre < len(m) && joined[pre] == m[pre] {
		pre++
	}
	for pre > 0 && pre < len(joined) && !utf8.RuneStart(joined[pre]) {
		pre--
	}
	suf := 0
	for suf < len(joined)-pre && suf < len(m)-pre && joined[len(joined)-1-suf] == m[len(m)-1-suf] {
		suf++
	}
	end := len(joined) - suf
	for end < len(joined) && !utf8.RuneStart(joined[end]) {
		end++
	}
	suf = len(joined) - end
	mid := m[pre : len(m)-suf]
	starts := make([]int, len(pieces)+1)
	for i, pc := range pieces {
		starts[i+1] = starts[i] + len(pc)
	}
	first, last := -1, -1
	for i := range pieces {
		s, e := starts[i], starts[i+1]
		if first < 0 && (e > pre || i == len(pieces)-1) {
			first = i
		}
		if s < end || i == first {
			last = i
		}
	}
	for i := first; i <= last; i++ {
		run[i].Name = ""
	}
	run[first].Name = joined[starts[first]:pre] + mid + joined[end:starts[last+1]]
}

// shownTextContains reports whether the text of a scrubbed tree (see scrubTree), as a snapshot
// shows it, contains want (folded, see foldText). The text nodes are read in document order,
// with and without a space between them, as text runs across elements either way; every piece
// is the masked one the snapshot prints, so no way of putting them together shows more than the
// snapshot does.
func shownTextContains(t *snapshot.Tree, want string) bool {
	var spaced, tight strings.Builder
	t.Walk(func(n *snapshot.Node) {
		if n.Role != "StaticText" || n.Name == "" {
			return
		}
		spaced.WriteString(n.Name)
		spaced.WriteByte(' ')
		tight.WriteString(n.Name)
	})
	return strings.Contains(foldText(spaced.String()), want) || strings.Contains(foldText(tight.String()), want)
}

// cleanResult applies the secret scrub and Options.Mask to every string in
// a result, including Data and notice data (map keys too).
func (p *Page) cleanResult(r *action.Result) {
	// The output masker, then the values typed in this page (masking twice changes nothing).
	f := func(s string) string {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.showLocked(nil, s)
	}
	// The address and the title are the page's own: they are masked with the address itself.
	if ownAddress(r.URL) && p.o.MaskFrom != nil {
		at := []string{r.URL}
		r.URL, r.Title = p.MaskFrom(at, r.URL), p.MaskFrom(at, r.Title)
	}
	r.URL, r.Title = f(r.URL), f(r.Title)
	for i := range r.Notices {
		r.Notices[i].Text = f(r.Notices[i].Text)
		if r.Notices[i].Data != nil {
			r.Notices[i].Data = cleanAny(r.Notices[i].Data, f).(map[string]any)
		}
	}
	if r.Snapshot != nil {
		o := *r.Snapshot
		o.Text = f(o.Text)
		r.Snapshot = &o
	}
	if r.Error != nil {
		e := *r.Error
		e.Message, e.Hint = f(e.Message), f(e.Hint)
		r.Error = &e
	}
	if r.Data != nil {
		r.Data = cleanAny(r.Data, f).(map[string]any)
	}
}

// cleanAny returns v with f applied to every string it holds: values,
// slice elements and map keys, at any depth. Other values are kept.
func cleanAny(v any, f func(string) string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return f(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[f(k)] = cleanAny(e, f)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cleanAny(e, f)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = f(e)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, e := range x {
			out[i] = cleanAny(e, f).(map[string]any)
		}
		return out
	}
	return cleanReflect(reflect.ValueOf(v), f)
}

// cleanReflect handles the remaining kinds: other maps, slices, arrays,
// pointers and structs are rebuilt as JSON-like values with strings
// cleaned; scalars are returned as they are.
func cleanReflect(rv reflect.Value, f func(string) string) any {
	switch rv.Kind() {
	case reflect.String:
		return f(rv.String())
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		it := rv.MapRange()
		for it.Next() {
			k := it.Key()
			ks := ""
			if k.Kind() == reflect.String {
				ks = k.String()
			} else {
				ks = reflectString(k)
			}
			out[f(ks)] = cleanAny(it.Value().Interface(), f)
		}
		return out
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
			return f(string(rv.Bytes()))
		}
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = cleanAny(rv.Index(i).Interface(), f)
		}
		return out
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return cleanAny(rv.Elem().Interface(), f)
	case reflect.Struct:
		out := map[string]any{}
		t := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			out[f(t.Field(i).Name)] = cleanAny(rv.Field(i).Interface(), f)
		}
		return out
	}
	if !rv.IsValid() {
		return nil
	}
	return rv.Interface()
}

func reflectString(v reflect.Value) string {
	if s, ok := v.Interface().(interface{ String() string }); ok {
		return s.String()
	}
	return reflect.ValueOf(v.Interface()).String()
}
