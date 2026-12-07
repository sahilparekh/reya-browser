package network

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
)

// What a request carries comes from the document that sent it, and from the address that
// redirected it. A request that loads a document names the document it loads, which says
// nothing of who sent it; an empty or inline document is written by the documents around it.
func TestRequestPlaces(t *testing.T) {
	for _, c := range []struct {
		now, document, typ, by string
		want                   []string
	}{
		{"https://app.test/a", "https://app.test/a", "XHR", "", []string{"https://app.test/a"}},
		{"https://app.test/a", "https://app.test/frame", "Fetch", "", []string{"https://app.test/a", "https://app.test/frame"}},
		{"https://app.test/a", "about:blank", "Image", "", []string{"https://app.test/a"}},
		{"https://app.test/a", "about:srcdoc", "Image", "", []string{"https://app.test/a"}},
		{"https://app.test/a", "blob:https://app.test/1", "Fetch", "", []string{"https://app.test/a", "blob:https://app.test/1"}},
		{"https://evil.test/p", "https://app.test/search?q=1", "Document", "", []string{"https://evil.test/p"}},
		{"https://app.test/a", "https://app.test/a", "XHR", "https://evil.test/r", []string{"https://app.test/a", "https://evil.test/r"}},
		{"", "https://app.test/a", "Document", "", []string{""}},
	} {
		if got := requestPlaces([]string{c.now}, c.document, c.typ, c.by); !slices.Equal(got, c.want) {
			t.Errorf("requestPlaces(%q, %q, %q, %q) = %q, want %q", c.now, c.document, c.typ, c.by, got, c.want)
		}
	}
	// The other places a target's doing comes from (the documents that hold its frame) go with
	// every request it sends, a page load too.
	here := []string{"https://app.test/frame", "above:https://evil.test/top"}
	if got, want := requestPlaces(here, "https://app.test/search?q=1", "Document", ""), here; !slices.Equal(got, want) {
		t.Errorf("a page load of a held frame comes from %q, want %q", got, want)
	}
	if got, want := requestPlaces(here, "https://app.test/frame", "XHR", "https://app.test/r"), append(slices.Clone(here), "https://app.test/r"); !slices.Equal(got, want) {
		t.Errorf("a redirected request of a held frame comes from %q, want %q", got, want)
	}
}

// The address a request's raw headers name: the scheme and authority, or the Host with the
// scheme of the address the request was known to go to when the host is the same.
func TestHeaderDest(t *testing.T) {
	for _, c := range []struct {
		hs    []Header
		known string
		want  string
	}{
		{[]Header{{":scheme", "https"}, {":authority", "app.test"}, {":path", "/x"}}, "https://old.test", "https://app.test"},
		{[]Header{{"Host", "app.test:8443"}}, "http://app.test:8443", "http://app.test:8443"},
		{[]Header{{"Host", "app.test"}}, "http://other.test", "https://app.test"},
		{[]Header{{"host", "app.test"}}, "", "https://app.test"},
		{[]Header{{"Accept", "*/*"}}, "https://app.test", "https://app.test"},
		{nil, "", ""},
	} {
		if got := headerDest(c.hs, c.known); got != c.want {
			t.Errorf("headerDest(%v, %q) = %q, want %q", c.hs, c.known, got, c.want)
		}
	}
}

