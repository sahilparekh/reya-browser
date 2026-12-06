package page

import (
	"reflect"
	"sort"
	"strings"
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
// whichever node shows it later.
func (p *Page) rememberSecret(value, name string) {
	if value == "" {
		return
	}
	p.frags.Add("", name, value)
	p.mu.Lock()
	defer p.mu.Unlock()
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

// rememberFragment keeps a piece of a secret (in memory only, for the
// page's lifetime) to be scrubbed from everything returned; pieces shorter
// than minScrub are not kept.
func (p *Page) rememberFragment(value string) {
	if len(value) < minScrub {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, f := range p.fragments {
		if f == value {
			return
		}
	}
	p.fragments = append(p.fragments, value)
	sort.SliceStable(p.fragments, func(i, j int) bool { return len(p.fragments[i]) > len(p.fragments[j]) })
}

// scrub replaces every known secret in s, then every fragment.
func (p *Page) scrub(s string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fragLocked(p.scrubLocked(s))
}

// scrubLocked replaces the whole secrets.
func (p *Page) scrubLocked(s string) string {
	if s == "" {
		return s
	}
	for _, v := range p.secretOrder {
		if len(v) < minScrub || !strings.Contains(s, v) {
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

// fragLocked replaces the fragments. Text holding one goes through the
// output masker first (when there is one), so a whole value the masker
// knows is hidden by it before a fragment cuts it up.
func (p *Page) fragLocked(s string) string {
	if s == "" || (!containsAny(s, p.fragments) && !p.frags.Contains(s)) {
		return s
	}
	if m := p.o.Mask; m != nil {
		s = m(s)
	}
	for _, v := range p.fragments {
		s = strings.ReplaceAll(s, v, "[secret]")
	}
	return p.frags.Mask(s)
}

func containsAny(s string, vals []string) bool {
	for _, v := range vals {
		if s != "" && strings.Contains(s, v) {
			return true
		}
	}
	return false
}

// hasSecret reports whether s contains a known secret or fragment.
func (p *Page) hasSecret(s string) bool {
	if s == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return containsAny(s, p.secretOrder) || containsAny(s, p.fragments) || p.frags.Contains(s)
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
// locked says the tab holds a typed secret (fieldlock.go): then every text field holding text the
// tool did not leave there is shown like a password too, since the page may have put the secret
// in it, as it was or re-rendered, copied, reformatted or restored.
func (p *Page) scrubTree(t *snapshot.Tree, locked bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mask := p.o.Mask
	if mask == nil && !locked && len(p.secrets) == 0 && len(p.secretOrder) == 0 && len(p.fragments) == 0 {
		return
	}
	contains := func(s string) bool {
		return containsAny(s, p.secretOrder) || containsAny(s, p.fragments) || p.frags.Contains(s)
	}
	clean := func(s string) string {
		if s == "" {
			return s
		}
		s = p.scrubLocked(s)
		if mask != nil {
			s = mask(s)
		}
		return p.fragLocked(s)
	}
	t.Title, t.URL = clean(t.Title), clean(t.URL)
	t.Walk(func(n *snapshot.Node) {
		unknown := false
		if locked && n.Value != "" && textField(n) {
			v, ok := p.sd.clean[n.Key]
			unknown = !ok || v != n.Value
		}
		if !n.Password && (p.secrets[n.Key] || unknown || contains(n.Value)) {
			n.Password = true
			n.ValueLen = len(n.Value)
			if n.ValueLen == 0 && p.secrets[n.Key] {
				n.ValueLen = 1 // contenteditable fields keep their text in children
			}
			n.Value = ""
		}
		n.Name, n.Value, n.URL = clean(n.Name), clean(n.Value), clean(n.URL)
		for k, v := range n.Attrs {
			n.Attrs[k] = clean(v)
		}
		if n.Frame != nil {
			n.Frame.URL = clean(n.Frame.URL)
		}
	})
	hideSplitText(t, clean)
}

// textField reports a node that holds text a person types: a text input, a text area, or an
// editable element.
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

// splitPiece is the longest text node (in runes) hideSplitText joins with its neighbours.
const splitPiece = 4

// hideSplitText hides a value a page shows split across text nodes of a few characters each: a
// one-time code drawn one digit per slot (the usual code-input widget lays a transparent input
// over a row of boxes), a card or key number previewed in groups. No text node holds the value,
// so masking them one by one shows it. Runs of consecutive short text nodes, in document order,
// are joined (as they are and with white space left out) and masked whole: when the join hides
// more than its pieces do, the nodes show the masked join (see spreadMasked). This is the
// masker's ordinary rule applied to the joined text (whole values, and the starts and ends of
// typed ones), so it tells nothing the masker does not tell about any other text.
//
// Every comparison of an agent's text with page text (text=, a role's name, wait for text) is
// made against a tree this has run on, so it sees what a snapshot shows (shownTextContains).
func hideSplitText(t *snapshot.Tree, clean func(string) string) {
	var run []*snapshot.Node
	flush := func() {
		if len(run) >= 2 {
			hideRun(run, clean)
		}
		run = run[:0]
	}
	t.Walk(func(n *snapshot.Node) {
		if n.Role != "StaticText" {
			return
		}
		s := strings.TrimSpace(n.Name)
		if s == "" || utf8.RuneCountInString(s) > splitPiece || strings.Contains(s, "[secret") {
			flush()
			return
		}
		if len(run) < 256 {
			run = append(run, n)
		}
	})
	flush()
}

// hideRun masks one run of short text nodes whole when that hides more than masking each did.
func hideRun(run []*snapshot.Node, clean func(string) string) {
	raw := make([]string, len(run))
	bare := make([]string, len(run))
	labels := 0
	for i, n := range run {
		raw[i] = n.Name
		bare[i] = strings.Join(strings.Fields(n.Name), "")
		labels += strings.Count(clean(n.Name), "[secret")
	}
	for _, pieces := range [][]string{raw, bare} {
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
	// Whole secrets, then the output masker, then the fragments of
	// secrets (which also mask first; masking twice changes nothing).
	f := p.scrub
	if m := p.o.Mask; m != nil {
		f = func(s string) string {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.fragLocked(m(p.scrubLocked(s)))
		}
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
