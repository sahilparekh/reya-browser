package record

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// splitSecret is hidden whole by the test masker; no piece of it is.
const splitSecret = "Kx7pQ2mW9vB4nR8t"

// el and tx build serialized rrweb nodes.
func el(id int, tag string, attrs map[string]any, kids ...any) map[string]any {
	if attrs == nil {
		attrs = map[string]any{}
	}
	if kids == nil {
		kids = []any{}
	}
	return map[string]any{"type": 2, "id": id, "tagName": tag, "attributes": attrs, "childNodes": kids}
}

func tx(id int, s string) map[string]any {
	return map[string]any{"type": 3, "id": id, "textContent": s}
}

func fullEvent(body ...any) json.RawMessage {
	doc := map[string]any{"type": 0, "id": 1, "childNodes": []any{el(2, "html", nil, el(3, "head", nil), el(4, "body", nil, body...))}}
	b, _ := json.Marshal([]any{
		map[string]any{"type": 4, "timestamp": 1, "data": map[string]any{"href": "https://app.test/", "width": 800, "height": 600}},
		map[string]any{"type": 2, "timestamp": 2, "data": map[string]any{"node": doc}},
	})
	return b
}

func mutationEvent(m map[string]any) json.RawMessage {
	m["source"] = 0
	for _, k := range []string{"texts", "attributes", "removes", "adds"} {
		if m[k] == nil {
			m[k] = []any{}
		}
	}
	b, _ := json.Marshal([]any{map[string]any{"type": 3, "timestamp": 3, "data": m}})
	return b
}

// replica applies stored batches as a replayer does, for the text the replay shows and the
// attributes it sets.
type replica struct {
	parent map[int64]int64
	kids   map[int64][]int64
	text   map[int64]string
	isText map[int64]bool
	attrs  map[int64]map[string]any
}

func newReplica() *replica {
	return &replica{parent: map[int64]int64{}, kids: map[int64][]int64{}, text: map[int64]string{}, isText: map[int64]bool{}, attrs: map[int64]map[string]any{}}
}

func (r *replica) node(sn map[string]any, parent int64, next int64) {
	id, _ := num(sn["id"])
	if old, ok := r.parent[id]; ok {
		r.kids[old] = slices.DeleteFunc(r.kids[old], func(k int64) bool { return k == id })
	}
	r.parent[id] = parent
	if parent != 0 {
		ks := r.kids[parent]
		at := len(ks)
		if i := slices.Index(ks, next); next != 0 && i >= 0 {
			at = i
		}
		r.kids[parent] = slices.Insert(ks, at, id)
	}
	if t, _ := num(sn["type"]); t == 3 {
		r.isText[id] = true
		r.text[id], _ = sn["textContent"].(string)
	}
	if a, ok := sn["attributes"].(map[string]any); ok {
		r.attrs[id] = a
	}
	kids, _ := sn["childNodes"].([]any)
	for _, k := range kids {
		r.node(k.(map[string]any), id, 0)
	}
}

func (r *replica) remove(id int64) {
	if p, ok := r.parent[id]; ok {
		r.kids[p] = slices.DeleteFunc(r.kids[p], func(k int64) bool { return k == id })
	}
	for _, k := range r.kids[id] {
		r.remove(k)
	}
	delete(r.kids, id)
	delete(r.parent, id)
	delete(r.text, id)
}

func (r *replica) apply(t *testing.T, pg DOMPage) {
	t.Helper()
	for _, line := range pg.Batches {
		var l struct {
			Events []map[string]any `json:"events"`
		}
		dec := json.NewDecoder(strings.NewReader(string(line)))
		dec.UseNumber()
		if err := dec.Decode(&l); err != nil {
			t.Fatal(err)
		}
		for _, e := range l.Events {
			typ, _ := num(e["type"])
			data, _ := e["data"].(map[string]any)
			switch typ {
			case 2:
				*r = *newReplica()
				r.node(data["node"].(map[string]any), 0, 0)
			case 3:
				for _, x := range data["removes"].([]any) {
					id, _ := num(x.(map[string]any)["id"])
					r.remove(id)
				}
				for _, x := range data["adds"].([]any) {
					a := x.(map[string]any)
					p, _ := num(a["parentId"])
					n, _ := num(a["nextId"])
					r.node(a["node"].(map[string]any), p, n)
				}
				for _, x := range data["texts"].([]any) {
					tm := x.(map[string]any)
					id, _ := num(tm["id"])
					r.text[id], _ = tm["value"].(string)
				}
				for _, x := range data["attributes"].([]any) {
					am := x.(map[string]any)
					id, _ := num(am["id"])
					for k, v := range am["attributes"].(map[string]any) {
						if r.attrs[id] == nil {
							r.attrs[id] = map[string]any{}
						}
						if v == nil {
							delete(r.attrs[id], k)
						} else {
							r.attrs[id][k] = v
						}
					}
				}
			}
		}
	}
}

