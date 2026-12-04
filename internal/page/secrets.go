package page

import (
	"reflect"
	"sort"
	"strings"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/snapshot"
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
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.secretVals[value]; !ok {
		p.secretVals[value] = name
		p.secretOrder = append(p.secretOrder, value)
		// Longest first, so a secret that contains another is replaced whole.
		sort.SliceStable(p.secretOrder, func(i, j int) bool { return len(p.secretOrder[i]) > len(p.secretOrder[j]) })
	}
}

// scrub replaces every known secret in s.
func (p *Page) scrub(s string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.scrubLocked(s)
}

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

// hasSecret reports whether s contains a known secret.
func (p *Page) hasSecret(s string) bool {
	if s == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range p.secretOrder {
		if strings.Contains(s, v) {
			return true
		}
	}
	return false
}

// secretField reports whether a secret was typed into the field.
func (p *Page) secretField(k snapshot.NodeKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.secrets[k]
}

// scrubTree removes known secrets from a captured tree: a node whose value
// holds one is masked like a password, and every other text (names, link
// targets, attributes, the title) has them replaced.
func (p *Page) scrubTree(t *snapshot.Tree) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.secrets) == 0 && len(p.secretOrder) == 0 {
		return
	}
	contains := func(s string) bool {
		for _, v := range p.secretOrder {
			if s != "" && strings.Contains(s, v) {
				return true
			}
		}
		return false
	}
	t.Title, t.URL = p.scrubLocked(t.Title), p.scrubLocked(t.URL)
	t.Walk(func(n *snapshot.Node) {
		if !n.Password && (p.secrets[n.Key] || contains(n.Value)) {
			n.Password = true
			n.ValueLen = len(n.Value)
			if n.ValueLen == 0 && p.secrets[n.Key] {
				n.ValueLen = 1 // contenteditable fields keep their text in children
			}
			n.Value = ""
		}
		n.Name, n.Value, n.URL = p.scrubLocked(n.Name), p.scrubLocked(n.Value), p.scrubLocked(n.URL)
		for k, v := range n.Attrs {
			n.Attrs[k] = p.scrubLocked(v)
		}
		if n.Frame != nil {
			n.Frame.URL = p.scrubLocked(n.Frame.URL)
		}
	})
}

// cleanResult applies the secret scrub and Options.Mask to every string in
// a result, including Data and notice data (map keys too).
func (p *Page) cleanResult(r *action.Result) {
	f := p.scrub
	if m := p.o.Mask; m != nil {
		f = func(s string) string { return m(p.scrub(s)) }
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
