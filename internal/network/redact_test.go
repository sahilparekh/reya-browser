package network

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRedactHeaders(t *testing.T) {
	r := NewRedactor(RedactRules{}, nil)
	cases := []struct{ name, in, want string }{
		{"Authorization", "Bearer abc.def", "Bearer [redacted]"},
		{"authorization", "opaque", "[redacted]"},
		{"Proxy-Authorization", "Basic dXNlcjpwYXNz", "Basic [redacted]"},
		{"Cookie", "sid=1; theme=dark", "sid=[redacted]; theme=[redacted]"},
		{"Set-Cookie", "sid=1; Path=/; HttpOnly\nlang=en; Secure", "sid=[redacted]; Path=/; HttpOnly\nlang=[redacted]; Secure"},
		{"X-API-Key", "k", "[redacted]"},
		{"x-csrf-token", "t", "[redacted]"},
		{"Content-Type", "application/json", "application/json"},
	}
	for _, c := range cases {
		if got, _ := r.Header(c.name, c.in); got != c.want {
			t.Errorf("%s: %q → %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestRedactRulesConfigurable(t *testing.T) {
	r := NewRedactor(RedactRules{AddHeaders: []string{"X-Tenant-Key"}, AddKeys: []string{"ssn"}, RemoveKeys: []string{"sig"}}, nil)
	if got, _ := r.Header("x-tenant-key", "abc"); got != Redacted {
		t.Fatalf("added header: %q", got)
	}
	if got, _ := r.Header("authorization", "Bearer x"); got != "Bearer [redacted]" {
		t.Fatalf("defaults lost: %q", got)
	}
	body, n := r.Body("application/json", "", []byte(`{"user":{"ssn":"123-45","password":"p"},"sig":"keep"}`))
	if string(body) != `{"user":{"ssn":"[redacted]","password":"[redacted]"},"sig":"keep"}` || n != 2 {
		t.Fatalf("json: %s (%d)", body, n)
	}
	none := NewRedactor(RedactRules{DisableDefaults: true}, nil)
	if got, _ := none.Header("authorization", "Bearer x"); got != "Bearer x" {
		t.Fatalf("defaults disabled: %q", got)
	}
}

func TestRedactOAuthCodeOnlyOnAuthPaths(t *testing.T) {
	r := NewRedactor(RedactRules{}, nil)
	cases := []struct{ in, want string }{
		{"https://app.test/oauth/callback?code=abc&state=s", "https://app.test/oauth/callback?code=[redacted]&state=s"},
		{"https://idp.test/authorize?client_id=x&code=abc", "https://idp.test/authorize?client_id=x&code=[redacted]"},
		{"https://app.test/search?code=abc", "https://app.test/search?code=abc"},
		{"https://app.test/x?token=t&a=1#access_token=zz&b=2", "https://app.test/x?token=[redacted]&a=1#access_token=[redacted]&b=2"},
		{"https://app.test/x?Pass%77ord=1", "https://app.test/x?Pass%77ord=[redacted]"},
		{"https://app.test/plain", "https://app.test/plain"},
	}
	for _, c := range cases {
		if got, _ := r.URL(c.in); got != c.want {
			t.Errorf("%s → %s, want %s", c.in, got, c.want)
		}
	}
}

func TestRedactBodies(t *testing.T) {
	r := NewRedactor(RedactRules{}, stubMasker{secret: "hunter2", name: "APP_PW"})
	cases := []struct{ ct, in, want string }{
		{"application/json", `{"a":[{"Token":{"x":1}}],"b":"<&>","n":1.50}`, `{"a":[{"Token":"[redacted]"}],"b":"<&>","n":1.50}`},
		{"application/json", `{"note":"hunter2"}`, `{"note":"[secret:APP_PW]"}`},
		{"application/json", `{"a":1} trailing`, `{"a":1} trailing`},
		{"application/json", `not json`, `not json`},
		{"", `{"password":"x"}`, `{"password":"[redacted]"}`},
		{"application/x-www-form-urlencoded", "user=sam&password=hunter2", "user=sam&password=[redacted]"},
		{"text/plain", "password=x", "password=[redacted]"},
		{"text/plain", "hello world", "hello world"},
		{"application/json", `{"password":"x",}`, `{"password":"[redacted]",}`},
		{"multipart/form-data; boundary=XX",
			"--XX\r\nContent-Disposition: form-data; name=\"user\"\r\n\r\nsam\r\n--XX\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\npw\r\n--XX--\r\n",
			"--XX\r\nContent-Disposition: form-data; name=\"user\"\r\n\r\nsam\r\n--XX\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\n[redacted]\r\n--XX--\r\n"},
	}
	for _, c := range cases {
		if got, _ := r.Body(c.ct, "https://app.test/x", []byte(c.in)); string(got) != c.want {
			t.Errorf("%s %q\n got %q\nwant %q", c.ct, c.in, got, c.want)
		}
	}
	deep := strings.Repeat("[", 2000) + strings.Repeat("]", 2000)
	if got, _ := r.Body("application/json", "", []byte(deep)); string(got) != deep {
		t.Fatal("deep JSON changed")
	}
}

func TestMaskerAppliedAtIngestAndRender(t *testing.T) {
	m := stubMasker{secret: "s3cr3t", name: "APP_PW"}
	g := newRig(t, Config{Masker: m})
	g.fake.Handle("Network.getResponseBody", fakeBody(`{"echo":"s3cr3t"}`))
	g.emit("S1", "Network.requestWillBeSent", request("R", "GET", "https://app.test/a?q=s3cr3t", "XHR", map[string]any{
		"request": map[string]any{"url": "https://app.test/a?q=s3cr3t", "method": "GET", "headers": map[string]any{"X-Echo": "s3cr3t"}}}))
	g.emit("S1", "Network.responseReceived", response("R", 200, "application/json", nil, nil))
	g.emit("S1", "Network.loadingFinished", finished("R", 100.1, 10))
	g.waitUntil("body", func() bool { e, _ := g.rec.Get("r1"); return e.RespBody != nil && e.RespBody.State == BodyStored })
	e := g.entry("r1")
	b, _ := g.rec.Body(g.ctx, "r1", PartResponse, false)
	all, _ := json.Marshal(e)
	all = append(all, b.Data...)
	for _, ev := range busData(g.bus, "network.request") {
		raw, _ := json.Marshal(ev)
		all = append(all, raw...)
	}
	if strings.Contains(string(all), "s3cr3t") || !strings.Contains(string(all), "[secret:APP_PW]") {
		t.Fatalf("secret leaked or not masked: %s", all)
	}
	if e.Redactions < 3 {
		t.Fatalf("redactions %d", e.Redactions)
	}

	// A secret that becomes known only after capture is hidden on output.
	late := stubMasker{secret: "app.test", name: "HOST"}
	r := New(Config{Masker: late, Redactor: NewRedactor(RedactRules{}, nil)})
	defer r.Close()
	addEntry(r, func(e *Entry) { e.URL = "https://app.test/x" })
	if got, _ := r.Get("r1"); got.URL != "https://[secret:HOST]/x" {
		t.Fatalf("render mask: %s", got.URL)
	}
	if res := r.List(&Filter{}); res.Entries[0].URL != "https://[secret:HOST]/x" {
		t.Fatalf("list mask: %s", res.Entries[0].URL)
	}
}

func FuzzRedactJSON(f *testing.F) {
	for _, s := range []string{`{"password":"x"}`, `[{"token":[1,2]},{"a":{"secret":null}}]`, `"x"`, `{"a":1e400}`, `{`, `{"k":"\u0000"}`} {
		f.Add(s)
	}
	r := NewRedactor(RedactRules{}, nil)
	f.Fuzz(func(t *testing.T, in string) {
		out, n := r.Body("application/json", "", []byte(in))
		if n == 0 {
			if string(out) != in {
				t.Fatalf("unchanged count but changed body: %q → %q", in, out)
			}
			return
		}
		if json.Valid([]byte(in)) && !json.Valid(out) {
			t.Fatalf("valid JSON became invalid: %q → %q", in, out)
		}
		var v any
		if err := json.Unmarshal(out, &v); err == nil {
			checkNoSensitive(t, v, in)
		}
	})
}

func checkNoSensitive(t *testing.T, v any, in string) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if (strings.EqualFold(k, "password") || strings.EqualFold(k, "token")) && val != Redacted {
				t.Fatalf("%s kept in %q", k, in)
			}
			checkNoSensitive(t, val, in)
		}
	case []any:
		for _, val := range x {
			checkNoSensitive(t, val, in)
		}
	}
}