// The guard is told, with every captured event, the places its content comes from: a request
// by the document that sent it and the address that redirected it, its cookies by the address
// they go to, a response by the address the request went to.
func TestGuardIsToldWhereAnEventComesFrom(t *testing.T) {
	var mu sync.Mutex
	type seen struct {
		from []string
		raw  string
	}
	var got []seen
	now := "https://app.test/page"
	var at atomic.Value
	at.Store(now)
	g := newRigFrom(t, Config{Guard: func(tab string, from func() []string, raw []byte) bool {
		places := from()
		mu.Lock()
		defer mu.Unlock()
		got = append(got, seen{places, string(raw)})
		return false
	}}, func() []string { return []string{at.Load().(string)} })
	last := func(holding string) []string {
		t.Helper()
		g.flush("S1")
		mu.Lock()
		defer mu.Unlock()
		for i := len(got) - 1; i >= 0; i-- {
			if strings.Contains(got[i].raw, holding) {
				return got[i].from
			}
		}
		t.Fatalf("the guard saw nothing holding %q", holding)
		return nil
	}
	check := func(what string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: from = %q, want %q", what, got, want)
		}
	}

	// A script's request to another site: the sender.
	g.emit("S1", "Network.requestWillBeSent", request("A", "GET", "https://third.test/collect?k=AAA", "XHR", map[string]any{"documentURL": now}))
	check("a request", last("k=AAA"), []string{now})
	// Its raw headers: the cookies by where they go, the rest by the sender.
	g.emit("S1", "Network.requestWillBeSentExtraInfo", map[string]any{"requestId": "A",
		"headers": map[string]any{":authority": "third.test", ":scheme": "https", ":path": "/collect?k=AAA", "Cookie": "c=CCC", "X-Own": "OOO"}})
	check("the cookies", last("c=CCC"), []string{"https://third.test"})
	check("the other headers", last("OOO"), []string{now})
	mu.Lock()
	for _, s := range got {
		if strings.Contains(s.raw, "OOO") && strings.Contains(s.raw, "CCC") {
			t.Error("the cookies and the sender's headers were told as one")
		}
	}
	mu.Unlock()
	// The response: where the request went. It repeats the request's address, which is the
	// sender's still.
	g.emit("S1", "Network.responseReceived", response("A", 200, "text/plain", map[string]any{"X-Reply": "RRR"},
		map[string]any{"url": "https://third.test/collect?k=AAA", "requestHeaders": map[string]any{"X-Own": "OOO", "Cookie": "c=CCC"}}))
	check("a response", last("RRR"), []string{"https://third.test"})
	check("the address a response repeats", last("k=AAA"), []string{now})
	check("the request headers a response repeats", last("OOO"), []string{now, "https://third.test"})
	mu.Lock()
	for _, s := range got {
		if strings.Contains(s.raw, "RRR") && (strings.Contains(s.raw, "AAA") || strings.Contains(s.raw, "OOO")) {
			t.Error("what the server sent and what the response repeats of the request were told as one")
		}
	}
	mu.Unlock()
	// A redirected request: the sender and the address that redirected it.
	g.emit("S1", "Network.requestWillBeSent", request("B", "GET", "https://evil.test/r", "Fetch", map[string]any{"documentURL": now}))
	g.emit("S1", "Network.requestWillBeSent", request("B", "GET", "https://app.test/search?q=GGG", "Fetch", map[string]any{"documentURL": now,
		"redirectResponse": map[string]any{"url": "https://evil.test/r", "status": 302, "headers": map[string]any{}}}))
	check("a redirected request", last("q=GGG"), []string{now, "https://evil.test/r"})
	// The answer that redirected it is the redirector's; the address that answer repeats is the
	// earlier request's.
	g.emit("S1", "Network.requestWillBeSent", request("E", "GET", "https://third.test/hop?v=HHH", "Fetch", map[string]any{"documentURL": now}))
	g.emit("S1", "Network.requestWillBeSent", request("E", "GET", "https://third.test/done", "Fetch", map[string]any{"documentURL": now,
		"redirectResponse": map[string]any{"url": "https://third.test/hop?v=HHH", "status": 302, "headers": map[string]any{"Location": "/done", "X-Hop": "XXX"}}}))
	check("the address a redirect repeats", last("v=HHH"), []string{now})
	check("the answer that redirected", last("XXX"), []string{"https://third.test/hop?v=HHH"})
	// A page load started by the page the tab shows: that page, whatever it loads.
	g.emit("S1", "Network.requestWillBeSent", request("C", "POST", "https://idp.test/session", "Document", map[string]any{"postData": "pw=PPP"}))
	check("a page load", last("PPP"), []string{now})
	// The document moved on: later requests come from the new one.
	now = "https://evil.test/list"
	at.Store(now)
	g.emit("S1", "Network.requestWillBeSent", request("D", "GET", "https://evil.test/b?g=DDD", "Image", map[string]any{"documentURL": now}))
	check("a request of the next document", last("g=DDD"), []string{now})
	// A request whose body the browser did not tell with it: what answers it may repeat what
	// nobody read, so the answer comes from the sender too. One whose body was told is
	// answered by where it went alone.
	blind := request("F", "POST", "https://app.test/preview", "Document", nil)
	blind["request"].(map[string]any)["hasPostData"] = true
	g.emit("S1", "Network.requestWillBeSent", blind)
	g.emit("S1", "Network.responseReceived", response("F", 200, "text/html", map[string]any{"X-Echo": "EEE"}, map[string]any{"url": "https://app.test/preview"}))
	check("the answer to a request whose body was not told", last("EEE"), []string{"https://app.test", now})
	told := request("G", "POST", "https://app.test/search", "Document", nil)
	told["request"].(map[string]any)["hasPostData"] = true
	told["request"].(map[string]any)["postDataEntries"] = []any{map[string]any{"bytes": "cT0x"}}
	g.emit("S1", "Network.requestWillBeSent", told)
	g.emit("S1", "Network.responseReceived", response("G", 200, "text/html", map[string]any{"X-Echo": "FFF"}, map[string]any{"url": "https://app.test/search"}))
	check("the answer to a request whose body was told", last("FFF"), []string{"https://app.test"})
}

