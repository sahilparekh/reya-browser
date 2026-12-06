package page

import (
	"testing"

	"github.com/sahilparekh/reya-browser/internal/input"
)

func TestUndoChord(t *testing.T) {
	cases := []struct {
		keys string
		plat input.Platform
		want bool
	}{
		{"Control+Z", "linux", true},
		{"Control+Shift+Z", "linux", true},
		{"Control+Y", "windows", true},
		{"Meta+Z", "darwin", true},
		{"Meta+Shift+Z", "darwin", true},
		{"Alt+Backspace", "windows", true},
		{"Alt+Backspace", "darwin", false}, // a word deletion there, refused in a locked field anyway
		{"Z", "linux", false},
		{"Backspace", "linux", false},
		{"Enter", "darwin", false},
	}
	for _, c := range cases {
		ch, err := input.ParseChord(c.keys, c.plat)
		if err != nil {
			t.Fatalf("%s: %v", c.keys, err)
		}
		if got := undoChord(ch, c.plat); got != c.want {
			t.Errorf("undoChord(%s on %s) = %v, want %v", c.keys, c.plat, got, c.want)
		}
	}
}