func FuzzRedactHeadersAndURL(f *testing.F) {
	f.Add("Cookie", "a=1; b", "https://x.test/p?token=1&a#b")
	f.Add("Set-Cookie", "s=v; Path=/\n=x", "https://x.test/oauth?code=%zz")
	f.Add("Authorization", "Bearer  ", "?&=&&==")
	r := NewRedactor(RedactRules{}, stubMasker{secret: "zz", name: "S"})
	f.Fuzz(func(t *testing.T, name, value, u string) {
		v, _ := r.Header(name, value)
		lname := strings.ToLower(name)
		if (lname == "x-api-key" || lname == "x-auth-token") && v != Redacted {
			t.Fatalf("%s not redacted: %q", name, v)
		}
		if strings.Contains(v, "zz") {
			t.Fatalf("secret kept in header %q → %q", value, v)
		}
		out, _ := r.URL(u)
		if strings.Contains(out, "zz") {
			t.Fatalf("secret kept in URL %q → %q", u, out)
		}
		_, _ = r.Body("multipart/form-data; boundary="+name, u, []byte(value))
		_, _ = r.Body("application/x-www-form-urlencoded", u, []byte(value))
	})
}

func FuzzParseHeaders(f *testing.F) {
	f.Add(`{"a":"b","C":"d\ne"}`)
	f.Add(`{"n":1,"o":{"x":[1]}}`)
	f.Add(`[1,2]`)
	f.Fuzz(func(t *testing.T, in string) {
		hs := parseHeaders([]byte(in))
		for _, h := range hs {
			_ = h.Name + h.Value
		}
		_ = renderHeaders(hs, "key")
		_ = renderHeaders(hs, "all")
		_ = harHeaders(hs)
		_ = harSetCookies(hs)
	})
}

