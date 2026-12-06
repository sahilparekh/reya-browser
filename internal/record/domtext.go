package record

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
)

// A page can show a value split across elements (a key or card number previewed in groups, a
// value typed into separate boxes, a word wrapped in markup): no string of the recording holds
// it whole, so masking strings one by one would store every piece that neither starts nor ends
// it in the clear. domMirror keeps, per recorded tab, the tree of the document as the recording
// has it (node ids, parents, child order and the text of text nodes) and checks the joined text
// of every element, children in document order, as the screenshots do: an element whose joined
// text masks differently from its children masked one by one shows a value no child holds alone.
// Such an element's text is hidden whole in what is stored: its first text node shows the masked
// joined text, its other text nodes nothing. The joined text is checked twice, as it is and with
// white space left out (a value shown in groups separated by spaces).
//
// The check runs on full snapshots and on every mutation: an added node, a changed text or a
// moved or removed node re-checks the joins around it in each of its ancestors, and when the
// state of an element changes, the text nodes under it are set again with text mutations added
// to the batch. Only the joins are compared, in a window of domWin bytes on each side, so a value
// longer than that, split over text nodes, is not caught.
//
// The mirror also takes out what would make a replay fetch from outside: resource hints (link
// rel=preconnect, dns-prefetch, prefetch, preload, modulepreload, prerender) and meta
// http-equiv, which a browser acts on whatever the player's Content-Security-Policy says.

const (
	domWin           = 512
	domMirrorNodes   = 500_000
	domMirrorText    = 16 << 20
	nodeOther        = 0
	nodeLink         = 1
	nodeMeta         = 2
	rrElement        = 2
	rrText           = 3
	rrIncremental    = 3
	rrFullSnapshot   = 2
	rrSourceMutation = 0
)

// hintRels are the link relations a browser acts on by itself (connections and fetches that no
// Content-Security-Policy directive governs, or that it governs by a destination the page picks).
var hintRels = map[string]bool{
	"preconnect": true, "dns-prefetch": true, "prefetch": true, "preload": true, "modulepreload": true,
	"prerender": true, "subresource": true, "next": true, "compression-dictionary": true,
}

// relHint reports whether a rel attribute names a resource hint (tokens are case-insensitive).
func relHint(rel string) bool {
	for _, t := range strings.Fields(strings.ToLower(rel)) {
		if hintRels[t] {
			return true
		}
	}
	return false
}

// attrKey returns the key of attrs equal to name ignoring case, and whether there is one.
func attrKey(attrs map[string]any, name string) (string, bool) {
	if _, ok := attrs[name]; ok {
		return name, true
	}
	for k := range attrs {
		if strings.EqualFold(k, name) {
			return k, true
		}
	}
	return "", false
}

// hintAttrs are the attributes of a resource hint taken out (or removed by a mutation).
var hintAttrs = []string{"rel", "href", "imagesrcset", "imagesizes"}

// neutralize takes the resource hint or http-equiv out of a serialized element's attributes, in
// place. It returns the node's kind and whether it is a hint.
func neutralize(tag string, attrs map[string]any) (kind uint8, hint bool) {
	switch strings.ToLower(tag) {
	case "link":
		kind = nodeLink
		if k, ok := attrKey(attrs, "rel"); ok {
			if rel, _ := attrs[k].(string); relHint(rel) {
				hint = true
				for _, a := range hintAttrs {
					if k, ok := attrKey(attrs, a); ok {
						delete(attrs, k)
					}
				}
			}
		}
	case "meta":
		kind = nodeMeta
		if k, ok := attrKey(attrs, "http-equiv"); ok {
			hint = true
			delete(attrs, k)
			if k, ok := attrKey(attrs, "content"); ok {
				delete(attrs, k)
			}
		}
	}
	return kind, hint
}

// neutralizeChange does the same for an attribute mutation of a node (n nil when unknown): an
// attribute a hint or http-equiv needs is removed instead of set.
func neutralizeChange(n *mnode, attrs map[string]any) {
	if k, ok := attrKey(attrs, "http-equiv"); ok || n != nil && n.kind == nodeMeta && n.hint {
		if ok {
			attrs[k] = nil
		}
		if k, ok := attrKey(attrs, "content"); ok {
			attrs[k] = nil
		}
		if n != nil {
			n.hint = true
		}
		return
	}
	if n != nil && n.kind == nodeMeta {
		return
	}
	hint := n != nil && n.hint
	if k, ok := attrKey(attrs, "rel"); ok {
		if rel, _ := attrs[k].(string); relHint(rel) {
			hint = true
		}
	}
	if !hint {
		return
	}
	if n != nil {
		n.hint = true
	}
	for _, a := range hintAttrs {
		if k, ok := attrKey(attrs, a); ok {
			attrs[k] = nil
		} else {
			attrs[a] = nil
		}
	}
}