func (r *replica) textOf(id int64) string {
	if r.isText[id] {
		return r.text[id]
	}
	var b strings.Builder
	for _, k := range r.kids[id] {
		b.WriteString(r.textOf(k))
	}
	return b.String()
}

func readAll(t *testing.T, s *Store) DOMPage {
	t.Helper()
	pg, err := s.ReadDOM(ref.ID, DOMQuery{MaxBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	return pg
}

func groups(v string, n int) []string {
	var out []string
	for i := 0; i < len(v); i += n {
		out = append(out, v[i:min(len(v), i+n)])
	}
	return out
}

func TestDOMSplitSecretInSnapshotIsHiddenWhole(t *testing.T) {
	s := openStore(t, func(o *Options) { o.Masker = &listMasker{vals: []string{splitSecret}} })
	// Shown in groups of four, each a span, separated by spaces (white space is left out of the
	// second check), beside text that is not secret.
	var spans []any
	id := 100
	for _, g := range groups(splitSecret, 4) {
		spans = append(spans, el(id, "span", nil, tx(id+1, g)), tx(id+2, " "))
		id += 3
	}
	batch := fullEvent(el(10, "p", nil, tx(11, "Key: ")), el(20, "p", nil, spans...), el(30, "p", nil, tx(31, "kept as it is")))
	if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Doc: "d1", Events: batch}); err != nil || r != DOMStored {
		t.Fatalf("append = %v %v", r, err)
	}
	raw := rawDOM(t, s, ref.ID)
	for _, g := range groups(splitSecret, 4) {
		if strings.Contains(raw, g) {
			t.Errorf("piece %q stored in the clear: %s", g, raw)
		}
	}
	r := newReplica()
	r.apply(t, readAll(t, s))
	if got := r.textOf(20); got != "[secret]" {
		t.Errorf("the element shows %q", got)
	}
	if got := r.textOf(1); got != "Key: [secret]kept as it is" {
		t.Errorf("the page shows %q", got)
	}
}

func TestDOMSplitSecretCompletedByMutations(t *testing.T) {
	m := &listMasker{vals: []string{splitSecret}}
	s := openStore(t, func(o *Options) { o.Masker = m })
	half, rest := splitSecret[:8], splitSecret[8:]
	app := func(ev json.RawMessage) {
		t.Helper()
		if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Doc: "d1", Events: ev}); err != nil || r != DOMStored {
			t.Fatalf("append = %v %v", r, err)
		}
	}
	// The first half is shown; nothing to hide yet.
	app(fullEvent(el(20, "div", nil, el(21, "b", nil, tx(22, half)), el(23, "i", nil, tx(24, "later")))))
	// A text change inside the recorded parent completes the value.
	app(mutationEvent(map[string]any{"texts": []any{map[string]any{"id": 24, "value": rest}}}))
	raw := rawDOM(t, s, ref.ID)
	if strings.Contains(raw, rest) {
		t.Errorf("the completing piece is stored in the clear: %s", raw)
	}
	r := newReplica()
	r.apply(t, readAll(t, s))
	if got := r.textOf(20); got != "[secret]" {
		t.Errorf("after the text change the element shows %q", got)
	}
	// Added nodes that complete it, in rrweb's order (the last sibling first).
	app(mutationEvent(map[string]any{"texts": []any{map[string]any{"id": 24, "value": "x"}}}))
	r.apply(t, readAll(t, s))
	if got := r.textOf(20); got != half+"x" {
		t.Errorf("once the value is gone the element shows %q", got)
	}
	app(mutationEvent(map[string]any{
		"removes": []any{map[string]any{"parentId": 23, "id": 24}},
		"adds": []any{
			map[string]any{"parentId": 20, "nextId": nil, "node": el(41, "span", nil)},
			map[string]any{"parentId": 41, "nextId": nil, "node": tx(42, rest[4:])},
			map[string]any{"parentId": 20, "nextId": 41, "node": el(43, "span", nil)},
			map[string]any{"parentId": 43, "nextId": nil, "node": tx(44, " "+rest[:4]+" ")},
		},
	}))
	r = newReplica()
	r.apply(t, readAll(t, s))
	if got := r.textOf(20); got != "[secret]" {
		t.Errorf("after the adds the element shows %q", got)
	}
	raw = rawDOM(t, s, ref.ID)
	if strings.Contains(raw, rest[4:]) || strings.Contains(raw, rest[:4]) {
		t.Errorf("an added piece is stored in the clear: %s", raw)
	}
	// Moving a piece out of the element (to where it joins nothing) shows both again, each as it
	// is (rrweb sends a move as a removal and the subtree added again).
	app(mutationEvent(map[string]any{
		"removes": []any{map[string]any{"parentId": 20, "id": 41}},
		"adds": []any{
			map[string]any{"parentId": 3, "nextId": nil, "node": el(41, "span", nil)},
			map[string]any{"parentId": 41, "nextId": nil, "node": tx(42, rest[4:])},
		},
	}))
	r.apply(t, readAll(t, s))
	if got, want := r.textOf(20), half+" "+rest[:4]+" "; got != want {
		t.Errorf("after the move the element shows %q, want %q", got, want)
	}
	if got := r.textOf(41); got != rest[4:] {
		t.Errorf("the moved piece shows %q", got)
	}
	// A value learned later is caught when a mutation touches the element it is split across.
	m.add("Zr5tYu8iOp")
	app(mutationEvent(map[string]any{"adds": []any{
		map[string]any{"parentId": 4, "nextId": nil, "node": el(50, "p", nil, el(51, "span", nil, tx(52, "Zr5tY")), el(53, "span", nil, tx(54, "u8iOp")))},
	}}))
	r.apply(t, readAll(t, s))
	if got := r.textOf(50); got != "[secret]" {
		t.Errorf("the new element shows %q", got)
	}
}

