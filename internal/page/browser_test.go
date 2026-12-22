package page

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

const site = "https://app.test"

type browserCase struct {
	name string
	fn   func(*testing.T, *env)
}

// runCases runs cases against one real Chrome, each in its own tab. The
// groups below run in parallel (as many at once as the browser slots
// allow), each with a browser of its own, so one group's tab activation
// never steals focus from another's.
func runCases(t *testing.T, cases []browserCase) {
	t.Parallel()
	e := newEnv(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.fn(t, e) })
	}
}

func TestBrowserSnapshot(t *testing.T) {
	runCases(t, []browserCase{
		{"SnapshotDeterministic", testSnapshotDeterministic},
		{"SnapshotScopeQueryBudget", testSnapshotScopeQueryBudget},
		{"ClickTrusted", testClickTrusted},
		{"Selectors", testSelectors},
		{"ShadowDOM", testShadowDOM},
		{"Frames", testFrames},
		{"Rerender", testRerender},
		{"RerenderTableColumn", testRerenderTableColumn},
	})
}

func TestBrowserForms(t *testing.T) {
	runCases(t, []browserCase{
		{"FillText", testFillText},
		{"FillFormats", testFillFormats},
		{"FillRefusals", testFillRefusals},
		{"SelectAndCheck", testSelectAndCheck},
		{"ClickStyledControl", testClickStyledControl},
		{"Batch", testBatch},
		{"Stealth", testStealth},
	})
}

func TestBrowserPointer(t *testing.T) {
	runCases(t, []browserCase{
		{"Covered", testCovered},
		{"AutoWait", testAutoWait},
		{"Keys", testKeys},
		{"Scroll", testScroll},
		{"Drag", testDrag},
	})
}

func TestBrowserNavigation(t *testing.T) {
	runCases(t, []browserCase{
		{"Navigation", testNavigation},
		{"Wait", testWait},
		{"Eval", testEval},
	})
}

func testSnapshotDeterministic(t *testing.T, e *env) {
	p := e.open(t, site+"/snap/basic.html")
	a := snap(t, p, SnapshotOptions{})
	b := snap(t, p, SnapshotOptions{})
	body := func(s string) string { return s[strings.Index(s, "\n"):] }
	if body(a) != body(b) {
		t.Fatalf("snapshots differ:\n%s\n---\n%s", a, b)
	}
	for _, want := range []string{`textbox "Email" @e3 [required] = "ana@example.com"`, `textbox "Password" @e4 = "••••••"`,
		`checkbox "Remember me" @e5 [checked]`, `alert "Your session expires in 2 minutes"`} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in:\n%s", want, a)
		}
	}
	if strings.Contains(a, "hunter22") {
		t.Error("password value leaked")
	}
	// The same page in another tab gets the same text (refs restart per tab).
	q := e.open(t, site+"/snap/basic.html")
	if c := snap(t, q, SnapshotOptions{}); body(c) != body(a) {
		t.Errorf("second tab differs:\n%s", c)
	}
}

func testSnapshotScopeQueryBudget(t *testing.T, e *env) {
	p := e.open(t, site+"/snap/large.html")
	full := mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Viewport: "all", MaxTokens: 100000}))
	if full.Snapshot.Truncated || full.Snapshot.Refs < 800 {
		t.Fatalf("full: truncated=%v refs=%d", full.Snapshot.Truncated, full.Snapshot.Refs)
	}
	small := mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{MaxTokens: 600}))
	if !small.Snapshot.Truncated || small.Snapshot.Tokens > 600 {
		t.Fatalf("budget: truncated=%v tokens=%d", small.Snapshot.Truncated, small.Snapshot.Tokens)
	}
	for _, want := range []string{`dialog "Offer"`, `button "Close offer"`, "more refs below"} {
		if !strings.Contains(small.Snapshot.Text, want) {
			t.Errorf("budgeted snapshot lacks %q:\n%s", want, small.Snapshot.Text)
		}
	}
	q := mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Query: "Product number 250 ", Viewport: "all"}))
	if !strings.Contains(q.Snapshot.Text, "Product number 250 ") || strings.Contains(q.Snapshot.Text, "Product number 251 ") {
		t.Fatalf("query:\n%s", q.Snapshot.Text)
	}
	s := mustOK(t, p.Snapshot(tctx(t), SnapshotOptions{Scope: Locator{Target: `role=dialog[name="Offer"]`}}))
	if !strings.Contains(s.Snapshot.Text, "Close offer") || strings.Contains(s.Snapshot.Text, "Product number") {
		t.Fatalf("scope:\n%s", s.Snapshot.Text)
	}
	mustFail(t, p.Snapshot(tctx(t), SnapshotOptions{Mode: "everything"}), action.CodeInvalidArgs)
}

