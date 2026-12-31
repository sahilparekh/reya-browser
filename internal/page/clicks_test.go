package page

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// An element that only listens for clicks is clicked by its ref, and text= still means the text
// itself inside a row, a table or a list that listens as a whole.
func TestClickListenersOfAnyRole(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/snap/clicks.html")
	ctx := tctx(t)
	txt := snap(t, p, SnapshotOptions{})
	for _, c := range []struct{ target, log string }{
		{refFor(t, txt, `clickable "Reports"`), "menu:Reports"},
		{refFor(t, txt, `clickable "Settings"`), "added:Settings"},
		{refFor(t, txt, `heading "Heading three"`), "h3:Heading three"},
		{refFor(t, txt, `row "34567 Acme LLC Open"`), "row:"},
		{refFor(t, txt, `cell "Closed"`), "cell:Closed"},
		{refFor(t, txt, `columnheader "Policy"`), "th:Policy"},
		{"text=Lookup", "menu:Lookup"},
		{"text=Heading three", "h3:Heading three"},
		{"text=34567", "row:34567"},
		{"text=34567 Acme LLC Open", "row:"},
		{"text=Closed", "cell:Closed"},
		{"text=Pune", "whole:Pune"}, // the middle of the table is another row
		{"text=M-3", "whole:M-3"},
		{"text=Second item", "list:Second item"},
		{"text=Go up", "nav:Go up"},
		{"text=Saved for later", "dialog:Saved for later"},
		{`role=row[name="34567 Acme LLC Open"]`, "row:"},
	} {
		mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: c.target}, Common: Common{Observe: "none"}}))
		var got string
		if evalIso(t, p, `() => document.getElementById('log').textContent`, &got); !strings.HasPrefix(got, c.log) {
			t.Errorf("a click on %s reached %q, want %q", c.target, got, c.log)
		}
	}
	// A part of what a whole table says is no text to click: its middle is some other row.
	if r := p.Click(ctx, ClickOptions{Locator: Locator{Target: "text=Pune P"}, Common: Common{TimeoutMS: 200}}); r.Error == nil {
		t.Error("text= with a part of a table's text clicked the table")
	}
}

// The name an element gets from its text shows no part of a secret in it: not where the name is
// shortened, nor when the page has the value in pieces.
func TestClickableNamesAreMasked(t *testing.T) {
	key := func(b int64) snapshot.NodeKey { return snapshot.NodeKey{FrameID: "F", LoaderID: "L", Backend: b} }
	const url = "https://own.test/settings"
	for what, texts := range map[string][]string{
		"shortened": {strings.Repeat("a", 77) + " 7310 and more"},
		"in pieces": {"code", "7", "3", "1", "0"},
	} {
		for _, role := range []string{"row", "generic"} {
			for _, mode := range []snapshot.Mode{snapshot.Interactive, snapshot.Full} {
				p, _ := ownPage()
				n := &snapshot.Node{Key: key(2), Role: role, Visible: true, Interactive: true, Clickable: true, TextNamed: true}
				for i, s := range texts {
					cell := &snapshot.Node{Key: key(int64(10 + 2*i)), Role: "cell", Visible: true, Parent: n}
					cell.Children = []*snapshot.Node{{Key: key(int64(11 + 2*i)), Role: "StaticText", Name: s, Visible: true, Parent: cell}}
					n.Children = append(n.Children, cell)
				}
				n.Name = n.Text()
				root := &snapshot.Node{Key: key(1), Role: "RootWebArea", Visible: true, Children: []*snapshot.Node{n}}
				n.Parent = root
				tr := &snapshot.Tree{Root: root, URL: url, Docs: []snapshot.Doc{{FrameID: "F", LoaderID: "L", URL: url, SessionID: "S"}}}
				p.scrubTree(tr, true)
				got := snapshot.Render(tr, snapshot.NewRegistry(), snapshot.RenderOptions{Seq: 1, Mode: mode}).Text(snapshot.TextOptions{}).Text
				if strings.Contains(got, "7") || strings.Contains(got, "31") {
					t.Errorf("%s, %s, %s: a part of the secret is shown:\n%s", what, role, mode, got)
				}
			}
		}
	}
}