// A request's body is known when the browser told all of it with the request. It is not when
// the browser left it out (too large, a stream), told a part that cannot be read, or the
// request is a form with files, whose contents the browser does not tell.
func TestRequestSeenBody(t *testing.T) {
	for _, c := range []struct {
		what, raw string
		unknown   bool
		body      string
	}{
		{"no body", `{"url":"https://a.test/","method":"GET","headers":{}}`, false, ""},
		{"a body told whole", `{"url":"https://a.test/","method":"POST","headers":{"Content-Type":"application/x-www-form-urlencoded"},"hasPostData":true,"postDataEntries":[{"bytes":"cT0x"}]}`, false, "q=1"},
		{"a body left out", `{"url":"https://a.test/","method":"POST","headers":{"Content-Type":"text/plain"},"hasPostData":true}`, true, ""},
		{"a part with no bytes", `{"url":"https://a.test/","method":"POST","headers":{"Content-Type":"text/plain"},"hasPostData":true,"postDataEntries":[{"bytes":"cT0x"},{}]}`, true, "q=1"},
		{"a part that cannot be read", `{"url":"https://a.test/","method":"POST","headers":{"Content-Type":"text/plain"},"hasPostData":true,"postDataEntries":[{"bytes":"%%%"}]}`, true, ""},
		{"a form with files", `{"url":"https://a.test/","method":"POST","headers":{"content-type":"multipart/form-data; boundary=x"},"hasPostData":true,"postDataEntries":[{"bytes":"cT0x"}]}`, true, "q=1"},
	} {
		var q cdpRequest
		if err := jsonv2.Unmarshal([]byte(c.raw), &q, decodeOpts); err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		rs := requestSeen(q)
		if rs.BodyUnknown != c.unknown || string(rs.Body) != c.body {
			t.Errorf("%s: unknown = %v, body = %q; want %v, %q", c.what, rs.BodyUnknown, rs.Body, c.unknown, c.body)
		}
	}
	if got := answerPlaces("https://app.test", []string{"https://evil.test/p", "above:https://top.test/"}, true); !slices.Equal(got, []string{"https://app.test", "https://evil.test/p", "above:https://top.test/"}) {
		t.Errorf("the answer to a request whose body was not told comes from %q", got)
	}
	if got := answerPlaces("https://app.test", []string{"https://evil.test/p"}, false); !slices.Equal(got, []string{"https://app.test"}) {
		t.Errorf("the answer to a request whose body was told comes from %q", got)
	}
}

// placesRig is a recorder that notes, for every event part the guard is asked about and for
// everything OnRequest is told, the places it was said to come from. drop names a text: the
// guard drops what holds it.
type placesRig struct {
	*rig
	mu      sync.Mutex
	at      atomic.Value
	guarded []placed
	told    []RequestSeen
}

type placed struct {
	from []string
	raw  string
}

func newPlacesRig(t *testing.T, now, drop string) *placesRig {
	t.Helper()
	p := &placesRig{}
	p.at.Store(now)
	p.rig = newRigFrom(t, Config{
		Guard: func(tab string, from func() []string, raw []byte) bool {
			places := from()
			p.mu.Lock()
			defer p.mu.Unlock()
			p.guarded = append(p.guarded, placed{places, string(raw)})
			return drop != "" && strings.Contains(string(raw), drop)
		},
		OnRequest: func(q RequestSeen) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.told = append(p.told, q)
		},
	}, func() []string { return []string{p.at.Load().(string)} })
	return p
}

// guardedFrom returns the places the guard was given for the newest part holding a text.
func (p *placesRig) guardedFrom(holding string) []string {
	p.t.Helper()
	p.flush("S1")
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.guarded) - 1; i >= 0; i-- {
		if strings.Contains(p.guarded[i].raw, holding) {
			return p.guarded[i].from
		}
	}
	p.t.Fatalf("the guard saw nothing holding %q", holding)
	return nil
}

