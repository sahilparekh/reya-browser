package network

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func TestHARTimingMapping(t *testing.T) {
	tm := harTiming(&cdpTiming{RequestTime: 10.002, DNSStart: 1, DNSEnd: 5, ConnectStart: 5, ConnectEnd: 20, SSLStart: 10, SSLEnd: 20,
		SendStart: 21, SendEnd: 22, ReceiveHeadersEnd: 60}, 10.0, 10.1)
	want := Timing{Blocked: 3, DNS: 4, Connect: 15, SSL: 10, Send: 1, Wait: 38, Receive: 38}
	near := func(a, b float64) bool { return math.Abs(a-b) < 0.01 }
	if !near(tm.Blocked, want.Blocked) || tm.DNS != want.DNS || tm.Connect != want.Connect || tm.SSL != want.SSL ||
		tm.Send != want.Send || tm.Wait != want.Wait || !near(tm.Receive, want.Receive) {
		t.Fatalf("got %+v want %+v", *tm, want)
	}
	if !near(tm.Total(), 3+4+15+1+38+38) {
		t.Fatalf("total %v", tm.Total())
	}
	reused := harTiming(&cdpTiming{RequestTime: 1, DNSStart: -1, DNSEnd: -1, ConnectStart: -1, ConnectEnd: -1, SSLStart: -1, SSLEnd: -1,
		SendStart: 0.5, SendEnd: 0.6, ReceiveHeadersEnd: 10}, 1, 0)
	if reused.DNS != -1 || reused.Connect != -1 || reused.SSL != -1 || reused.Blocked != 0.5 || reused.Receive != 0 {
		t.Fatalf("reused connection %+v", *reused)
	}
}

func harRig(t *testing.T) (*rig, string) {
	dir := t.TempDir()
	g := newRig(t, Config{ExportDir: filepath.Join(dir, "exports"), AllowedDirs: []string{filepath.Join(dir, "dl")}})
	if err := os.MkdirAll(filepath.Join(dir, "dl"), 0o700); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
	g.fake.Handle("Network.getResponseBody", func(r cdptest.Request) (any, error) {
		var p struct {
			RequestID string `json:"requestId"`
		}
		_ = r.Decode(&p)
		if p.RequestID == "IMG" {
			return map[string]any{"body": base64.StdEncoding.EncodeToString(png), "base64Encoded": true}, nil
		}
		return map[string]any{"body": `{"ok":1}`}, nil
	})
	g.emit("S1", "Network.requestWillBeSent", request("D", "GET", "https://app.test/", "Document", nil))
	g.emit("S1", "Network.responseReceived", response("D", 200, "text/html", map[string]any{"Content-Type": "text/html"}, nil))
	g.emit("S1", "Network.loadingFinished", finished("D", 100.2, 10))
	g.emit("S1", "Page.domContentEventFired", map[string]any{"timestamp": 100.3})
	g.emit("S1", "Page.loadEventFired", map[string]any{"timestamp": 100.5})
	g.emit("S1", "Network.requestWillBeSent", request("J", "POST", "https://app.test/api?x=1&token=t", "XHR", map[string]any{
		"request": map[string]any{"url": "https://app.test/api?x=1&token=t", "method": "POST",
			"headers":     map[string]any{"Content-Type": "application/json", "Cookie": "sid=1"},
			"hasPostData": true, "postDataEntries": []any{map[string]any{"bytes": base64.StdEncoding.EncodeToString([]byte(`{"q":1}`))}}}}))
	g.emit("S1", "Network.responseReceived", response("J", 200, "application/json", map[string]any{"Set-Cookie": "sid=2; HttpOnly"}, nil))
	g.emit("S1", "Network.loadingFinished", finished("J", 100.3, 8))
	g.emit("S1", "Network.requestWillBeSent", request("IMG", "GET", "https://app.test/a.png", "Image", nil))
	g.emit("S1", "Network.responseReceived", response("IMG", 200, "image/png", nil, nil))
	g.emit("S1", "Network.loadingFinished", finished("IMG", 100.3, 7))
	g.emit("S1", "Network.webSocketCreated", map[string]any{"requestId": "WS", "url": "wss://app.test/ws", "initiator": map[string]any{"type": "script"}})
	g.emit("S1", "Network.webSocketFrameSent", map[string]any{"requestId": "WS", "timestamp": 1, "response": map[string]any{"opcode": 1, "payloadData": "hi"}})
	g.waitUntil("bodies", func() bool {
		d, _ := g.rec.Get("r1")
		j, _ := g.rec.Get("r2")
		w, _ := g.rec.Get("r4")
		return d.RespBody != nil && j.RespBody != nil && d.RespBody.State == BodyStored && j.RespBody.State == BodyStored &&
			w.WS != nil && w.WS.Sent == 1
	})
	return g, dir
}

