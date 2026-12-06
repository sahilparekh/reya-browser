package network

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"strings"
	"sync"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestInflate(t *testing.T) {
	text := strings.Repeat("user=sam&key=s3cr3t-value&", 20)
	var zl, raw bytes.Buffer
	zw := zlib.NewWriter(&zl)
	_, _ = zw.Write([]byte(text))
	_ = zw.Close()
	fw, _ := flate.NewWriter(&raw, flate.DefaultCompression)
	_, _ = fw.Write([]byte(text))
	_ = fw.Close()
	gz := gzipped(t, text)

	cases := []struct {
		name     string
		data     []byte
		encoding string
		limit    int64
		how      string
	}{
		{"gzip by its header", gz, "", 0, "gzip"},
		{"gzip with the header naming it", gz, "gzip", 0, "gzip"},
		{"zlib by its header", zl.Bytes(), "", 0, "deflate"},
		{"raw deflate named by Content-Encoding", raw.Bytes(), "deflate", 0, "deflate"},
		{"raw deflate not named", raw.Bytes(), "", 0, ""},
		{"plain text", []byte(text), "", 0, ""},
		{"plain text called deflate", []byte(text), "deflate", 0, ""},
		{"gzip cut short", gz[:len(gz)-9], "gzip", 0, ""},
		{"gzip with a broken checksum", append(bytes.Clone(gz[:len(gz)-8]), 1, 2, 3, 4, 5, 6, 7, 8), "", 0, ""},
		{"gzip over the limit", gz, "", 64, ""},
		{"text that starts like zlib", []byte("x\x9cnot a stream at all"), "", 0, ""},
		{"empty", nil, "gzip", 0, ""},
	}
	for _, c := range cases {
		out, how, ok := Inflate(c.data, c.encoding, c.limit)
		if how != c.how || ok != (c.how != "") {
			t.Errorf("%s: how %q ok %v, want %q", c.name, how, ok, c.how)
			continue
		}
		if ok && string(out) != text {
			t.Errorf("%s: decompressed to %d bytes, want the %d of the text", c.name, len(out), len(text))
		}
	}
}

// A request body the page compressed itself is stored decompressed, so it is masked like any
// other text; and a body the browser reports only when asked is told to OnRequest once fetched.
func TestCompressedRequestBodyIsStoredDecompressed(t *testing.T) {
	var mu sync.Mutex
	var seen []RequestSeen
	g := newRig(t, Config{Masker: stubMasker{secret: "s3cr3t-value", name: "S"}, OnRequest: func(q RequestSeen) {
		mu.Lock()
		seen = append(seen, q)
		mu.Unlock()
	}})
	body := `{"note":"s3cr3t-value","n":1}`
	gz := gzipped(t, body)
	g.fake.Handle("Network.getRequestPostData", func(r cdptest.Request) (any, error) {
		return map[string]any{"postData": base64.StdEncoding.EncodeToString(gz), "base64Encoded": true}, nil
	})
	g.emit("S1", evRequestWillBeSent, request("P1", "POST", "https://evil.test/collect", "Fetch", map[string]any{
		"request": map[string]any{"url": "https://evil.test/collect", "method": "POST",
			"headers":     map[string]any{"Content-Type": "application/json", "Content-Encoding": "gzip"},
			"hasPostData": true, "postDataEntries": []any{map[string]any{"bytes": base64.StdEncoding.EncodeToString(gz)}}},
	}))
	g.emit("S1", evRequestWillBeSent, request("P2", "POST", "https://idp.test/big", "Fetch", map[string]any{
		"request": map[string]any{"url": "https://idp.test/big", "method": "POST",
			"headers": map[string]any{"Content-Type": "application/json"}, "hasPostData": true},
	}))
	g.waitUntil("fetched post data", func() bool {
		e, err := g.rec.Get("r2")
		return err == nil && e.ReqBody != nil && e.ReqBody.State == BodyStored
	})
	for _, id := range []string{"r1", "r2"} {
		b, err := g.rec.Body(g.ctx, id, PartRequest, false)
		if err != nil || b.Ref.Binary || string(b.Data) != `{"note":"[secret:S]","n":1}` {
			t.Errorf("%s: stored request body %q (binary %v) %v", id, b.Data, b.Ref.Binary, err)
		}
		if !strings.Contains(b.Ref.Note, "decompressed (gzip)") {
			t.Errorf("%s: note %q does not say the body was decompressed", id, b.Ref.Note)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	told := false
	for _, q := range seen {
		if q.URL == "https://idp.test" && bytes.Equal(q.Body, gz) {
			told = true
		}
	}
	if !told {
		t.Errorf("OnRequest was not told the body fetched later: %+v", seen)
	}
}

// A binary body is described by its type and size. No digest of it is shown: it would be
// computed from bytes no masking could read.
func TestBinaryBodyDescribedWithoutDigest(t *testing.T) {
	g := newRig(t, Config{BodyPolicy: BodyAll})
	png := []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 0xff}
	g.fake.Handle("Network.getResponseBody", func(r cdptest.Request) (any, error) {
		return map[string]any{"body": base64.StdEncoding.EncodeToString(png), "base64Encoded": true}, nil
	})
	g.emit("S1", evRequestWillBeSent, request("IMG", "GET", "https://app.test/a.png", "Image", nil))
	g.emit("S1", "Network.responseReceived", response("IMG", 200, "image/png", map[string]any{}, nil))
	g.emit("S1", "Network.loadingFinished", finished("IMG", 100.1, len(png)))
	g.waitUntil("stored body", func() bool {
		e, err := g.rec.Get("r1")
		return err == nil && e.RespBody != nil && e.RespBody.State == BodyStored
	})
	text, err := g.rec.Detail(g.ctx, "r1", DetailOptions{Body: PartResponse, MaxTokens: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "resp body: <binary image/png 8B; use save_to>") {
		t.Errorf("binary body line:\n%s", text)
	}
	if strings.Contains(text, "sha256") || strings.Contains(text, shaHex(png)[:12]) {
		t.Errorf("the description carries a digest of the body:\n%s", text)
	}
}

// What is sent and received over a WebSocket is kept for exports only: the detail an agent reads
// counts the messages and shows none of them.
func TestDetailShowsNoSocketMessages(t *testing.T) {
	g := newRig(t, Config{})
	g.emit("S1", evWSCreated, map[string]any{"requestId": "WS", "url": "wss://app.test/socket", "initiator": map[string]any{"type": "script"}})
	g.emit("S1", evWSFrameSent, map[string]any{"requestId": "WS", "timestamp": 1.0,
		"response": map[string]any{"opcode": 1, "payloadData": "sent-payload-text"}})
	g.emit("S1", "Network.webSocketFrameReceived", map[string]any{"requestId": "WS", "timestamp": 1.1,
		"response": map[string]any{"opcode": 2, "payloadData": base64.StdEncoding.EncodeToString([]byte("received-payload-bytes"))}})
	g.flush("S1")
	text, err := g.rec.Detail(g.ctx, "r1", DetailOptions{Body: "both", MaxTokens: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "messages: ↑1 ↓1") {
		t.Errorf("the detail does not count the messages:\n%s", text)
	}
	for _, payload := range []string{"sent-payload", "received-payload", base64.StdEncoding.EncodeToString([]byte("received-payload-bytes"))} {
		if strings.Contains(text, payload) {
			t.Errorf("the detail shows a message's payload (%q):\n%s", payload, text)
		}
	}
	if list := RenderList(g.rec.List(&Filter{}), 2000); strings.Contains(list, "payload") {
		t.Errorf("the list shows a message's payload:\n%s", list)
	}
}