// mview is a window on a subtree's text: its first and last domWin bytes (the whole text when it
// is no longer) and its length.
type mview struct {
	head, tail string
	size       int
}

func textView(s string) mview {
	return mview{head: s[:min(len(s), domWin)], tail: s[max(0, len(s)-domWin):], size: len(s)}
}

// advance returns the window of text ending after v, given the window ending before it.
func (v mview) advance(run string) string {
	if v.size > domWin {
		return v.tail
	}
	run += v.head
	return run[max(0, len(run)-domWin):]
}

type mnode struct {
	parent int64 // 0: none (rrweb ids start at 1)
	kids   []int64
	text   string
	isText bool
	kind   uint8
	hint   bool

	valid   bool // raw, str and flag are up to date
	fresh   bool // never checked: check every join
	touched bool // changed since its parent was checked: check the joins around it
	flag    uint8
	raw     mview
	str     mview // white space left out

	// What the recording shows for a text node: its text, or (hidden) shownVal.
	shownHid bool
	shownVal string
}

func (n *mnode) view(strip bool) mview {
	if strip {
		return n.str
	}
	return n.raw
}

// Flags of an element whose joined text shows a value no child shows alone.
const (
	flagJoined   = 1 // as it is
	flagStripped = 2 // with white space left out
)

type domMirror struct {
	nodes map[int64]*mnode
	text  int
	mask  func(string) string // nil: nothing is checked

	// per event
	dirty   []int64 // nodes made invalid (with their ancestors)
	changed []int64
	touched []int64
	moved   []int64
	regions map[int64]*mregion
}

type mregion struct {
	first int64
	text  string
}

func newDOMMirror() *domMirror { return &domMirror{nodes: map[int64]*mnode{}} }

// num reads a JSON number of a decoded event.
func num(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case float64:
		return int64(t), true
	}
	return 0, false
}

// batch runs a batch's events (decoded with UseNumber) through the mirror and rewrites them in
// place. False when they cannot be checked (malformed, or a page too large to mirror); the
// mirror is then to be dropped and the batch withheld.
func (m *domMirror) batch(evs []any) bool {
	for _, e := range evs {
		ev, ok := e.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := num(ev["type"])
		data, _ := ev["data"].(map[string]any)
		if data == nil {
			continue
		}
		m.dirty, m.changed, m.touched, m.moved, m.regions = nil, nil, nil, nil, map[int64]*mregion{}
		switch typ {
		case rrFullSnapshot:
			node, _ := data["node"].(map[string]any)
			if node == nil {
				continue
			}
			m.nodes, m.text = map[int64]*mnode{}, 0
			if _, ok := m.add(node, 0, 0, 0); !ok {
				return false
			}
			m.settle()
			m.rewrite(node)
		case rrIncremental:
			if src, _ := num(data["source"]); src != rrSourceMutation {
				continue
			}
			if !m.mutation(data) {
				return false
			}
		}
		if len(m.nodes) > domMirrorNodes || m.text > domMirrorText {
			return false
		}
	}
	m.dirty, m.changed, m.touched, m.moved, m.regions = nil, nil, nil, nil, nil
	return true
}

