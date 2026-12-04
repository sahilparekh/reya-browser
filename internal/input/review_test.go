package input

import (
	"strings"
	"testing"
)

// Every key we define has a code and virtual key code, and every chord
// parses back from its own String().
func TestReviewChordRoundTrip(t *testing.T) {
	for _, p := range []Platform{"darwin", "linux"} {
		for name, k := range keys {
			if k.Code == "" || k.KeyCode == 0 {
				t.Errorf("%q has no code/keycode: %+v", name, k)
			}
			if k.Location != 0 {
				continue // a modifier key alone is parsed as a modifier when others are held
			}
			for _, m := range []Mods{0, ModShift, ModCtrl, ModAlt | ModShift, ModCtrl | ModShift | ModAlt} {
				c := Chord{Mods: m, Key: k}
				got, err := ParseChord(c.String(), p)
				if err != nil {
					t.Errorf("%s: ParseChord(%q): %v", p, c.String(), err)
					continue
				}
				if got.Mods != m || got.Key.Code != k.Code {
					t.Errorf("%s: %q parsed to %v %v", p, c.String(), got.Mods, got.Key.Code)
				}
			}
		}
	}
}

// Select-all is recognised per platform only with the right modifier.
func TestReviewSelectAllPlatforms(t *testing.T) {
	for _, tc := range []struct {
		in   string
		p    Platform
		want bool
	}{
		{"ControlOrMeta+A", "darwin", true}, {"ControlOrMeta+A", "linux", true},
		{"Meta+a", "darwin", true}, {"Control+a", "darwin", false}, {"Control+A", "linux", true},
		{"Meta+A", "linux", false}, {"Control+Shift+A", "linux", false}, {"A", "linux", false},
	} {
		c, err := ParseChord(tc.in, tc.p)
		if err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if got := c.IsSelectAll(tc.p); got != tc.want {
			t.Errorf("%s on %s: IsSelectAll=%v", tc.in, tc.p, got)
		}
	}
}

// A shortcut chord types nothing: with Control/Alt/Meta held the key event
// carries no text, with Shift only it carries the shifted character.
func TestReviewKeyParamsText(t *testing.T) {
	d := &Plain{Platform: "linux"}
	c, _ := ParseChord("Control+c", "linux")
	if p := d.keyParams(c, true); p.Text != "" || p.Type != "rawKeyDown" {
		t.Errorf("Control+c: %+v", p)
	}
	c, _ = ParseChord("Shift+a", "linux")
	if p := d.keyParams(c, true); p.Text != "A" || p.Key != "A" || p.Code != "KeyA" {
		t.Errorf("Shift+a: %+v", p)
	}
	c, _ = ParseChord("Enter", "linux")
	if p := d.keyParams(c, true); p.Text != "\r" {
		t.Errorf("Enter: %+v", p)
	}
}

func FuzzReviewParseKeys(f *testing.F) {
	for _, s := range []string{"Enter", "Ctrl+Shift+k", "ControlOrMeta+A", "ArrowDown ArrowDown Enter", "a,b c", "+", "++", "Control++", "Shift+", " ", "F13", "\x00", "Meta+Meta", "Control+Control+a", "é", "Ctrl+é"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, p := range []Platform{"darwin", "linux"} {
			cs, err := ParseKeys(s, p)
			if err != nil {
				if !strings.Contains(err.Error(), "") {
					t.Fatal("unreachable")
				}
				continue
			}
			for _, c := range cs {
				if c.Key.Code == "" {
					t.Fatalf("%q parsed to a key with no code: %+v", s, c)
				}
				// every parsed chord must re-parse from its canonical form
				if _, err := ParseChord(c.String(), p); err != nil {
					t.Fatalf("%q -> %q does not re-parse: %v", s, c.String(), err)
				}
				_ = EditCommands(c, p)
			}
		}
	})
}