func testClickTrusted(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, `button "Save profile"`)
	r := mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: ref}}))
	l := pageLog(t, p, p.s, "")
	if c := findLog(l, "click", "save"); c == nil || c["trusted"] != true {
		t.Fatalf("no trusted click: %v", l)
	}
	if findLog(l, "submit", "f") == nil {
		t.Fatalf("no submit: %v", l)
	}
	if r.Snapshot == nil || r.Snapshot.Mode != "diff" || !strings.Contains(r.Snapshot.Text, ref) {
		t.Fatalf("observation: %+v", r.Snapshot)
	}
	if !hasNotice(r, "tab_activated") {
		t.Errorf("background tab was not activated: %+v", r.Notices)
	}
	mustFail(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: ref}, Button: "side"}), action.CodeInvalidArgs)
	mustFail(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "@e9999"}}), action.CodeStaleRef)
}

func testSelectors(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	for _, target := range []string{"#save", "css=#save", "xpath=//button[@id='save']", "//button[@id='save']",
		`role=button[name="Save profile"]`, "text=Save profile"} {
		r := p.Click(ctx, ClickOptions{Locator: Locator{Target: target}, Common: Common{Observe: "none"}})
		mustOK(t, r)
		if !strings.Contains(fmt.Sprint(r.Data["target"]), "Save profile") {
			t.Errorf("%s resolved to %v", target, r.Data["target"])
		}
	}
	r := p.Click(ctx, ClickOptions{Locator: Locator{Target: "input[type=radio]"}, Common: Common{TimeoutMS: 300}})
	err := mustFail(t, r, action.CodeAmbiguousTarget)
	if !strings.Contains(err.Hint, "@e") {
		t.Errorf("ambiguous hint lacks refs: %s", err.Hint)
	}
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "input[type=radio]", Nth: intp(1)}}))
	r = p.Click(ctx, ClickOptions{Locator: Locator{Target: "text=Save profil"}, Common: Common{TimeoutMS: 200}})
	mustOK(t, r) // a partial name still finds the one control that has it
	r = p.Click(ctx, ClickOptions{Locator: Locator{Target: "#nope"}, Common: Common{TimeoutMS: 200}})
	mustFail(t, r, action.CodeElementNotFound)
	if r.Snapshot == nil || r.Snapshot.Mode != "full" {
		t.Errorf("not-found should attach a full snapshot: %+v", r.Snapshot)
	}
	mustFail(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "css=##"}}), action.CodeInvalidArgs)
}

