package detect

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Unit tests: no browser.

func TestReportSummaryAndJSON(t *testing.T) {
	r := &Report{Mode: "headless", Browser: "Chrome/1.0", OS: "linux", Checks: []Check{
		{ID: "b.two", Status: Fail, Evidence: "x", Note: "bad"},
		{ID: "a.one", Status: Pass, Evidence: "ok"},
		{ID: "c.three", Status: Known, Evidence: "k"},
		{ID: "d.four", Status: NA},
		{ID: "e.five", Status: Pass},
	}}
	r.finish()
	if got := []string{r.Checks[0].ID, r.Checks[1].ID, r.Checks[4].ID}; got[0] != "a.one" || got[1] != "b.two" || got[2] != "e.five" {
		t.Errorf("checks not sorted: %v", got)
	}
	want := Summary{Pass: 2, Fail: 1, Known: 1, NA: 1, Score: 66}
	if r.Summary != want {
		t.Errorf("summary %+v, want %+v", r.Summary, want)
	}
	if r.OK() || len(r.Failed()) != 1 {
		t.Errorf("OK %v failed %v", r.OK(), r.Failed())
	}
	a, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := r.JSON()
	if !bytes.Equal(a, b) {
		t.Error("JSON is not stable")
	}
	var back Report
	if err := json.Unmarshal(a, &back); err != nil || back.Summary != want || len(back.Checks) != 5 {
		t.Errorf("round trip: %v %+v", err, back.Summary)
	}
	for _, k := range []string{`"mode"`, `"checks"`, `"summary"`, `"cdp_audit"`, `"status": "fail"`, `"n_a": 1`} {
		if !bytes.Contains(a, []byte(k)) {
			t.Errorf("JSON lacks %s", k)
		}
	}
	tab := r.Table()
	for _, k := range []string{"STATUS", "b.two", "bad", "score 66"} {
		if !strings.Contains(tab, k) {
			t.Errorf("table lacks %q:\n%s", k, tab)
		}
	}
	empty := &Report{}
	empty.finish()
	if empty.Summary.Score != 100 || !empty.OK() {
		t.Errorf("empty report %+v", empty.Summary)
	}
}

// bannedMethod returns a method the policy bans outright, read from the
// policy table.
func bannedMethod(t *testing.T) string {
	t.Helper()
	for _, r := range cdp.Rules() {
		if r.Grant == 0 && r.Condition == "" && !strings.HasSuffix(r.Method, ".*") {
			return r.Method
		}
	}
	t.Fatal("the policy bans nothing outright")
	return ""
}

func TestAuditSummary(t *testing.T) {
	banned := bannedMethod(t)
	if !outrightBan(banned) || outrightBan("Page.navigate") || outrightBan("Runtime.callFunctionOn") {
		t.Fatal("outrightBan disagrees with the policy table")
	}
	a := cdp.NewAuditLog(16)
	a.Record(cdp.AuditEntry{Method: "Page.navigate", Verdict: cdp.VerdictAllowed})
	from := markOf(a)
	a.Record(cdp.AuditEntry{Method: "Page.navigate", Verdict: cdp.VerdictAllowed})
	a.Record(cdp.AuditEntry{Method: banned, Verdict: cdp.VerdictAllowed})
	a.Record(cdp.AuditEntry{Method: banned, Verdict: cdp.VerdictDenied})
	a.Record(cdp.AuditEntry{Method: "Runtime.callFunctionOn", Verdict: cdp.VerdictGranted, Grant: cdp.GrantMainWorld})
	a.Record(cdp.AuditEntry{Method: "Runtime.callFunctionOn", Verdict: cdp.VerdictWarned})
	to := markOf(a)
	a.Record(cdp.AuditEntry{Method: banned, Verdict: cdp.VerdictAllowed}) // after the run
	s := summarizeAudit(a, from, to)
	if s.Calls != 5 || s.MainWorld != 1 || s.Truncated {
		t.Errorf("summary %+v", s)
	}
	if want := []string{"Runtime.callFunctionOn x1", banned + " x1"}; !slices.Equal(s.BannedSent, slices.Sorted(slices.Values(want))) {
		t.Errorf("banned %v, want %v", s.BannedSent, want)
	}
	if len(s.Denied) != 1 {
		t.Errorf("denied %v", s.Denied)
	}
	for _, c := range auditChecks(s) {
		if c.ID != "cdp.audit-complete" && c.Status != Fail {
			t.Errorf("%s %s", c.ID, c.Status)
		}
	}
	clean := summarizeAudit(a, 0, from)
	for _, c := range auditChecks(clean) {
		if c.Status != Pass {
			t.Errorf("clean run: %s %s", c.ID, c.Status)
		}
	}
	// A ring that dropped the start of the run says so.
	small := cdp.NewAuditLog(2)
	for range 5 {
		small.Record(cdp.AuditEntry{Method: "Page.navigate"})
	}
	if !summarizeAudit(small, 0, markOf(small)).Truncated {
		t.Error("overflow not noticed")
	}
}

