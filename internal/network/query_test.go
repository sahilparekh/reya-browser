package network

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func ids(res ListResult) []string {
	out := make([]string, len(res.Entries))
	for i, s := range res.Entries {
		out[i] = s.ID
	}
	return out
}

func TestFilterForms(t *testing.T) {
	r := New(Config{})
	defer r.Close()
	now := time.Now()
	add := func(method, url, typ string, status int, state, tab string, age time.Duration) string {
		return addEntry(r, func(e *Entry) {
			e.Method, e.URL, e.Type, e.Status, e.State, e.Tab = method, url, typ, status, state, tab
			e.Start = now.Add(-age)
		}).ID
	}
	add("GET", "https://app.test/dashboard", "document", 200, StateDone, "t1", time.Hour)       // r1
	add("GET", "https://app.test/api/me", "fetch", 200, StateDone, "t1", time.Minute)           // r2
	add("POST", "https://app.test/api/session", "fetch", 401, StateDone, "t1", 30*time.Second)  // r3
	add("GET", "https://ads.test/px.gif", "image", 0, StateFailed, "t1", 10*time.Second)        // r4
	add("GET", "https://app.test/static/app.js", "script", 200, StateDone, "t2", 5*time.Second) // r5
	add("GET", "https://app.test/api/poll?since=1", "xhr", 0, StatePending, "t2", time.Second)  // r6
	add("GET", "https://cdn.test/report.csv", "other", 500, StateDone, "sw", 0)                 // r7
	add("PUT", "https://app.test/api/upload/x", "xhr", 204, StateDone, "t1", 0)                 // r8
	cases := []struct {
		q    Query
		want string
	}{
		{Query{Scope: "session"}, "r1 r2 r3 r4 r6 r7 r8"}, // successful static hidden by default
		{Query{Scope: "session", Type: "all"}, "r1 r2 r3 r4 r5 r6 r7 r8"},
		{Query{Scope: "session", Type: "api"}, "r2 r3 r6 r8"},
		{Query{Scope: "session", Type: "image,script"}, "r4 r5"},
		{Query{Scope: "session", URL: "/api/"}, "r2 r3 r6 r8"},
		{Query{Scope: "session", URL: "**/api/*"}, "r2 r3 r6"},
		{Query{Scope: "session", URL: "app.test/api/{me,session}"}, "r2 r3"},
		{Query{Scope: "session", URL: "*.csv"}, "r7"},
		{Query{Scope: "session", URL: "**/upload*"}, ""},
		{Query{Scope: "session", URL: "**/upload/*"}, "r8"},
		{Query{Scope: "session", URL: `/poll\?since=\d/`}, "r6"},
		{Query{Scope: "session", Method: "post,put"}, "r3 r8"},
		{Query{Scope: "session", Status: "2xx"}, "r1 r2 r8"},
		{Query{Scope: "session", Status: "400-599"}, "r3 r7"},
		{Query{Scope: "session", Status: "!2xx", Type: "all"}, "r3 r4 r6 r7"},
		{Query{Scope: "session", Status: "2xx-3xx", Type: "all"}, "r1 r2 r5 r8"},
		{Query{Scope: "session", Status: "failed"}, "r4"},
		{Query{Scope: "session", Status: "pending"}, "r6"},
		{Query{Scope: "session", Status: "401,500"}, "r3 r7"},
		{Query{Scope: "session", Since: "-45s"}, "r3 r4 r6 r7 r8"},
		{Query{Scope: "session", Until: now.Add(-50 * time.Second).Format(time.RFC3339Nano)}, "r1 r2"},
		{Query{Scope: "session", Tab: "t2", Type: "all"}, "r5 r6"},
		{Query{Scope: "session", ActiveTab: "sw"}, "r7"},
		{Query{Scope: "session", Tab: "all", ActiveTab: "sw"}, "r1 r2 r3 r4 r6 r7 r8"},
		{Query{Scope: "session", After: "n3"}, "r4 r6 r7 r8"},
		{Query{Scope: "session", Before: "n3"}, "r1 r2"},
		{Query{Scope: "session", Limit: 2}, "r7 r8"},
		{Query{Scope: "action", ActionSeq: 6}, "r7 r8"},
		{Query{Scope: "session", Q: "ADS.test"}, "r4"},
		{Query{Scope: "session", Q: "/api/(me|poll)/"}, "r2 r6"},
	}
	for _, c := range cases {
		f, err := ParseQuery(c.q, now)
		if err != nil {
			t.Fatalf("%+v: %v", c.q, err)
		}
		if got := strings.Join(ids(r.List(f)), " "); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.q, got, c.want)
		}
	}
}

