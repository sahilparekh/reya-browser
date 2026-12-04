package input

import (
	"runtime"
	"sort"
	"strings"
	"unicode"
)

// KeyDef describes one key of a US keyboard layout as the DOM reports it.
type KeyDef struct {
	// Key is the DOM key value without Shift ("a", "Enter", "1").
	Key string
	// ShiftKey is the key value with Shift held ("A", "!"); empty if Shift
	// does not change it.
	ShiftKey string
	// Code is the physical key ("KeyA", "Enter", "Digit1").
	Code string
	// KeyCode is the Windows virtual key code.
	KeyCode int64
	// Text is the character the key types without Shift ("a", "\r"); empty
	// for keys that type nothing.
	Text string
	// ShiftText is the character typed with Shift held.
	ShiftText string
	// Location is 1 for left modifiers, 2 for right ones, 3 for the keypad.
	Location int64
}

// Printable reports whether the key types a character (with the given
// modifiers).
func (k KeyDef) Printable() bool { return k.Text != "" }

// keys maps every key name we accept (canonical DOM names and single
// characters) to its definition.
var keys = map[string]KeyDef{}

// chars maps a character to the key that types it and whether Shift is needed.
var chars = map[rune]struct {
	def   KeyDef
	shift bool
}{}

func addKey(k KeyDef) {
	keys[k.Key] = k
	if k.Text != "" {
		for _, r := range k.Text {
			if _, ok := chars[r]; !ok {
				chars[r] = struct {
					def   KeyDef
					shift bool
				}{k, false}
			}
		}
	}
	if k.ShiftText != "" {
		for _, r := range k.ShiftText {
			if _, ok := chars[r]; !ok {
				chars[r] = struct {
					def   KeyDef
					shift bool
				}{k, true}
			}
		}
	}
}

func init() {
	for c := 'a'; c <= 'z'; c++ {
		up := unicode.ToUpper(c)
		addKey(KeyDef{Key: string(c), ShiftKey: string(up), Code: "Key" + string(up), KeyCode: int64(up),
			Text: string(c), ShiftText: string(up)})
	}
	shifted := ")!@#$%^&*("
	for d := '0'; d <= '9'; d++ {
		s := string(shifted[d-'0'])
		addKey(KeyDef{Key: string(d), ShiftKey: s, Code: "Digit" + string(d), KeyCode: int64(d), Text: string(d), ShiftText: s})
	}
	punct := []struct {
		key, shift, code string
		kc               int64
	}{
		{"-", "_", "Minus", 189}, {"=", "+", "Equal", 187}, {"[", "{", "BracketLeft", 219},
		{"]", "}", "BracketRight", 221}, {"\\", "|", "Backslash", 220}, {";", ":", "Semicolon", 186},
		{"'", "\"", "Quote", 222}, {",", "<", "Comma", 188}, {".", ">", "Period", 190},
		{"/", "?", "Slash", 191}, {"`", "~", "Backquote", 192},
	}
	for _, p := range punct {
		addKey(KeyDef{Key: p.key, ShiftKey: p.shift, Code: p.code, KeyCode: p.kc, Text: p.key, ShiftText: p.shift})
	}
	named := []KeyDef{
		{Key: "Enter", Code: "Enter", KeyCode: 13, Text: "\r"},
		{Key: "Tab", Code: "Tab", KeyCode: 9},
		{Key: " ", Code: "Space", KeyCode: 32, Text: " ", ShiftText: " "},
		{Key: "Backspace", Code: "Backspace", KeyCode: 8},
		{Key: "Delete", Code: "Delete", KeyCode: 46},
		{Key: "Escape", Code: "Escape", KeyCode: 27},
		{Key: "ArrowLeft", Code: "ArrowLeft", KeyCode: 37},
		{Key: "ArrowUp", Code: "ArrowUp", KeyCode: 38},
		{Key: "ArrowRight", Code: "ArrowRight", KeyCode: 39},
		{Key: "ArrowDown", Code: "ArrowDown", KeyCode: 40},
		{Key: "Home", Code: "Home", KeyCode: 36},
		{Key: "End", Code: "End", KeyCode: 35},
		{Key: "PageUp", Code: "PageUp", KeyCode: 33},
		{Key: "PageDown", Code: "PageDown", KeyCode: 34},
		{Key: "Insert", Code: "Insert", KeyCode: 45},
		{Key: "CapsLock", Code: "CapsLock", KeyCode: 20},
		{Key: "ContextMenu", Code: "ContextMenu", KeyCode: 93},
		{Key: "Shift", Code: "ShiftLeft", KeyCode: 16, Location: 1},
		{Key: "Control", Code: "ControlLeft", KeyCode: 17, Location: 1},
		{Key: "Alt", Code: "AltLeft", KeyCode: 18, Location: 1},
		{Key: "Meta", Code: "MetaLeft", KeyCode: 91, Location: 1},
	}
	for _, k := range named {
		addKey(k)
	}
	for i := 1; i <= 12; i++ {
		n := "F" + itoa(i)
		addKey(KeyDef{Key: n, Code: n, KeyCode: int64(111 + i)})
	}
	// Newline typed as a character means Enter.
	chars['\n'] = chars['\r']
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}

