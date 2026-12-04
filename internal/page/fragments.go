package page

import (
	"net/url"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// MinFragment is the shortest piece of a typed secret that is hidden on its
// own: a page (or its requests) may show the start or the end of a value
// ("ends in 4821", a value cut short, a live check sent as it grows).
const MinFragment = 4

// FragmentSet hides, in any text, every run of a typed secret's characters
// that starts the secret or ends it and is MinFragment characters or longer:
// "[secret:NAME]" for the whole value, "[secret:NAME…]" for a start and
// "[secret:…NAME]" for an end ("[secret]" when the name is not known).
// Values are kept in memory only, per owner (a session), until dropped.
//
// Each value costs two scans of the text (for its first and its last
// MinFragment bytes) whatever its length, and as many again for each of its
// URL-encoded spellings that differ.
type FragmentSet struct {
	mu     sync.RWMutex
	owners map[string]map[string]string // owner -> value -> name
	vals   []fragValue                  // the union of the owners' values and their spellings, longest first
}

type fragValue struct{ v, name string }

// NewFragmentSet returns an empty set.
func NewFragmentSet() *FragmentSet {
	return &FragmentSet{owners: map[string]map[string]string{}}
}

// Add remembers a typed secret, named name ("" when not known), for owner.
func (f *FragmentSet) Add(owner, name, value string) {
	if f == nil || utf8.RuneCountInString(value) < MinFragment {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.owners[owner]
	if o == nil {
		o = map[string]string{}
		f.owners[owner] = o
	}
	if old, ok := o[value]; ok && (old != "" || name == "") {
		return
	}
	o[value] = name
	f.rebuildLocked()
}

// Drop forgets owner's values.
func (f *FragmentSet) Drop(owner string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.owners[owner]; !ok {
		return
	}
	for v := range f.owners[owner] {
		delete(f.owners[owner], v)
	}
	delete(f.owners, owner)
	f.rebuildLocked()
}

func (f *FragmentSet) rebuildLocked() {
	seen := map[string]int{}
	var vals []fragValue
	for _, o := range f.owners {
		for v, name := range o {
			for _, s := range []string{v, url.QueryEscape(v), url.PathEscape(v)} {
				if i, ok := seen[s]; ok {
					if vals[i].name == "" {
						vals[i].name = name
					}
					continue
				}
				seen[s] = len(vals)
				vals = append(vals, fragValue{s, name})
			}
		}
	}
	sort.Slice(vals, func(i, j int) bool {
		if len(vals[i].v) != len(vals[j].v) {
			return len(vals[i].v) > len(vals[j].v)
		}
		return vals[i].v < vals[j].v
	})
	f.vals = vals
}

// Empty reports whether no value is remembered.
func (f *FragmentSet) Empty() bool {
	if f == nil {
		return true
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.vals) == 0
}

// Contains reports whether s holds a piece of a remembered value.
func (f *FragmentSet) Contains(s string) bool {
	if f == nil || len(s) < MinFragment {
		return false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, v := range f.vals {
		if len(fragmentRanges(s, v, nil)) > 0 {
			return true
		}
	}
	return false
}

// Mask replaces every piece of a remembered value in s with "[secret]".
func (f *FragmentSet) Mask(s string) string {
	if f == nil || len(s) < MinFragment {
		return s
	}
	f.mu.RLock()
	var rs []fragRange
	for _, v := range f.vals {
		rs = fragmentRanges(s, v, rs)
	}
	f.mu.RUnlock()
	if len(rs) == 0 {
		return s
	}
	// By start; at one start, the longest first, so it labels the run.
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].start != rs[j].start {
			return rs[i].start < rs[j].start
		}
		return rs[i].end > rs[j].end
	})
	var b strings.Builder
	b.Grow(len(s))
	at := 0
	for i := 0; i < len(rs); {
		first := rs[i]
		start, end := first.start, first.end
		for i++; i < len(rs) && rs[i].start <= end; i++ {
			end = max(end, rs[i].end)
		}
		if start < at {
			start = at
		}
		b.WriteString(s[at:start])
		b.WriteString(first.label())
		at = end
	}
	b.WriteString(s[at:])
	return b.String()
}

// MaskBytes is Mask for bytes.
func (f *FragmentSet) MaskBytes(b []byte) []byte {
	if f.Empty() || len(b) < MinFragment {
		return b
	}
	s := string(b)
	if out := f.Mask(s); out != s {
		return []byte(out)
	}
	return b
}

// fragRange is a run of s that is a piece of a value: [start, end) in s, the
// value's name, and which piece (whole, a start, an end).
type fragRange struct {
	start, end int
	name       string
	whole, top bool
}

func (r fragRange) label() string {
	switch {
	case r.name == "":
		return "[secret]"
	case r.whole:
		return "[secret:" + r.name + "]"
	case r.top:
		return "[secret:" + r.name + "…]"
	}
	return "[secret:…" + r.name + "]"
}

// fragmentRanges appends the byte ranges of s that are a start or an end of
// fv's value, MinFragment characters or longer, each as long as it goes.
func fragmentRanges(s string, fv fragValue, out []fragRange) []fragRange {
	v := fv.v
	head, tail := runeHead(v, MinFragment), runeTail(v, MinFragment)
	if head == "" || tail == "" {
		return out
	}
	// Starts: where the first characters are, as far as the value goes on.
	for i := 0; ; {
		j := strings.Index(s[i:], head)
		if j < 0 {
			break
		}
		at := i + j
		k := len(head)
		for at+k < len(s) && k < len(v) && s[at+k] == v[k] {
			k++
		}
		for k < len(v) && k > len(head) && !utf8.RuneStart(v[k]) {
			k-- // end on a whole character of the value
		}
		out = append(out, fragRange{start: at, end: at + k, name: fv.name, whole: k == len(v), top: true})
		i = at + 1
	}
	// Ends: where the last characters are, as far back as the value goes.
	for i := 0; ; {
		j := strings.Index(s[i:], tail)
		if j < 0 {
			break
		}
		end := i + j + len(tail)
		k := len(tail)
		for end-k-1 >= 0 && k < len(v) && s[end-k-1] == v[len(v)-k-1] {
			k++
		}
		for k < len(v) && k > len(tail) && !utf8.RuneStart(v[len(v)-k]) {
			k--
		}
		out = append(out, fragRange{start: end - k, end: end, name: fv.name, whole: k == len(v)})
		i = end - len(tail) + 1
	}
	return out
}

// runeHead returns the first n characters of v ("" when it has fewer).
func runeHead(v string, n int) string {
	i := 0
	for c := 0; c < n; c++ {
		if i >= len(v) {
			return ""
		}
		_, w := utf8.DecodeRuneInString(v[i:])
		i += w
	}
	return v[:i]
}

// runeTail returns the last n characters of v ("" when it has fewer).
func runeTail(v string, n int) string {
	i := len(v)
	for c := 0; c < n; c++ {
		if i <= 0 {
			return ""
		}
		_, w := utf8.DecodeLastRuneInString(v[:i])
		i -= w
	}
	return v[i:]
}