func TestBadFilters(t *testing.T) {
	for _, q := range []Query{
		{URL: "/(/"}, {Status: "2yy"}, {Status: "700"}, {Status: "500-400"}, {Type: "images"}, {Type: "!all"},
		{Scope: "tab"}, {Since: "yesterday"}, {Since: "-5 minutes"}, {After: "x12"}, {Method: "GE T"},
		{URL: "{a,b"}, {URL: "a*}"}, {Q: "/[/"}, {Limit: -1}, {URL: strings.Repeat("a", 5000)},
	} {
		_, err := ParseQuery(q, time.Now())
		var ae *action.Error
		if err == nil || action.CodeOf(err) != CodeBadFilter {
			t.Errorf("%+v: want NET_BAD_FILTER, got %v", q, err)
			continue
		}
		if ae = err.(*action.Error); ae.Hint == "" {
			t.Errorf("%+v: no hint", q)
		}
	}
}

func TestStoreBoundsAndCursorGap(t *testing.T) {
	r := New(Config{Limits: Limits{MaxEntries: 100}})
	defer r.Close()
	for i := 0; i < 20_000; i++ {
		addEntry(r, func(e *Entry) { e.URL = fmt.Sprintf("https://app.test/%d", i) })
	}
	st := r.Stats()
	if st.Store.Entries != 100 || st.Store.Evicted != 19_900 || st.Requests != 20_000 {
		t.Fatalf("store %+v", st.Store)
	}
	res := r.List(&Filter{After: 19_800, Limit: 10})
	if res.Gap == nil || res.Gap.Code != CodeCursorExpired || res.Gap.Dropped != 100 || len(res.Entries) != 10 {
		t.Fatalf("gap %+v entries %d", res.Gap, len(res.Entries))
	}
	if !strings.Contains(res.Notes[0], "NET_CURSOR_EXPIRED") {
		t.Fatalf("notes %v", res.Notes)
	}
	// A cursor older than the eviction log reports an upper bound.
	if res := r.List(&Filter{After: 10, Limit: 10}); res.Gap == nil || res.Gap.Dropped < 19_890 || res.Gap.Dropped > 19_900 {
		t.Fatalf("old cursor gap %+v", res.Gap)
	}
	if res := r.List(&Filter{After: r.Head() - 5}); res.Gap != nil || len(res.Entries) != 5 {
		t.Fatalf("fresh cursor: %+v", res)
	}
	if _, err := r.Get("r1"); action.CodeOf(err) != CodeRequestNotFound || !strings.Contains(err.Error(), "oldest r19901") {
		t.Fatalf("evicted get: %v", err)
	}
	// The byte cap bounds metadata too.
	r2 := New(Config{Limits: Limits{MaxMetaBytes: 64 << 10}})
	defer r2.Close()
	for i := 0; i < 1000; i++ {
		addEntry(r2, func(e *Entry) { e.URL = "https://app.test/" + strings.Repeat("x", 1000) })
	}
	if st := r2.Stats(); st.Store.MetaBytes > 64<<10 || st.Store.Evicted == 0 {
		t.Fatalf("meta cap %+v", st.Store)
	}
	if n := r2.Clear(); n == 0 || r2.Stats().Store.Entries != 0 {
		t.Fatal("clear")
	}
}

