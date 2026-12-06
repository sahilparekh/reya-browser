package page

import (
	"slices"
	"testing"

	"github.com/chromedp/cdproto/domsnapshot"
	"github.com/sahilparekh/reya-browser/internal/input"
)

func TestExplained(t *testing.T) {
	cases := []struct {
		name               string
		before, typed, now string
		rich, want         bool
	}{
		{"typed into an empty field", "", "hello", "hello", false, true},
		{"nothing typed, nothing there", "", "", "", false, true},
		{"appended to known text", "abc", "de", "abcde", false, true},
		{"put inside known text", "abcd", "X", "abXcd", false, true},
		{"a part taken out by a deleting key", "abcdef", "", "abef", false, true},
		{"a selection replaced", "abcdef", "X", "aXf", false, true},
		{"only some of the typed characters kept", "", "123456", "1234", false, true},
		{"a piece from inside what was typed", "", "123456", "345", false, true},
		{"the page completed the typed text", "", "R", "Rev1ew-Host", false, false},
		{"the page completed after known text", "ab", "c", "abcd", false, false},
		{"the page put other text in place", "", "hello", "ev1ew-Host-Secret", false, false},
		{"the page put text in front", "abc", "d", "Zabcd", false, false},
		{"text appeared with nothing typed", "", "", "x", false, false},
		{"text appeared around a deletion", "abc", "", "abZ", false, false},
		{"upper case of what was typed", "", "loud words", "LOUD WORDS", false, true},
		{"digits in groups", "", "4111111111111111", "4111 1111 1111 1111", false, true},
		{"a mask's separators", "", "5551234567", "(555) 123-4567", false, true},
		{"groups after an append", "4111 11", "11", "4111 1111", false, true},
		{"digits the page appended", "", "12", "12.00", false, false},
		{"a letter the page added inside the format", "", "abcd", "AB-x-CD", false, false},
		{"only separators left", "", "ab", "--", false, true},
		{"rich text with line breaks", "one two", "three", "one\ntwo three", true, true},
		{"rich text with other words", "one two", "three", "one two four", true, false},
	}
	for _, c := range cases {
		if got := explained(c.before, c.typed, c.now, c.rich); got != c.want {
			t.Errorf("%s: explained(%q, %q, %q, %v) = %v, want %v", c.name, c.before, c.typed, c.now, c.rich, got, c.want)
		}
	}
}

func TestOwnText(t *testing.T) {
	cases := []struct {
		got, expect string
		want        bool
	}{
		{"hello", "hello", true},
		{"hell", "hello", true}, // a length limit kept the start
		{"HELLO", "hello", true},
		{"4111 1111", "41111111", true},
		{"hello there", "hello", false},
		{"ev1ew-Host", "hello", false},
		{"", "hello", true},
		{"12.00", "12", false},
	}
	for _, c := range cases {
		if got := ownText(c.got, c.expect); got != c.want {
			t.Errorf("ownText(%q, %q) = %v, want %v", c.got, c.expect, got, c.want)
		}
	}
}

func TestChordKind(t *testing.T) {
	cases := map[string]string{
		"a": lockText, "Shift+A": lockText, "7": lockText, "Space": lockSpace,
		"Backspace": lockText, "Delete": lockText, "Control+Backspace": lockText, "Alt+Delete": lockText, "Insert": lockText,
		"ArrowLeft": lockMove, "Home": lockMove, "PageDown": lockMove, "F2": lockMove,
		"Control+A": lockMove, "Meta+K": lockMove, "Control+Enter": lockMove, "Shift+Enter": lockMove,
	}
	for keys, want := range cases {
		c, err := input.ParseChord(keys, input.HostPlatform)
		if err != nil {
			t.Fatalf("%s: %v", keys, err)
		}
		if got := chordKind(c); got != want {
			t.Errorf("chordKind(%s) = %q, want %q", keys, got, want)
		}
	}
}

// In a tab under the secret rules a screenshot covers the inputs that hold text and the
// editable elements, and leaves the controls that hold none as they are.
func TestScreenshotFieldsUnderRules(t *testing.T) {
	strs := []string{"", "type", "text", "checkbox", "on", "typed words", "submit", "Save", "contenteditable", "true", "false",
		"role", "textbox", "searchbox presentation", "button", "range", "5"}
	ix := func(s string) domsnapshot.StringIndex {
		for i, v := range strs {
			if v == s {
				return domsnapshot.StringIndex(i)
			}
		}
		t.Fatalf("no string %q", s)
		return 0
	}
	attrs := func(kv ...string) domsnapshot.ArrayOfStrings {
		var out domsnapshot.ArrayOfStrings
		for _, s := range kv {
			out = append(out, int64(ix(s)))
		}
		return out
	}
	d := &domsnapshot.DocumentSnapshot{Nodes: &domsnapshot.NodeTreeSnapshot{
		Attributes: []domsnapshot.ArrayOfStrings{
			attrs("type", "text"),                   // 0: a text input that holds text
			attrs("type", "checkbox"),               // 1: a check box (its value is "on")
			attrs("type", "submit"),                 // 2: a button with a caption
			attrs(),                                 // 3: an input without a type
			attrs("contenteditable", "true"),        // 4
			attrs("contenteditable", "false"),       // 5
			attrs("role", "textbox"),                // 6
			attrs("role", "searchbox presentation"), // 7
			attrs("role", "button"),                 // 8
			attrs("type", "range"),                  // 9
			attrs("type", "text"),                   // 10: empty
		},
		InputValue: &domsnapshot.RareStringData{
			Index: []int64{0, 1, 2, 3, 9, 10},
			Value: []domsnapshot.StringIndex{ix("typed words"), ix("on"), ix("Save"), ix("typed words"), ix("5"), ix("")},
		},
	}}
	if got, want := filledFields(d, strs), []int{0, 3}; !equalInts(got, want) {
		t.Errorf("filledFields = %v, want %v", got, want)
	}
	if got, want := editableHosts(d, strs), []int{4, 6, 7}; !equalInts(got, want) {
		t.Errorf("editableHosts = %v, want %v", got, want)
	}
	// With the computed style that says an element's content can be edited: the outermost
	// such element is a host too, whatever its attributes say (a style sheet, design mode).
	strs = append(strs, "read-only", "read-write", "read-write-plaintext-only")
	d.Nodes.ParentIndex = []int64{-1, 0, 0, 0, 0, 0, 0, 0, 0, 8, 9}
	d.Layout = &domsnapshot.LayoutTreeSnapshot{
		NodeIndex: []int64{0, 4, 8, 9, 10, 2},
		Styles: []domsnapshot.ArrayOfStrings{{int64(ix("read-only"))}, {int64(ix("read-write"))}, {int64(ix("read-write"))},
			{int64(ix("read-write"))}, {int64(ix("read-write"))}, {int64(ix("read-write-plaintext-only"))}},
	}
	got := editableHosts(d, strs)
	slices.Sort(got)
	if want := []int{2, 4, 4, 6, 7, 8}; !equalInts(got, want) {
		t.Errorf("editableHosts with styles = %v, want %v", got, want)
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