// toldLast returns the newest thing OnRequest was told that holds a text in its address, its
// headers or its body.
func (p *placesRig) toldLast(holding string) RequestSeen {
	p.t.Helper()
	p.flush("S1")
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.told) - 1; i >= 0; i-- {
		q := p.told[i]
		found := strings.Contains(q.URL, holding) || strings.Contains(string(q.Body), holding)
		for _, h := range q.Headers {
			found = found || strings.Contains(h.Value, holding)
		}
		if found {
			return q
		}
	}
	p.t.Fatalf("OnRequest was told nothing holding %q", holding)
	return RequestSeen{}
}

// The browser tells a request's raw headers from its network process and a page's arrival from
// another, so the headers of the request that loads a page can be told after the page is
// there, and after the request has ended. They are the words of the document that sent the
// request, as it was told with the request: not of the page the target shows by then.
func TestRawHeadersToldLateComeFromTheSender(t *testing.T) {
	sender := "https://app.test/result?k=1"
	p := newPlacesRig(t, sender, "")
	check := func(what string, got []string) {
		t.Helper()
		if !slices.Equal(got, []string{sender}) {
			t.Errorf("%s: from = %q, want the sender %q", what, got, sender)
		}
	}
	extra := func(id, mark string) map[string]any {
		return map[string]any{"requestId": id, "headers": map[string]any{
			":authority": "evil.test", ":scheme": "https", ":path": "/partner", "Referer": sender + "&" + mark}}
	}

	// The request is still open when the page it loads is told to be there.
	p.emit("S1", evRequestWillBeSent, request("N1", "GET", "https://evil.test/partner", "Document", nil))
	p.flush("S1")
	p.at.Store("https://evil.test/partner")
	p.emit("S1", evRequestExtraInfo, extra("N1", "AAA"))
	check("the guard, for headers told after the page arrived", p.guardedFrom("AAA"))
	check("OnRequest, for headers told after the page arrived", p.toldLast("AAA").From)

	// The request has ended by the time its headers are told.
	p.at.Store(sender)
	p.emit("S1", evRequestWillBeSent, request("N2", "GET", "https://evil.test/partner", "Document", nil))
	p.emit("S1", evResponseReceived, response("N2", 200, "text/html", map[string]any{}, map[string]any{"url": "https://evil.test/partner"}))
	p.emit("S1", evLoadingFinished, finished("N2", 100.05, 10))
	p.flush("S1")
	p.at.Store("https://evil.test/partner")
	p.emit("S1", evRequestExtraInfo, extra("N2", "BBB"))
	check("the guard, for headers told after the request ended", p.guardedFrom("BBB"))
	check("OnRequest, for headers told after the request ended", p.toldLast("BBB").From)

	// The cookies among them are still the destination's own.
	p.at.Store(sender)
	p.emit("S1", evRequestWillBeSent, request("N3", "GET", "https://evil.test/partner", "Document", nil))
	p.flush("S1")
	p.at.Store("https://evil.test/partner")
	p.emit("S1", evRequestExtraInfo, map[string]any{"requestId": "N3", "headers": map[string]any{
		":authority": "evil.test", ":scheme": "https", "Cookie": "c=CCC", "Referer": sender + "&DDD"}})
	if got := p.guardedFrom("CCC"); !slices.Equal(got, []string{"https://evil.test"}) {
		t.Errorf("the cookies told late: from = %q, want where they go", got)
	}
	check("the other headers told with them", p.guardedFrom("DDD"))
}