// FuzzRedactMalformedJSON: a sensitive key and its value survive in no
// malformed JSON-like body, whatever structure (without quotes) comes before
// and whatever comes after.
func FuzzRedactMalformedJSON(f *testing.F) {
	f.Add("{", `}`, "hunter2", uint8(0))
	f.Add("[1,2,{a:", `,}} ;`, "s e c", uint8(1))
	f.Add("password:", "", "x", uint8(2))
	f.Add("\xef\xbb\xbf{", "\n{\"b\":", "tok", uint8(3))
	red := NewRedactor(RedactRules{}, nil)
	f.Fuzz(func(t *testing.T, prefix, suffix, secret string, form uint8) {
		prefix = strings.Map(func(r rune) rune {
			if r == '"' || r == '\'' || r == '\\' {
				return -1
			}
			return r
		}, prefix)
		c := canary(secret)
		var field string
		switch form % 4 {
		case 0:
			field = `"password":"` + c + `"`
		case 1:
			field = `'token': '` + c + `'`
		case 2:
			field = `api_key: ` + c
		default:
			field = `"secret": {"x": ["` + c + `"]}`
		}
		body := prefix + " " + field + suffix // the space keeps a bare key from joining the prefix
		for _, ct := range []string{"application/json", "application/x-ndjson", ""} {
			out, _ := red.Body(ct, "https://h.test/api", []byte(body))
			if ct == "" && !looksJSON([]byte(body)) {
				continue // not sniffed as JSON
			}
			if strings.Contains(string(out), c) {
				t.Fatalf("%s %q -> %q", ct, body, out)
			}
		}
	})
}

// A request's cookies are masked as the log shows them: the values are taken out first, so a
// label can stand only in a cookie's name, which is the text the recorder has judged
// (shownCookie). A value that begins in a name and runs on into the cookie's value is not
// labelled: what is shown of it is the name alone, as it is for any other cookie.
func TestCookieHeaderIsMaskedAsItIsShown(t *testing.T) {
	r := NewRedactor(RedactRules{}, stubMasker{secret: "n=v", name: "S"})
	for _, c := range []struct{ in, want string }{
		{"n=v=z; a=1", "n=" + Redacted + "; a=" + Redacted},
		{"x=n=v", "x=" + Redacted},
		{"a=1; lone", "a=" + Redacted + ";" + Redacted},
	} {
		if got, _ := r.Header("Cookie", c.in); got != c.want {
			t.Errorf("Header(Cookie, %q) = %q, want %q", c.in, got, c.want)
		}
		if got, want := shownCookie(r, c.in), c.want; got != want {
			t.Errorf("shownCookie(%q) = %q, want what is stored when nothing is masked: %q", c.in, got, want)
		}
	}
	// A value in a name is labelled there, and is in the text the recorder has judged.
	r = NewRedactor(RedactRules{}, stubMasker{secret: "hunter2", name: "APP_PW"})
	got, n := r.Header("cookie", "g1+hunter2+g3=1; sid=hunter2")
	if want := "g1+[secret:APP_PW]+g3=" + Redacted + "; sid=" + Redacted; got != want || n != 2 {
		t.Errorf("Header = %q (%d hidden), want %q (2 hidden)", got, n, want)
	}
	if s := shownCookie(r, "g1+hunter2+g3=1; sid=hunter2"); !strings.Contains(s, "g1+hunter2+g3=") || strings.Contains(s, "sid=hunter2") {
		t.Errorf("shownCookie = %q, want the names and no value", s)
	}
	// A redactor that does not hide cookies shows all of the header, and one that does not
	// say what it shows is taken to show all of it.
	open := NewRedactor(RedactRules{RemoveHeaders: []string{"cookie"}}, nil)
	if s := shownCookie(open, "a=1; b=2"); s != "a=1; b=2" {
		t.Errorf("shownCookie without the cookie rule = %q, want the whole header", s)
	}
	if s := shownCookie(plainRedactor{}, "a=1"); s != "a=1" {
		t.Errorf("shownCookie of a redactor that does not say = %q, want the whole header", s)
	}
}

// plainRedactor hides nothing and does not say what it shows of a Cookie header.
type plainRedactor struct{}

func (plainRedactor) URL(u string) (string, int)               { return u, 0 }
func (plainRedactor) Header(_, v string) (string, int)         { return v, 0 }
func (plainRedactor) Body(_, _ string, b []byte) ([]byte, int) { return b, 0 }
func (plainRedactor) Text(s string) (string, int)              { return s, 0 }
