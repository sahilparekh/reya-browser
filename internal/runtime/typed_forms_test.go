package runtime

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/network"
)

// A request body the page compressed itself, and a value in an encoding laid over another,
// take the secret to the receiving site as a plain one does.
func TestObserveRequestReadsCompressedAndNestedForms(t *testing.T) {
	rt := &Session{svc: typedService(t)}
	rt.noteTyped(map[string]bool{"app.test": true})
	body := []byte(`{"form":{"key":"` + typedValue + `"},"t":1}`)
	var gz, zl, raw bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write(body)
	_ = gw.Close()
	zw := zlib.NewWriter(&zl)
	_, _ = zw.Write(body)
	_ = zw.Close()
	fw, _ := flate.NewWriter(&raw, flate.BestCompression)
	_, _ = fw.Write(body)
	_ = fw.Close()
	if bytes.Contains(gz.Bytes(), []byte(typedValue)) || bytes.Contains(raw.Bytes(), []byte(typedValue)) {
		t.Fatal("the compressed bodies hold the value in clear; the test proves nothing")
	}
	twice := url.QueryEscape(url.QueryEscape(typedValue + "&=")) // a query inside a query
	for _, rs := range []network.RequestSeen{
		{URL: "https://gzip.test/c", Headers: []network.Header{{Name: "Content-Encoding", Value: "gzip"}}, Body: gz.Bytes()},
		{URL: "https://gzipbare.test/c", Body: gz.Bytes()},
		{URL: "https://zlib.test/c", Body: zl.Bytes()},
		{URL: "https://deflate.test/c", Headers: []network.Header{{Name: "Content-Encoding", Value: "deflate"}}, Body: raw.Bytes()},
		{URL: "https://rawbare.test/c", Body: raw.Bytes()},
		{URL: "https://twice.test/c?next=" + twice},
		{URL: "https://b64pct.test/c?d=" + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(typedValue)))},
		{URL: "https://jsonjson.test/c", Body: []byte(`{"payload":"{\"key\":\"` + typedValue + `\"}"}`)},
		{URL: "https://noise.test/c", Body: []byte{0x1f, 0x8b, 8, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18}},
		{URL: "https://other.test/c", Body: []byte(`{"key":"something else"}`)},
	} {
		rt.observeRequest(rs)
	}
	got, all := rt.typed.list()
	want := []string{"app.test", "b64pct.test", "deflate.test", "gzip.test", "gzipbare.test", "jsonjson.test", "rawbare.test", "twice.test", "zlib.test"}
	if all || !slices.Equal(got, want) {
		t.Errorf("sites = %v (all %v), want %v", got, all, want)
	}
}

// heldSince is the moment the session's first secret was about to be typed, and the zero time
// for a session whose profile brought secret sites along.
func TestHeldSince(t *testing.T) {
	rt := &Session{svc: typedService(t)}
	if !rt.heldSince().IsZero() {
		t.Error("a session that typed nothing has a moment")
	}
	before := time.Now()
	rt.noteTyped(map[string]bool{"app.test": true})
	first := rt.heldSince()
	if first.Before(before) || first.After(time.Now()) {
		t.Errorf("heldSince = %v, want a moment between %v and now", first, before)
	}
	rt.noteTyped(map[string]bool{"other.test": true})
	if !rt.heldSince().Equal(first) {
		t.Error("a second secret moved the moment")
	}
	rt.typedCarried.Store(true)
	if !rt.heldSince().IsZero() {
		t.Error("a session on a profile that carries secret sites has a moment other than the zero time")
	}
}