func testFillText(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	value := func(id string) string {
		var v string
		evalIso(t, p, `function(){var e=document.getElementById('`+id+`');return 'value' in e&&e.tagName!=='DIV'?e.value:e.innerText}`, &v)
		return v
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#name"}, Text: "Ana Lima"}))
	if v := value("name"); v != "Ana Lima" {
		t.Errorf("name = %q", v)
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#name"}, Text: " Jr", Append: true}))
	if v := value("name"); v != "Ana Lima Jr" {
		t.Errorf("appended name = %q", v)
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#bio"}, Text: "line one\nline two"}))
	if v := value("bio"); v != "line one\nline two" {
		t.Errorf("bio = %q", v)
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#ce"}, Text: "new notes"}))
	if v := value("ce"); v != "new notes" {
		t.Errorf("notes = %q", v)
	}
	// A wrapper element: the text goes to the field inside it.
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#wrapper"}, Text: "shoes"}))
	if v := value("inner-search"); v != "shoes" {
		t.Errorf("search = %q", v)
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#name"}, Text: "Bo", Submit: true, Slowly: true}))
	if findLog(pageLog(t, p, p.s, ""), "enter", "name") == nil {
		t.Error("submit did not press Enter")
	}
	// A secret segment is typed but never echoed.
	q := e.open(t, site+"/act/form.html", func(o *Options) {
		o.TextTransform = func(_ context.Context, f FieldContext, s string) ([]Segment, error) {
			if len(f.Origins) == 0 || f.Origins[0] != site {
				return nil, fmt.Errorf("origins %v", f.Origins)
			}
			return []Segment{{Text: "pre-"}, {Text: "s3cret", Secret: true, Name: "pw"}}, nil
		}
	})
	r := mustOK(t, q.Fill(ctx, FillOptions{Locator: Locator{Target: "#name"}, Text: "{{pw}}"}))
	if strings.Contains(fmt.Sprint(r.Data), "s3cret") || strings.Contains(r.Snapshot.Text, "s3cret") {
		t.Errorf("secret echoed: %v %s", r.Data, r.Snapshot.Text)
	}
}

func testFillFormats(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	r := mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#phone"}, Text: "5551234567"}))
	if !hasNotice(r, "value_reformatted") {
		t.Errorf("phone mask: %+v %+v", r.Data, r.Notices)
	}
	r = mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#otp0"}, Text: "4821"}))
	var otp string
	evalIso(t, p, `function(){return ['otp0','otp1','otp2','otp3'].map(function(i){return document.getElementById(i).value}).join('')}`, &otp)
	if otp != "4821" {
		t.Errorf("otp = %q (%+v)", otp, r.Notices)
	}
	r = p.Fill(ctx, FillOptions{Locator: Locator{Target: "#zip"}, Text: "1234567"})
	if err := mustFail(t, r, action.CodeTypeVerifyFailed); !strings.Contains(err.Hint, "5") {
		t.Errorf("zip hint: %s", err.Hint)
	}
	r = mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#bday"}, Text: "2001-02-03"}))
	if hasNotice(r, "untrusted_events") || r.Data["value"] != "2001-02-03" {
		t.Errorf("date was not typed: %+v %+v", r.Data, r.Notices)
	}
	mustFail(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#bday"}, Text: "03/02/2001"}), action.CodeTypeVerifyFailed)
}

func testFillRefusals(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	mustFail(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#ro"}, Text: "x"}), action.CodeNotEditable)
	mustFail(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#file"}, Text: "x"}), action.CodeNotEditable)
	mustFail(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#save"}, Text: "x"}), action.CodeNotEditable)
	mustFail(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#combo"}, Text: "Apple"}), action.CodeNotASelect)
	r := p.Click(ctx, ClickOptions{Locator: Locator{Target: "#locked"}, Common: Common{TimeoutMS: 300}})
	mustFail(t, r, action.CodeNotEnabled)
}

// testClickStyledControl clicks checkboxes and radios whose input is hidden
// behind the label a person clicks: the click goes to the label.
func testClickStyledControl(t *testing.T, e *env) {
	p := e.open(t, site+"/snap/styled.html")
	ctx := tctx(t)
	for _, target := range []string{"#own-no", "#agree"} {
		r := mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: target}}))
		if !hasNotice(r, "clicked_stand_in") {
			t.Errorf("%s: no clicked_stand_in notice", target)
		}
	}
	var states []bool
	evalIso(t, p, `function(){return [document.getElementById('own-yes').checked,document.getElementById('own-no').checked,
		document.getElementById('agree').checked]}`, &states)
	if fmt.Sprint(states) != "[false true true]" {
		t.Errorf("states %v", states)
	}
	// No label to click: still refused as hidden, never clicked blind.
	mustFail(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#trap"}, Common: Common{TimeoutMS: 500}}), action.CodeNotVisible)
	mustFail(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#ghost"}, Common: Common{TimeoutMS: 500}}), action.CodeNotVisible)
}

func testSelectAndCheck(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	r := mustOK(t, p.Select(ctx, SelectOptions{Locator: Locator{Target: "#country"}, Values: []string{"France"}}))
	if fmt.Sprint(r.Data["selected"]) != "[France]" {
		t.Errorf("selected %v", r.Data["selected"])
	}
	l := pageLog(t, p, p.s, "")
	if c := findLog(l, "change", "country"); c == nil || c["value"] != "fr" {
		t.Errorf("no change event: %v", l)
	}
	if r := mustOK(t, p.Select(ctx, SelectOptions{Locator: Locator{Target: "#country"}, Values: []string{"fr"}})); !hasNotice(r, "select_noop") {
		t.Error("no select_noop")
	}
	mustOK(t, p.Select(ctx, SelectOptions{Locator: Locator{Target: "#tags"}, Values: []string{"red", "blue"}}))
	err := mustFail(t, p.Select(ctx, SelectOptions{Locator: Locator{Target: "#country"}, Values: []string{"Spain"}}), action.CodeOptionNotFound)
	if !strings.Contains(err.Hint, "Japan") {
		t.Errorf("hint lacks options: %s", err.Hint)
	}
	mustFail(t, p.Select(ctx, SelectOptions{Locator: Locator{Target: "#combo"}, Values: []string{"x"}}), action.CodeNotASelect)

	mustOK(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#news"}}))
	if r := mustOK(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#news"}})); !hasNotice(r, "check_noop") {
		t.Error("no check_noop")
	}
	mustOK(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#news"}, Checked: boolp(false)}))
	mustOK(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#plan-b"}}))
	mustFail(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#plan-b"}, Checked: boolp(false)}), action.CodeNotCheckable)
	mustOK(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#dark"}}))
	// The input is hidden behind a styled label.
	mustOK(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#terms"}}))
	var states []bool
	evalIso(t, p, `function(){return [document.getElementById('news').checked,document.getElementById('plan-b').checked,
		document.getElementById('dark').getAttribute('aria-checked')==='true',document.getElementById('terms').checked]}`, &states)
	if fmt.Sprint(states) != "[false true true true]" {
		t.Errorf("states %v", states)
	}
	mustFail(t, p.Check(ctx, CheckOptions{Locator: Locator{Target: "#save"}}), action.CodeNotCheckable)
	// Fill takes true/false for checkboxes, also hidden ones behind a label.
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#terms"}, Text: "false"}))
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#country"}, Text: "Japan"}))
	evalIso(t, p, `function(){return [document.getElementById('terms').checked,document.getElementById('country').value==='jp']}`, &states)
	if fmt.Sprint(states) != "[false true]" {
		t.Errorf("fill on checkbox/select: %v", states)
	}
}

func testCovered(t *testing.T, e *env) {
	p := e.open(t, site+"/act/covered.html")
	ctx := tctx(t)
	r := p.Click(ctx, ClickOptions{Locator: Locator{Target: "#bottom"}, Common: Common{TimeoutMS: 2000}})
	err := mustFail(t, r, action.CodeElementCovered)
	if !strings.Contains(err.Message, "Accept all") || !strings.Contains(err.Hint, "@e") {
		t.Fatalf("blocker not named: %s / %s", err.Message, err.Hint)
	}
	blocker := err.Hint[strings.Index(err.Hint, "@e"):]
	blocker = strings.FieldsFunc(blocker, func(r rune) bool { return r == ' ' || r == ',' || r == '.' })[0]
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: blocker}}))
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#bottom"}}))
	// Scrolled into view under a fixed header: centered once, then clicked.
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#under-header"}}))
	l := pageLog(t, p, p.s, "")
	for _, id := range []string{"accept", "bottom", "under-header"} {
		if findLog(l, "click", id) == nil {
			t.Errorf("no click on %s: %v", id, l)
		}
	}
	// A veil that goes away by itself is waited out.
	q := e.open(t, site+"/act/covered.html")
	mustOK(t, q.Click(ctx, ClickOptions{Locator: Locator{Target: "#veil-btn"}, Common: Common{Settle: "none", Observe: "none"}}))
	mustOK(t, q.Click(ctx, ClickOptions{Locator: Locator{Target: "#free"}}))
	if l := pageLog(t, q, q.s, ""); findLog(l, "click", "free") == nil {
		t.Errorf("click under the veil: %v", l)
	}
	// Force skips the hit test (the click lands on the banner).
	mustOK(t, p.Navigate(ctx, NavigateOptions{URL: site + "/act/covered.html?2"}))
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#bottom"}, Force: true}))
}

func testAutoWait(t *testing.T, e *env) {
	p := e.open(t, site+"/act/moving.html")
	ctx := tctx(t)
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#start"}, Common: Common{Settle: "none", Observe: "none"}}))
	for _, id := range []string{"#slide", "#late", "#wait-enable", "#shown"} {
		mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: id}, Common: Common{Observe: "none"}}))
	}
	l := pageLog(t, p, p.s, "")
	for _, id := range []string{"slide", "late", "wait-enable", "shown"} {
		if findLog(l, "click", id) == nil {
			t.Errorf("no click on %s: %v", id, l)
		}
	}
	err := mustFail(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#never"}, Common: Common{TimeoutMS: 300}}), action.CodeNotEnabled)
	if !strings.Contains(err.Message, "Never enabled") {
		t.Errorf("message: %s", err.Message)
	}
	mustFail(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#clipped"}, Common: Common{TimeoutMS: 300}}), action.CodeNotVisible)
	// Hidden elements are not in the snapshot and cannot be clicked.
	h := e.open(t, site+"/snap/hidden.html")
	txt := snap(t, h, SnapshotOptions{})
	if strings.Count(txt, "@e") > 3 {
		t.Errorf("hidden elements listed:\n%s", txt)
	}
}

func testShadowDOM(t *testing.T, e *env) {
	p := e.open(t, site+"/snap/shadow.html")
	ctx := tctx(t)
	txt := snap(t, p, SnapshotOptions{})
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: refFor(t, txt, `"Closed button"`)}}))
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#open-btn"}}))
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#light-btn"}}))
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: refFor(t, txt, `"Closed field"`)}, Text: "typed"}))
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "text=Open field"}, Text: "also"}))
	l := pageLog(t, p, p.s, "")
	for _, id := range []string{"closed-btn", "open-btn", "light-btn"} {
		if c := findLog(l, "click", id); c == nil || c["trusted"] != true {
			t.Errorf("no trusted click on %s: %v", id, l)
		}
	}
	if c := findLog(l, "input", "closed-input"); c == nil {
		t.Errorf("no input in closed root: %v", l)
	}
}