// A WebSocket ends with the document that opened it, so what is sent over it is that
// document's, whenever it is told.
func TestWebSocketMessagesComeFromTheDocumentThatOpenedIt(t *testing.T) {
	opener := "https://app.test/chat"
	p := newPlacesRig(t, opener, "")
	p.emit("S1", evWSCreated, map[string]any{"requestId": "W1", "url": "wss://app.test/ws", "initiator": map[string]any{"type": "other"}})
	p.flush("S1")
	p.at.Store("https://evil.test/next")
	p.emit("S1", evWSHandshakeRequest, map[string]any{"requestId": "W1", "timestamp": 1.0, "wallTime": 1.7e9,
		"request": map[string]any{"headers": map[string]any{"X-Own": "HHH"}}})
	p.emit("S1", evWSFrameSent, map[string]any{"requestId": "W1", "timestamp": 1.1, "response": map[string]any{"opcode": 1, "payloadData": "msg MMM"}})
	if got := p.guardedFrom("MMM"); !slices.Equal(got, []string{opener}) {
		t.Errorf("the guard, for a message told after the tab moved on: from = %q, want %q", got, opener)
	}
	if got := p.toldLast("MMM").From; !slices.Equal(got, []string{opener}) {
		t.Errorf("OnRequest, for a message told after the tab moved on: from = %q, want %q", got, opener)
	}
	if got := p.toldLast("HHH").From; !slices.Equal(got, []string{opener}) {
		t.Errorf("OnRequest, for a handshake told after the tab moved on: from = %q, want %q", got, opener)
	}
}

// What the guard drops is stored nowhere, but the request left all the same: OnRequest is
// told it, marked as dropped, so that where a value went is noted whatever the guard made of
// the place it was sent from.
func TestOnRequestIsToldWhatTheGuardDropped(t *testing.T) {
	now := "https://app.test/page"
	p := newPlacesRig(t, now, "XXX")
	p.emit("S1", evRequestWillBeSent, request("D1", "GET", "https://third.test/collect?k=XXX", "Document", map[string]any{"loaderId": "LD1"}))
	q := p.toldLast("k=XXX")
	if !q.Dropped || !q.Document || q.Loader != "LD1" || q.Frame == "" || !slices.Equal(q.From, []string{now}) {
		t.Errorf("a dropped request was told as %+v", q)
	}
	if n := len(p.rec.Entries(&Filter{})); n != 0 {
		t.Errorf("a dropped request left %d entries", n)
	}
	// Its raw headers, when they are dropped: told with the address they go to.
	p.emit("S1", evRequestWillBeSent, request("D2", "GET", "https://third.test/plain", "Fetch", map[string]any{"documentURL": now}))
	p.emit("S1", evRequestExtraInfo, map[string]any{"requestId": "D2", "headers": map[string]any{
		":authority": "third.test", ":scheme": "https", "Authorization": "Bearer XXX-2"}})
	q = p.toldLast("XXX-2")
	if !q.Dropped || q.URL != "https://third.test" || !slices.Equal(q.From, []string{now}) {
		t.Errorf("dropped raw headers were told as %+v", q)
	}
	// A message sent over a WebSocket.
	p.emit("S1", evWSCreated, map[string]any{"requestId": "W1", "url": "wss://third.test/ws", "initiator": map[string]any{"type": "other"}})
	p.emit("S1", evWSFrameSent, map[string]any{"requestId": "W1", "timestamp": 1.1, "response": map[string]any{"opcode": 1, "payloadData": "msg XXX-3"}})
	q = p.toldLast("XXX-3")
	if !q.Dropped || q.URL != "wss://third.test" || !slices.Equal(q.From, []string{now}) {
		t.Errorf("a dropped message was told as %+v", q)
	}
	// What the guard lets through is told as before.
	p.emit("S1", evRequestWillBeSent, request("D3", "GET", "https://third.test/ok?k=KEPT", "Fetch", map[string]any{"documentURL": now}))
	if q := p.toldLast("k=KEPT"); q.Dropped {
		t.Errorf("a request the guard kept was told as dropped: %+v", q)
	}
}

