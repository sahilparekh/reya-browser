package page

import (
	"slices"
	"testing"

	"github.com/chromedp/cdproto/domsnapshot"
)

// factsOf reads rendered text, laid-out iframes and password inputs, and every script's src.
func TestFactsOf(t *testing.T) {
	strs := []string{"https://app.test/p/", "BODY", "SCRIPT", "src", "/js/a.js", "IFRAME", "https://frames.test/c",
		"INPUT", "type", "password", "#text", "Hello", "world", "IFRAME", "/hidden"}
	si := func(i int) domsnapshot.StringIndex { return domsnapshot.StringIndex(i) }
	d := &domsnapshot.DocumentSnapshot{
		DocumentURL: si(0), BaseURL: si(0),
		Nodes: &domsnapshot.NodeTreeSnapshot{
			ParentIndex: []int64{-1, 0, 0, 0, 0, 0, 0},
			NodeType:    []int64{1, 1, 1, 1, 3, 3, 1},
			NodeName:    []domsnapshot.StringIndex{si(1), si(2), si(5), si(7), si(10), si(10), si(13)},
			Attributes:  []domsnapshot.ArrayOfStrings{nil, {3, 4}, {3, 6}, {8, 9}, nil, nil, {3, 14}},
		},
		Layout: &domsnapshot.LayoutTreeSnapshot{
			NodeIndex: []int64{0, 2, 3, 4, 5, 6},
			Bounds:    []domsnapshot.Rectangle{{0, 0, 800, 600}, {0, 0, 300, 150}, {0, 0, 200, 30}, {0, 0, 50, 10}, {0, 0, 50, 10}, {0, 0, 0, 0}},
			Text:      []domsnapshot.StringIndex{-1, -1, -1, si(11), si(12), -1},
		},
	}
	var f Facts
	factsOf(&f, d, strs)
	if f.Text != "Hello world" || !f.PasswordField {
		t.Errorf("facts: %+v", f)
	}
	if !slices.Equal(f.ScriptURLs, []string{"https://app.test/js/a.js"}) || !slices.Equal(f.FrameURLs, []string{"https://frames.test/c"}) {
		t.Errorf("urls: %v %v", f.ScriptURLs, f.FrameURLs)
	}
}