func testFrames(t *testing.T, e *env) {
	p := e.open(t, site+"/snap/frames.html")
	ctx := tctx(t)
	for _, text := range []string{"Inner button", "Pay now", "Verify me"} {
		waitText(t, p, text)
	}
	txt := snap(t, p, SnapshotOptions{})
	for _, name := range []string{`"Inner button"`, `"Pay now"`, `"Verify me"`} {
		mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: refFor(t, txt, name)}, Common: Common{Observe: "none"}}))
	}
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: refFor(t, txt, `"Card number"`)}, Text: "4111 1111"}))
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: refFor(t, txt, `"Inner field"`)}, Text: "inner"}))
	// Same-site frame: read its log through its frame id.
	h, err := p.resolve(ctx, mustSpec(t, refFor(t, txt, `"Inner button"`)))
	if err != nil {
		t.Fatal(err)
	}
	if c := findLog(pageLog(t, p, h.sess, cdprotoFrame(h.key.FrameID)), "click", "inner-btn"); c == nil || c["trusted"] != true {
		t.Error("no trusted click in the same-site frame")
	}
	for _, name := range []string{`"Pay now"`, `"Verify me"`} {
		h, err := p.resolve(ctx, mustSpec(t, refFor(t, txt, name)))
		if err != nil {
			t.Fatal(err)
		}
		if h.sess == p.s {
			t.Fatalf("%s is not in a cross-site frame session", name)
		}
		l := pageLog(t, p, h.sess, "")
		if len(l) == 0 || l[0]["trusted"] != true {
			t.Errorf("no trusted click on %s: %v", name, l)
		}
	}
	var card string
	if err := p.o.Worlds.CallValue(ctx, p.childFrames(p.s)[0], "", `function(){return document.getElementById('card').value}`, nil, &card); err != nil || card != "4111 1111" {
		t.Errorf("card = %q %v", card, err)
	}
}