func TestForeignFrames(t *testing.T) {
	stack := strings.Join([]string{
		"Error: probe",
		"    at proto.<computed> [as querySelector] (https://detect.test/probe/early.js:38:56)",
		"    at HTMLDocument.<anonymous> (<anonymous>:1:26)",
		"    at Array.forEach (native)",
		"    at https://detect-other.test/probe/frame.js:3:1",
	}, "\n")
	if got := foreignFrames(stack); len(got) != 0 {
		t.Errorf("clean stack flagged: %v", got)
	}
	for _, bad := range []string{
		"    at HTMLDocument.<anonymous> (pptr:evaluate;probe:3:13)",
		"    at app.js:4:14",
		"    at UtilityScript.evaluate (<anonymous>:1:2)",
		"    at x (__puppeteer_evaluation_script__:1:2)",
		"    at y (https://elsewhere.example/a.js:1:2)",
	} {
		if got := foreignFrames("Error: probe\n" + bad); len(got) != 1 {
			t.Errorf("%q not flagged: %v", bad, got)
		}
	}
}

// pointerClick records a click on target after moves pointer moves.
func pointerClick(target string, x, y float64, pressure float64, moves int) []event {
	var out []event
	ts := 100.0
	add := func(e event) {
		e.Trusted, e.TS, e.Target = true, ts, target
		e.SX, e.SY = e.X+10, e.Y+80
		ts += 16
		out = append(out, e)
	}
	for i := moves; i > 0; i-- {
		px, py := x-float64(i*30), y-float64(i*10)
		add(event{Type: "pointermove", X: px, Y: py, PType: "mouse"})
		add(event{Type: "mousemove", X: px, Y: py, MX: 30, MY: 10})
	}
	add(event{Type: "pointerover", X: x, Y: y, PType: "mouse"})
	add(event{Type: "pointerdown", X: x, Y: y, Buttons: 1, PType: "mouse", Pressure: pressure})
	add(event{Type: "mousedown", X: x, Y: y, Buttons: 1, Detail: 1})
	add(event{Type: "pointerup", X: x, Y: y, PType: "mouse"})
	add(event{Type: "mouseup", X: x, Y: y, Detail: 1})
	add(event{Type: "click", X: x, Y: y, Detail: 1, PType: "mouse"})
	return out
}

func statusOf(c *checker, id string) Status {
	for _, ck := range c.checks {
		if ck.ID == id {
			return ck.Status
		}
	}
	return ""
}

