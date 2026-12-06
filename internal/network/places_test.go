package network

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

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
