package page

import (
	"context"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/input"
)

func TestTrustedChoices(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/choose.html")
	txt := snap(t, p, SnapshotOptions{})
	ref := func(name string) Locator { return Locator{Target: refFor(t, txt, name)} }
	c := Common{TimeoutMS: scaledMS(5000)}
	mustOK(t, p.Select(tctx(t), SelectOptions{Common: c, Locator: ref(`"Size"`), Values: []string{"Medium large"}}))
	mustOK(t, p.Select(tctx(t), SelectOptions{Common: c, Locator: ref(`"Size"`), Values: []string{"Large"}}))
	mustOK(t, p.Select(tctx(t), SelectOptions{Common: c, Locator: ref(`"Toppings"`), Values: []string{"Ham", "Peppers"}}))
	for _, c := range []struct{ name, text string }{
		{`"Alarm"`, "21:05"},
		{`"Meeting"`, "2026-03-04T09:30"},
		{`"Start month"`, "2025-11"},
		{`"Sprint week"`, "2026-W07"},
	} {
		r := mustOK(t, p.Fill(tctx(t), FillOptions{Common: Common{TimeoutMS: scaledMS(5000)}, Locator: ref(c.name), Text: c.text}))
		for _, n := range r.Notices {
			if n.Type == "untrusted_events" {
				t.Errorf("fill %s fell back to script: %s", c.name, n.Text)
			}
		}
	}
	var got map[string]any
	evalIso(t, p, `function(){var d=document,s=d.getElementById('tops');return {size:d.getElementById('size').value,
		tops:Array.prototype.map.call(s.selectedOptions,function(o){return o.value}).join(','),
		alarm:d.getElementById('alarm').value,meet:d.getElementById('meet').value,mon:d.getElementById('mon').value,wk:d.getElementById('wk').value}}`, &got)
	want := map[string]any{"size": "Large", "tops": "Ham,Peppers", "alarm": "21:05", "meet": "2026-03-04T09:30", "mon": "2025-11", "wk": "2026-W07"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	for _, en := range pageLog(t, p, p.s, "") {
		if en["trusted"] != true {
			t.Errorf("untrusted %v event on #%v", en["type"], en["target"])
		}
	}
	// A color input has no typing model: the documented scripted fallback.
	r := mustOK(t, p.Fill(tctx(t), FillOptions{Locator: ref(`"Tint"`), Text: "#3366ff"}))
	found := false
	for _, n := range r.Notices {
		found = found || n.Type == "untrusted_events"
	}
	if !found {
		t.Errorf("color fill has no untrusted_events notice: %+v", r.Notices)
	}
}

func TestDateParts(t *testing.T) {
	cases := []struct {
		typ, text string
		want      map[string]string
		ok        bool
	}{
		{"date", "2001-02-03", map[string]string{"year": "2001", "month": "02", "day": "03"}, true},
		{"datetime-local", "2026-03-04T09:30:15", map[string]string{"year": "2026", "month": "03", "day": "04", "hour": "09", "minute": "30", "second": "15"}, true},
		{"week", "2026-W07", map[string]string{"year": "2026", "week": "07"}, true},
		{"time", "25:00", nil, false},
		{"date", "2001-2-3", nil, false},
		{"month", "2001", nil, false},
		{"date", "", map[string]string{}, true},
	}
	for _, c := range cases {
		got, ok := dateParts(c.typ, c.text)
		if ok != c.ok {
			t.Errorf("dateParts(%q, %q) ok = %v", c.typ, c.text, ok)
			continue
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("dateParts(%q, %q)[%s] = %q, want %q", c.typ, c.text, k, got[k], v)
			}
		}
	}
}

// slowKeys models a machine so busy that key presses arrive more than a
// second apart, which restarts a select's type-ahead search on every key.
type slowKeys struct{ input.NoTiming }

func (slowKeys) Before(ctx context.Context, st input.Step) error {
	if st.Kind != input.StepKeyDown {
		return nil
	}
	t := time.NewTimer(typeAheadReset)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// With keys that slow, typing "Ba" selects "Ba" then the next option
// starting with "a"; the select still ends on the right option, with
// trusted events only.
func TestSelectWithSlowKeys(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/choose.html", func(o *Options) { o.Driver = &input.Plain{Timing: slowKeys{}} })
	txt := snap(t, p, SnapshotOptions{})
	r := mustOK(t, p.Select(tctx(t), SelectOptions{Locator: Locator{Target: refFor(t, txt, `"Grade"`)}, Values: []string{"Ba"},
		Common: Common{TimeoutMS: scaledMS(15000)}}))
	if hasNotice(r, "untrusted_events") {
		t.Fatalf("fell back to script: %+v", r.Notices)
	}
	var v string
	evalIso(t, p, `function(){return document.getElementById('grade').value}`, &v)
	if v != "Ba" {
		t.Fatalf("grade = %q", v)
	}
	for _, en := range pageLog(t, p, p.s, "") {
		if en["trusted"] != true {
			t.Errorf("untrusted %v event on #%v", en["type"], en["target"])
		}
	}
}