func TestInputChecks(t *testing.T) {
	keys := []event{
		{Type: "keydown", Key: "a", Code: "KeyA", KeyCode: 65, TS: 1000},
		{Type: "keypress", Key: "a", Code: "KeyA", TS: 1000},
		{Type: "input", TS: 1001},
		{Type: "keyup", Key: "a", Code: "KeyA", KeyCode: 65, TS: 1070},
		{Type: "keydown", Key: "b", Code: "KeyB", KeyCode: 66, TS: 1190},
		{Type: "keypress", Key: "b", Code: "KeyB", TS: 1190},
		{Type: "input", TS: 1191},
		{Type: "keyup", Key: "b", Code: "KeyB", KeyCode: 66, TS: 1240},
		{Type: "keydown", Key: "4", Code: "Digit4", KeyCode: 52, TS: 1330},
		{Type: "keypress", Key: "4", Code: "Digit4", TS: 1330},
		{Type: "input", TS: 1331},
		{Type: "keyup", Key: "4", Code: "Digit4", KeyCode: 52, TS: 1420},
		{Type: "keydown", Key: " ", Code: "Space", KeyCode: 32, TS: 1600},
		{Type: "keypress", Key: " ", Code: "Space", TS: 1600},
		{Type: "input", TS: 1601},
		{Type: "keyup", Key: " ", Code: "Space", KeyCode: 32, TS: 1640},
	}
	for i := range keys {
		keys[i].Trusted = true
	}
	human := append(pointerClick("target", 500, 300, 0.5, 15), keys...)
	// Shift the key timestamps after the pointer ones.
	for i := range human {
		if i >= len(human)-len(keys) {
			human[i].TS += 1000
		}
	}
	c := &checker{}
	inputChecks(c, &observation{events: human, inputRan: true, live: liveView{Win: []int{1360, 860, 10, 0, 1360, 780}}})
	for _, ck := range c.checks {
		if ck.Status != Pass {
			t.Errorf("human input: %s %s %s (%s)", ck.ID, ck.Status, ck.Note, ck.Evidence)
		}
	}

	// What a careless driver does: no pressure, no trail, untrusted,
	// keyCode 0, identical timing.
	bot := pointerClick("target", 500, 300, 0, 0)
	bot[2].Trusted = false
	for i := range keys {
		k := keys[i]
		k.TS = 5000 + float64(i/4)*50 + float64(i%4)*10
		if k.Type == "keydown" {
			k.KeyCode = 0
		}
		bot = append(bot, k)
	}
	c = &checker{}
	inputChecks(c, &observation{events: bot, inputRan: true})
	for _, id := range []string{"input.trusted", "input.pointer-sequence", "input.pointer-pressure", "input.key-events", "input.key-timing", "input.movement"} {
		if st := statusOf(c, id); st != Fail {
			t.Errorf("careless input: %s is %s", id, st)
		}
	}

	// A driver error fails every input check rather than passing them.
	c = &checker{}
	inputChecks(c, &observation{inputRan: true, inputErr: "boom"})
	if len(c.checks) == 0 || slices.ContainsFunc(c.checks, func(ck Check) bool { return ck.Status != Fail }) {
		t.Errorf("driver error: %+v", c.checks)
	}
}

// The fixture handler serves every probe file with its type and policy,
// fills in the request headers and echoes them.
func TestProbeHandler(t *testing.T) {
	sub, err := subProbeFiles()
	if err != nil {
		t.Fatal(err)
	}
	h := probeHandler(sub)
	get := func(path string) (*httptest.ResponseRecorder, string) {
		req := httptest.NewRequest("GET", "https://"+ProbeHost+path, nil)
		req.Header.Set("User-Agent", "UA<&>")
		req.Header.Set("Sec-Ch-Ua", `"X";v="1"`)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		b, _ := io.ReadAll(w.Result().Body)
		return w, string(b)
	}
	w, body := get("/probe/index.html")
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'") ||
		strings.Contains(body, "{{NAV}}") || !strings.Contains(body, `UA\u003c\u0026\u003e`) || !strings.Contains(body, "&#34;X") {
		t.Errorf("index: %d %v %q", w.Code, w.Header(), body[:200])
	}
	for _, f := range []string{"collect.js", "early.js", "probe.js", "worker.js", "shared.js", "sw.js", "frame.js", "popup.js", "part.js"} {
		if w, _ := get("/probe/" + f); w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
			t.Errorf("%s: %d %s", f, w.Code, w.Header().Get("Content-Type"))
		}
	}
	w, body = get("/probe/echo")
	var hd map[string]string
	if err := json.Unmarshal([]byte(body), &hd); err != nil || hd["User-Agent"] != "UA<&>" || hd["Sec-Ch-Ua"] != `"X";v="1"` {
		t.Errorf("echo %v %v", err, hd)
	}
	if w, _ := get("/probe/../../harness.go"); w.Code != 404 {
		t.Errorf("escape: %d", w.Code)
	}
	if w, _ := get("/probe/missing.js"); w.Code != 404 {
		t.Errorf("missing: %d", w.Code)
	}
}