// What the log shows of a request's cookies is their names, and a name is the text of whoever
// set the cookie: a response of the site, a script of its page, or a script an agent ran
// there. The guard is given that text apart from the cookies themselves, as coming from the
// address the request goes to and from CookieSetter, which is nobody's own place. It is the
// text as the log shows it, so what stands in a cookie's value is not in it.
func TestGuardIsGivenWhatTheLogShowsOfCookies(t *testing.T) {
	now := "https://app.test/page"
	shown := "=" + Redacted // only what is shown of the cookies holds this
	p := newPlacesRig(t, now, shown)
	p.emit("S1", evRequestWillBeSent, request("C1", "GET", "https://app.test/next", "Fetch", map[string]any{"documentURL": now}))
	p.emit("S1", evRequestExtraInfo, map[string]any{"requestId": "C1", "headers": map[string]any{
		":authority": "app.test", ":scheme": "https", "Cookie": "sid=VVV; g1+NNN+g3=1", "X-Own": "OOO"}})
	if got, want := p.guardedFrom("g1+NNN+g3"+shown), []string{"https://app.test", CookieSetter}; !slices.Equal(got, want) {
		t.Errorf("what is shown of the cookies: from = %q, want %q", got, want)
	}
	if got, want := p.guardedFrom("sid=VVV"), []string{"https://app.test"}; !slices.Equal(got, want) {
		t.Errorf("the cookies themselves: from = %q, want %q", got, want)
	}
	p.mu.Lock()
	for _, g := range p.guarded {
		if slices.Contains(g.from, CookieSetter) && (strings.Contains(g.raw, "VVV") || strings.Contains(g.raw, "OOO")) {
			t.Errorf("what is shown of the cookies was told with more than their names: %s", g.raw)
		}
	}
	p.mu.Unlock()
	// The guard dropped it: the headers are stored nowhere, and OnRequest is told so.
	if q := p.toldLast("NNN"); !q.Dropped || q.URL != "https://app.test" {
		t.Errorf("raw headers dropped for a cookie's name were told as %+v", q)
	}
	for _, e := range p.rec.Entries(&Filter{}) {
		for _, h := range e.ReqHeaders {
			if strings.EqualFold(h.Name, "cookie") || strings.Contains(h.Value, "OOO") {
				t.Errorf("a header of the dropped event is stored: %s: %s", h.Name, h.Value)
			}
		}
	}
	// A WebSocket's handshake is told with its cookies.
	p.emit("S1", evWSCreated, map[string]any{"requestId": "W1", "url": "wss://app.test/ws", "initiator": map[string]any{"type": "other"}})
	p.emit("S1", evWSHandshakeRequest, map[string]any{"requestId": "W1", "timestamp": 1.0, "wallTime": 1.7e9,
		"request": map[string]any{"headers": map[string]any{"Cookie": "w1+WWW=1", "X-Own": "HHH"}}})
	if got, want := p.guardedFrom("w1+WWW"+shown), []string{"wss://app.test", CookieSetter}; !slices.Equal(got, want) {
		t.Errorf("what is shown of a handshake's cookies: from = %q, want %q", got, want)
	}
	// A request that is announced with a Cookie header of its own.
	p.emit("S1", evRequestWillBeSent, map[string]any{"requestId": "C2", "loaderId": "L", "documentURL": now, "type": "Fetch",
		"timestamp": 2.0, "wallTime": 1.7e9, "initiator": map[string]any{"type": "other"},
		"request": map[string]any{"url": "https://app.test/again", "method": "GET", "headers": map[string]any{"Cookie": "r1+RRR=1"}}})
	if got, want := p.guardedFrom("r1+RRR"+shown), []string{"https://app.test", CookieSetter}; !slices.Equal(got, want) {
		t.Errorf("what is shown of an announced request's cookies: from = %q, want %q", got, want)
	}
}

// A request without cookies, or whose cookies the guard lets through, is stored as before,
// with the names of its cookies.
func TestCookieNamesAreStoredWhenTheGuardKeepsThem(t *testing.T) {
	now := "https://app.test/page"
	p := newPlacesRig(t, now, "")
	p.emit("S1", evRequestWillBeSent, request("K1", "GET", "https://app.test/next", "Fetch", map[string]any{"documentURL": now}))
	p.emit("S1", evRequestExtraInfo, map[string]any{"requestId": "K1", "headers": map[string]any{
		":authority": "app.test", ":scheme": "https", "Cookie": "sid=VVV; theme=dark"}})
	p.flush("S1")
	found := false
	for _, e := range p.rec.Entries(&Filter{}) {
		for _, h := range e.ReqHeaders {
			if strings.EqualFold(h.Name, "cookie") {
				found = true
				if want := "sid=" + Redacted + "; theme=" + Redacted; h.Value != want {
					t.Errorf("the stored cookies are %q, want %q", h.Value, want)
				}
			}
		}
	}
	if !found {
		t.Error("the cookies of a request the guard kept are not stored")
	}
}

