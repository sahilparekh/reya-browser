package snapshot

import (
	"fmt"
	"strings"
	"testing"
)

// fakeTree makes synthetic trees for tests that need no browser.
type fakeTree struct {
	next   int64
	y      float64
	frame  string
	loader string
	all    map[int64]bool
}

func newFake() *fakeTree {
	return &fakeTree{frame: "F1", loader: "L1", all: map[int64]bool{}}
}

// n makes a visible node 30 px below the previous one.
func (b *fakeTree) n(role, name string, kids ...*Node) *Node {
	b.next++
	b.all[b.next] = true
	x := &Node{Role: role, Name: name, Key: NodeKey{b.frame, b.loader, b.next}, SessionID: "S1",
		Visible: true, HasRect: true, Rect: Rect{X: 10, Y: b.y, W: 100, H: 20}, Children: kids,
		Interactive: interactiveRoles[role]}
	b.y += 30
	for _, k := range kids {
		k.Parent = x
	}
	return x
}

func (b *fakeTree) build(kids ...*Node) *Tree {
	root := b.n("RootWebArea", "Test page", kids...)
	t := &Tree{Root: root, URL: "https://shop.test/cart", Title: "Cart", ViewW: 1280, ViewH: 800,
		ContentH: b.y, MainLoader: b.loader,
		Docs: []Doc{{FrameID: b.frame, LoaderID: b.loader, URL: "https://shop.test/cart", SessionID: "S1", Backends: b.all}}}
	t.Walk(func(n *Node) {
		switch {
		case n.Rect.Y+n.Rect.H <= 0:
			n.VP = Above
		case n.Rect.Y >= t.ViewH:
			n.VP = Below
		}
	})
	return t
}

func render(t *Tree, reg *Registry, seq int) *Snapshot {
	reg.Observe(t.Docs)
	return Render(t, reg, RenderOptions{Seq: seq, Tab: "t1"})
}