// The probe scripts are fixtures served to pages, but they must not carry
// what would give an automation tool away if one were ever injected, and
// they never name a script.
func TestProbeScriptsCarryNoScriptNames(t *testing.T) {
	sub, err := subProbeFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"collect.js", "early.js", "probe.js", "worker.js", "shared.js", "sw.js", "frame.js", "popup.js", "part.js"} {
		b, err := fs.ReadFile(sub, f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "sourceURL") {
			t.Errorf("%s names itself", f)
		}
	}
}

// TestWindowChecks proves the window-geometry checks have teeth: a session
// window, same-site popup or new tab without a size fails, a cross-site
// popup without one at its first script is only a known limitation, one
// that stays without a size fails, and a background tab fails when it
// differs from one opened by a modifier click.
func TestWindowChecks(t *testing.T) {
	ok := []int{1200, 800, 0, 0, 1200, 800}
	zero := []int{0, 0, 0, 0, 1200, 800}
	good := func(via string) winSample { return winSample{via: via, First: ok, Later: ok} }
	bad := func(via string) winSample { return winSample{via: via, First: zero, Later: zero} }
	clean := func() windowPhase {
		return windowPhase{windows: []winSample{good("w")}, newTabs: []winSample{good("t")}, crossSite: []winSample{good("x")},
			background: []winSample{bad("b")}, userBackground: []winSample{bad("u")}}
	}
	type want struct {
		windows               bool // environment.window-size gets a problem
		newTab, cross, backgr Status
	}
	cases := []struct {
		name   string
		change func(*windowPhase)
		want   want
	}{
		{"clean", func(*windowPhase) {}, want{false, Pass, Pass, Pass}},
		{"window zero", func(w *windowPhase) { w.windows[0].First = zero }, want{true, Pass, Pass, Pass}},
		{"popup zero later", func(w *windowPhase) { w.windows = append(w.windows, winSample{via: "p", First: ok, Later: zero}) }, want{true, Pass, Pass, Pass}},
		{"popup missing", func(w *windowPhase) { w.errs = []string{"same-site popup 3: timeout"} }, want{true, Pass, Pass, Pass}},
		{"new tab zero", func(w *windowPhase) { w.newTabs[0] = bad("t") }, want{false, Fail, Pass, Pass}},
		{"new tab missing", func(w *windowPhase) { w.tabErrs = []string{"tab 0: timeout"} }, want{false, Fail, Pass, Pass}},
		{"cross-site first zero", func(w *windowPhase) { w.crossSite[0].First = zero }, want{false, Pass, Known, Pass}},
		{"cross-site stays zero", func(w *windowPhase) { w.crossSite[0] = bad("x") }, want{false, Pass, Fail, Pass}},
		{"cross-site missing", func(w *windowPhase) { w.crossErrs = []string{"cross-site popup 0: timeout"} }, want{false, Pass, Fail, Pass}},
		{"background differs", func(w *windowPhase) { w.background[0] = good("b") }, want{false, Pass, Pass, Fail}},
		{"both sized", func(w *windowPhase) { w.background[0], w.userBackground[0] = good("b"), good("u") }, want{false, Pass, Pass, Pass}},
		{"no reference", func(w *windowPhase) { w.userBackground = nil }, want{false, Pass, Pass, Fail}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := clean()
			tc.change(&w)
			c := &checker{}
			p, ev := windowChecks(c, &w)
			if (len(p) > 0) != tc.want.windows {
				t.Errorf("window-size problems %v (evidence %q), want some: %v", p, ev, tc.want.windows)
			}
			for id, st := range map[string]Status{"environment.window-size-new-tab": tc.want.newTab,
				"environment.window-size-cross-site-popup": tc.want.cross, "environment.window-size-background-tab": tc.want.backgr} {
				if got := statusOf(c, id); got != st {
					t.Errorf("%s is %s, want %s", id, got, st)
				}
			}
		})
	}
}