// aliases maps lower-case alternative names to canonical key names.
var aliases = map[string]string{
	"ctrl": "Control", "control": "Control", "cmd": "Meta", "command": "Meta", "meta": "Meta",
	"super": "Meta", "win": "Meta", "windows": "Meta", "os": "Meta",
	"alt": "Alt", "option": "Alt", "opt": "Alt", "shift": "Shift",
	"esc": "Escape", "escape": "Escape", "return": "Enter", "enter": "Enter",
	"del": "Delete", "delete": "Delete", "backspace": "Backspace", "bksp": "Backspace",
	"space": " ", "spacebar": " ", "tab": "Tab",
	"up": "ArrowUp", "down": "ArrowDown", "left": "ArrowLeft", "right": "ArrowRight",
	"arrowup": "ArrowUp", "arrowdown": "ArrowDown", "arrowleft": "ArrowLeft", "arrowright": "ArrowRight",
	"home": "Home", "end": "End", "pageup": "PageUp", "pagedown": "PageDown", "pgup": "PageUp", "pgdn": "PageDown",
	"insert": "Insert", "ins": "Insert", "capslock": "CapsLock", "contextmenu": "ContextMenu", "menu": "ContextMenu",
	"controlormeta": "ControlOrMeta", "plus": "+",
}

// LookupKey returns the definition of a key name (canonical or alias, case
// insensitive for names longer than one character) or a single character.
func LookupKey(name string) (KeyDef, bool) {
	if k, ok := keys[name]; ok {
		return k, true
	}
	if len([]rune(name)) == 1 {
		r := []rune(name)[0]
		if c, ok := chars[r]; ok {
			return c.def, true
		}
		return KeyDef{}, false
	}
	low := strings.ToLower(name)
	if a, ok := aliases[low]; ok {
		if k, ok := keys[a]; ok {
			return k, true
		}
	}
	for n, k := range keys {
		if strings.EqualFold(n, name) {
			return k, true
		}
	}
	return KeyDef{}, false
}

// CharKey returns the key that types r on a US layout and whether Shift is
// needed.
func CharKey(r rune) (KeyDef, bool, bool) {
	c, ok := chars[r]
	return c.def, c.shift, ok
}

// SuggestKeys returns up to three known key names closest to name.
func SuggestKeys(name string) []string {
	low := strings.ToLower(name)
	type cand struct {
		name string
		d    int
	}
	seen := map[string]bool{}
	var cs []cand
	add := func(n string) {
		if seen[n] || len(n) < 2 {
			return
		}
		seen[n] = true
		cs = append(cs, cand{n, editDistance(low, strings.ToLower(n))})
	}
	for n := range keys {
		add(n)
	}
	for _, n := range []string{"Control", "Meta", "Alt", "Shift", "ControlOrMeta", "Escape", "Space"} {
		add(n)
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].d != cs[j].d {
			return cs[i].d < cs[j].d
		}
		return cs[i].name < cs[j].name
	})
	var out []string
	for _, c := range cs {
		if len(out) == 3 || c.d > max(2, len(low)/2) {
			break
		}
		out = append(out, c.name)
	}
	return out
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

// nativeKeyCode is the native key code of k for the browser on this host
// (the browser runs where this binary does). On macOS it is left out: the
// browser there treats a key event with a native code as a real Cocoa key
// event, and after one that types no text (Shift, Backspace, arrows) it
// holds every later mouse event for seconds. Pages never see native codes.
// Elsewhere it is the Windows code, as before.
func nativeKeyCode(k KeyDef) int64 {
	if runtime.GOOS == "darwin" {
		return 0
	}
	return k.KeyCode
}
