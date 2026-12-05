package network

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/vault"
)

// The HAR queryString holds each parameter decoded. A value the stored URL holds in a
// form the masker does not know can decode into one it does, so the decoded names and
// values are masked again.
func TestHARQueryStringMaskedAfterDecoding(t *testing.T) {
	const secret = "s3cret value&x"
	r := New(Config{Masker: stubMasker{secret: secret, name: "PW"}})
	defer r.Close()
	enc := url.QueryEscape(secret)
	addEntry(r, func(e *Entry) {
		e.URL = "https://a.test/p?pw=" + enc + "&" + enc + "=1&plain=ok"
		e.Start = time.Unix(0, 0)
	})
	h, _ := r.BuildHAR(t.Context(), &Filter{}, HAROptions{})
	q := h.Log.Entries[0].Request.QueryString
	want := []HARNV{{"pw", "[secret:PW]"}, {"[secret:PW]", "1"}, {"plain", "ok"}}
	if len(q) != len(want) {
		t.Fatalf("queryString = %+v", q)
	}
	for i := range want {
		if q[i] != want[i] {
			t.Errorf("queryString[%d] = %+v, want %+v", i, q[i], want[i])
		}
	}
}

// With the vault's masker, a page sending base64 of the value through
// encodeURIComponent is masked in the list, the detail and every part of the HAR,
// the queryString (decoded) included.
func TestHARPercentEncodedBase64Masked(t *testing.T) {
	const secret = "Pq7Rw3 +&%\"\\é€~Tz9Kx4Vb"
	m := vault.NewMaskTable([]vault.MaskEntry{{Name: "MIX", Value: []byte(secret)}})
	r := New(Config{Masker: m})
	defer r.Close()
	b64 := base64.StdEncoding.EncodeToString([]byte(secret))
	if !strings.ContainsAny(b64, "+/=") {
		t.Fatal("the test value's base64 needs '+', '/' or '='")
	}
	u := "https://app.test/enc/query?b64=" + url.QueryEscape(b64) + "&low=" + lowerHexEscapes(url.QueryEscape(b64)) +
		"&path=" + url.PathEscape(b64)
	addEntry(r, func(e *Entry) {
		e.URL = u
		e.Start = time.Unix(0, 0)
	})
	h, _ := r.BuildHAR(t.Context(), &Filter{}, HAROptions{})
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	core := strings.TrimRight(b64, "=")
	core = core[4 : len(core)-4]
	for _, leak := range []string{"Pq7Rw3", "Tz9Kx4Vb", core} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the HAR shows %q: %s", leak, raw)
		}
	}
	for _, q := range h.Log.Entries[0].Request.QueryString {
		if q.Value != "[secret:MIX]" {
			t.Errorf("queryString %s = %q, want the marker", q.Name, q.Value)
		}
	}
	list := r.List(&Filter{})
	if s := list.Entries[0].URL; strings.Contains(s, core) || strings.Count(s, "[secret:MIX]") != 3 {
		t.Errorf("list URL = %q", s)
	}
}

// lowerHexEscapes lower-cases the hex digits of %XX escapes, as some encoders write them.
func lowerHexEscapes(s string) string {
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			b[i+1], b[i+2] = strings.ToLower(string(b[i+1]))[0], strings.ToLower(string(b[i+2]))[0]
			i += 2
		}
	}
	return string(b)
}