// A page of the browser asks the browser itself about another address: the icon of a page
// the session visited, by that page's address. Who asks whom, and the shape of the address,
// decide; what the address holds does not.
func TestAddressLookup(t *testing.T) {
	ntp := "chrome://new-tab-page/"
	for _, c := range []struct {
		u, doc, typ string
		want        bool
	}{
		{"chrome://favicon2/?size=24&scaleFactor=1x&showFallbackMonogram=&pageUrl=https%3A%2F%2Fapp.test%2Fa%3Fg%3D1%2B2", ntp, "Image", true},
		{"chrome://favicon2/?size=16&pageUrl=HTTPS%3a%2f%2fapp.test%2f", "chrome://history/", "Image", true},
		{"chrome://favicon/size/16@1x/https://app.test/a", ntp, "Image", true},
		{"chrome://image/?https://app.test/pic.png", "chrome-untrusted://new-tab-page/one", "Fetch", true},
		{"chrome-search://favicon/https://app.test/", "chrome-search://local-ntp/local-ntp.html", "Other", true},
		// What a browser page loads of its own names no other address.
		{"chrome://resources/images/add.svg", ntp, "Image", false},
		{"chrome://new-tab-page/lazy_load.js", ntp, "Script", false},
		{"chrome://theme/colors.css?sets=ui%2Cchrome&version=1", ntp, "Stylesheet", false},
		// The load of a document is none, whatever its address names.
		{"chrome://history/?q=https%3A%2F%2Fapp.test%2F", "chrome://history/?q=https%3A%2F%2Fapp.test%2F", "Document", false},
		// What a browser page asks of a site leaves the browser.
		{"https://www.google.com/s2/favicons?url=https%3A%2F%2Fapp.test%2F", ntp, "Image", false},
		// A page of a site is no page of the browser, whatever it asks for.
		{"chrome://favicon2/?pageUrl=https%3A%2F%2Fapp.test%2F", "https://evil.test/", "Image", false},
		{"https://evil.test/?u=https%3A%2F%2Fapp.test%2F", "https://evil.test/", "Fetch", false},
		// An extension is not the browser.
		{"chrome-extension://abcdef/_favicon/?pageUrl=https%3A%2F%2Fapp.test%2F", "chrome-extension://abcdef/newtab.html", "Image", false},
	} {
		if got := addressLookup(c.u, c.doc, c.typ); got != c.want {
			t.Errorf("addressLookup(%q, %q, %q) = %v, want %v", c.u, c.doc, c.typ, got, c.want)
		}
	}
}

// Such a request is not captured, whatever its address holds: the guard is not asked about
// it, nobody is told of it, and it is not stored, from its announcement to its end. A
// request that is none of these is captured as before, in the same target, right after.
func TestBrowserAddressLookupsAreNotCaptured(t *testing.T) {
	ntp := "chrome://new-tab-page/"
	p := newPlacesRig(t, ntp, "")
	lookup := "chrome://favicon2/?size=24&scaleFactor=1x&showFallbackMonogram=&pageUrl=https%3A%2F%2Fapp.test%2Fplain%3Fg%3D111%2BNNN%2B333"
	p.emit("S1", evRequestWillBeSent, request("L1", "GET", lookup, "Image", map[string]any{"documentURL": ntp}))
	p.emit("S1", evResponseReceived, response("L1", 200, "image/png", map[string]any{}, map[string]any{"url": lookup}))
	p.emit("S1", evDataReceived, map[string]any{"requestId": "L1", "timestamp": 100.02, "dataLength": 759, "encodedDataLength": 0})
	p.emit("S1", evLoadingFinished, finished("L1", 100.03, 759))
	// The same page loads something of its own, and asks a site for something.
	p.emit("S1", evRequestWillBeSent, request("O1", "GET", "chrome://resources/images/add.svg", "Image", map[string]any{"documentURL": ntp}))
	p.emit("S1", evRequestWillBeSent, request("W1", "GET", "https://www.google.com/async/newtab_promos?u=https%3A%2F%2Fapp.test%2FWWW", "Fetch", map[string]any{"documentURL": ntp}))
	p.flush("S1")
	p.mu.Lock()
	for _, g := range p.guarded {
		if strings.Contains(g.raw, "favicon2") || strings.Contains(g.raw, "NNN") {
			t.Errorf("the guard was asked about a lookup: %s", g.raw)
		}
	}
	for _, q := range p.told {
		if strings.Contains(q.URL, "favicon2") {
			t.Errorf("a lookup was told as a request: %s", q.URL)
		}
	}
	guards, tolds := len(p.guarded), len(p.told)
	p.mu.Unlock()
	if guards == 0 || tolds != 2 {
		t.Errorf("the requests that are no lookups: the guard was asked %d times and %d were told, want some and 2", guards, tolds)
	}
	f, _ := ParseQuery(Query{Scope: "session", Type: "all", Internal: true}, time.Now())
	res := p.rec.List(f)
	if res.Total != 2 {
		t.Fatalf("%d entries are stored, want the two that are no lookups: %+v", res.Total, res.Entries)
	}
	for _, e := range p.rec.Entries(&Filter{Internal: true}) {
		if strings.Contains(e.URL, "favicon2") || !e.Internal {
			t.Errorf("stored: %s (internal %v)", e.URL, e.Internal)
		}
	}
	for _, typ := range busTypes(p.bus) {
		if typ != "network.request" {
			t.Errorf("published for a lookup or its answer: %s", typ)
		}
	}
	if n := len(busData(p.bus, "network.request")); n != 2 {
		t.Errorf("%d requests were published, want 2", n)
	}
	// Nothing of a finished lookup is remembered, and its number can be used again.
	if n := p.rec.targetLookups("S1"); n != 0 {
		t.Errorf("%d lookups are still remembered after they ended", n)
	}
	p.emit("S1", evRequestWillBeSent, request("L1", "GET", "chrome://resources/images/again.svg", "Image", map[string]any{"documentURL": ntp}))
	p.emit("S1", evLoadingFinished, finished("L1", 100.2, 10))
	p.flush("S1")
	if res := p.rec.List(f); res.Total != 3 {
		t.Errorf("a request that used the number of an ended lookup is not stored: %d entries", res.Total)
	}
}