func body(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, l := range lines {
		if !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func loginTree() (*fakeTree, *Tree) {
	b := newFake()
	email := b.n("textbox", "Email")
	email.Value = "ana@example.com"
	email.Flags = FlagRequired
	pw := b.n("textbox", "Password")
	pw.Password, pw.ValueLen, pw.Value = true, 8, ""
	cb := b.n("checkbox", "Remember me")
	cb.Flags = FlagChecked
	h := b.n("heading", "Sign in")
	h.Level = 1
	t := b.build(
		b.n("navigation", "Main", b.n("link", "Home"), b.n("link", "Help")),
		b.n("main", "", h, b.n("form", "Sign in", email, pw, cb, b.n("button", "Continue"))),
	)
	return b, t
}

func TestRenderFormat(t *testing.T) {
	_, tr := loginTree()
	reg := NewRegistry()
	s := render(tr, reg, 1)
	got := s.Text(TextOptions{}).Text
	want := `navigation "Main":
  link "Home" @e1
  link "Help" @e2
main:
  heading "Sign in" [h1]
  form "Sign in":
    textbox "Email" @e3 [required] = "ana@example.com"
    textbox "Password" @e4 = "••••••"
    checkbox "Remember me" @e5 [checked]
    button "Continue" @e6
`
	if body(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if !strings.HasPrefix(got, "# Cart · https://shop.test/cart · t1 · snap 1 · interactive\n") {
		t.Errorf("header:\n%s", got)
	}
	if strings.Contains(got, "hunter") {
		t.Error("password printed")
	}
}

func TestRefsStable(t *testing.T) {
	b, tr := loginTree()
	reg := NewRegistry()
	s1 := render(tr, reg, 1)
	s2 := render(tr, reg, 2)
	if fmt.Sprint(s1.Refs) != fmt.Sprint(s2.Refs) {
		t.Fatalf("refs moved: %v %v", s1.Refs, s2.Refs)
	}
	// A new node gets a new number; old ones keep theirs.
	form := tr.Find(func(n *Node) bool { return n.Role == "form" })
	extra := b.n("button", "Forgot password")
	extra.Parent = form
	form.Children = append([]*Node{extra}, form.Children...)
	tr.Docs[0].Backends[extra.Key.Backend] = true
	s3 := render(tr, reg, 3)
	if r, _ := reg.RefOf(extra.Key); r != 7 {
		t.Errorf("new ref = %d, want 7", r)
	}
	if got := s3.Text(TextOptions{}).Text; !strings.Contains(got, `button "Continue" @e6`) {
		t.Errorf("old ref changed:\n%s", got)
	}
	// Removed nodes are tombstoned and their numbers never reused.
	form.Children = form.Children[1:]
	delete(tr.Docs[0].Backends, extra.Key.Backend)
	render(tr, reg, 4)
	if e, ok := reg.Lookup(7); !ok || e.State == Live {
		t.Errorf("removed node still live: %+v", e)
	}
	another := b.n("button", "Another")
	another.Parent = form
	form.Children = append(form.Children, another)
	tr.Docs[0].Backends[another.Key.Backend] = true
	render(tr, reg, 5)
	if r, _ := reg.RefOf(another.Key); r != 8 {
		t.Errorf("ref reused: %d", r)
	}
}

func TestRefsNavigation(t *testing.T) {
	_, tr := loginTree()
	reg := NewRegistry()
	render(tr, reg, 1)
	key := tr.Find(func(n *Node) bool { return n.Name == "Continue" }).Key
	ref, _ := reg.RefOf(key)
	// The frame loads a new document.
	b2 := newFake()
	b2.loader = "L2"
	tr2 := b2.build(b2.n("button", "Next"))
	render(tr2, reg, 2)
	if e, _ := reg.Lookup(ref); e.State != Retired {
		t.Fatalf("state after navigation = %v", e.State)
	}
	// Back to the first document (restored from the cache).
	reg.Revive(key.Doc())
	if e, _ := reg.Lookup(ref); e.State != Live {
		t.Fatalf("state after restore = %v", e.State)
	}
	if _, ok := ParseRef("@e12"); !ok {
		t.Error("ParseRef @e12")
	}
	for _, bad := range []string{"e", "@x1", "@e0", "@e-1", "e1x"} {
		if _, ok := ParseRef(bad); ok {
			t.Errorf("ParseRef(%q) ok", bad)
		}
	}
}

func TestRebindOnlyUnique(t *testing.T) {
	b := newFake()
	tr := b.build(b.n("region", "Billing", b.n("button", "Save")), b.n("region", "Shipping", b.n("button", "Save")), b.n("button", "Pay"))
	reg := NewRegistry()
	s := render(tr, reg, 1)
	got := s.Text(TextOptions{}).Text
	if !strings.Contains(got, `button "Save" @e1 in:"Billing"`) || !strings.Contains(got, `button "Save" @e2 in:"Shipping"`) {
		t.Fatalf("hints:\n%s", got)
	}
	if e, _ := reg.Lookup(1); !e.Unique {
		t.Error("a hinted duplicate is unique within its container")
	}
	if e, _ := reg.Lookup(3); !e.Unique {
		t.Error("Pay is unique")
	}
	if err := reg.Rebind(3, NodeKey{"F1", "L1", 999}, "S1"); err != nil {
		t.Fatal(err)
	}
	if r, _ := reg.RefOf(NodeKey{"F1", "L1", 999}); r != 3 {
		t.Errorf("rebound ref = %d", r)
	}
}

func TestHintsAttribute(t *testing.T) {
	b := newFake()
	e1, e2 := b.n("button", "Edit"), b.n("button", "Edit")
	e1.Attrs = map[string]string{"data-testid": "edit-ana"}
	e2.Attrs = map[string]string{"id": "edit-ben"}
	tr := b.build(e1, e2)
	got := render(tr, NewRegistry(), 1).Text(TextOptions{}).Text
	if !strings.Contains(got, `button "Edit" @e1 testid:"edit-ana"`) || !strings.Contains(got, `button "Edit" @e2 id:"edit-ben"`) {
		t.Fatalf("attribute hints:\n%s", got)
	}
}

func bigTree(n int) *Tree {
	b := newFake()
	var kids []*Node
	dlg := b.n("dialog", "Offer", b.n("button", "Close offer"))
	dlg.Rect.Y = 10
	kids = append(kids, b.n("heading", "Catalog"), dlg)
	for i := 1; i <= n; i++ {
		kids = append(kids, b.n("link", fmt.Sprintf("Product number %d with a long name", i)))
	}
	return b.build(b.n("main", "", kids...))
}

func TestBudget(t *testing.T) {
	s := render(bigTree(400), NewRegistry(), 1)
	all := s.Text(TextOptions{MaxTokens: 1 << 20, Viewport: ViewAll})
	if all.Truncated || all.Refs != 401 {
		t.Fatalf("all: truncated=%v refs=%d", all.Truncated, all.Refs)
	}
	cut := s.Text(TextOptions{MaxTokens: 500})
	if !cut.Truncated || cut.Tokens > 500 {
		t.Fatalf("cut: truncated=%v tokens=%d", cut.Truncated, cut.Tokens)
	}
	for _, want := range []string{`dialog "Offer"`, `button "Close offer"`, `"Product number 1 with a long name"`, "more refs below", "max_tokens="} {
		if !strings.Contains(cut.Text, want) {
			t.Errorf("cut lacks %q:\n%s", want, cut.Text)
		}
	}
	if cut.Omitted.Below == 0 || cut.Omitted.Total() != 401-cut.Refs {
		t.Errorf("omitted %+v with %d refs shown", cut.Omitted, cut.Refs)
	}
	if again := s.Text(TextOptions{MaxTokens: 500}); again.Text != cut.Text {
		t.Error("budgeted text is not deterministic")
	}
	if EstimateTokens(cut.Text) != cut.Tokens {
		t.Errorf("token count %d vs %d", EstimateTokens(cut.Text), cut.Tokens)
	}
	// Viewport "visible" prints only what is in view.
	vis := s.Text(TextOptions{MaxTokens: 1 << 20, Viewport: ViewVisible})
	if strings.Contains(vis.Text, "Product number 300 ") {
		t.Error("visible mode printed a line below the fold")
	}
}

func TestQuery(t *testing.T) {
	s := render(bigTree(50), NewRegistry(), 1)
	q := s.Text(TextOptions{Query: "number 42 ", Viewport: ViewAll})
	if !strings.Contains(q.Text, "Product number 42 ") || strings.Contains(q.Text, "Product number 41 ") || q.Matches != 1 {
		t.Fatalf("substring query (%d):\n%s", q.Matches, q.Text)
	}
	q = s.Text(TextOptions{Query: "/number (7|8) /i", Viewport: ViewAll})
	if q.Matches != 2 {
		t.Fatalf("regexp query matched %d:\n%s", q.Matches, q.Text)
	}
	if !strings.Contains(q.Text, "main:") {
		t.Errorf("query dropped ancestors:\n%s", q.Text)
	}
}

func TestDiff(t *testing.T) {
	b, tr := loginTree()
	reg := NewRegistry()
	s1 := render(tr, reg, 1)
	if d := Diff(s1, render(tr, reg, 2), 3000); !d.Empty() || !strings.Contains(d.Text, "(no changes)") {
		t.Fatalf("empty diff:\n%s", d.Text)
	}
	email := tr.Find(func(n *Node) bool { return n.Name == "Email" })
	email.Value = "bo@example.com"
	form := tr.Find(func(n *Node) bool { return n.Role == "form" })
	alert := b.n("alert", "Wrong password")
	alert.Parent = form
	form.Children = append(form.Children, alert)
	tr.Docs[0].Backends[alert.Key.Backend] = true
	nav := tr.Root.Children[0]
	nav.Children = nav.Children[:1] // Help link removed
	s3 := render(tr, reg, 3)
	d := Diff(s1, s3, 3000)
	for _, want := range []string{`~ `, `"bo@example.com"`, `+ `, `alert "Wrong password"`, `- `, `link "Help" @e2`, "# diff vs snap 1"} {
		if !strings.Contains(d.Text, want) {
			t.Errorf("diff lacks %q:\n%s", want, d.Text)
		}
	}
	if d.Added != 1 || d.Changed != 1 || d.Removed != 1 {
		t.Errorf("counts +%d ~%d -%d", d.Added, d.Changed, d.Removed)
	}
}

func TestCleanText(t *testing.T) {
	cases := map[string]string{
		"a\u200bb":                          "ab",
		"  lots \n of\t space ":             "lots of space",
		"Day Day":                           "Day",
		"Show date picker Show date picker": "Show date picker",
		"Ana Ana Lima":                      "Ana Ana Lima",
	}
	for in, want := range cases {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("x", 200)
	if got := CleanName(long); len([]rune(got)) != maxName {
		t.Errorf("long name has %d runes", len([]rune(got)))
	}
}
