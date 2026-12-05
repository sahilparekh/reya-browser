package input

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func TestParseChord(t *testing.T) {
	cases := []struct {
		in, plat, want string
	}{
		{"Enter", "linux", "Enter"},
		{"enter", "linux", "Enter"},
		{"a", "linux", "a"},
		{"A", "linux", "Shift+A"},
		{"Control+Shift+K", "linux", "Control+Shift+K"},
		{"ctrl+shift+k", "linux", "Control+Shift+K"},
		{"ControlOrMeta+A", "darwin", "Meta+a"},
		{"ControlOrMeta+A", "linux", "Control+a"},
		{"Shift++", "linux", "Shift++"},
		{"+", "linux", "Shift++"},
		{"Control++", "linux", "Control+Shift++"},
		{"!", "linux", "Shift+!"},
		{"Space", "linux", "Space"},
		{"esc", "linux", "Escape"},
		{"Cmd+Z", "darwin", "Meta+z"},
		{"F5", "linux", "F5"},
		{"PageDown", "linux", "PageDown"},
	}
	for _, c := range cases {
		ch, err := ParseChord(c.in, Platform(c.plat))
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if got := ch.String(); got != c.want {
			t.Errorf("%q on %s = %q, want %q", c.in, c.plat, got, c.want)
		}
	}
	for _, bad := range []string{"", "Entr", "Control+Nope", "Hyper+A"} {
		_, err := ParseChord(bad, "linux")
		if action.CodeOf(err) != action.CodeKeyUnknown {
			t.Errorf("%q: err %v", bad, err)
		}
	}
	_, err := ParseChord("Entr", "linux")
	if e := action.AsError(err); e.Hint == "" || !strings.Contains(e.Hint, "Enter") {
		t.Errorf("no suggestion: %+v", e)
	}
}

func TestParseKeys(t *testing.T) {
	cases := map[string]string{
		"ArrowDown ArrowDown Enter": "[ArrowDown ArrowDown Enter]",
		"a,b":                       "[a b]",
		",":                         "[,]",
		"Shift+, Tab":               "[Shift+< Tab]",
		" ":                         "[Space]",
	}
	for in, want := range cases {
		cs, err := ParseKeys(in, "linux")
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		var names []string
		for _, c := range cs {
			names = append(names, c.String())
		}
		if got := fmt.Sprint(names); got != want {
			t.Errorf("%q = %s, want %s", in, got, want)
		}
	}
}

func TestSelectAllAndEditCommands(t *testing.T) {
	mac, _ := ParseChord("Meta+A", "darwin")
	lin, _ := ParseChord("Control+A", "linux")
	if !mac.IsSelectAll("darwin") || mac.IsSelectAll("linux") || !lin.IsSelectAll("linux") || lin.IsSelectAll("darwin") {
		t.Error("IsSelectAll")
	}
	if got := EditCommands(mac, "darwin"); fmt.Sprint(got) != "[selectAll]" {
		t.Errorf("mac select-all commands %v", got)
	}
	if got := EditCommands(mac, "linux"); got != nil {
		t.Errorf("linux commands %v", got)
	}
	bs, _ := ParseChord("Alt+Backspace", "darwin")
	if got := EditCommands(bs, "darwin"); fmt.Sprint(got) != "[deleteWordBackward]" {
		t.Errorf("Alt+Backspace %v", got)
	}
}

func TestKeymap(t *testing.T) {
	for r, want := range map[rune]string{'a': "KeyA", 'A': "KeyA", '1': "Digit1", '!': "Digit1", ' ': "Space", '\n': "Enter", '?': "Slash"} {
		k, _, ok := CharKey(r)
		if !ok || k.Code != want {
			t.Errorf("CharKey(%q) = %+v %v", r, k, ok)
		}
	}
	if _, shift, _ := CharKey('A'); !shift {
		t.Error("A needs Shift")
	}
	if _, _, ok := CharKey('é'); ok {
		t.Error("é is not on a US keyboard")
	}
	if k, ok := LookupKey("return"); !ok || k.Key != "Enter" {
		t.Errorf("alias return: %+v", k)
	}
	if s := SuggestKeys("Escpe"); len(s) == 0 || s[0] != "Escape" {
		t.Errorf("suggest %v", s)
	}
}

func TestParseMods(t *testing.T) {
	m, err := ParseMods([]string{"Shift", "ControlOrMeta"}, "darwin")
	if err != nil || m != ModShift|ModMeta {
		t.Errorf("%v %v", m, err)
	}
	if _, err := ParseMods([]string{"Hyper"}, "linux"); action.CodeOf(err) != action.CodeInvalidArgs {
		t.Errorf("unknown modifier: %v", err)
	}
}

func TestQuad(t *testing.T) {
	q := Quad{10, 20, 110, 20, 110, 70, 10, 70}
	if c := q.Center(); c != (Point{60, 45}) {
		t.Errorf("center %v", c)
	}
	if a := q.Area(); a != 5000 {
		t.Errorf("area %v", a)
	}
	if x, y, w, h := q.Bounds(); x != 10 || y != 20 || w != 100 || h != 50 {
		t.Errorf("bounds %v %v %v %v", x, y, w, h)
	}
	if p := NoTiming.Path(NoTiming{}, Point{0, 0}, Point{10, 10}, 5); len(p) != 5 || p[4] != (Point{10, 10}) {
		t.Errorf("path %v", p)
	}
}