func TestHARBuildAndBodiesModes(t *testing.T) {
	g, dir := harRig(t)
	f, _ := ParseQuery(Query{Scope: "session", Type: "all"}, time.Now())
	for _, mode := range []string{HARBodiesNone, HARBodiesText, HARBodiesAll} {
		res, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Bodies: mode, FetchMissing: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.Entries != 4 || res.Pages != 1 || !strings.HasPrefix(res.Path, mustEval(t, filepath.Join(dir, "exports"))) {
			t.Fatalf("%s: %+v", mode, res)
		}
		raw, err := os.ReadFile(res.Path)
		if err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Stat(res.Path); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", fi.Mode())
		}
		var h HAR
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatal(err)
		}
		validateHAR(t, raw)
		img := h.Log.Entries[2]
		api := h.Log.Entries[1]
		switch mode {
		case HARBodiesNone:
			if api.Response.Content.Text != "" || api.Request.PostData != nil {
				t.Fatalf("none mode has bodies")
			}
		case HARBodiesText:
			if api.Response.Content.Text != `{"ok":1}` || api.Request.PostData.Text != `{"q":1}` || img.Response.Content.Text != "" {
				t.Fatalf("text mode: %+v / %+v", api.Response.Content, img.Response.Content)
			}
		case HARBodiesAll:
			if img.Response.Content.Encoding != "base64" || img.Response.Content.Text == "" {
				t.Fatalf("all mode image: %+v", img.Response.Content)
			}
		}
		if api.Request.URL != "https://app.test/api?x=1&token=[redacted]" || len(api.Request.QueryString) != 2 ||
			api.Request.Cookies[0].Name != "sid" || api.Request.Cookies[0].Value != Redacted || !api.Response.Cookies[0].HTTPOnly {
			t.Fatalf("request %+v", api.Request)
		}
		if h.Log.Pages[0].PageTimings.OnLoad < 499 || h.Log.Pages[0].PageTimings.OnContentLoad < 299 || api.PageRef != h.Log.Pages[0].ID {
			t.Fatalf("pages %+v", h.Log.Pages)
		}
		ws := h.Log.Entries[3]
		if len(ws.WSMessages) != 1 || ws.WSMessages[0].Type != "send" || ws.WSMessages[0].Data != "hi" {
			t.Fatalf("ws %+v", ws.WSMessages)
		}
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// validateHAR checks the fields HAR 1.2 requires.
func validateHAR(t *testing.T, raw []byte) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	log := doc["log"].(map[string]any)
	for _, k := range []string{"version", "creator", "entries"} {
		if _, ok := log[k]; !ok {
			t.Fatalf("log lacks %s", k)
		}
	}
	for _, e := range log["entries"].([]any) {
		m := e.(map[string]any)
		for _, k := range []string{"startedDateTime", "time", "request", "response", "cache", "timings"} {
			if _, ok := m[k]; !ok {
				t.Fatalf("entry lacks %s", k)
			}
		}
		if _, err := time.Parse(time.RFC3339, m["startedDateTime"].(string)); err != nil {
			t.Fatal(err)
		}
		req, resp := m["request"].(map[string]any), m["response"].(map[string]any)
		for _, k := range []string{"method", "url", "httpVersion", "cookies", "headers", "queryString", "headersSize", "bodySize"} {
			if _, ok := req[k]; !ok {
				t.Fatalf("request lacks %s", k)
			}
		}
		for _, k := range []string{"status", "statusText", "httpVersion", "cookies", "headers", "content", "redirectURL", "headersSize", "bodySize"} {
			if _, ok := resp[k]; !ok {
				t.Fatalf("response lacks %s", k)
			}
		}
		c := resp["content"].(map[string]any)
		if _, ok := c["size"]; !ok || c["mimeType"] == nil {
			t.Fatal("content lacks size or mimeType")
		}
		tm := m["timings"].(map[string]any)
		sum := 0.0
		for _, k := range []string{"blocked", "dns", "connect", "send", "wait", "receive"} {
			v, ok := tm[k].(float64)
			if !ok {
				t.Fatalf("timings lack %s", k)
			}
			if v > 0 {
				sum += v
			}
		}
		if math.Abs(sum-m["time"].(float64)) > 1 {
			t.Fatalf("time %v != sum %v", m["time"], sum)
		}
	}
}