func (m *domMirror) mutation(data map[string]any) bool {
	removes, _ := data["removes"].([]any)
	for _, r := range removes {
		if rm, ok := r.(map[string]any); ok {
			if id, ok := num(rm["id"]); ok {
				m.remove(id)
			}
		}
	}
	adds, _ := data["adds"].([]any)
	for _, a := range adds {
		am, ok := a.(map[string]any)
		if !ok {
			continue
		}
		node, _ := am["node"].(map[string]any)
		parent, ok := num(am["parentId"])
		if node == nil || !ok {
			continue
		}
		next, _ := num(am["nextId"])
		prev, _ := num(am["previousId"])
		if _, ok := m.add(node, parent, next, prev); !ok {
			return false
		}
	}
	texts, _ := data["texts"].([]any)
	for _, t := range texts {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		id, _ := num(tm["id"])
		if n := m.nodes[id]; n != nil && n.isText {
			s, _ := tm["value"].(string)
			m.text += len(s) - len(n.text)
			n.text = s
			m.touch(id, n)
		}
	}
	attrs, _ := data["attributes"].([]any)
	for _, a := range attrs {
		am, ok := a.(map[string]any)
		if !ok {
			continue
		}
		id, _ := num(am["id"])
		if as, ok := am["attributes"].(map[string]any); ok {
			neutralizeChange(m.nodes[id], as)
		}
	}
	m.settle()
	// What the batch sets, as the recording is to show it.
	for _, a := range adds {
		if am, ok := a.(map[string]any); ok {
			if node, ok := am["node"].(map[string]any); ok {
				m.rewrite(node)
			}
		}
	}
	set := map[int64]bool{}
	for _, t := range texts {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		id, _ := num(tm["id"])
		if n := m.nodes[id]; n != nil && n.isText {
			hid, val := m.desired(id)
			if hid {
				tm["value"] = val
			}
			n.shownHid, n.shownVal = hid, val
			set[id] = true
		}
	}
	// And the text nodes whose element changed state, or whose hidden element changed.
	roots := map[int64]bool{}
	for _, id := range m.changed {
		if m.nodes[id] == nil {
			continue
		}
		if top := m.top(id); top != 0 {
			roots[top] = true
		} else {
			roots[id] = true
		}
	}
	for _, id := range m.touched {
		if m.nodes[id] != nil {
			if top := m.top(id); top != 0 {
				roots[top] = true
			}
		}
	}
	for _, id := range m.moved {
		if m.nodes[id] != nil {
			roots[id] = true
		}
	}
	for root := range roots {
		m.each(root, func(id int64, n *mnode) {
			hid, val := m.desired(id)
			if hid == n.shownHid && (!hid || val == n.shownVal) {
				return
			}
			v := n.text
			if hid {
				v = val
			}
			texts = append(texts, map[string]any{"id": json.Number(strconv.FormatInt(id, 10)), "value": v})
			n.shownHid, n.shownVal = hid, val
		})
	}
	if len(texts) > 0 {
		data["texts"] = texts
	}
	return true
}

// add puts a serialized node (and its serialized children) under parent (0: a root), before next
// or after prev when one of them is a child of parent, else last. A node already known is moved.
func (m *domMirror) add(sn map[string]any, parent, next, prev int64) (int64, bool) {
	id, ok := num(sn["id"])
	if !ok || id == 0 {
		return 0, false
	}
	n := m.nodes[id]
	if n != nil {
		m.detach(n)
		m.moved = append(m.moved, id)
	} else {
		n = &mnode{fresh: true}
		m.nodes[id] = n
	}
	typ, _ := num(sn["type"])
	switch typ {
	case rrText:
		s, _ := sn["textContent"].(string)
		m.text += len(s) - len(n.text)
		n.text, n.isText = s, true
	case rrElement:
		tag, _ := sn["tagName"].(string)
		if attrs, ok := sn["attributes"].(map[string]any); ok {
			kind, hint := neutralize(tag, attrs)
			n.kind, n.hint = kind, n.hint || hint
		}
	}
	m.touch(id, n)
	if parent != 0 {
		if !m.attach(id, n, parent, next, prev) {
			return 0, false
		}
	}
	kids, _ := sn["childNodes"].([]any)
	for _, k := range kids {
		if km, ok := k.(map[string]any); ok {
			if _, ok := m.add(km, id, 0, 0); !ok {
				return 0, false
			}
		}
	}
	return id, true
}

// attach links n under parent; false when that would make a cycle.
func (m *domMirror) attach(id int64, n *mnode, parent, next, prev int64) bool {
	for a := parent; a != 0; {
		if a == id {
			return false
		}
		an := m.nodes[a]
		if an == nil {
			break
		}
		a = an.parent
	}
	p := m.nodes[parent]
	if p == nil {
		// A parent the mirror has not seen: kept as a root of its own.
		p = &mnode{fresh: true}
		m.nodes[parent] = p
	}
	at := len(p.kids)
	if i := m.index(p, next); next != 0 && i >= 0 {
		at = i
	} else if i := m.index(p, prev); prev != 0 && i >= 0 {
		at = i + 1
	}
	p.kids = append(p.kids, 0)
	copy(p.kids[at+1:], p.kids[at:])
	p.kids[at] = id
	n.parent = parent
	if at+1 < len(p.kids) {
		m.touchJoin(p.kids[at+1])
	}
	m.invalidate(parent)
	return true
}

func (m *domMirror) index(p *mnode, id int64) int {
	for i, k := range p.kids {
		if k == id {
			return i
		}
	}
	return -1
}