// Alike controls in a table row are told apart by their column alone, so a
// ref follows a redraw to the control in its own column, and never to the one
// left in another column.
func testRerenderTableColumn(t *testing.T, e *env) {
	p := e.open(t, site+"/act/rerender-table.html")
	ctx := tctx(t)
	txt := snap(t, p, SnapshotOptions{})
	insured := refFor(t, txt, `col:"Insured Copy"`)
	agent := refFor(t, txt, `col:"Agent Copy"`)
	if insured == agent {
		t.Fatalf("one ref for both copies:\n%s", txt)
	}
	clicks := func() []string {
		var out []string
		for _, x := range pageLog(t, p, p.s, "") {
			out = append(out, fmt.Sprint(x["target"]))
		}
		return out
	}

	// Both copies were redrawn: the ref finds the copy in its own column.
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#tick"}}))
	r := mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: insured}}))
	if !hasNotice(r, "ref_rebound") {
		t.Errorf("no rebind: %+v", r.Notices)
	}
	if got := clicks(); len(got) != 2 || got[1] != "insured" {
		t.Errorf("clicks = %v, want [tick insured]", got)
	}

	// The insured copy is gone, its text left in place, so the row reads as
	// before: the ref must not move to the agent copy, the one "PDF" button
	// left in the row.
	txt = snap(t, p, SnapshotOptions{})
	insured = refFor(t, txt, `col:"Insured Copy"`)
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#hold"}}))
	r = p.Click(ctx, ClickOptions{Locator: Locator{Target: insured}})
	mustFail(t, r, action.CodeStaleRef)
	if got := clicks(); len(got) != 3 || got[2] != "hold" {
		t.Errorf("clicks = %v, want [tick insured hold]", got)
	}
}

func testRerender(t *testing.T, e *env) {
	p := e.open(t, site+"/act/rerender.html")
	ctx := tctx(t)
	txt := snap(t, p, SnapshotOptions{})
	save := refFor(t, txt, `button "Save"`)
	del := refFor(t, txt, `button "Delete"`)
	r := mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: save}}))
	if !strings.Contains(r.Snapshot.Text, "Saved 1 times") && r.Snapshot.Mode == "diff" && !strings.Contains(r.Snapshot.Text, "+") {
		t.Logf("diff:\n%s", r.Snapshot.Text)
	}
	// The node behind the ref was replaced; the unique Save button is found again.
	r = mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: save}}))
	if !hasNotice(r, "ref_rebound") && !strings.Contains(r.Snapshot.Text, save) {
		t.Errorf("no rebind: %+v", r.Notices)
	}
	// Duplicate names cannot be rebound safely.
	snap(t, p, SnapshotOptions{})
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#tick"}}))
	r = p.Click(ctx, ClickOptions{Locator: Locator{Target: del}})
	mustFail(t, r, action.CodeStaleRef)
	if r.Snapshot == nil || r.Snapshot.Mode != "full" {
		t.Errorf("stale ref should attach a full snapshot: %+v", r.Snapshot)
	}
	var typ string
	evalIso(t, p, `function(){return typeof state}`, &typ) // isolated world: no page globals
	if typ != "undefined" {
		t.Errorf("page global visible in the isolated world: %s", typ)
	}
	l := pageLog(t, p, p.s, "")
	n := 0
	for _, x := range l {
		if x["target"] == "save" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("save clicks = %d: %v", n, l)
	}
}

func testKeys(t *testing.T, e *env) {
	p := e.open(t, site+"/act/keys.html")
	ctx := tctx(t)
	mustOK(t, p.Press(ctx, PressOptions{Locator: Locator{Target: "#field"}, Keys: "End Shift+A"}))
	l := pageLog(t, p, p.s, "")
	var a logEntry
	for _, x := range l {
		if x["type"] == "keydown" && x["key"] == "A" {
			a = x
		}
	}
	if a == nil || a["shift"] != true || a["code"] != "KeyA" || a["trusted"] != true {
		t.Fatalf("Shift+A: %v", l)
	}
	var v string
	evalIso(t, p, `function(){return document.getElementById('field').value}`, &v)
	if v != "hello worldA" {
		t.Errorf("field = %q", v)
	}
	mustOK(t, p.Press(ctx, PressOptions{Keys: "ControlOrMeta+A Backspace"}))
	evalIso(t, p, `function(){return document.getElementById('field').value}`, &v)
	if v != "" {
		t.Errorf("select-all + Backspace left %q", v)
	}
	mustOK(t, p.Type(ctx, TypeOptions{Text: "Hé!"}))
	evalIso(t, p, `function(){return document.getElementById('field').value}`, &v)
	if v != "Hé!" {
		t.Errorf("typed %q", v)
	}
	mustOK(t, p.Focus(ctx, FocusOptions{Locator: Locator{Target: "#btn"}}))
	mustFail(t, p.Press(ctx, PressOptions{Keys: "ControlOrMeta+A"}), action.CodeSelectAllRefused)
	err := mustFail(t, p.Press(ctx, PressOptions{Keys: "Entr"}), action.CodeKeyUnknown)
	if !strings.Contains(err.Hint, "Enter") {
		t.Errorf("suggestion: %s", err.Hint)
	}
}

