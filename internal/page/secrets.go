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
func (p *Page) scrubTree(t *snapshot.Tree) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mask := p.o.Mask
	if mask == nil && len(p.secrets) == 0 && len(p.secretOrder) == 0 && len(p.fragments) == 0 {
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
		if !n.Password && (p.secrets[n.Key] || contains(n.Value)) {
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

// splitPiece is the longest text node (in runes) hideSplitText joins with its neighbours.
const splitPiece = 4

// hideSplitText hides a value a page shows split across text nodes of a few characters each: a
// one-time code drawn one digit per slot (the usual code-input widget lays a transparent input
// over a row of boxes), a card or key number previewed in groups. No text node holds the value,
// so masking them one by one shows it. Runs of consecutive short text nodes, in document order,
// are joined (as they are and with white space left out) and masked whole: when the join hides
// more than its pieces do, the first node shows the masked join and the others nothing. This is
// the masker's ordinary rule applied to the joined text (whole values, and the starts and ends
// of typed ones), so it tells nothing the masker does not tell about any other text.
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
	var raw, bare, each strings.Builder
	for _, n := range run {
		raw.WriteString(n.Name)
		bare.WriteString(strings.Join(strings.Fields(n.Name), ""))
		each.WriteString(clean(n.Name))
	}
	labels := strings.Count(each.String(), "[secret")
	for _, joined := range []string{raw.String(), bare.String()} {
		m := clean(joined)
		if m == joined || strings.Count(m, "[secret") <= labels {
			continue
		}
		run[0].Name = m
		for _, n := range run[1:] {
			n.Name = ""
		}
		return
	}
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