// detach unlinks n from its parent.
func (m *domMirror) detach(n *mnode) {
	if n.parent == 0 {
		return
	}
	p := m.nodes[n.parent]
	pid := n.parent
	n.parent = 0
	if p == nil {
		return
	}
	for i, k := range p.kids {
		if m.nodes[k] == n {
			p.kids = append(p.kids[:i], p.kids[i+1:]...)
			if i < len(p.kids) {
				m.touchJoin(p.kids[i])
			}
			break
		}
	}
	m.invalidate(pid)
}

// remove drops a node and its subtree.
func (m *domMirror) remove(id int64) {
	n := m.nodes[id]
	if n == nil {
		return
	}
	m.detach(n)
	var drop func(id int64)
	drop = func(id int64) {
		n := m.nodes[id]
		if n == nil {
			return
		}
		delete(m.nodes, id)
		m.text -= len(n.text)
		for _, k := range n.kids {
			drop(k)
		}
	}
	drop(id)
}

// touch notes that a node changed: it and its ancestors are checked again.
func (m *domMirror) touch(id int64, n *mnode) {
	n.valid, n.touched = false, true
	m.touched = append(m.touched, id)
	m.dirty = append(m.dirty, id)
	m.invalidate(n.parent)
}

// touchJoin notes that the node's join with its previous sibling changed.
func (m *domMirror) touchJoin(id int64) {
	if n := m.nodes[id]; n != nil {
		n.touched = true
		m.invalidate(n.parent)
	}
}

func (m *domMirror) invalidate(id int64) {
	if id != 0 {
		m.dirty = append(m.dirty, id)
	}
	for id != 0 {
		n := m.nodes[id]
		if n == nil || !n.valid && n.touched {
			return
		}
		n.valid, n.touched = false, true
		id = n.parent
	}
}

// settle checks every node that changed.
func (m *domMirror) settle() {
	seen := map[int64]bool{}
	for _, id := range m.dirty {
		n := m.nodes[id]
		if n == nil || n.valid || seen[id] {
			continue
		}
		root := id
		for r := n; r.parent != 0; {
			p := m.nodes[r.parent]
			if p == nil {
				break
			}
			root, r = r.parent, p
		}
		if seen[root] {
			continue
		}
		seen[root] = true
		if rn := m.nodes[root]; rn != nil {
			m.eval(root, rn)
			rn.touched = false
		}
	}
}

func (m *domMirror) eval(id int64, n *mnode) {
	if n.valid {
		return
	}
	n.valid = true
	if n.isText {
		n.raw, n.str = textView(n.text), textView(stripSpace(n.text))
		return
	}
	for _, k := range n.kids {
		if c := m.nodes[k]; c != nil && !c.valid {
			m.eval(k, c)
		}
	}
	n.raw, n.str = m.joinView(n, false), m.joinView(n, true)
	old := n.flag
	var f uint8
	if m.mask != nil {
		if n.fresh || n.flag != 0 {
			f = m.scan(n, 0, false)
		} else {
			for i, k := range n.kids {
				if c := m.nodes[k]; c != nil && c.touched {
					f |= m.scan(n, i, true)
				}
			}
		}
	}
	for _, k := range n.kids {
		if c := m.nodes[k]; c != nil {
			c.touched = false
		}
	}
	n.flag, n.fresh = f, false
	if f != old {
		m.changed = append(m.changed, id)
	}
}

// joinView is the window on an element's text, from its children's.
func (m *domMirror) joinView(n *mnode, strip bool) mview {
	var v mview
	var head strings.Builder
	for _, k := range n.kids {
		c := m.nodes[k]
		if c == nil {
			continue
		}
		cv := c.view(strip)
		v.size += cv.size
		if head.Len() < domWin {
			head.WriteString(cv.head)
		}
	}
	h := head.String()
	v.head = h[:min(len(h), domWin)]
	var parts []string
	total := 0
	for i := len(n.kids) - 1; i >= 0 && total < domWin; i-- {
		c := m.nodes[n.kids[i]]
		if c == nil {
			continue
		}
		cv := c.view(strip)
		if cv.size == 0 {
			continue
		}
		parts = append(parts, cv.tail)
		total += len(cv.tail)
	}
	var tail strings.Builder
	for i := len(parts) - 1; i >= 0; i-- {
		tail.WriteString(parts[i])
	}
	t := tail.String()
	v.tail = t[max(0, len(t)-domWin):]
	return v
}