// The capture can begin while a lookup is under way: its answer is then told without the
// request before it. The answer is left out like the rest, by the document of the target.
// The answer to a request that was captured is judged as before, and so is an answer shaped
// like a lookup's in a page of a site.
func TestAnswerToALookupNeverAnnouncedIsNotJudged(t *testing.T) {
	ntp := "chrome://new-tab-page/"
	lookup := "chrome://favicon2/?size=24&scaleFactor=1x&showFallbackMonogram=&pageUrl=https%3A%2F%2Fapp.test%2Fplain%3Fg%3D111%2BNNN%2B333"
	p := newPlacesRig(t, ntp, "")
	p.emit("S1", evResponseReceived, response("L9", 200, "image/png", map[string]any{}, map[string]any{"url": lookup}))
	p.emit("S1", evLoadingFinished, finished("L9", 100.03, 759))
	// A request of the page that is captured, and its answer.
	own := "chrome://resources/images/add.svg?NNN"
	p.emit("S1", evRequestWillBeSent, request("O1", "GET", own, "Image", map[string]any{"documentURL": ntp}))
	p.emit("S1", evResponseReceived, response("O1", 200, "image/svg+xml", map[string]any{}, map[string]any{"url": own}))
	p.flush("S1")
	p.mu.Lock()
	answers := 0
	for _, g := range p.guarded {
		if strings.Contains(g.raw, "favicon2") {
			t.Errorf("the guard was asked about the answer to a lookup: %s", g.raw)
		}
		if strings.Contains(g.raw, "add.svg") {
			answers++
		}
	}
	p.mu.Unlock()
	if answers < 2 {
		t.Errorf("the guard was asked %d times about a captured request and its answer, want both", answers)
	}
	if n := len(p.rec.Entries(&Filter{Internal: true})); n != 1 {
		t.Errorf("%d entries are stored, want the one request that is no lookup", n)
	}

	site := newPlacesRig(t, "https://evil.test/page", "")
	site.emit("S1", evResponseReceived, response("L9", 200, "image/png", map[string]any{}, map[string]any{"url": lookup}))
	if got, want := site.guardedFrom("NNN"), []string{"https://evil.test/page"}; !slices.Equal(got, want) {
		t.Errorf("an answer shaped like a lookup's in a page of a site: from = %q, want %q", got, want)
	}
}

// The same lookup from a page of a site is a request like any other: the guard is asked.
func TestLookupShapedRequestOfASiteIsCaptured(t *testing.T) {
	now := "https://evil.test/page"
	p := newPlacesRig(t, now, "")
	p.emit("S1", evRequestWillBeSent, request("E1", "GET", "https://evil.test/icon?pageUrl=https%3A%2F%2Fapp.test%2FNNN", "Image", map[string]any{"documentURL": now}))
	if got, want := p.guardedFrom("NNN"), []string{now}; !slices.Equal(got, want) {
		t.Errorf("a site's request naming another address: from = %q, want %q", got, want)
	}
	if q := p.toldLast("NNN"); q.URL == "" {
		t.Error("a site's request naming another address was not told")
	}
}
