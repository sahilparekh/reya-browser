package page

import (
	"slices"
	"strings"
	"testing"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/domsnapshot"
)

// snapDoc builds a snapshot document from (parent, type, value) rows; backend ids are index+100.
func snapDoc(strs *[]string, rows [][3]any) *domsnapshot.DocumentSnapshot {
	nt := &domsnapshot.NodeTreeSnapshot{}
	idx := func(s string) domsnapshot.StringIndex {
		if s == "" {
			return -1
		}
		*strs = append(*strs, s)
		return domsnapshot.StringIndex(len(*strs) - 1)
	}
	for i, r := range rows {
		nt.ParentIndex = append(nt.ParentIndex, int64(r[0].(int)))
		nt.NodeType = append(nt.NodeType, int64(r[1].(int)))
		nt.NodeValue = append(nt.NodeValue, idx(r[2].(string)))
		nt.BackendNodeID = append(nt.BackendNodeID, cdproto.BackendNodeID(i+100))
	}
	return &domsnapshot.DocumentSnapshot{Nodes: nt}
}

// The nodes painted over for a known secret: a text node that holds it, the smallest element
// whose text holds it when markup splits it, an input whose value holds it, and a join inside a
// long element that no child holds alone.
func TestTextMatches(t *testing.T) {
	const secret = "Sup3r-Secret-Value"
	mask := func(s string) string { return strings.ReplaceAll(s, secret, "[secret]") }
	var strs []string
	long := strings.Repeat("filler text ", 500) // over the whole-text limit
	doc := snapDoc(&strs, [][3]any{
		{-1, 9, ""},              // 0 document
		{0, 1, ""},               // 1 html
		{1, 1, ""},               // 2 body
		{2, 1, ""},               // 3 p (split secret)
		{3, 3, "Key: Sup3r-"},    // 4
		{3, 1, ""},               // 5 b
		{5, 3, "Secret"},         // 6
		{3, 3, "-Value!"},        // 7
		{2, 1, ""},               // 8 p (whole secret)
		{8, 3, "x " + secret},    // 9
		{2, 1, ""},               // 10 input
		{2, 1, ""},               // 11 div long
		{11, 3, long + "Sup3r"},  // 12
		{11, 3, "-Secret-Value"}, // 13
		{2, 1, ""},               // 14 p nothing
		{14, 3, "harmless"},      // 15
	})
	strs = append(strs, "typed "+secret)
	doc.Nodes.InputValue = &domsnapshot.RareStringData{Index: []int64{10}, Value: []domsnapshot.StringIndex{domsnapshot.StringIndex(len(strs) - 1)}}
	got := textMatches(doc, strs, mask)
	// A masker that also changes one of the pieces on its own: the paragraph that joins the
	// whole value is still flagged, and so is the piece.
	frag := func(s string) string { return strings.ReplaceAll(mask(s), "Sup3r-", "[frag]") }
	if g := textMatches(doc, strs, frag); !slices.Contains(g, 3) || !slices.Contains(g, 4) {
		t.Errorf("with a masker that changes a piece: %v", g)
	}
	ids := func(is ...int) []int { return is }
	for _, want := range ids(3, 9, 10, 11) {
		if !slices.Contains(got, want) {
			t.Errorf("node %d not flagged; got %v", want, got)
		}
	}
	for _, not := range ids(0, 1, 2, 4, 6, 7, 8, 14, 15) {
		if slices.Contains(got, not) {
			t.Errorf("node %d flagged; got %v", not, got)
		}
	}
}

// What is rendered but is no text node is matched too: an attribute (a placeholder, or what
// CSS attr() draws), the generated text of a pseudo element, alone or joined with its
// neighbours, and any text of the layout.
func TestRenderedMatches(t *testing.T) {
	const secret = "Sup3r-Secret-Value"
	mask := func(s string) string { return strings.ReplaceAll(s, secret, "[secret]") }
	var strs []string
	doc := snapDoc(&strs, [][3]any{
		{-1, 9, ""},        // 0 document
		{0, 1, ""},         // 1 body
		{1, 1, ""},         // 2 input with a placeholder
		{1, 1, ""},         // 3 p with ::after drawing the whole value
		{3, 1, ""},         // 4 ::after
		{1, 1, ""},         // 5 p: text joined with ::after
		{5, 3, "Sup3r-"},   // 6
		{5, 1, ""},         // 7 ::after
		{1, 1, ""},         // 8 p harmless, with a harmless attribute
		{8, 3, "harmless"}, // 9
		{1, 1, ""},         // 10 element laid out with text not in the DOM
	})
	str := func(v string) int64 { strs = append(strs, v); return int64(len(strs) - 1) }
	nt := doc.Nodes
	nt.Attributes = make([]domsnapshot.ArrayOfStrings, len(nt.ParentIndex))
	nt.Attributes[2] = domsnapshot.ArrayOfStrings{str("placeholder"), str("x " + secret)}
	nt.Attributes[8] = domsnapshot.ArrayOfStrings{str("title"), str("fine"), str("data-x"), str("")}
	nt.PseudoType = &domsnapshot.RareStringData{Index: []int64{4, 7}, Value: []domsnapshot.StringIndex{domsnapshot.StringIndex(str("after")), domsnapshot.StringIndex(str("after"))}}
	doc.Layout = &domsnapshot.LayoutTreeSnapshot{
		NodeIndex: []int64{4, 7, 9, 10},
		Text: []domsnapshot.StringIndex{domsnapshot.StringIndex(str(secret)), domsnapshot.StringIndex(str("Secret-Value")),
			domsnapshot.StringIndex(str("harmless")), domsnapshot.StringIndex(str("<" + secret + ">"))},
	}
	got := renderedMatches(doc, strs, mask)
	for _, want := range []int{2, 4, 5, 10} {
		if !slices.Contains(got, want) {
			t.Errorf("node %d not flagged; got %v", want, got)
		}
	}
	for _, not := range []int{0, 1, 3, 6, 7, 8, 9} {
		if slices.Contains(got, not) {
			t.Errorf("node %d flagged; got %v", not, got)
		}
	}
	if !slices.IsSorted(got) || len(slices.Compact(slices.Clone(got))) != len(got) {
		t.Errorf("not sorted and unique: %v", got)
	}
}