// scan checks the joins of an element's children from child from on: all of them, or (limited)
// those whose window still holds text of child from. It returns the element's flags.
func (m *domMirror) scan(n *mnode, from int, limited bool) uint8 {
	var f uint8
	for vi, strip := range []bool{false, true} {
		run := ""
		if from > 0 {
			run = m.before(n, from, strip)
		}
		since := 0
		for j := from; j < len(n.kids); j++ {
			c := m.nodes[n.kids[j]]
			if c == nil {
				continue
			}
			v := c.view(strip)
			if v.size == 0 {
				continue
			}
			if limited && j > from && since >= domWin {
				break
			}
			if m.spans(run, v.head) {
				f |= 1 << vi
			}
			run = v.advance(run)
			if j > from {
				since += v.size
			}
		}
	}
	return f
}

// before is the window of an element's text before child i.
func (m *domMirror) before(n *mnode, i int, strip bool) string {
	var parts []string
	total := 0
	for j := i - 1; j >= 0 && total < domWin; j-- {
		c := m.nodes[n.kids[j]]
		if c == nil {
			continue
		}
		v := c.view(strip)
		if v.size == 0 {
			continue
		}
		parts = append(parts, v.tail)
		total += len(v.tail)
	}
	var b strings.Builder
	for j := len(parts) - 1; j >= 0; j-- {
		b.WriteString(parts[j])
	}
	s := b.String()
	return s[max(0, len(s)-domWin):]
}

// spans reports whether a value shows in a+b that neither shows alone.
func (m *domMirror) spans(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ab := a + b
	mab := m.mask(ab)
	return mab != ab && mab != m.mask(a)+m.mask(b)
}

// top returns the outermost flagged element holding id (id itself included), or 0.
func (m *domMirror) top(id int64) int64 {
	top := int64(0)
	for id != 0 {
		n := m.nodes[id]
		if n == nil {
			break
		}
		if n.flag != 0 {
			top = id
		}
		id = n.parent
	}
	return top
}

// region returns what a hidden element shows: the masked joined text, in its first text node.
func (m *domMirror) region(top int64) *mregion {
	if r := m.regions[top]; r != nil {
		return r
	}
	r := &mregion{}
	strip := false
	var b strings.Builder
	m.each(top, func(id int64, n *mnode) {
		if r.first == 0 {
			r.first = id
		}
		b.WriteString(n.text)
	})
	m.walk(top, func(n *mnode) {
		if n.flag&flagStripped != 0 {
			strip = true
		}
	})
	t := b.String()
	if strip {
		t = stripSpace(t)
	}
	if m.mask != nil {
		t = m.mask(t)
	}
	r.text = t
	if m.regions != nil {
		m.regions[top] = r
	}
	return r
}

// desired is what the recording is to show for a text node: hidden, and what instead.
func (m *domMirror) desired(id int64) (bool, string) {
	top := m.top(id)
	if top == 0 {
		return false, ""
	}
	if r := m.region(top); r.first == id {
		return true, r.text
	}
	return true, ""
}

// each calls fn for every text node of a subtree, in document order.
func (m *domMirror) each(id int64, fn func(int64, *mnode)) {
	n := m.nodes[id]
	if n == nil {
		return
	}
	if n.isText {
		fn(id, n)
		return
	}
	for _, k := range n.kids {
		m.each(k, fn)
	}
}

func (m *domMirror) walk(id int64, fn func(*mnode)) {
	n := m.nodes[id]
	if n == nil {
		return
	}
	fn(n)
	for _, k := range n.kids {
		m.walk(k, fn)
	}
}

// rewrite sets the text of a serialized subtree's text nodes to what the recording is to show.
func (m *domMirror) rewrite(sn map[string]any) {
	if typ, _ := num(sn["type"]); typ == rrText {
		id, _ := num(sn["id"])
		if n := m.nodes[id]; n != nil && n.isText {
			hid, val := m.desired(id)
			if hid {
				sn["textContent"] = val
			}
			n.shownHid, n.shownVal = hid, val
		}
		return
	}
	kids, _ := sn["childNodes"].([]any)
	for _, k := range kids {
		if km, ok := k.(map[string]any); ok {
			m.rewrite(km)
		}
	}
}

// stripSpace leaves white space (and invisible separators) out of s.
func stripSpace(s string) string {
	if strings.IndexFunc(s, isSpaceLike) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isSpaceLike(r) {
			return -1
		}
		return r
	}, s)
}

func isSpaceLike(r rune) bool {
	switch r {
	case '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff', '\u00ad':
		return true
	}
	return unicode.IsSpace(r)
}