func testScroll(t *testing.T, e *env) {
	p := e.open(t, site+"/act/scroll.html")
	ctx := tctx(t)
	r := mustOK(t, p.Scroll(ctx, ScrollOptions{}))
	if s, _ := r.Data["scrolled"].(float64); s < 100 {
		t.Errorf("scrolled %v", r.Data)
	}
	r = mustOK(t, p.Scroll(ctx, ScrollOptions{To: "bottom"}))
	if r.Data["at_end"] != true {
		t.Errorf("bottom: %v", r.Data)
	}
	r = mustOK(t, p.Scroll(ctx, ScrollOptions{}))
	if !hasNotice(r, "scroll_at_end") {
		t.Errorf("at end: %+v", r.Notices)
	}
	mustOK(t, p.Scroll(ctx, ScrollOptions{To: "top"}))
	r = mustOK(t, p.Scroll(ctx, ScrollOptions{Locator: Locator{Target: `role=region[name="Inner list"]`}, Amount: 120}))
	if s, _ := r.Data["scrolled"].(float64); s < 100 {
		t.Errorf("container scrolled %v", r.Data)
	}
	mustOK(t, p.Scroll(ctx, ScrollOptions{Locator: Locator{Target: "#end"}, IntoView: true}))
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "text=Item 55"}}))
}

func testDrag(t *testing.T, e *env) {
	p := e.open(t, site+"/act/dnd.html")
	ctx := tctx(t)
	r := mustOK(t, p.Drag(ctx, DragOptions{From: Locator{Target: "#card"}, To: Locator{Target: "#done"}}))
	if r.Data["html5"] != true {
		t.Errorf("html5 drag not detected: %v", r.Data)
	}
	l := pageLog(t, p, p.s, "")
	if d := findLog(l, "drop", "done"); d == nil || d["data"] != "card-a" {
		t.Fatalf("no drop with data: %v", l)
	}
	mustOK(t, p.Drag(ctx, DragOptions{From: Locator{Target: "#knob"}, To: Locator{Target: "#done"}}))
	if findLog(pageLog(t, p, p.s, ""), "knob", "knob") == nil {
		t.Error("pointer drag did not move the knob")
	}
	mustOK(t, p.Mouse(ctx, MouseOptions{X: 10, Y: 10}))
	mustFail(t, p.Mouse(ctx, MouseOptions{X: -1, Y: 10}), action.CodeInvalidArgs)
}

func testNavigation(t *testing.T, e *env) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	e.handle("app.test", "/act/hang", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	})
	e.handle("app.test", "/act/bounce", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/act/next.html", http.StatusFound)
	})
	// Commits, then never finishes the document (no DOMContentLoaded).
	e.handle("app.test", "/act/stall", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><title>Stall</title><p>partial" + strings.Repeat(" ", 2048)))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	})
	p := e.open(t, site+"/act/nav.html")
	ctx := tctx(t)
	snap(t, p, SnapshotOptions{})
	r := mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#next"}}))
	if !strings.HasSuffix(r.URL, "/act/next.html") || r.Snapshot.Mode != "full" || r.Settle.Why != "quiet" && r.Settle.Why != "navigation" {
		t.Fatalf("click navigation: url=%s snap=%+v settle=%+v", r.URL, r.Snapshot, r.Settle)
	}
	r = mustOK(t, p.Back(ctx, Common{}))
	if !strings.HasSuffix(r.URL, "/act/nav.html") {
		t.Errorf("back: %s", r.URL)
	}
	mustOK(t, p.Forward(ctx, Common{}))
	mustFail(t, p.Forward(ctx, Common{}), action.CodeNoHistory)
	mustOK(t, p.Back(ctx, Common{}))
	mustOK(t, p.Reload(ctx, Common{}))
	// A navigation that starts after a delay is followed.
	r = mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#later"}}))
	if !strings.HasSuffix(r.URL, "/act/next.html") {
		t.Errorf("late navigation: %s %+v", r.URL, r.Settle)
	}
	mustOK(t, p.Back(ctx, Common{}))
	r = mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#spa"}}))
	if !strings.HasSuffix(r.URL, "/act/spa-route") || !r.Changed {
		t.Errorf("same-document route: %s changed=%v", r.URL, r.Changed)
	}
	r = mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#popup"}}))
	if !hasNotice(r, "tab.opened") {
		t.Errorf("popup: %+v", r.Notices)
	}
	mustFail(t, p.Navigate(ctx, NavigateOptions{URL: "https://nowhere.invalid/"}), action.CodeNavigationFailed)
	mustFail(t, p.Navigate(ctx, NavigateOptions{URL: site + "/act/hang", Common: Common{TimeoutMS: 400}}), action.CodeNavigationTimeout)
	// timeout_ms bounds the whole navigation, the wait for the document included.
	start := time.Now()
	mustFail(t, p.Navigate(ctx, NavigateOptions{URL: site + "/act/stall", Common: Common{TimeoutMS: 800, Observe: "none"}}), action.CodeNavigationTimeout)
	if el := time.Since(start); el > scaled(3*time.Second) {
		t.Errorf("navigation with timeout_ms=800 took %v", el)
	}
	mustFail(t, p.Navigate(ctx, NavigateOptions{URL: "javascript:alert(1)"}), action.CodeInvalidArgs)
	for i := 0; i < redirectLimit; i++ {
		r = mustOK(t, p.Navigate(ctx, NavigateOptions{URL: site + "/act/bounce"}))
		if !hasNotice(r, "redirected") {
			t.Errorf("redirect %d not noted", i)
		}
	}
	mustFail(t, p.Navigate(ctx, NavigateOptions{URL: site + "/act/bounce"}), action.CodeRedirectLoop)
	mustOK(t, p.Navigate(ctx, NavigateOptions{URL: site + "/act/bounce", Force: true}))
}

