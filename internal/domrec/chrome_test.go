package domrec_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/domrec"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/rrweb"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

type env struct {
	b   *launcher.Browser
	m   *targets.Manager
	reg *worlds.Registry
	rec *domrec.Recorder

	mu      sync.Mutex
	batches []domrec.Payload
}

func start(t *testing.T) *env {
	t.Helper()
	chrometest.Require(t)
	site := testsite.Start(t)
	e := &env{}
	e.b = chrometest.Launch(t, chrometest.Options(t, site))
	var err error
	if e.reg, err = worlds.New(e.b.Conn(), worlds.RandomName(), worlds.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.reg.Close)
	e.rec, err = domrec.New(domrec.Options{Worlds: e.reg, Deliver: func(b domrec.Batch) {
		p, ok := e.rec.Decode(b)
		if !ok {
			return
		}
		e.mu.Lock()
		e.batches = append(e.batches, p)
		e.mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	e.m = targets.New(e.b.Conn(), targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			e.reg.Track(tg.Session())
		}
	}})
	e.m.AddHook(targets.Hook{Name: "domrec", Priority: 40, Types: []string{"page"}, Run: func(ctx context.Context, tg *targets.Target) error {
		return e.rec.Attach(ctx, tg.Session())
	}})
	t.Cleanup(e.m.Close)
	if err := e.m.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	return e
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func (e *env) open(t *testing.T, url string) *cdp.Session {
	t.Helper()
	tg, err := e.m.Open(ctx(t), "", targets.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e.nav(t, tg.Session(), url)
	return tg.Session()
}

func (e *env) nav(t *testing.T, s *cdp.Session, url string) {
	t.Helper()
	loaded := s.Listen(page.LoadEventFired.Method)
	defer loaded.Close()
	c := ctx(t)
	if res, err := cdproto.Call(c, s, page.Navigate, page.NavigateParams{URL: url}); err != nil || res.ErrorText != "" {
		t.Fatalf("navigate %s: %v %s", url, err, res.ErrorText)
	}
	select {
	case <-loaded.C():
	case <-c.Done():
		t.Fatalf("%s did not load", url)
	}
}

// events returns every event recorded so far, in order.
func (e *env) events() []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []map[string]any
	for _, b := range e.batches {
		var evs []map[string]any
		_ = json.Unmarshal(b.Events, &evs)
		out = append(out, evs...)
	}
	return out
}

func (e *env) waitFor(t *testing.T, what string, ok func([]map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if evs := e.events(); ok(evs) {
			return evs
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s (%d events)", what, len(e.events()))
	return nil
}

func countType(evs []map[string]any, typ float64) int {
	n := 0
	for _, ev := range evs {
		if ev["type"] == typ {
			n++
		}
	}
	return n
}

// snapshotsWith returns the full snapshots that hold text: those of one page, not of the blank
// documents of the other tabs (or of the tab before it navigated), which are recorded too.
func snapshotsWith(evs []map[string]any, text string) []map[string]any {
	var out []map[string]any
	for _, ev := range evs {
		if ev["type"] == float64(2) {
			if b, _ := json.Marshal(ev); strings.Contains(string(b), text) {
				out = append(out, ev)
			}
		}
	}
	return out
}

func TestChromeRecordsThroughTheWorldAndSurvivesNavigation(t *testing.T) {
	e := start(t)
	s := e.open(t, "https://app.test/record/form.html")
	// Every page of the browser is recorded, the blank documents that come before the page
	// included, and batches leave on a timer: the first full snapshot to arrive need not be the
	// page's. Wait for the page's own snapshot, and for its same-origin frame, which rrweb adds when
	// the frame has loaded (in that snapshot, or in an event of its own after it).
	e.waitFor(t, "the page's full snapshot", func(evs []map[string]any) bool { return len(snapshotsWith(evs, "Account settings")) >= 1 })
	e.waitFor(t, "the same-origin frame in the recording", func(evs []map[string]any) bool {
		b, _ := json.Marshal(evs)
		return strings.Contains(string(b), "Inside the same-origin frame")
	})
	e.nav(t, s, "https://app.test/record/probe.html")
	e.waitFor(t, "a snapshot of the second document", func(evs []map[string]any) bool {
		b, _ := json.Marshal(evs)
		return countType(evs, 2) >= 2 && strings.Contains(string(b), "Recording probe")
	})
	// The page's own world sees no binding and no control object.
	var keys []string
	if err := e.reg.CallMainWorld(cdp.WithGrant(ctx(t), cdp.GrantMainWorld, "test"), s, "",
		`function (names) { return names.filter(function (k) { return k in window || document.querySelector(k) !== null }) }`,
		[]any{e.rec.Names()}, &keys); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Errorf("the page's world sees %v", keys)
	}
	for _, en := range e.b.Conn().Audit().Entries() {
		if en.Verdict == cdp.VerdictDenied {
			continue
		}
		if en.Method == "Runtime"+".enable" || strings.HasPrefix(en.Method, "Debugger.") || en.Method == "Console"+".enable" || en.Grant == cdp.GrantMainWorld && !strings.Contains(en.Method, "Runtime.callFunctionOn") && en.Method != "DOM.resolveNode" {
			t.Errorf("sent %s", en.Method)
		}
	}
}

type probeReport struct {
	Seq          int      `json:"seq"`
	Globals      []string `json:"globals"`
	Foreign      []string `json:"foreign"`
	ForeignCount int      `json:"foreignCount"`
	Messages     []string `json:"messages"`
	Patched      []string `json:"patched"`
	Resources    []string `json:"resources"`
	Frames       int      `json:"frames"`
	RRAttrs      int      `json:"rrAttrs"`
}

func (e *env) probe(t *testing.T, s *cdp.Session, after int) probeReport {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var raw string
		_ = e.reg.CallValue(ctx(t), s, "", `function () { var p = document.getElementById('probe'); return p ? p.textContent : '' }`, nil, &raw)
		var r probeReport
		if raw != "" && json.Unmarshal([]byte(raw), &r) == nil && r.Seq > after {
			return r
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the probe page did not report")
	return probeReport{}
}

func TestChromePageCannotTellItIsRecorded(t *testing.T) {
	e := start(t)
	s := e.open(t, "https://app.test/record/probe.html")
	e.waitFor(t, "a full snapshot", func(evs []map[string]any) bool { return countType(evs, 2) >= 1 })
	// Let the page switch its password field, insert rules and attach a shadow root many times.
	first := e.probe(t, s, 0)
	time.Sleep(2 * time.Second)
	if err := e.rec.Snapshot(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	r := e.probe(t, s, first.Seq+10)
	if len(r.Globals) != 0 || r.ForeignCount != 0 || len(r.Messages) != 0 || len(r.Patched) != 0 ||
		len(r.Resources) != 0 || r.Frames != 0 || r.RRAttrs != 0 {
		t.Errorf("the page noticed the recording: %+v", r)
	}
	if n := countType(e.events(), 3); n == 0 {
		t.Error("no incremental events were recorded, so the probe proves nothing")
	}
	// The probe does notice a change made from the page's own world.
	if err := e.reg.CallMainWorld(cdp.WithGrant(ctx(t), cdp.GrantMainWorld, "test"), s, "",
		`function () { window.leak = 1; document.body.setAttribute('data-x', '1'); return 0 }`, nil, nil); err != nil {
		t.Fatal(err)
	}
	r = e.probe(t, s, r.Seq+2)
	if len(r.Globals) == 0 || r.ForeignCount == 0 {
		t.Errorf("the probe misses changes it should see: %+v", r)
	}
}

// textOf collects a document's visible text (scripts and styles left out), whitespace folded.
const jsTextOf = `function textOf(doc) {
	var out = [];
	(function walk(n) {
		for (var c = n.firstChild; c; c = c.nextSibling) {
			if (c.nodeType === 3) { var t = c.textContent.replace(/\s+/g, ' ').trim(); if (t) out.push(t); }
			else if (c.nodeType === 1 && !/^(SCRIPT|STYLE|NOSCRIPT|TEMPLATE)$/.test(c.tagName)) walk(c);
		}
	})(doc.body);
	return out.join(' ');
}`

// A recording replays to the page it recorded: the vendored replayer, run on the recorded
// events, rebuilds the same text, list and same-origin frame as the live page shows.
func TestChromeReplayRebuildsThePage(t *testing.T) {
	e := start(t)
	s := e.open(t, "https://app.test/record/form.html")
	e.waitFor(t, "a full snapshot", func(evs []map[string]any) bool { return countType(evs, 2) >= 1 })
	if err := e.reg.CallMainWorld(cdp.WithGrant(ctx(t), cdp.GrantMainWorld, "test"), s, "", `function () {
		var tok = document.getElementById('token');
		tok.value = 'plain words';
		tok.dispatchEvent(new Event('input'));
		tok.dispatchEvent(new Event('change'));
		document.getElementById('save').click();
		document.getElementById('save').click();
		return 0;
	}`, nil, nil); err != nil {
		t.Fatal(err)
	}
	evs := e.waitFor(t, "the second save", func(evs []map[string]any) bool {
		b, _ := json.Marshal(evs)
		return strings.Contains(string(b), "Saved item 2")
	})
	type view struct {
		Text  string `json:"text"`
		Items int    `json:"items"`
		Inner string `json:"inner"`
		Value string `json:"value"`
	}
	var live view
	if err := e.reg.CallValue(ctx(t), s, "", `function () { `+jsTextOf+`
		var f = document.getElementById('inner');
		return { text: textOf(document), items: document.querySelectorAll('#items li').length,
			inner: f && f.contentDocument ? textOf(f.contentDocument) : '' };
	}`, nil, &live); err != nil {
		t.Fatal(err)
	}
	src, err := rrweb.ReplayScript()
	if err != nil {
		t.Fatal(err)
	}
	other := e.open(t, "https://app.test/record/inner.html")
	var got view
	if err := e.reg.CallValue(ctx(t), other, "", `async function (src, events) { `+jsTextOf+`
		var module = { exports: {} };
		(new Function('module', 'exports', src))(module, module.exports);
		var root = document.createElement('div');
		document.body.appendChild(root);
		var r = new module.exports.Replayer(events, { root: root, UNSAFE_replayCanvas: false, showWarning: false, mouseTail: false });
		// Events strictly before the offset are applied: one past the last one.
		r.pause(r.getMetaData().totalTime + 1);
		await new Promise(function (ok) { setTimeout(ok, 300); });
		var doc = r.iframe.contentDocument;
		var f = doc.getElementById('inner');
		var tok = doc.getElementById('token');
		return { text: textOf(doc), items: doc.querySelectorAll('#items li').length,
			inner: f && f.contentDocument && f.contentDocument.body ? textOf(f.contentDocument) : '',
			value: tok ? tok.value : 'missing' };
	}`, []any{string(src), evs}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Text != live.Text || got.Items != live.Items || got.Inner != live.Inner || live.Items != 2 {
		t.Errorf("the replay differs from the page:\nlive   %+v\nreplay %+v", live, got)
	}
	// Input values are masked at the source.
	if got.Value != "********" {
		t.Errorf("the token field replays as %q", got.Value)
	}
	t.Logf("replayed %d events: %q", len(evs), got.Text)

}

// A field a secret goes into is left out whole from the next snapshot on, through the element's
// handle in our world; the call passes the protocol policy.
func TestChromeMarkLeavesAFieldOut(t *testing.T) {
	e := start(t)
	s := e.open(t, "https://app.test/record/form.html")
	e.waitFor(t, "the page's full snapshot", func(evs []map[string]any) bool { return len(snapshotsWith(evs, "Account settings")) >= 1 })
	obj, err := e.reg.Call(ctx(t), s, "", `function () { return document.getElementById('token') }`, nil, worlds.CallOptions{})
	if err != nil || obj == nil || obj.ObjectID == "" {
		t.Fatalf("handle: %v %+v", err, obj)
	}
	if err := e.rec.Mark(ctx(t), s, obj.ObjectID); err != nil {
		t.Fatal(err)
	}
	if err := e.rec.Snapshot(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	evs := e.waitFor(t, "a second snapshot of the page", func(evs []map[string]any) bool { return len(snapshotsWith(evs, "Account settings")) >= 2 })
	snaps := snapshotsWith(evs, "Account settings")
	b, _ := json.Marshal(snaps[len(snaps)-1])
	if strings.Contains(string(b), `"id":"token"`) || !strings.Contains(string(b), `"id":"email"`) {
		t.Errorf("the marked field is still in the snapshot")
	}
	for _, en := range e.b.Conn().Audit().Entries() {
		if en.Verdict == cdp.VerdictDenied {
			t.Errorf("denied %s", en.Method)
		}
	}
}

// A same-origin frame the start-up script did not run in (here: made while the recording was
// suspended) gets the same answers from the top document's recorder before it records the frame,
// so its secret fields are still left out.
func TestChromeFrameWithoutTheScriptKeepsFieldsOut(t *testing.T) {
	e := start(t)
	s := e.open(t, "https://app.test/record/written-frame.html")
	e.waitFor(t, "the written frame", func(evs []map[string]any) bool {
		b, _ := json.Marshal(evs)
		return strings.Contains(string(b), "written text")
	})
	if b, _ := json.Marshal(e.events()); strings.Contains(string(b), `"wpw"`) || strings.Contains(string(b), `"wpin"`) {
		t.Errorf("a secret field of the written frame is recorded: %s", b)
	}
	e.rec.Suspend(ctx(t))
	if _, err := e.reg.Call(ctx(t), s, "", `function () {
		var f = document.createElement('iframe');
		document.body.appendChild(f);
		var d = f.contentDocument;
		d.open();
		d.write('<!doctype html><body><input id="lpw" type="password"><p>late frame text</p></body>');
		d.close();
		return 0 }`, nil, worlds.CallOptions{ReturnByValue: true}); err != nil {
		t.Fatal(err)
	}
	e.rec.Resume(ctx(t))
	evs := e.waitFor(t, "the late frame", func(evs []map[string]any) bool {
		b, _ := json.Marshal(evs)
		return strings.Contains(string(b), "late frame text")
	})
	if b, _ := json.Marshal(evs); strings.Contains(string(b), `"lpw"`) {
		t.Errorf("a secret field of a frame made while suspended is recorded")
	}
}

// Everything inside a marked element is left out, text changes deep inside it included.
func TestChromeMarkCoversWhatIsInside(t *testing.T) {
	e := start(t)
	s := e.open(t, "https://app.test/record/written-frame.html")
	e.waitFor(t, "a full snapshot", func(evs []map[string]any) bool { return countType(evs, 2) >= 1 })
	obj, err := e.reg.Call(ctx(t), s, "", `function () { return document.getElementById('ce') }`, nil, worlds.CallOptions{})
	if err != nil || obj == nil || obj.ObjectID == "" {
		t.Fatalf("handle: %v %+v", err, obj)
	}
	if err := e.rec.Mark(ctx(t), s, obj.ObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.reg.Call(ctx(t), s, "", `function () {
		document.getElementById('cep').firstChild.data = 'Kx7-typed-in-place';
		var b = document.createElement('b'); b.textContent = 'Kx7-added-inside';
		document.getElementById('cep').appendChild(b);
		document.querySelector('h1').textContent = 'changed outside';
		return 0 }`, nil, worlds.CallOptions{ReturnByValue: true}); err != nil {
		t.Fatal(err)
	}
	evs := e.waitFor(t, "the change outside", func(evs []map[string]any) bool {
		b, _ := json.Marshal(evs)
		return strings.Contains(string(b), "changed outside")
	})
	if b, _ := json.Marshal(evs); strings.Contains(string(b), "Kx7-") {
		t.Errorf("text inside the marked element is recorded: %s", b)
	}
}

// A snapshot too large to send stops the document's recording: reported once, and the service's
// requests for a snapshot change nothing. Only the tab the test opened counts: every page of the
// browser is recorded, and the tab a browser starts with may hold a document of its own that
// does not fit either (a start page rather than an empty one), which says so once for itself.
func TestChromeTooLargeIsReportedOnce(t *testing.T) {
	chrometest.Require(t)
	site := testsite.Start(t)
	b := chrometest.Launch(t, chrometest.Options(t, site))
	reg, err := worlds.New(b.Conn(), worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	st := domrec.DefaultSettings(0)
	st.MaxBatch, st.ResnapMS, st.RetryMS = 600, 500, 200
	var mu sync.Mutex
	type batch struct {
		domrec.Payload
		tab string // the CDP session it came through
	}
	var got []batch
	var rec *domrec.Recorder
	rec, err = domrec.New(domrec.Options{Worlds: reg, Settings: st, Deliver: func(bt domrec.Batch) {
		if p, ok := rec.Decode(bt); ok {
			mu.Lock()
			got = append(got, batch{p, string(bt.Session.ID())})
			mu.Unlock()
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	m := targets.New(b.Conn(), targets.Options{OnAttach: func(tg *targets.Target) { reg.Track(tg.Session()) }})
	m.AddHook(targets.Hook{Name: "domrec", Priority: 40, Types: []string{"page"}, Run: func(ctx context.Context, tg *targets.Target) error {
		return rec.Attach(ctx, tg.Session())
	}})
	t.Cleanup(m.Close)
	if err := m.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	e := &env{b: b, m: m, reg: reg, rec: rec}
	s := e.open(t, "https://app.test/record/form.html")
	time.Sleep(time.Second)
	for i := 0; i < 3; i++ {
		_ = rec.Snapshot(ctx(t), s)
		time.Sleep(300 * time.Millisecond)
	}
	time.Sleep(time.Second)
	mu.Lock()
	defer mu.Unlock()
	// Every batch with the tab and document it came from, for a failure's message.
	var seen []string
	perDoc := map[string]int{}
	var mine []batch
	for _, p := range got {
		tab := "another tab"
		if p.tab == string(s.ID()) {
			tab = "the opened tab"
			mine = append(mine, p)
		}
		if p.TooLarge {
			perDoc[p.Doc]++
		}
		seen = append(seen, fmt.Sprintf("{%s doc %s epoch %d seq %d lost %d too-large %v}", tab, p.Doc, p.Epoch, p.Seq, p.Lost, p.TooLarge))
	}
	all := strings.Join(seen, " ")
	for doc, n := range perDoc {
		if n != 1 {
			t.Errorf("document %s sent %d too-large reports, want 1: %s", doc, n, all)
		}
	}
	big, page := 0, ""
	for _, p := range mine {
		if p.TooLarge {
			big++
			page = p.Doc
		}
	}
	if big != 1 {
		t.Fatalf("%d too-large reports from the opened tab, want 1: %s", big, all)
	}
	for _, p := range mine {
		// The tab's first, empty document may have sent its own small batch before the page.
		if p.Doc == page && string(p.Events) != "[]" {
			t.Errorf("a batch from the page after giving up: %.200s (%s)", p.Events, all)
		}
	}
}