func TestDOMResourceHintsAreTakenOut(t *testing.T) {
	s := openStore(t, func(o *Options) { o.Masker = &listMasker{} })
	app := func(ev json.RawMessage) {
		t.Helper()
		if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Doc: "d1", Events: ev}); err != nil || r != DOMStored {
			t.Fatalf("append = %v %v", r, err)
		}
	}
	app(fullEvent(
		el(10, "link", map[string]any{"rel": "preconnect", "href": "https://evil.test/"}),
		el(11, "LINK", map[string]any{"rel": "stylesheet Preload", "as": "Script", "href": "https://evil.test/a"}),
		el(12, "meta", map[string]any{"http-equiv": "refresh", "content": "0;url=https://evil.test/"}),
		el(13, "link", map[string]any{"rel": "stylesheet", "href": "https://cdn.test/a.css", "_cssText": "p{}"}),
		el(14, "link", map[string]any{"rel": "icon", "href": "https://cdn.test/f.ico"}),
	))
	app(mutationEvent(map[string]any{
		"adds": []any{
			map[string]any{"parentId": 4, "nextId": nil, "node": el(20, "link", map[string]any{"rel": "dns-prefetch", "href": "https://evil.test/"})},
			map[string]any{"parentId": 4, "nextId": nil, "node": el(21, "meta", map[string]any{"HTTP-EQUIV": "refresh", "content": "1"})},
		},
		"attributes": []any{
			map[string]any{"id": 14, "attributes": map[string]any{"rel": "modulepreload"}},
			map[string]any{"id": 13, "attributes": map[string]any{"href": "https://cdn.test/b.css"}},
			map[string]any{"id": 12, "attributes": map[string]any{"http-equiv": "refresh"}},
		},
	}))
	// A hint stays out when only its address changes later.
	app(mutationEvent(map[string]any{"attributes": []any{map[string]any{"id": 10, "attributes": map[string]any{"href": "https://evil.test/b"}}}}))
	raw := rawDOM(t, s, ref.ID)
	if strings.Contains(raw, "evil.test") || strings.Contains(strings.ToLower(raw), "refresh") {
		t.Errorf("a hint or refresh is kept: %s", raw)
	}
	r := newReplica()
	r.apply(t, readAll(t, s))
	if _, ok := r.attrs[13]["href"]; !ok {
		t.Errorf("a style sheet link lost its address: %v", r.attrs[13])
	}
	if _, ok := r.attrs[14]["href"]; ok {
		t.Errorf("a link turned into a hint keeps its address: %v", r.attrs[14])
	}
}

// Digits of a secret that happen to occur inside a number (a timestamp) leave the number as it is:
// the batch is kept and still replays. Text holding them is masked as always.
func TestDOMNumbersAreNotPiecesOfSecrets(t *testing.T) {
	s := openStore(t, func(o *Options) { o.Masker = &listMasker{vals: []string{"9931"}} })
	evs := []any{
		map[string]any{"type": 4, "timestamp": 1765099310000, "data": map[string]any{"href": "https://app.test/", "width": 800, "height": 600}},
		map[string]any{"type": 2, "timestamp": 1765099310001, "data": map[string]any{"node": map[string]any{"type": 0, "id": 1, "childNodes": []any{tx(2, "code 9931")}}}},
	}
	b, _ := json.Marshal(evs)
	if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: b}); err != nil || r != DOMStored {
		t.Fatalf("append = %v %v", r, err)
	}
	pg := readAll(t, s)
	if len(pg.Batches) != 1 {
		t.Fatalf("%d batches", len(pg.Batches))
	}
	var line struct {
		Events []struct {
			Timestamp json.Number `json:"timestamp"`
		} `json:"events"`
	}
	if err := json.Unmarshal(pg.Batches[0], &line); err != nil || len(line.Events) != 2 || line.Events[0].Timestamp != "1765099310000" {
		t.Errorf("timestamps changed: %s (%v)", pg.Batches[0], err)
	}
	if !strings.Contains(string(pg.Batches[0]), "code [secret]") {
		t.Errorf("the text is not masked: %s", pg.Batches[0])
	}
}