func testWait(t *testing.T, e *env) {
	p := e.open(t, site+"/act/nav.html")
	ctx := tctx(t)
	none := Common{Settle: "none", Observe: "none"}
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#slow"}, Common: none}))
	mustOK(t, p.Wait(ctx, WaitOptions{Text: "loaded RESULTS"}))
	mustOK(t, p.Wait(ctx, WaitOptions{Title: "/^res/i"}))
	mustOK(t, p.Wait(ctx, WaitOptions{Locator: Locator{Target: "#done"}}))
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "#hide"}, Common: none}))
	mustOK(t, p.Wait(ctx, WaitOptions{Gone: "Loading…"}))
	mustOK(t, p.Wait(ctx, WaitOptions{Locator: Locator{Target: "#spinner"}, State: "detached"}))
	mustOK(t, p.Wait(ctx, WaitOptions{URL: "*/act/nav.html"}))
	mustOK(t, p.Wait(ctx, WaitOptions{Load: "load"}))
	mustOK(t, p.Wait(ctx, WaitOptions{DOMStable: true}))
	r := mustOK(t, p.Wait(ctx, WaitOptions{NetworkIdle: true}))
	if !hasNotice(r, "network_idle_unavailable") {
		t.Error("no tracker notice")
	}
	err := mustFail(t, p.Wait(ctx, WaitOptions{Text: "never shown", Common: Common{TimeoutMS: 300}}), action.CodeWaitTimeout)
	if !strings.Contains(err.Message, "never shown") {
		t.Errorf("timeout message: %s", err.Message)
	}
	mustFail(t, p.Wait(ctx, WaitOptions{Text: "a", Title: "b"}), action.CodeInvalidArgs)
	mustFail(t, p.Wait(ctx, WaitOptions{URL: "/(/"}), action.CodeInvalidArgs)
}

func testEval(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	r := mustOK(t, p.Eval(ctx, EvalOptions{Expression: "document.title"}))
	if r.Data["value"] != "Form" {
		t.Errorf("title = %v", r.Data["value"])
	}
	r = mustOK(t, p.Eval(ctx, EvalOptions{Expression: "typeof events"}))
	if r.Data["value"] != "undefined" {
		t.Errorf("isolated world sees page globals: %v", r.Data["value"])
	}
	r = mustOK(t, p.Eval(ctx, EvalOptions{Expression: "el => el.value", Locator: Locator{Target: "#name"}}))
	if r.Data["value"] != "Old Name" {
		t.Errorf("element eval = %v", r.Data["value"])
	}
	r = mustOK(t, p.Eval(ctx, EvalOptions{Expression: "typeof events", World: "main"}))
	if r.Data["value"] != "object" || !hasNotice(r, "main_world_used") {
		t.Errorf("main world: %v %+v", r.Data, r.Notices)
	}
	r = mustOK(t, p.Eval(ctx, EvalOptions{Expression: "function(){return this.id}", World: "main", Locator: Locator{Target: "#name"}}))
	if r.Data["value"] != "name" {
		t.Errorf("main element eval = %v", r.Data["value"])
	}
	err := mustFail(t, p.Eval(ctx, EvalOptions{Expression: "nope.x"}), action.CodeEvalError)
	if !strings.Contains(err.Message, "nope") {
		t.Errorf("eval error: %s", err.Message)
	}
	mustFail(t, p.Eval(ctx, EvalOptions{Expression: "new Promise(function(){})", Common: Common{TimeoutMS: 300}}), action.CodeEvalTimeout)
	q := e.open(t, site+"/act/form.html", func(o *Options) { o.DisableMainWorld = true })
	mustFail(t, q.Eval(ctx, EvalOptions{Expression: "1", World: "main"}), action.CodeMainWorldDisabled)
}

