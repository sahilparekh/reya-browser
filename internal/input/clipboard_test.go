package input

import "testing"

// Every spelling of copy, cut and paste is recognised on every platform, and nothing else is.
func TestClipboardOp(t *testing.T) {
	for _, p := range []Platform{"darwin", "linux", "windows"} {
		for keys, want := range map[string]string{
			"Control+C": "copy", "Meta+C": "copy", "ControlOrMeta+C": "copy", "Control+Shift+C": "copy", "Control+c": "copy",
			"Control+Insert": "copy",
			"Control+X":      "cut", "Meta+X": "cut", "ControlOrMeta+X": "cut", "Shift+Delete": "cut",
			"Control+V": "paste", "Meta+V": "paste", "Meta+Alt+Shift+V": "paste", "Shift+Insert": "paste", "Control+Shift+Insert": "paste",
			"C": "", "c": "", "Control+A": "", "ControlOrMeta+A": "", "Delete": "", "Insert": "", "Enter": "", "Alt+C": "",
		} {
			c, err := ParseChord(keys, p)
			if err != nil {
				t.Fatalf("%s: %v", keys, err)
			}
			if got := ClipboardOp(c, p); got != want {
				t.Errorf("%s on %s: %q, want %q", keys, p, got, want)
			}
		}
	}
}