func TestFollowWaitsForMatchingChange(t *testing.T) {
	r := New(Config{})
	defer r.Close()
	addEntry(r, nil)
	f, _ := ParseQuery(Query{Scope: "session", After: Cursor(r.Head()), URL: "**/upload*"}, time.Now())
	done := make(chan ListResult, 1)
	go func() {
		res, err := r.Wait(context.Background(), f)
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	addEntry(r, func(e *Entry) { e.URL = "https://app.test/other" })
	e := addEntry(r, func(e *Entry) { e.URL = "https://app.test/upload?id=1"; e.State = StatePending })
	select {
	case res := <-done:
		if len(res.Entries) != 1 || res.Entries[0].ID != e.ID {
			t.Fatalf("follow got %+v", res.Entries)
		}
	case <-time.After(testDeadline):
		t.Fatal("wait did not return")
	}
	// A timeout returns empty with the same cursor.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	f2, _ := ParseQuery(Query{Scope: "session", After: Cursor(r.Head())}, time.Now())
	res, err := r.Wait(ctx, f2)
	if err != nil || len(res.Entries) != 0 || res.Cursor != Cursor(r.Head()) {
		t.Fatalf("timeout: %+v %v", res, err)
	}
}

func TestDefaultListFitsBudget(t *testing.T) {
	r := New(Config{})
	defer r.Close()
	for i := 0; i < 300; i++ {
		typ, state := "fetch", StateDone
		switch i % 3 {
		case 0:
			typ = "image"
		case 1:
			typ = "script"
		}
		if i%50 == 0 {
			state = StateFailed
		}
		addEntry(r, func(e *Entry) {
			e.Type, e.State, e.Status = typ, state, 200
			e.URL = fmt.Sprintf("https://app.test/api/items/%d?page=%d&sort=price", i, i)
			e.BodyBytes, e.T0, e.End = 14000, 1, 1.12
			if state == StateFailed {
				e.Status, e.Error = 0, "net::ERR_CONNECTION_RESET"
			}
		})
	}
	f, _ := ParseQuery(Query{Scope: "session"}, time.Now())
	res := r.List(f)
	if len(res.Entries) != 50 {
		t.Fatalf("got %d entries", len(res.Entries))
	}
	for _, s := range res.Entries {
		if (s.Type == "image" || s.Type == "script") && s.State != StateFailed {
			t.Fatalf("successful static shown: %+v", s)
		}
	}
	out := RenderList(res, 0)
	if lines := strings.Count(out, "\n"); lines != 51 || len(out) > 4800 {
		t.Fatalf("%d lines, %d bytes:\n%s", lines, len(out), out)
	}
	if !strings.HasPrefix(out, "# 50 of ") || !strings.Contains(out, "older: before=n") {
		t.Fatalf("header: %s", strings.SplitN(out, "\n", 2)[0])
	}
	small := RenderList(res, 100)
	if len(small) > 400 || !strings.Contains(small, "older: before=") {
		t.Fatalf("budgeted list %d bytes:\n%s", len(small), small)
	}
}

func TestListLineFormats(t *testing.T) {
	cases := []struct {
		s    Summary
		want string
	}{
		{Summary{ID: "r12", Method: "GET", Status: 200, Type: "document", URL: "https://app.test/dashboard", Size: 14000, MS: 120, State: StateDone},
			"r12 GET  200 document app.test/dashboard 14kB 120ms"},
		{Summary{ID: "r18", Method: "GET", Type: "image", URL: "https://ads.test/px.gif", State: StateFailed, Error: "net::ERR_BLOCKED_BY_CLIENT", MS: 3},
			"r18 GET  ERR_BLOCKED_BY_CLIENT image    ads.test/px.gif 3ms"},
		{Summary{ID: "r19", Method: "GET", Status: 101, Type: "websocket", URL: "wss://rt.app.test/socket", State: StatePending, WS: &WSInfo{Sent: 14, Received: 203, Open: true}},
			"r19 GET  101 websocket rt.app.test/socket ↑14 ↓203 frames open"},
		{Summary{ID: "r21", Method: "GET", Type: "xhr", URL: "https://app.test/api/poll?since=1733000000000&cursor=abcdefghijklmnopqrstuvwxyz", State: StatePending, MS: -1},
			"r21 GET  …   xhr      app.test/api/poll?since=1733000000000&cursor=abcdefghijklm…(+13) pending"},
	}
	for _, c := range cases {
		if got := ListLine(c.s); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}

func TestDetailHeadersBodyGrepAndBudget(t *testing.T) {
	g := newRig(t, Config{})
	body := `{"error":"invalid_credentials","retry":true,"items":[` + strings.Repeat(`{"sku":"A1","price":1},`, 1500) + `{"sku":"Z9"}]}`
	g.fake.Handle("Network.getResponseBody", fakeBody(body))
	g.emit("S1", "Network.requestWillBeSent", request("R", "POST", "https://app.test/api/session", "Fetch", map[string]any{
		"request": map[string]any{"url": "https://app.test/api/session", "method": "POST", "headers": map[string]any{
			"Content-Type": "application/json", "Authorization": "Bearer eyJhbGciOi", "Cookie": "sid=1; theme=dark", "X-Other": "keep"}},
		"initiator": map[string]any{"type": "script", "url": "https://app.test/static/app.js", "lineNumber": 120, "columnNumber": 18},
	}))
	g.emit("S1", "Network.responseReceived", response("R", 401, "application/json", map[string]any{
		"Content-Type": "application/json", "Set-Cookie": "sid=new; HttpOnly; Secure", "Cache-Control": "no-store", "X-Trace": "t"},
		map[string]any{"statusText": "Unauthorized", "timing": map[string]any{"requestTime": 100, "dnsStart": -1, "dnsEnd": -1,
			"connectStart": -1, "connectEnd": -1, "sslStart": -1, "sslEnd": -1, "sendStart": 1, "sendEnd": 1.5, "receiveHeadersEnd": 38.5}}))
	g.emit("S1", "Network.loadingFinished", finished("R", 100.041, 310))
	g.waitUntil("body", func() bool { e, _ := g.rec.Get("r1"); return e.RespBody != nil && e.RespBody.State == BodyStored })

	out, err := g.rec.Detail(g.ctx, "r1", DetailOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"r1 POST https://app.test/api/session → 401 Unauthorized (fetch · h2 · 41ms",
		"initiator: script https://app.test/static/app.js:120:18 (stack needs debug mode)",
		"\nreq  ", "content-type: application/json", "authorization: Bearer [redacted]", "cookie: sid, theme",
		"\nresp ", "set-cookie: sid (HttpOnly; Secure)", "cache-control: no-store",
		`resp body (json`, `{"error":"invalid_credentials","retry":true`,
		"<truncated at", "use range= or save_to=>",
		"timing ms: queue 1 · dns - · connect - · tls - · send 1 · wait 37 · receive 2",
		"redirects: none · cache: network · remote 127.0.0.1:8443",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("detail lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "x-other") || strings.Contains(out, "eyJhbGciOi") {
		t.Fatalf("key headers leak: %s", out)
	}
	if len(out) > 12000 {
		t.Fatalf("default detail %d bytes", len(out))
	}
	all, _ := g.rec.Detail(g.ctx, "r1", DetailOptions{Headers: "all", Body: "none"})
	if !strings.Contains(all, "x-other: keep") || strings.Contains(all, "resp body") {
		t.Fatalf("headers=all body=none:\n%s", all)
	}
	grep, _ := g.rec.Detail(g.ctx, "r1", DetailOptions{Grep: "/invalid_cred/", Body: "response"})
	if !strings.Contains(grep, "resp body (json") || !strings.Contains(grep, "  1: {\"error\"") {
		t.Fatalf("grep:\n%s", grep)
	}
	rng, _ := g.rec.Detail(g.ctx, "r1", DetailOptions{Range: "0-8"})
	if !strings.Contains(rng, `[0-8 of`) || !strings.Contains(rng, `{"error"`) {
		t.Fatalf("range:\n%s", rng)
	}
	tiny, _ := g.rec.Detail(g.ctx, "r1", DetailOptions{MaxTokens: 100})
	if len(tiny) > 400 {
		t.Fatalf("max_tokens=100 gave %d bytes", len(tiny))
	}
	if _, err := g.rec.Detail(g.ctx, "r1", DetailOptions{Range: "9-1"}); action.CodeOf(err) != CodeBadFilter {
		t.Fatalf("bad range: %v", err)
	}
	if !slices.Contains(busTypes(g.bus), "network.finished") {
		t.Fatal("no finished event")
	}
}

func TestGrepLinesContext(t *testing.T) {
	text := "a\nb\nneedle one\nc\nd\ne\nneedle two\nf"
	got := grepLines(text, func(s string) bool { return strings.Contains(s, "needle") }, 1000)
	want := "  2: b\n  3: needle one\n  4: c\n  --\n  6: e\n  7: needle two\n  8: f\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	many := strings.Repeat("x needle\n", 100)
	if n := strings.Count(grepLines(many, func(s string) bool { return strings.Contains(s, "needle") }, 1<<20), "needle"); n != 41 {
		t.Fatalf("match cap: %d lines", n) // 40 matches plus one line of trailing context
	}
	if got := grepLines("abc", func(string) bool { return false }, 100); !strings.Contains(got, "no lines match") {
		t.Fatal(got)
	}
}