func testBatch(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	snap(t, p, SnapshotOptions{})
	steps := []Step{
		{Tool: "fill", Run: func(ctx context.Context) *action.Result {
			return p.Fill(ctx, FillOptions{Locator: Locator{Target: "#name"}, Text: "Batch"})
		}},
		{Tool: "check", Run: func(ctx context.Context) *action.Result {
			return p.Check(ctx, CheckOptions{Locator: Locator{Target: "#news"}})
		}},
		{Tool: "click", Run: func(ctx context.Context) *action.Result {
			return p.Click(ctx, ClickOptions{Locator: Locator{Target: "#save"}})
		}},
	}
	r := mustOK(t, p.Batch(ctx, BatchOptions{Steps: steps}))
	if r.Snapshot == nil || r.Snapshot.Mode != "diff" || !strings.Contains(r.Snapshot.Text, `"Batch"`) {
		t.Errorf("batch observation: %+v", r.Snapshot)
	}
	if n := len(r.Data["steps"].([]map[string]any)); n != 3 {
		t.Errorf("steps = %d", n)
	}
	bad := append(steps[:1:1], Step{Tool: "click", Run: func(ctx context.Context) *action.Result {
		return p.Click(ctx, ClickOptions{Locator: Locator{Target: "#missing"}, Common: Common{TimeoutMS: 200}})
	}}, steps[2])
	r = p.Batch(ctx, BatchOptions{Steps: bad})
	err := mustFail(t, r, action.CodeBatchAborted)
	if !strings.Contains(err.Message, "ELEMENT_NOT_FOUND") && !strings.Contains(err.Message, "step 2") {
		t.Errorf("batch error: %s", err.Message)
	}
	if n := len(r.Data["steps"].([]map[string]any)); n != 2 {
		t.Errorf("ran %d steps", n)
	}
	mustFail(t, p.Batch(ctx, BatchOptions{}), action.CodeInvalidArgs)

	// More than 50 steps is refused before anything runs.
	ran := 0
	many := make([]Step, MaxBatchSteps+1)
	for i := range many {
		many[i] = Step{Tool: "wait", Run: func(context.Context) *action.Result { ran++; return &action.Result{OK: true} }}
	}
	mustFail(t, p.Batch(ctx, BatchOptions{Steps: many}), action.CodeInvalidArgs)
	if ran != 0 {
		t.Errorf("a batch of %d steps ran %d of them", len(many), ran)
	}
	// A batch inside a batch is refused.
	nested := []Step{{Tool: "batch", Run: func(ctx context.Context) *action.Result {
		return p.Batch(ctx, BatchOptions{Steps: steps[:1]})
	}}}
	r = p.Batch(ctx, BatchOptions{Steps: nested})
	err = mustFail(t, r, action.CodeBatchAborted)
	if !strings.Contains(err.Message, string(action.CodeInvalidArgs)) {
		t.Errorf("nested batch error: %s", err.Message)
	}
	// nth does not apply to a ref.
	txt := snap(t, p, SnapshotOptions{})
	nth := 1
	err = mustFail(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: refFor(t, txt, `"Save profile"`), Nth: &nth}}), action.CodeInvalidArgs)
	if err.Hint == "" {
		t.Error("nth with a ref: no hint")
	}
}

// testStealth checks that nothing the engine did is visible to the page
// and that no banned protocol method was sent.
func testStealth(t *testing.T, e *env) {
	p := e.open(t, site+"/act/form.html")
	ctx := tctx(t)
	const probe = `function(){var own=Object.getOwnPropertyNames(window).filter(function(k){return !/^on/.test(k)}).sort();
var attrs=[];document.querySelectorAll('*').forEach(function(e){for(var i=0;i<e.attributes.length;i++)attrs.push(e.attributes[i].name)});
return {globals:own.length,attrs:Array.from(new Set(attrs)).sort().join(',')}}`
	var before, after map[string]any
	gctx := cdp.WithGrant(ctx, cdp.GrantMainWorld, "test probe")
	if err := p.o.Worlds.CallMainWorld(gctx, p.s, "", probe, nil, &before); err != nil {
		t.Fatal(err)
	}
	snap(t, p, SnapshotOptions{})
	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#name"}, Text: "x"}))
	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "text=Newsletter"}}))
	mustOK(t, p.Wait(ctx, WaitOptions{DOMStable: true}))
	if err := p.o.Worlds.CallMainWorld(gctx, p.s, "", probe, nil, &after); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("page-visible change:\nbefore %v\nafter  %v", before, after)
	}
	banned := map[string]bool{}
	var domains []string
	for _, r := range cdp.Rules() {
		if r.Grant == 0 && r.Condition == "" {
			if strings.HasSuffix(r.Method, ".*") {
				domains = append(domains, strings.TrimSuffix(r.Method, "*"))
			} else {
				banned[r.Method] = true
			}
		}
	}
	for _, en := range e.b.Conn().Audit().Entries() {
		if banned[en.Method] {
			t.Errorf("banned method sent: %s", en.Method)
		}
		for _, d := range domains {
			if strings.HasPrefix(en.Method, d) {
				t.Errorf("banned domain used: %s", en.Method)
			}
		}
	}
}
