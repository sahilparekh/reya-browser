package page

import (
	"regexp"
	"testing"
)

// An agent that knows nothing of a page but its snapshot operates every hidden control through
// the ref it is listed with.
func TestStandInsByRef(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/snap/standin.html")
	ctx := tctx(t)
	ref := func(name string) Locator {
		t.Helper()
		r := mustOK(t, p.Snapshot(ctx, SnapshotOptions{}))
		m := regexp.MustCompile(`"` + regexp.QuoteMeta(name) + `" (@e\d+)`).FindStringSubmatch(r.Snapshot.Text)
		if m == nil {
			t.Fatalf("%q is not listed:\n%s", name, r.Snapshot.Text)
		}
		return Locator{Target: m[1]}
	}
	value := func(at Locator, expr string) any {
		t.Helper()
		return mustOK(t, p.Eval(ctx, EvalOptions{Expression: expr, Locator: at})).Data["value"]
	}
	for _, name := range []string{"Not rendered", "Invisible", "Off the page", "Wrapped", "Wrapped deeper", "Laid over", "Named beside",
		"Second label", "In a component", "Cut away", "Cut by a path"} {
		at := ref(name)
		mustOK(t, p.Click(ctx, ClickOptions{Locator: at}))
		if value(at, "el.checked") != true {
			t.Errorf("click: %q is not checked", name)
		}
	}
	no := false
	for _, name := range []string{"Laid over", "Named beside", "Second label", "In a component"} {
		at := ref(name)
		mustOK(t, p.Check(ctx, CheckOptions{Locator: at, Checked: &no}))
		if value(at, "el.checked") != false {
			t.Errorf("uncheck: %q is still checked", name)
		}
	}
	mustOK(t, p.Check(ctx, CheckOptions{Locator: ref("Wrapped")}))
	for _, c := range [][2]string{{"Laid over list", "Two"}, {"Replaced list", "Two"}, {"Code", "123456"}, {"Clipped text", "abc"},
		{"Opens on click", "find me"}, {"Day", "2026-01-02"}, {"Volume", "70"}} {
		at := ref(c[0])
		mustOK(t, p.Fill(ctx, FillOptions{Locator: at, Text: c[1]}))
		if v := value(at, "el.value"); v != c[1] {
			t.Errorf("fill: %q holds %v", c[0], v)
		}
	}
}
