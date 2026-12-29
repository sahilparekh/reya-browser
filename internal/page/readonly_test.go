package page

import (
	"regexp"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// Whether a field can be typed in is what the browser allows: aria-readonly says nothing about a
// native field, a real readonly locks it whatever its role or type, and the snapshot says the same.
func TestReadonlyIsWhatTheBrowserAllows(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/snap/fields.html")
	ctx := tctx(t)
	txt := snap(t, p, SnapshotOptions{})
	line := func(name string) string {
		t.Helper()
		m := regexp.MustCompile(`(?m)^.*"` + regexp.QuoteMeta(name) + `" @e\d+.*$`).FindString(txt)
		if m == "" {
			t.Fatalf("%q is not listed:\n%s", name, txt)
		}
		return m
	}
	value := func(at Locator) any {
		t.Helper()
		return mustOK(t, p.Eval(ctx, EvalOptions{Expression: "'value' in el ? el.value : el.textContent", Locator: at})).Data["value"]
	}
	for _, c := range [][2]string{{"Search", "find me"}, {"Reference", "XY-99"}, {"Notes", "two words"}, {"Amount", "42"}, {"Day", "2026-03-04"},
		{"Level", "70"}, {"Pick", "Two"}} {
		at := Locator{Target: refFor(t, txt, `"`+c[0]+`" @e`)}
		if l := line(c[0]); strings.Contains(l, "readonly") {
			t.Errorf("shown as locked: %s", l)
		}
		if r := p.Fill(ctx, FillOptions{Locator: at, Text: c[1]}); !r.OK {
			t.Errorf("fill %q: %v", c[0], r.Error)
		} else if v := value(at); v != c[1] {
			t.Errorf("fill %q: it holds %v", c[0], v)
		}
	}
	for _, c := range []struct{ name, text, holds string }{
		{"Locked list", "x", "kept"}, {"Locked text", "x", "kept"}, {"Locked search", "x", "kept"}, {"Locked area", "x", "kept"},
		{"Locked number", "8", "7"}, {"Locked day", "2026-03-04", "2026-01-02"},
		{"Locked custom", "x", "kept"}, {"Locked custom list", "x", "kept"},
	} {
		at := Locator{Target: refFor(t, txt, `"`+c.name+`" @e`)}
		if l := line(c.name); !strings.Contains(l, "readonly]") {
			t.Errorf("not shown as locked: %s", l)
		}
		if r := p.Fill(ctx, FillOptions{Locator: at, Text: c.text}); r.OK || r.Error.Code != action.CodeNotEditable {
			t.Errorf("fill %q: %v, want %s", c.name, r.Error, action.CodeNotEditable)
		}
		if v := value(at); v != c.holds {
			t.Errorf("fill %q: it holds %v", c.name, v)
		}
	}
	if l := line("Tick"); strings.Contains(l, "readonly") {
		t.Errorf("a checkbox is shown as locked: %s", l)
	}
	mustOK(t, p.Wait(ctx, WaitOptions{Locator: Locator{Target: "#a"}, State: "editable", Common: Common{TimeoutMS: 2000}}))
	mustFail(t, p.Wait(ctx, WaitOptions{Locator: Locator{Target: "#c"}, State: "editable", Common: Common{TimeoutMS: 300}}), action.CodeWaitTimeout)
}

// A placeholder the snapshot prints is masked like the names it prints: a stored value in it is
// shown by its label, and the text of a hidden field is taken out, wherever the page copied it.
func TestPlaceholdersAreMasked(t *testing.T) {
	const url, held = "https://own.test/settings", "page-made-7421-text"
	key := func(b int64) snapshot.NodeKey { return snapshot.NodeKey{FrameID: "F", LoaderID: "L", Backend: b} }
	field := func(b int64, name, value string, attrs map[string]string) *snapshot.Node {
		return &snapshot.Node{Key: key(b), Tag: "INPUT", InputType: "text", Role: "textbox", Name: name, Value: value, Attrs: attrs,
			Visible: true, Interactive: true}
	}
	root := &snapshot.Node{Key: key(1), Role: "RootWebArea", Visible: true, Children: []*snapshot.Node{
		field(2, "Label", "", map[string]string{"placeholder": "pin 7310"}),
		field(3, "Held", held, map[string]string{"placeholder": "was " + held}),
		field(4, "Copy", "", map[string]string{"placeholder": "now " + held}),
		field(5, "", "", map[string]string{"aria-placeholder": "aria " + held}),
	}}
	for _, c := range root.Children {
		c.Parent = root
	}
	p, _ := ownPage()
	tr := &snapshot.Tree{Root: root, URL: url, Docs: []snapshot.Doc{{FrameID: "F", LoaderID: "L", URL: url, SessionID: "S"}}}
	p.scrubTree(tr, true)
	got := snapshot.Render(tr, snapshot.NewRegistry(), snapshot.RenderOptions{Seq: 1}).Text(snapshot.TextOptions{}).Text
	if strings.Contains(got, "7310") || strings.Contains(got, "7421") {
		t.Errorf("a hidden text is shown:\n%s", got)
	}
	for _, want := range []string{`placeholder:"pin [secret:PIN]"`, `placeholder:"was ••••••"`, `placeholder:"now ••••••"`, `placeholder:"aria ••••••"`} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s:\n%s", want, got)
		}
	}
}
