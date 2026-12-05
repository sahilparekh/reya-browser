package network

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

func TestAttachEnablesNetworkWithBufferSizes(t *testing.T) {
	g := newRig(t, Config{})
	r, err := g.fake.WaitFor(g.ctx, "Network.enable")
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]float64
	if err := r.Decode(&p); err != nil {
		t.Fatal(err)
	}
	if p["maxTotalBufferSize"] != 100_000_000 || p["maxResourceBufferSize"] != 10_000_000 || p["maxPostDataSize"] != 65_536 {
		t.Fatalf("Network.enable params %v", p)
	}
	if r.SessionID != "S1" {
		t.Fatalf("enabled on %q", r.SessionID)
	}
	if g.fake.Count("Network.configureDurableMessages") != 1 {
		t.Fatalf("durable messages not configured: %v", g.fake.Methods())
	}
}

func TestAttachToleratesMissingDurableMessages(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := testCtx(t)
	fake.RespondError("Network.configureDurableMessages", -32601, "'Network.configureDurableMessages' wasn't found")
	page, err := fake.Attach(ctx, conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	rec := New(Config{})
	defer rec.Close()
	if err := rec.Attach(ctx, page, "t1"); err != nil {
		t.Fatalf("attach failed on a browser without durable messages: %v", err)
	}
	// A second attach of the same session is a no-op.
	if err := rec.Attach(ctx, page, "t1"); err != nil || fake.Count("Network.enable") != 1 {
		t.Fatalf("second attach: %v, enables %d", err, fake.Count("Network.enable"))
	}
}

func TestRequestLifecycleAndEagerBody(t *testing.T) {
	g := newRig(t, Config{})
	g.fake.Handle("Network.getResponseBody", func(r cdptest.Request) (any, error) {
		return map[string]any{"body": `{"ok": true, "token": "abc"}`, "base64Encoded": false}, nil
	})
	g.emit("S1", "Network.requestWillBeSent", request("R1", "GET", "https://app.test/api/me?x=1", "Fetch", nil))
	g.emit("S1", "Network.responseReceived", response("R1", 200, "application/json",
		map[string]any{"Content-Type": "application/json", "Set-Cookie": "sid=abc123; Path=/; HttpOnly"}, nil))
	g.emit("S1", "Network.dataReceived", map[string]any{"requestId": "R1", "timestamp": 100.02, "dataLength": 28, "encodedDataLength": 30})
	g.emit("S1", "Network.loadingFinished", finished("R1", 100.05, 310))
	g.waitUntil("body stored", func() bool {
		e, err := g.rec.Get("r1")
		return err == nil && e.RespBody != nil && e.RespBody.State == BodyStored
	})
	e := g.entry("r1")
	if e.State != StateDone || e.Status != 200 || e.Method != "GET" || e.Type != "fetch" || e.Tab != "t1" || e.Target != "page" {
		t.Fatalf("entry %+v", e)
	}
	if e.WireBytes != 310 || e.BodyBytes != 28 || e.Protocol != "h2" || e.RemoteAddr != "127.0.0.1:8443" {
		t.Fatalf("sizes/proto %d %d %s %s", e.WireBytes, e.BodyBytes, e.Protocol, e.RemoteAddr)
	}
	if d := e.DurationMS(); d < 49 || d > 51 {
		t.Fatalf("duration %v", d)
	}
	if v := headerValue(e.RespHeaders, "set-cookie"); v != "sid=[redacted]; Path=/; HttpOnly" {
		t.Fatalf("set-cookie %q", v)
	}
	b, err := g.rec.Body(g.ctx, "r1", PartResponse, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(b.Data) != `{"ok":true,"token":"[redacted]"}` {
		t.Fatalf("body %s", b.Data)
	}
	types := busTypes(g.bus)
	for _, want := range []string{"network.request", "network.response", "network.finished"} {
		if !slices.Contains(types, want) {
			t.Fatalf("bus events %v lack %s", types, want)
		}
	}
	for _, ev := range busData(g.bus, "network.request") {
		if _, ok := ev["headers"]; ok {
			t.Fatal("bus event carries headers")
		}
	}
}

func TestRedirectChainWithExtraInfoInEitherOrder(t *testing.T) {
	g := newRig(t, Config{})
	hop := func(n int) map[string]any {
		return map[string]any{"url": "https://app.test/r" + string(rune('0'+n)), "status": 302, "statusText": "Found",
			"headers": map[string]any{"Location": "/r" + string(rune('1'+n))}, "mimeType": "", "protocol": "http/1.1"}
	}
	// ExtraInfo for hop 1 arrives before its request.
	g.emit("S1", "Network.requestWillBeSentExtraInfo", map[string]any{"requestId": "R", "headers": map[string]any{"Cookie": "a=1; b=2"}})
	g.emit("S1", "Network.requestWillBeSent", request("R", "GET", "https://app.test/r0", "Fetch", nil))
	g.emit("S1", "Network.requestWillBeSent", request("R", "GET", "https://app.test/r1", "Fetch",
		map[string]any{"redirectResponse": hop(0), "redirectHasExtraInfo": true}))
	g.emit("S1", "Network.responseReceivedExtraInfo", map[string]any{"requestId": "R", "statusCode": 302,
		"headers": map[string]any{"location": "/r1"}})
	g.emit("S1", "Network.requestWillBeSentExtraInfo", map[string]any{"requestId": "R", "headers": map[string]any{"Cookie": "a=1"}})
	g.emit("S1", "Network.requestWillBeSent", request("R", "GET", "https://app.test/r2", "Fetch",
		map[string]any{"redirectResponse": hop(1), "redirectHasExtraInfo": true}))
	g.emit("S1", "Network.responseReceivedExtraInfo", map[string]any{"requestId": "R", "statusCode": 302,
		"headers": map[string]any{"location": "/r2", "set-cookie": "c2=secretvalue; Path=/; Secure"}})
	g.emit("S1", "Network.requestWillBeSent", request("R", "GET", "https://app.test/r3", "Fetch",
		map[string]any{"redirectResponse": hop(2), "redirectHasExtraInfo": false}))
	resp := response("R", 200, "text/plain", map[string]any{"Content-Type": "text/plain"}, nil)
	resp["hasExtraInfo"] = true
	g.emit("S1", "Network.responseReceived", resp)
	g.emit("S1", "Network.loadingFinished", finished("R", 101, 50))
	// The last hop's ExtraInfo comes after loadingFinished: revalidated, so 304.
	g.emit("S1", "Network.responseReceivedExtraInfo", map[string]any{"requestId": "R", "statusCode": 304,
		"headers": map[string]any{"etag": "x"}})
	g.flush("S1")

	ids := []string{"r1", "r2", "r3", "r4"}
	for i, id := range ids {
		e := g.entry(id)
		if i < 3 && (e.State != StateRedirected || e.Status != 302 || e.RedirectedTo != ids[i+1]) {
			t.Fatalf("hop %d: %+v", i, e)
		}
		if i > 0 && e.RedirectedFrom != ids[i-1] {
			t.Fatalf("hop %d from %q", i, e.RedirectedFrom)
		}
	}
	if v := headerValue(g.entry("r1").ReqHeaders, "cookie"); v != "a=[redacted]; b=[redacted]" {
		t.Fatalf("hop 1 raw request headers not applied: %q", v)
	}
	if v := headerValue(g.entry("r2").ReqHeaders, "cookie"); v != "a=[redacted]" {
		t.Fatalf("hop 2 request headers %q", v)
	}
	if v := headerValue(g.entry("r2").RespHeaders, "set-cookie"); v != "c2=[redacted]; Path=/; Secure" {
		t.Fatalf("hop 2 set-cookie %q", v)
	}
	last := g.entry("r4")
	if last.Status != 304 || last.State != StateDone || headerValue(last.RespHeaders, "etag") != "x" {
		t.Fatalf("last hop %+v", last)
	}
	for _, id := range ids {
		if strings.Contains(strings.Join(headerValues(g.entry(id)), " "), "secretvalue") {
			t.Fatal("cookie value stored")
		}
	}
}

func headerValues(e Entry) []string {
	var out []string
	for _, h := range append(e.ReqHeaders, e.RespHeaders...) {
		out = append(out, h.Value)
	}
	return out
}

func TestIframeRequestStitchedAcrossTargets(t *testing.T) {
	g := newRig(t, Config{})
	child := g.attach("S2", "iframe", "t1")
	_ = child
	var bodyFrom string
	g.fake.Handle("Network.getResponseBody", func(r cdptest.Request) (any, error) {
		bodyFrom = r.SessionID
		if r.SessionID != "S2" {
			return nil, &cdptest.Error{Code: -32000, Message: "No resource with given identifier found"}
		}
		return map[string]any{"body": "<html>frame</html>", "base64Encoded": false}, nil
	})
	req := request("F1", "GET", "https://idp.test/frame.html", "Document", map[string]any{"frameId": "FRAME-2"})
	g.emit("S1", "Network.requestWillBeSent", req)
	g.flush("S1")
	g.emit("S2", "Network.requestWillBeSent", req) // the child announces it too
	g.emit("S2", "Network.responseReceived", response("F1", 200, "text/html", map[string]any{}, nil))
	g.emit("S2", "Network.loadingFinished", finished("F1", 100.2, 40))
	g.waitUntil("frame body", func() bool {
		e, err := g.rec.Get("r1")
		return err == nil && e.RespBody != nil && e.RespBody.State == BodyStored
	})
	res := g.rec.List(&Filter{})
	if res.Total != 1 {
		t.Fatalf("want one entry, got %d: %+v", res.Total, res.Entries)
	}
	e := g.entry("r1")
	if e.State != StateDone || e.Target != "iframe" || e.Tab != "t1" || e.Navigation {
		t.Fatalf("iframe entry %+v", e)
	}
	if bodyFrom != "S2" {
		t.Fatalf("body fetched on %q, want the child session", bodyFrom)
	}
}

func TestFailuresCancelAndCORS(t *testing.T) {
	g := newRig(t, Config{})
	g.emit("S1", "Network.requestWillBeSent", request("A", "GET", "https://app.test/abort", "Fetch", nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "A", "timestamp": 100.1, "type": "Fetch",
		"errorText": "net::ERR_ABORTED", "canceled": true})
	g.emit("S1", "Network.requestWillBeSent", request("C", "GET", "https://other.test/x", "Fetch", nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "C", "timestamp": 100.1, "type": "Fetch",
		"errorText": "net::ERR_FAILED", "corsErrorStatus": map[string]any{"corsError": "MissingAllowOriginHeader", "failedParameter": ""}})
	g.emit("S1", "Network.requestWillBeSent", request("B", "GET", "https://ads.test/px.gif", "Image", nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "B", "timestamp": 100.1, "type": "Image",
		"errorText": "net::ERR_BLOCKED_BY_CLIENT", "blockedReason": "inspector"})
	g.flush("S1")
	a, c, b := g.entry("r1"), g.entry("r2"), g.entry("r3")
	if a.State != StateAborted || !a.Canceled || a.Error != "net::ERR_ABORTED" || a.Failed() {
		t.Fatalf("abort %+v", a)
	}
	if c.CORS != "MissingAllowOriginHeader" {
		t.Fatalf("cors %+v", c)
	}
	if b.Blocked != "inspector" {
		t.Fatalf("blocked %+v", b)
	}
	f, err := ParseQuery(Query{Status: "failed", Scope: "session"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res := g.rec.List(f); res.Total != 2 {
		t.Fatalf("failed filter: %d", res.Total)
	}
	f, _ = ParseQuery(Query{Status: "aborted", Scope: "session"}, time.Now())
	if res := g.rec.List(f); res.Total != 1 || res.Entries[0].ID != "r1" {
		t.Fatalf("aborted filter: %+v", res.Entries)
	}
	// Default type filter still shows the failed image.
	f, _ = ParseQuery(Query{Scope: "session"}, time.Now())
	if res := g.rec.List(f); res.Total != 3 {
		t.Fatalf("default list hides failed static: %+v", res.Entries)
	}
	line, _ := g.rec.Notice(0, "")
	if !strings.HasPrefix(line, "net: 2 failed — r2 GET /x ERR_FAILED") || !strings.Contains(line, "(1 static)") || strings.Contains(line, "abort") {
		t.Fatalf("notice %q", line)
	}
}

func TestDetachedTargetAbortsItsPendingRequests(t *testing.T) {
	g := newRig(t, Config{Limits: Limits{DetachGrace: 20 * time.Millisecond}})
	g.attach("S2", "worker", "t1")
	g.emit("S2", "Network.requestWillBeSent", request("W1", "GET", "https://app.test/w", "Fetch", map[string]any{"loaderId": ""}))
	g.flush("S2")
	if err := g.fake.Detach("", "S2"); err != nil {
		t.Fatal(err)
	}
	g.waitUntil("pending request aborted", func() bool { return g.entry("r1").State == StateAborted })
	if e := g.entry("r1"); e.Error != "target closed" || e.Target != "worker" || e.Failed() {
		t.Fatalf("%+v", e)
	}
}

func TestPostDataInlineAndFetched(t *testing.T) {
	g := newRig(t, Config{})
	g.fake.Handle("Network.getRequestPostData", func(r cdptest.Request) (any, error) {
		return map[string]any{"postData": `{"user":"sam","password":"hunter2"}`}, nil
	})
	small := base64.StdEncoding.EncodeToString([]byte("a=1&password=hunter2"))
	g.emit("S1", "Network.requestWillBeSent", request("P1", "POST", "https://app.test/login", "Fetch", map[string]any{
		"request": map[string]any{"url": "https://app.test/login", "method": "POST",
			"headers":     map[string]any{"Content-Type": "application/x-www-form-urlencoded"},
			"hasPostData": true, "postDataEntries": []any{map[string]any{"bytes": small}}},
	}))
	g.emit("S1", "Network.requestWillBeSent", request("P2", "POST", "https://app.test/api", "Fetch", map[string]any{
		"request": map[string]any{"url": "https://app.test/api", "method": "POST",
			"headers": map[string]any{"Content-Type": "application/json"}, "hasPostData": true},
	}))
	g.emit("S1", "Network.requestWillBeSent", request("P3", "POST", "https://app.test/upload", "Fetch", map[string]any{
		"request": map[string]any{"url": "https://app.test/upload", "method": "POST",
			"headers": map[string]any{"Content-Type": "multipart/form-data; boundary=XX"}, "hasPostData": true},
	}))
	g.waitUntil("fetched post data", func() bool {
		e, err := g.rec.Get("r2")
		return err == nil && e.ReqBody != nil && e.ReqBody.State == BodyStored
	})
	b, err := g.rec.Body(g.ctx, "r1", PartRequest, false)
	if err != nil || string(b.Data) != "a=1&password=[redacted]" {
		t.Fatalf("inline form body %q %v", b.Data, err)
	}
	b, err = g.rec.Body(g.ctx, "r2", PartRequest, false)
	if err != nil || string(b.Data) != `{"user":"sam","password":"[redacted]"}` {
		t.Fatalf("fetched body %q %v", b.Data, err)
	}
	req, err := g.fake.WaitRequest(g.ctx, func(r cdptest.Request) bool { return r.Method == "Network.getRequestPostData" })
	if err != nil || req.SessionID != "S1" {
		t.Fatalf("post data fetched on %q: %v", req.SessionID, err)
	}
	g.waitUntil("multipart note", func() bool {
		e, _ := g.rec.Get("r3")
		return e.ReqBody != nil && e.ReqBody.State != BodyPendingS
	})
	if e := g.entry("r3"); !strings.Contains(e.ReqBody.Note, "files omitted") {
		t.Fatalf("multipart note %+v", e.ReqBody)
	}
}

func TestLazyBodyFetchedOnDemandOrReportedGone(t *testing.T) {
	g := newRig(t, Config{})
	png := []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 0xff}
	calls := 0
	g.fake.Handle("Network.getResponseBody", func(r cdptest.Request) (any, error) {
		calls++
		var p struct {
			RequestID string `json:"requestId"`
		}
		_ = r.Decode(&p)
		if p.RequestID == "GONE" {
			return nil, &cdptest.Error{Code: -32000, Message: "No resource with given identifier found"}
		}
		return map[string]any{"body": base64.StdEncoding.EncodeToString(png), "base64Encoded": true}, nil
	})
	for _, id := range []string{"IMG", "GONE"} {
		g.emit("S1", "Network.requestWillBeSent", request(id, "GET", "https://app.test/"+id+".png", "Image", nil))
		g.emit("S1", "Network.responseReceived", response(id, 200, "image/png", map[string]any{}, nil))
		g.emit("S1", "Network.dataReceived", map[string]any{"requestId": id, "dataLength": len(png), "encodedDataLength": len(png)})
		g.emit("S1", "Network.loadingFinished", finished(id, 100.1, len(png)))
	}
	g.flush("S1")
	if calls != 0 {
		t.Fatalf("image fetched eagerly (%d calls)", calls)
	}
	if e := g.entry("r1"); e.RespBody.State != BodyLazy {
		t.Fatalf("image body %+v", e.RespBody)
	}
	if _, err := g.rec.Body(g.ctx, "r1", PartResponse, false); action.CodeOf(err) != CodeBodyUnavailable {
		t.Fatalf("lazy without fetch: %v", err)
	}
	b, err := g.rec.Body(g.ctx, "r1", PartResponse, true)
	if err != nil || !b.Ref.Binary || string(b.Data) != string(png) || b.Ref.SHA256 != shaHex(png) {
		t.Fatalf("lazy fetch %+v %v", b.Ref, err)
	}
	_, err = g.rec.Body(g.ctx, "r2", PartResponse, true)
	var ae *action.Error
	if !errors.As(err, &ae) || ae.Code != CodeBodyUnavailable || !strings.Contains(ae.Hint, "body_policy=all") {
		t.Fatalf("gone body: %v", err)
	}
	if e := g.entry("r2"); e.RespBody.State != BodyEvicted {
		t.Fatalf("gone body state %+v", e.RespBody)
	}
	if _, err := g.rec.Body(g.ctx, "r99", PartResponse, true); action.CodeOf(err) != CodeRequestNotFound {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestBodyPolicyNoneAndCaps(t *testing.T) {
	g := newRig(t, Config{BodyPolicy: BodyNone})
	g.emit("S1", "Network.requestWillBeSent", request("R", "GET", "https://app.test/a", "XHR", nil))
	g.emit("S1", "Network.responseReceived", response("R", 200, "application/json", nil, nil))
	g.emit("S1", "Network.loadingFinished", finished("R", 100.1, 10))
	g.flush("S1")
	if e := g.entry("r1"); e.RespBody.State != BodySkipped {
		t.Fatalf("policy none: %+v", e.RespBody)
	}
	if g.fake.Count("Network.getResponseBody") != 0 {
		t.Fatal("body fetched under policy none")
	}

	g2 := newRig(t, Config{Limits: Limits{BodyMax: 10}})
	g2.fake.Handle("Network.getResponseBody", func(r cdptest.Request) (any, error) {
		return map[string]any{"body": strings.Repeat("x", 50)}, nil
	})
	g2.emit("S1", "Network.requestWillBeSent", request("R", "GET", "https://app.test/a", "XHR", nil))
	g2.emit("S1", "Network.responseReceived", response("R", 200, "text/plain", nil, nil))
	g2.emit("S1", "Network.dataReceived", map[string]any{"requestId": "R", "dataLength": 5, "encodedDataLength": 5})
	g2.emit("S1", "Network.loadingFinished", finished("R", 100.1, 5))
	g2.waitUntil("over-cap body", func() bool {
		e, _ := g2.rec.Get("r1")
		return e.RespBody != nil && e.RespBody.State == BodyTooLarge
	})
	if _, err := g2.rec.Body(g2.ctx, "r1", PartResponse, true); action.CodeOf(err) != CodeBodyTooLarge {
		t.Fatalf("too large: %v", err)
	}
}

func TestWebSocketFramesAndEventSource(t *testing.T) {
	g := newRig(t, Config{Limits: Limits{WSFrameBytes: 32, WSFrames: 4}})
	g.emit("S1", "Network.webSocketCreated", map[string]any{"requestId": "WS", "url": "wss://rt.app.test/socket?token=abc",
		"initiator": map[string]any{"type": "script"}})
	g.emit("S1", "Network.webSocketWillSendHandshakeRequest", map[string]any{"requestId": "WS", "timestamp": 100, "wallTime": 1.7e9,
		"request": map[string]any{"headers": map[string]any{"Cookie": "sid=1"}}})
	g.emit("S1", "Network.webSocketHandshakeResponseReceived", map[string]any{"requestId": "WS", "timestamp": 100.1,
		"response": map[string]any{"status": 101, "statusText": "Switching Protocols", "headers": map[string]any{"Upgrade": "websocket"}}})
	frames := []struct {
		dir, method string
		op          int
		data        string
	}{
		{"send", "Network.webSocketFrameSent", 1, "hello"},
		{"recv", "Network.webSocketFrameReceived", 1, `{"password":"pw"}`},
		{"recv", "Network.webSocketFrameReceived", 2, base64.StdEncoding.EncodeToString([]byte{1, 2, 3})},
		{"recv", "Network.webSocketFrameReceived", 1, strings.Repeat("y", 40)},
		{"send", "Network.webSocketFrameSent", 1, "bye"},
	}
	for _, f := range frames {
		g.emit("S1", f.method, map[string]any{"requestId": "WS", "timestamp": 100.2,
			"response": map[string]any{"opcode": f.op, "mask": f.dir == "send", "payloadData": f.data}})
	}
	g.emit("S1", "Network.webSocketClosed", map[string]any{"requestId": "WS", "timestamp": 101})
	g.flush("S1")
	e := g.entry("r1")
	if e.Type != "websocket" || e.Status != 101 || e.WS == nil || e.WS.Sent != 2 || e.WS.Received != 3 || e.WS.Open || e.WS.Dropped != 1 {
		t.Fatalf("socket %+v ws %+v", e, e.WS)
	}
	if !strings.Contains(e.URL, "token=[redacted]") {
		t.Fatalf("socket URL not redacted: %s", e.URL)
	}
	msgs, next, dropped, err := g.rec.Messages("r1", 0, 0)
	if err != nil || len(msgs) != 4 || dropped != 1 || next != msgs[3].Seq {
		t.Fatalf("messages %+v %d %d %v", msgs, next, dropped, err)
	}
	if msgs[0].Data != `{"password":"[redacted]"}` || msgs[1].Op != 2 || msgs[1].Len != 3 {
		t.Fatalf("frames %+v", msgs[:2])
	}
	if !msgs[2].Truncated || len(msgs[2].Data) != 32 || msgs[2].Len != 40 {
		t.Fatalf("truncation %+v", msgs[2])
	}

	g.emit("S1", "Network.requestWillBeSent", request("ES", "GET", "https://app.test/sse", "EventSource", nil))
	g.emit("S1", "Network.responseReceived", response("ES", 200, "text/event-stream", nil, nil))
	for i := 0; i < 3; i++ {
		g.emit("S1", "Network.eventSourceMessageReceived", map[string]any{"requestId": "ES", "timestamp": 100.3,
			"eventName": "tick", "eventId": string(rune('0' + i)), "data": "n"})
	}
	g.flush("S1")
	msgs, _, _, _ = g.rec.Messages("r2", 0, 0)
	if len(msgs) != 3 || msgs[2].Event != "tick" || msgs[2].EventID != "2" {
		t.Fatalf("sse %+v", msgs)
	}
}

func TestNavigationScope(t *testing.T) {
	g := newRig(t, Config{})
	doc := func(id, url string) {
		g.emit("S1", "Network.requestWillBeSent", request(id, "GET", url, "Document", map[string]any{"frameId": "T-S1"}))
		g.emit("S1", "Network.responseReceived", response(id, 200, "text/html", nil, nil))
		g.emit("S1", "Network.loadingFinished", finished(id, 100.1, 10))
	}
	g.fake.HandleDefault(func(r cdptest.Request) (any, error) { return map[string]any{"body": "x"}, nil })
	doc("D1", "https://app.test/one")
	g.emit("S1", "Network.requestWillBeSent", request("X1", "GET", "https://app.test/api/1", "XHR", nil))
	doc("D2", "https://app.test/two")
	g.emit("S1", "Network.requestWillBeSent", request("X2", "GET", "https://app.test/api/2", "XHR", nil))
	g.flush("S1")
	f, _ := ParseQuery(Query{Tab: "t1"}, time.Now())
	res := g.rec.List(f)
	var urls []string
	for _, s := range res.Entries {
		urls = append(urls, s.URL)
	}
	slices.Sort(urls) // the document's body arrives later and moves it to the end
	if strings.Join(urls, " ") != "https://app.test/api/2 https://app.test/two" {
		t.Fatalf("scope nav: %v", urls)
	}
	if !g.entry("r3").Navigation {
		t.Fatal("document not marked as navigation")
	}
	if _, seq, ok := g.rec.NavStart("t1"); !ok || seq != g.entry("r3").Seq {
		t.Fatal("NavStart")
	}
}

func TestStealthOnlyAllowedMethodsSent(t *testing.T) {
	g := newRig(t, Config{})
	g.fake.HandleDefault(func(r cdptest.Request) (any, error) { return map[string]any{"body": "x", "postData": "y"}, nil })
	g.emit("S1", "Network.requestWillBeSent", request("R", "POST", "https://app.test/a", "XHR", map[string]any{
		"request": map[string]any{"url": "https://app.test/a", "method": "POST", "hasPostData": true}}))
	g.emit("S1", "Network.responseReceived", response("R", 200, "text/plain", nil, nil))
	g.emit("S1", "Network.loadingFinished", finished("R", 100.1, 1))
	g.waitUntil("bodies", func() bool {
		e, _ := g.rec.Get("r1")
		return e.RespBody != nil && e.ReqBody != nil && e.RespBody.State == BodyStored && e.ReqBody.State == BodyStored
	})
	router := NewRouter(RouterConfig{Recorder: g.rec})
	defer router.Close()
	if err := router.Attach(g.ctx, g.page, "t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := router.AddRule(g.ctx, RuleSpec{URL: "**/x", Do: DoBlock}); err != nil {
		t.Fatal(err)
	}
	if _, err := router.SetBlockedURLs(g.ctx, nil, true); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"Network.enable": true, "Network.configureDurableMessages": true, "Network.getResponseBody": true,
		"Network.getRequestPostData": true, "Network.setBlockedURLs": true, "Fetch.enable": true, "Fetch.disable": true,
	}
	policy := cdp.NewPolicy(cdp.ModeStrict)
	for _, r := range g.fake.Requests() {
		if !allowed[r.Method] {
			t.Errorf("unexpected method %s", r.Method)
		}
		if d := policy.Check(context.Background(), cdp.CallInfo{Method: r.Method, Params: r.Params}); !d.Allowed() || d.Detectable {
			t.Errorf("%s not allowed by the strict policy", r.Method)
		}
	}
	for _, a := range g.conn.Audit().Entries() {
		if a.Verdict != cdp.VerdictAllowed {
			t.Errorf("audit: %+v", a)
		}
	}
}