// TestPlatformVersionRule checks the platform-version rule against values
// recorded from real browsers and against the ones an override can get
// wrong.
func TestPlatformVersionRule(t *testing.T) {
	cases := []struct {
		platform, v string
		ok          bool
	}{
		// Recorded: headed Chrome 158 on Ubuntu (CI, under a virtual
		// display) reports the empty string, as Chromium's source and the
		// specification say it must.
		{"Linux", "", true},
		// What the headless identity presents on Linux: the kernel release.
		{"Linux", "6.8.0", false},
		{"Linux", "6.11.0-1018-azure", false},
		// Recorded: Chrome 158 on macOS 26.
		{"macOS", "26.6.2", true},
		{"macOS", "15.1.0", true},
		{"macOS", "10.15.7", true},
		{"macOS", "", false},
		{"macOS", "26.6", false},
		// Windows: the Universal API contract version.
		{"Windows", "15.0.0", true},
		{"Windows", "19.0.0", true},
		{"Windows", "10.0.0", true},
		{"Windows", "0.3.0", true},
		{"Windows", "14.1.0", true},
		{"Windows", "15.0.3", false},
		{"Windows", "", false},
		{"Windows", "10.0.22631", false},
	}
	for _, tc := range cases {
		prob, covered := platformVersionRule(tc.platform, tc.v)
		if !covered || (prob == "") != tc.ok {
			t.Errorf("%s %q: problem %q covered %v, want ok %v", tc.platform, tc.v, prob, covered, tc.ok)
		}
	}
	if _, covered := platformVersionRule("Chrome OS", "1.0.0"); covered {
		t.Error("a platform without a rule is covered")
	}

	// The check over contexts and requests, with the values the headed CI
	// run recorded on Linux and with the headless override's.
	run := func(platform, pv, header, model string) Status {
		hi := &highEntropy{Architecture: "x86", Bitness: "64", Model: model, PlatformVersion: pv, UAFullVersion: "158.0.8127.88"}
		v := &identityView{UAPlatform: platform, High: hi, Headers: map[string]string{"Sec-Ch-Ua-Platform-Version": header}}
		c := &checker{}
		platformVersionCheck(c, nil, []ctxView{{"page", v}, {"worker", &identityView{UAPlatform: platform, High: hi}}})
		return statusOf(c, "identity.platform-version")
	}
	for _, tc := range []struct {
		name                        string
		platform, pv, header, model string
		want                        Status
	}{
		{"linux headed", "Linux", "", `""`, "", Pass},
		{"linux headless override", "Linux", "6.8.0", `"6.8.0"`, "", Fail},
		{"linux header only", "Linux", "", `"6.8.0"`, "", Fail},
		{"mac", "macOS", "26.6.2", `"26.6.2"`, "", Pass},
		{"mac empty", "macOS", "", `""`, "", Fail},
		{"windows contract", "Windows", "15.0.0", `"15.0.0"`, "", Pass},
		{"windows empty", "Windows", "", "", "", Fail},
		{"desktop model", "Linux", "", `""`, "Pixel 9", Fail},
		{"header never sent", "Linux", "", "", "", Fail},
	} {
		if got := run(tc.platform, tc.pv, tc.header, tc.model); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// probe.target-init fails for a target that ran after a failed hook, and
// passes (listing them) for one the product withheld and for a late reply
// to the resume.
func TestTargetInitCheck(t *testing.T) {
	core := initFailure{target: "A", hook: "core", text: "core of A"}
	for _, c := range []struct {
		name  string
		fails []initFailure
		want  Status
	}{
		{"none", nil, Pass},
		{"ran after a failed hook", []initFailure{core}, Fail},
		{"withheld", []initFailure{core, {target: "A", hook: "withheld", text: "A closed"}}, Pass},
		{"late resume reply", []initFailure{{target: "B", hook: "resume", text: "B resume"}}, Pass},
		{"another target withheld", []initFailure{core, {target: "B", hook: "withheld", text: "B closed"}}, Fail},
		{"a later hook failed and it ran", []initFailure{{target: "C", hook: "domrec", text: "C domrec"}}, Fail},
	} {
		var ck checker
		ck.targetInit(c.fails)
		if len(ck.checks) != 1 || ck.checks[0].ID != "probe.target-init" || ck.checks[0].Status != c.want {
			t.Errorf("%s: %+v, want %s", c.name, ck.checks, c.want)
		}
	}
}
