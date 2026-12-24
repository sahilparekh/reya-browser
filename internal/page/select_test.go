package page

import (
	"regexp"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// An agent that knows nothing of a page but its snapshot sees what a native select offers, before
// and after a click on it, reads a long list whole by its ref, and chooses by the text it was shown.
func TestSelectByWhatTheSnapshotLists(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/snap/select.html")
	ctx := tctx(t)
	const listed = `options:"Please Select|$250|$500|$1,000"`
	txt := snap(t, p, SnapshotOptions{Mode: "full"})
	at := Locator{Target: refFor(t, txt, `combobox "Property deductible"`)}
	if !strings.Contains(txt, listed) {
		t.Fatalf("closed:\n%s", txt)
	}
	mustOK(t, p.Click(ctx, ClickOptions{Locator: at}))
	if txt = snap(t, p, SnapshotOptions{Mode: "full"}); !strings.Contains(txt, listed) {
		t.Fatalf("after a click:\n%s", txt)
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: at, Text: "$250"}))
	state := Locator{Target: regexp.MustCompile(`State 15" \(15 of 51; snapshot scope=(@e\d+) for all\)`).FindStringSubmatch(txt)[1]}
	if all := snap(t, p, SnapshotOptions{Scope: state}); !strings.Contains(all, `option "State 51"`) {
		t.Fatalf("scoped:\n%s", all)
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: state, Text: "State 51"}))
	txt = snap(t, p, SnapshotOptions{})
	for _, want := range []string{`= "$250" ` + listed, `= "State 51" options:"State 1|`} {
		if !strings.Contains(txt, want) {
			t.Errorf("after choosing, lacks %q:\n%s", want, txt)
		}
	}
}

// A secret among a select's options is shown by its label, as in any other text of the page, and
// masked before a long option is shortened. Once it is the select's value, no option is listed.
func TestSelectOptionsAreMasked(t *testing.T) {
	const url = "https://own.test/settings"
	tree := func(value string) (*snapshot.Tree, *snapshot.Node) {
		key := func(b int64) snapshot.NodeKey { return snapshot.NodeKey{FrameID: "F", LoaderID: "L", Backend: b} }
		long := strings.Repeat("a", 56) + "7310 and more"
		pick := &snapshot.Node{Key: key(2), Tag: "SELECT", Role: "combobox", Name: "Pick", Value: value, Visible: true, Interactive: true}
		for i, name := range []string{"none", "pin 7310", long} {
			pick.Children = append(pick.Children, &snapshot.Node{Key: key(int64(3 + i)), Tag: "OPTION", Role: "option", Name: name, Parent: pick})
		}
		root := &snapshot.Node{Key: key(1), Role: "RootWebArea", Visible: true, Children: []*snapshot.Node{pick}}
		pick.Parent = root
		return &snapshot.Tree{Root: root, URL: url, Docs: []snapshot.Doc{{FrameID: "F", LoaderID: "L", URL: url, SessionID: "S"}}}, pick
	}
	for _, scoped := range []bool{false, true} {
		for _, value := range []string{"none", "pin 7310"} {
			p, _ := ownPage()
			tr, pick := tree(value)
			p.scrubTree(tr, true)
			o := snapshot.RenderOptions{Seq: 1}
			if scoped {
				o.Scope = pick
			}
			got := snapshot.Render(tr, snapshot.NewRegistry(), o).Text(snapshot.TextOptions{}).Text
			if strings.Contains(got, "731") {
				t.Errorf("scoped %v, value %q: a part of the secret is shown:\n%s", scoped, value, got)
			}
			if shown := strings.Contains(got, "pin [secret:PIN]"); shown != (value == "none") {
				t.Errorf("scoped %v, value %q: options listed = %v:\n%s", scoped, value, shown, got)
			}
		}
	}
}