func TestExportPathPolicy(t *testing.T) {
	g, dir := harRig(t)
	f := &Filter{}
	if _, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Path: filepath.Join(dir, "elsewhere.har")}); action.CodeOf(err) != CodePathNotAllowed {
		t.Fatalf("outside: %v", err)
	}
	if _, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Path: "relative.har"}); action.CodeOf(err) != CodePathNotAllowed {
		t.Fatalf("relative: %v", err)
	}
	if _, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Path: filepath.Join(dir, "dl", "..", "x.har")}); action.CodeOf(err) != CodePathNotAllowed {
		t.Fatalf("dot-dot: %v", err)
	}
	// A symlinked directory that points outside is refused.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "dl", "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Path: filepath.Join(dir, "dl", "link", "x.har")}); action.CodeOf(err) != CodePathNotAllowed {
		t.Fatalf("symlink escape: %v", err)
	}
	// A symlink in place of the file is refused, never followed.
	target := filepath.Join(outside, "victim")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "dl", "file.har")); err != nil {
		t.Fatal(err)
	}
	if _, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Path: filepath.Join(dir, "dl", "file.har")}); action.CodeOf(err) != CodePathNotAllowed {
		t.Fatalf("symlinked file: %v", err)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatal("followed a link")
	}
	res, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Path: filepath.Join(dir, "dl", "ok.har"), Bodies: "text"})
	if err != nil || res.Bytes == 0 {
		t.Fatalf("allowed dir: %+v %v", res, err)
	}
	if _, err := g.rec.ExportHAR(g.ctx, f, HAROptions{Path: filepath.Join(dir, "dl", "ok2.har"), Bodies: "some"}); action.CodeOf(err) != CodeBadFilter {
		t.Fatalf("bad bodies: %v", err)
	}
	// SaveBody writes the body under the same policy.
	saved, err := g.rec.SaveBody(g.ctx, "r3", filepath.Join(dir, "dl", "a.png"))
	if err != nil || saved.Bytes != 7 || saved.SHA256 != shaHex([]byte{0x89, 'P', 'N', 'G', 1, 2, 3}) {
		t.Fatalf("save: %+v %v", saved, err)
	}
	if _, err := g.rec.SaveBody(g.ctx, "r3", filepath.Join(outside, "a.png")); action.CodeOf(err) != CodePathNotAllowed {
		t.Fatalf("save outside: %v", err)
	}
	// Rejected and unrelated paths create nothing; the default export path
	// creates the export directory, private.
	if _, err := os.Stat(filepath.Join(dir, "exports")); !os.IsNotExist(err) {
		t.Fatalf("export dir created by other paths: %v", err)
	}
	if _, err := g.rec.ExportHAR(g.ctx, f, HAROptions{}); err != nil {
		t.Fatal(err)
	}
	if m := permtest.Perm(t, filepath.Join(dir, "exports")); m != 0o700 {
		t.Fatalf("export dir mode: %v", m)
	}
}

func FuzzHARFromEntries(f *testing.F) {
	f.Add("GET", "https://a.test/?x=1&y", "Cookie", "a=1; b", "set-cookie", "s=1; Path=/\nt", "h2", "1.2.3.4:80", 200)
	f.Add("", "", "", "", "", "", "", "[::1]:443", 0)
	f.Fuzz(func(t *testing.T, method, u, h1, v1, h2, v2, proto, remote string, status int) {
		r := New(Config{})
		defer r.Close()
		addEntry(r, func(e *Entry) {
			e.Method, e.URL, e.Protocol, e.RemoteAddr, e.Status = method, u, proto, remote, status
			e.ReqHeaders = []Header{{Name: h1, Value: v1}}
			e.RespHeaders = []Header{{Name: h2, Value: v2}}
			e.Start = time.Unix(0, 0)
		})
		h, res := r.BuildHAR(t.Context(), &Filter{}, HAROptions{})
		if res.Entries != 1 {
			t.Fatal(res)
		}
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid(raw) {
			t.Fatal("invalid json")
		}
	})
}
