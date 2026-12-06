package page

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// ownPage is a page that typed a short stored value and a one-time code, with an output
// masker that replaces nothing and records what it was given, and one place (own.test) where
// the stored value may be shown as a label.
func ownPage() (*Page, *[]string) {
	var seen []string
	note := func(s string) string { seen = append(seen, s); return s }
	p := &Page{secrets: map[snapshot.NodeKey]bool{}, secretVals: map[string]string{}, secretCodes: map[string]bool{}, sd: newSecretDocs(),
		o: Options{
			Mask:     note,
			MaskFrom: func(_ []string, s string) string { return note(s) },
			OwnFrom: func(from []string, name string) bool {
				return name == "PIN" && len(from) == 1 && strings.HasPrefix(from[0], "https://own.test/")
			},
		}}
	p.rememberSecret("7310", "PIN", "stored")
	p.rememberSecret("246810", "OTP", SecretCode)
	return p, &seen
}

// A value typed in a page is replaced by its label, wherever it stands in a text, only in text
// of a place where its secret may be shown. In the text of any other place the page engine
// replaces nothing: a label there would tell which of the texts that place wrote is the value.
// The output masker reads every text first, as the page has it. A one-time code is replaced
// everywhere.
func TestTypedValueIsLabelledOnlyWhereItsSecretMayShow(t *testing.T) {
	p, seen := ownPage()
	if got := p.MaskFrom([]string{"https://own.test/settings"}, "pin x7310x, code 246810"); got != "pin x[secret:PIN]x, code [secret:OTP]" {
		t.Errorf("on the secret's own site: %q", got)
	}
	if got := p.MaskFrom([]string{"https://other.test/list"}, "x7309x x7310x x7311x 246810"); got != "x7309x x7310x x7311x [secret:OTP]" {
		t.Errorf("on another site: %q", got)
	}
	// A frame of the secret's own site inside a page of another site: that page can send the
	// frame anywhere, so the text is told with it and is not the own site's alone.
	if got := p.MaskFrom([]string{"https://own.test/settings", "above:https://other.test/"}, "x7310x"); got != "x7310x" {
		t.Errorf("in a frame of the own site held by another site: %q", got)
	}
	if got := p.maskUnknown("x7310x"); got != "x7310x" {
		t.Errorf("in a place that is not known: %q", got)
	}
	if got := p.Mask("x7310x"); got != "x7310x" {
		t.Errorf("with no address, when the page the tab shows is not the secret's own: %q", got)
	}
	for _, s := range *seen {
		if strings.Contains(s, "[secret") {
			t.Errorf("the output masker was given text already replaced: %q", s)
		}
	}
	if len(*seen) != 5 {
		t.Errorf("the output masker read %d texts, want 5", len(*seen))
	}
}

// The same holds for what hides an element by the value it holds: an element of another
// site's document that holds a typed value is left to the output masker like the texts around
// it, and one of the secret's own site is shown like a password.
func TestElementHoldingATypedValueIsHiddenOnlyWhereItsSecretMayShow(t *testing.T) {
	for _, c := range []struct {
		url    string
		hidden bool
	}{{"https://own.test/settings", true}, {"https://other.test/list", false}} {
		p, _ := ownPage()
		pick := &snapshot.Node{Key: snapshot.NodeKey{FrameID: "F", LoaderID: "L", Backend: 2}, Tag: "SELECT", Role: "combobox", Value: "7310"}
		text := &snapshot.Node{Key: snapshot.NodeKey{FrameID: "F", LoaderID: "L", Backend: 3}, Role: "StaticText", Name: "x7310x"}
		root := &snapshot.Node{Key: snapshot.NodeKey{FrameID: "F", LoaderID: "L", Backend: 1}, Role: "RootWebArea", Children: []*snapshot.Node{pick, text}}
		pick.Parent, text.Parent = root, root
		tr := &snapshot.Tree{Root: root, URL: c.url, Docs: []snapshot.Doc{{FrameID: "F", LoaderID: "L", URL: c.url, SessionID: "S"}}}
		p.scrubTree(tr, true)
		if pick.Password != c.hidden {
			t.Errorf("%s: element holding the value hidden = %v, want %v", c.url, pick.Password, c.hidden)
		}
		if labelled := strings.Contains(text.Name, "[secret:PIN]"); labelled != c.hidden {
			t.Errorf("%s: text holding the value = %q", c.url, text.Name)
		}
		if !c.hidden && (pick.Value != "7310" || text.Name != "x7310x") {
			t.Errorf("%s: the texts of another site were changed: %q, %q", c.url, pick.Value, text.Name)
		}
	}
}
