package snapshot

import (
	"strings"
	"testing"
)

func TestPlaceholderIsShownWhenTheNameDoesNotSayIt(t *testing.T) {
	b := newFake()
	field := func(tag, typ, role, name, attr, text string) *Node {
		n := b.n(role, name)
		n.Tag, n.InputType, n.Attrs = tag, typ, map[string]string{attr: text}
		return n
	}
	filled := field("INPUT", "text", "textbox", "Code", "placeholder", "AB-12345")
	filled.Value, filled.Flags = "CD-1", FlagRequired
	secret := field("INPUT", "password", "textbox", "Password", "placeholder", "8 or more")
	secret.Password, secret.ValueLen = true, 9
	editor := field("DIV", "", "generic", "Message", "aria-placeholder", "Say something")
	editor.Flags, editor.Interactive = FlagEditable|FlagFocusable, true
	tr := b.build(
		field("INPUT", "text", "combobox", "Search", "placeholder", " Enter  name or \n code "),
		filled, secret,
		field("TEXTAREA", "", "textbox", "Notes", "placeholder", `Say "hi"`),
		field("INPUT", "text", "textbox", "Your Email", "placeholder", "your  email"),
		field("INPUT", "text", "textbox", "Empty", "placeholder", "  "),
		field("INPUT", "date", "Date", "Day", "placeholder", "never drawn"),
		field("SELECT", "", "combobox", "Pick", "placeholder", "never drawn"),
		field("BUTTON", "", "button", "Go", "placeholder", "never drawn"),
		field("INPUT", "text", "textbox", "Long", "placeholder", strings.Repeat("x", maxName+5)),
		editor)
	want := `combobox "Search" @e1 placeholder:"Enter name or code"
textbox "Code" @e2 [required] = "CD-1" placeholder:"AB-12345"
textbox "Password" @e3 = "••••••" placeholder:"8 or more"
textbox "Notes" @e4 placeholder:"Say \"hi\""
textbox "Your Email" @e5
textbox "Empty" @e6
datefield "Day" @e7
combobox "Pick" @e8
button "Go" @e9
textbox "Long" @e10 placeholder:"` + strings.Repeat("x", maxName-1) + `…"
textbox "Message" @e11 placeholder:"Say something"
`
	for _, mode := range []Mode{Interactive, Full} {
		if got := body(Render(tr, NewRegistry(), RenderOptions{Seq: 1, Mode: mode}).Text(TextOptions{}).Text); got != want {
			t.Errorf("%s: got:\n%s\nwant:\n%s", mode, got, want)
		}
	}
}
