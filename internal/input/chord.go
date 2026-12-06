package input

import (
	"runtime"
	"strings"
	"unicode"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Mods is the CDP modifier bit field.
type Mods uint8

// Modifier bits, as Input.dispatch*Event expects them.
const (
	ModAlt   Mods = 1
	ModCtrl  Mods = 2
	ModMeta  Mods = 4
	ModShift Mods = 8
)

// String returns the modifiers as "Alt+Control+Meta+Shift" (in that order).
func (m Mods) String() string {
	var parts []string
	if m&ModAlt != 0 {
		parts = append(parts, "Alt")
	}
	if m&ModCtrl != 0 {
		parts = append(parts, "Control")
	}
	if m&ModMeta != 0 {
		parts = append(parts, "Meta")
	}
	if m&ModShift != 0 {
		parts = append(parts, "Shift")
	}
	return strings.Join(parts, "+")
}

// Platform names the keyboard conventions to follow: "darwin" or anything
// else (Linux and Windows behave alike).
type Platform string

// HostPlatform is the platform this binary runs on.
var HostPlatform = Platform(runtime.GOOS)

// Mac reports whether p uses macOS conventions (Meta for shortcuts, editing
// commands sent with key events).
func (p Platform) Mac() bool { return p == "darwin" }

// Chord is one key press with modifiers held, such as Control+Shift+K.
type Chord struct {
	Mods Mods
	Key  KeyDef
}

// String returns the chord in canonical form ("Control+Shift+K").
func (c Chord) String() string {
	k := c.Key.Key
	if c.Mods&ModShift != 0 && c.Key.ShiftKey != "" && len([]rune(c.Key.Key)) == 1 {
		k = c.Key.ShiftKey
	}
	if k == " " {
		k = "Space"
	}
	if c.Mods == 0 {
		return k
	}
	return c.Mods.String() + "+" + k
}

// IsSelectAll reports whether the chord selects all on platform p.
func (c Chord) IsSelectAll(p Platform) bool {
	if c.Key.Code != "KeyA" || c.Mods&(ModAlt|ModShift) != 0 {
		return false
	}
	if p.Mac() {
		return c.Mods == ModMeta
	}
	return c.Mods == ModCtrl
}

// modifierBit returns the bit for a modifier name (canonical or alias).
func modifierBit(name string, p Platform) (Mods, bool) {
	switch strings.ToLower(name) {
	case "alt", "option", "opt":
		return ModAlt, true
	case "control", "ctrl":
		return ModCtrl, true
	case "meta", "cmd", "command", "super", "win", "windows", "os":
		return ModMeta, true
	case "shift":
		return ModShift, true
	case "controlormeta", "mod", "primary":
		if p.Mac() {
			return ModMeta, true
		}
		return ModCtrl, true
	}
	return 0, false
}

// ParseChord parses one chord such as "Enter", "a", "Control+Shift+K",
// "ControlOrMeta+A" or "Shift++". Names are case-insensitive. An upper-case
// single letter without modifiers is typed with Shift.
func ParseChord(s string, p Platform) (Chord, error) {
	if s == "" {
		return Chord{}, action.KeyUnknown(s, nil)
	}
	var parts []string
	if s == "+" {
		parts = []string{"+"}
	} else {
		parts = strings.Split(s, "+")
		switch {
		case strings.HasSuffix(s, "++"): // "Shift++": the key is "+"
			parts = append(parts[:len(parts)-2], "+")
		case strings.HasSuffix(s, "+"):
			parts = append(parts[:len(parts)-1], "+")
		}
	}
	var c Chord
	for i, part := range parts {
		if part != " " {
			part = strings.TrimSpace(part)
		}
		last := i == len(parts)-1
		if !last {
			bit, ok := modifierBit(part, p)
			if !ok {
				return Chord{}, action.KeyUnknown(part, SuggestKeys(part))
			}
			c.Mods |= bit
			continue
		}
		if bit, ok := modifierBit(part, p); ok && len(parts) > 1 {
			// "Control+Shift": the last modifier is the key itself.
			c.Mods |= bit
			c.Key, _ = LookupKey(modifierKeyName(bit))
			return c, nil
		}
		if strings.EqualFold(part, "ControlOrMeta") {
			bit, _ := modifierBit(part, p)
			c.Key, _ = LookupKey(modifierKeyName(bit))
			return c, nil
		}
		k, ok := LookupKey(part)
		if !ok {
			return Chord{}, action.KeyUnknown(part, SuggestKeys(part))
		}
		if r := []rune(part); len(r) == 1 {
			// A shifted symbol needs Shift; an upper-case letter means
			// Shift only when typed on its own ("A"), not in "Control+K".
			if _, shift, ok := CharKey(r[0]); ok && shift && (c.Mods == 0 || !unicode.IsLetter(r[0])) {
				c.Mods |= ModShift
			}
		}
		c.Key = k
	}
	return c, nil
}

func modifierKeyName(m Mods) string {
	switch m {
	case ModAlt:
		return "Alt"
	case ModCtrl:
		return "Control"
	case ModMeta:
		return "Meta"
	default:
		return "Shift"
	}
}

// ParseKeys parses a sequence of chords separated by spaces or commas, such
// as "Tab Tab Enter". A single space or comma character is a key of its own.
func ParseKeys(s string, p Platform) ([]Chord, error) {
	if s == " " || s == "," {
		c, err := ParseChord(s, p)
		return []Chord{c}, err
	}
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' })
	var out []Chord
	for _, f := range fields {
		// "a,b" is two keys, but a lone "," or a chord ending in "," stays.
		var items []string
		if strings.Contains(f, ",") && f != "," && !strings.HasSuffix(f, "+,") {
			for _, x := range strings.Split(f, ",") {
				if x != "" {
					items = append(items, x)
				}
			}
		} else {
			items = []string{f}
		}
		for _, it := range items {
			c, err := ParseChord(it, p)
			if err != nil {
				return nil, err
			}
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, action.KeyUnknown(s, nil)
	}
	return out, nil
}

// macCommands maps "<mods>+<code>" to the editing commands macOS would run
// for that key. CDP key events skip the native key bindings, so without them
// shortcuts such as select-all or word deletion do nothing on macOS.
var macCommands = map[string][]string{
	"Meta+KeyA":            {"selectAll"},
	"Meta+KeyC":            {"copy"},
	"Meta+KeyX":            {"cut"},
	"Meta+KeyV":            {"paste"},
	"Meta+KeyZ":            {"undo"},
	"Meta+Shift+KeyZ":      {"redo"},
	"Backspace":            {"deleteBackward"},
	"Shift+Backspace":      {"deleteBackward"},
	"Alt+Backspace":        {"deleteWordBackward"},
	"Meta+Backspace":       {"deleteToBeginningOfLine"},
	"Delete":               {"deleteForward"},
	"Alt+Delete":           {"deleteWordForward"},
	"Meta+Delete":          {"deleteToEndOfLine"},
	"ArrowLeft":            {"moveLeft"},
	"ArrowRight":           {"moveRight"},
	"ArrowUp":              {"moveUp"},
	"ArrowDown":            {"moveDown"},
	"Shift+ArrowLeft":      {"moveLeftAndModifySelection"},
	"Shift+ArrowRight":     {"moveRightAndModifySelection"},
	"Shift+ArrowUp":        {"moveUpAndModifySelection"},
	"Shift+ArrowDown":      {"moveDownAndModifySelection"},
	"Alt+ArrowLeft":        {"moveWordLeft"},
	"Alt+ArrowRight":       {"moveWordRight"},
	"Alt+Shift+ArrowLeft":  {"moveWordLeftAndModifySelection"},
	"Alt+Shift+ArrowRight": {"moveWordRightAndModifySelection"},
	"Meta+ArrowLeft":       {"moveToBeginningOfLine"},
	"Meta+ArrowRight":      {"moveToEndOfLine"},
	"Meta+ArrowUp":         {"moveToBeginningOfDocument"},
	"Meta+ArrowDown":       {"moveToEndOfDocument"},
	"Meta+Shift+ArrowLeft": {"moveToBeginningOfLineAndModifySelection"},
	"Meta+Shift+ArrowRight": {
		"moveToEndOfLineAndModifySelection",
	},
	"Meta+Shift+ArrowUp":   {"moveToBeginningOfDocumentAndModifySelection"},
	"Meta+Shift+ArrowDown": {"moveToEndOfDocumentAndModifySelection"},
	"Home":                 {"scrollToBeginningOfDocument"},
	"End":                  {"scrollToEndOfDocument"},
	"PageUp":               {"scrollPageUp"},
	"PageDown":             {"scrollPageDown"},
}

// EditCommands returns the macOS editing commands for a chord on platform p
// (none elsewhere).
func EditCommands(c Chord, p Platform) []string {
	if !p.Mac() {
		return nil
	}
	key := c.Key.Code
	if c.Mods != 0 {
		key = c.Mods.String() + "+" + c.Key.Code
	}
	return macCommands[key]
}

// ClipboardOp returns what a chord does with the clipboard on platform p: "copy", "cut",
// "paste", or "" for none. It covers every spelling a browser takes on any platform, whatever p
// is (Control or Meta with C, X or V, with or without other modifiers; Control+Insert,
// Shift+Insert and Shift+Delete), and the macOS editing commands the chord is sent with on p.
func ClipboardOp(c Chord, p Platform) string {
	for _, cmd := range EditCommands(c, p) {
		switch {
		case cmd == "copy":
			return "copy"
		case cmd == "cut":
			return "cut"
		case strings.HasPrefix(cmd, "paste"):
			return "paste"
		}
	}
	primary := c.Mods&(ModCtrl|ModMeta) != 0
	switch c.Key.Code {
	case "KeyC":
		if primary {
			return "copy"
		}
	case "KeyX":
		if primary {
			return "cut"
		}
	case "KeyV":
		if primary {
			return "paste"
		}
	case "Insert":
		switch {
		case c.Mods&ModShift != 0:
			return "paste"
		case primary:
			return "copy"
		}
	case "Delete":
		if c.Mods&ModShift != 0 {
			return "cut"
		}
	}
	return ""
}

// ParseMods parses modifier names ("Shift", "Control", "Alt", "Meta",
// "ControlOrMeta" and their aliases) into a bit field.
func ParseMods(names []string, p Platform) (Mods, error) {
	var m Mods
	for _, n := range names {
		b, ok := modifierBit(strings.TrimSpace(n), p)
		if !ok {
			return 0, action.New(action.CodeInvalidArgs, "unknown modifier "+strconvQuote(n),
				"Use Shift, Control, Alt, Meta or ControlOrMeta.")
		}
		m |= b
	}
	return m, nil
}

func strconvQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }
