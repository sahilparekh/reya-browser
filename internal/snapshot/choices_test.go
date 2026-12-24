package snapshot

import (
	"fmt"
	"strings"
	"testing"
)

// sel makes a native select with its options under a popup, as the browser reports them.
func (b *fakeTree) sel(name, value string, options ...string) *Node {
	var kids []*Node
	for _, o := range options {
		k := b.n("option", o)
		if k.Tag = "OPTION"; o == value {
			k.Flags |= FlagSelected
		}
		kids = append(kids, k)
	}
	s := b.n("combobox", name, b.n("MenuListPopup", "", kids...))
	s.Tag, s.Value, s.Flags = "SELECT", value, FlagCollapsed
	return s
}

func option(n *Node, name string) *Node {
	for _, c := range optionsIn(n) {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestSelectListsItsOptions(t *testing.T) {
	for _, mode := range []Mode{Interactive, Full} {
		b := newFake()
		size := b.sel("Size", "Small", "", "Small", "Huge", "Retired", `7" plate`)
		option(size, "Retired").Attrs = map[string]string{"hidden": ""}
		option(size, "Huge").Flags |= FlagDisabled
		locked := b.sel("Locked", "On", "On", "Off")
		locked.Flags |= FlagDisabled
		option(locked, "Off").Flags |= FlagDisabled // the browser marks every option of a disabled select
		custom := b.n("combobox", "Fruit", b.n("listbox", "", b.n("option", "Apple")))
		custom.Tag = "DIV"
		tr := b.build(b.sel("Deductible", "$1,000", "Please Select", "$250", "$500", "$1,000"), size, locked,
			b.sel("Empty", ""), b.sel("City", "Bora Bora", "Bora Bora", "Walla Walla"), custom)
		got := body(Render(tr, NewRegistry(), RenderOptions{Seq: 1, Mode: mode}).Text(TextOptions{}).Text)
		want := `combobox "Deductible" @e1 [collapsed] = "$1,000" options:"Please Select|$250|$500|$1,000"
combobox "Size" @e2 [collapsed] = "Small" options:"Small|Huge [disabled]|7\" plate"
combobox "Locked" @e3 [collapsed, disabled] = "On" options:"On|Off"
combobox "Empty" @e4 [collapsed]
combobox "City" @e5 [collapsed] = "Bora Bora" options:"Bora Bora|Walla Walla"
combobox "Fruit" @e6
`
		if got != want {
			t.Errorf("%s: got:\n%s\nwant:\n%s", mode, got, want)
		}
	}
}

func TestLongSelectIsShortenedUnlessScoped(t *testing.T) {
	b := newFake()
	var states []string
	for i := 1; i <= 51; i++ {
		states = append(states, fmt.Sprintf("State %d", i))
	}
	long := strings.Repeat("actual cash value ", 6) + "end"
	state, cover := b.sel("State", "State 40", states...), b.sel("Cover", "None", "None", long)
	option(state, "State 3").Flags |= FlagDisabled
	wide := b.sel("Wide", "", long+"1", long+"2", long+"3", long+"4")
	tr := b.build(state, cover, wide)
	reg := NewRegistry()
	got := render(tr, reg, 1).Text(TextOptions{}).Text
	for _, want := range []string{
		`|State 15" (15 of 51; snapshot scope=@e1 for all)`, `|State 3 [disabled]|State 4|`,
		`…" (shortened; snapshot scope=@e2 for all)`, `…" (3 of 4; snapshot scope=@e3 for all)`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "State 16") {
		t.Errorf("a long list is printed whole:\n%s", got)
	}
	s := Render(tr, reg, RenderOptions{Seq: 2, Scope: state})
	scoped := s.Text(TextOptions{}).Text
	for _, want := range []string{
		"combobox \"State\" @e1 [collapsed] = \"State 40\":\n  option \"State 1\"\n  option \"State 2\"\n  option \"State 3\" [disabled]\n",
		"  option \"State 40\" [selected]\n", "  option \"State 51\"\n",
	} {
		if !strings.Contains(scoped, want) {
			t.Errorf("scoped lacks %q:\n%s", want, scoped)
		}
	}
	if len(s.Refs) != 1 || strings.Contains(scoped, "options:") {
		t.Errorf("scoped: %d refs:\n%s", len(s.Refs), scoped)
	}
	if q := s.Text(TextOptions{Query: "state 27"}); q.Matches != 1 {
		t.Errorf("a query in a scoped list matched %d:\n%s", q.Matches, q.Text)
	}
	if got := Render(tr, reg, RenderOptions{Seq: 3, Scope: cover}).Text(TextOptions{}).Text; !strings.Contains(got, `option "`+long+`"`) {
		t.Errorf("scoped, a long option is not whole:\n%s", got)
	}
}

// A select whose value is hidden (a secret was chosen in it) does not list what it may be.
func TestHiddenSelectDoesNotListItsOptions(t *testing.T) {
	b := newFake()
	pin := b.sel("PIN", "7310", "7309", "7310")
	pin.Password, pin.ValueLen, pin.Value = true, 4, ""
	tr := b.build(pin)
	for _, scope := range []*Node{nil, pin} {
		got := Render(tr, NewRegistry(), RenderOptions{Seq: 1, Scope: scope}).Text(TextOptions{}).Text
		if strings.Contains(got, "73") || !strings.Contains(got, `combobox "PIN" @e1 [collapsed] = "••••••"`) {
			t.Errorf("got:\n%s", got)
		}
	}
}

func TestDiffShowsNewOptions(t *testing.T) {
	b := newFake()
	city := b.sel("City", "", "Pune")
	tr := b.build(city)
	reg := NewRegistry()
	before := render(tr, reg, 1)
	option(city, "Pune").Name = "Nashik"
	d := Diff(before, render(tr, reg, 2), 0)
	if d.Changed != 1 || !strings.Contains(d.Text, `~ combobox "City" @e1 [collapsed] options:"Nashik"`) {
		t.Errorf("diff:\n%s", d.Text)
	}
}
