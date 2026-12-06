package network

import (
	"context"
	"testing"
	"time"
)

// The text search (q=) looks at the masked view of an entry "so q= cannot probe for a secret the
// Masker learned after capture" (matchQ). The url filter does not: it matches the URL as it was
// stored, masked only with what the masker knew at capture. A request sent before a value became
// a secret (a key the page sent before the operator stored it, a value answered to a secret
// request later) shows as [secret:NAME] in every listing, but url=/key=R/ against url=/key=X/
// tells its characters one guess at a time through which entries are listed.
func TestReviewURLFilterProbesLateSecret(t *testing.T) {
	const secret = "Sk-Late-Known-Value-9137"
	late := stubMasker{secret: secret, name: "API_KEY"}
	r := New(Config{Masker: late, Redactor: NewRedactor(RedactRules{}, nil)})
	defer r.Close()
	addEntry(r, func(e *Entry) { e.URL = "https://app.test/api?key=" + secret })

	if res := r.List(&Filter{}); len(res.Entries) != 1 || res.Entries[0].URL != "https://app.test/api?key=[secret:API_KEY]" {
		t.Fatalf("the listing does not mask the late secret: %+v", res.Entries)
	}
	count := func(pattern string) int {
		m, err := CompileURL(pattern)
		if err != nil {
			t.Fatal(err)
		}
		return len(r.List(&Filter{URL: m}).Entries)
	}
	// Recover the value one character at a time from yes/no answers.
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	got := ""
	for len(got) < len(secret)+1 {
		next := ""
		for _, c := range alphabet {
			if count("/key="+got+string(c)+"/") > 0 {
				next = string(c)
				break
			}
		}
		if next == "" {
			break
		}
		got += next
	}
	if got == secret {
		t.Errorf("the url filter read the masked value %q out of the stored URL one character at a time", got)
	}
}

// A wait for a request and a HAR export select entries with the same filter: a url pattern there
// is matched against the masked URL too.
func TestURLFilterMasksLateSecretInWaitsAndExports(t *testing.T) {
	const secret = "Sk-Late-Known-Value-9137"
	r := New(Config{Masker: stubMasker{secret: secret, name: "API_KEY"}, Redactor: NewRedactor(RedactRules{}, nil)})
	defer r.Close()
	addEntry(r, func(e *Entry) { e.URL = "https://app.test/api?key=" + secret })
	for _, tc := range []struct {
		pattern string
		want    int
	}{
		{"/key=Sk/", 0}, {"*key=Sk-*", 0}, {"Late-Known", 0}, {"/key=S/", 0},
		{"key=[secret:API_KEY]", 1}, {"/key=\\[secret/", 1}, {"*/api*", 1},
	} {
		m, err := CompileURL(tc.pattern)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(r.Entries(&Filter{URL: m})); n != tc.want {
			t.Errorf("export with url %q: %d entries, want %d", tc.pattern, n, tc.want)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		res, err := r.Wait(ctx, &Filter{URL: m})
		cancel()
		if got := len(res.Entries); err == nil && got != tc.want || err != nil && tc.want != 0 {
			t.Errorf("wait with url %q: %d entries (err %v), want %d", tc.pattern, got, err, tc.want)
		}
	}
}

// A route rule with a url pattern does not apply to a request whose URL holds a masked value:
// whether it applied is seen (its hits, the request blocked or not), so the pattern would test
// what the hidden value holds. A rule without a pattern applies as before.
func TestRouteURLPatternSkipsSecretURL(t *testing.T) {
	const secret = "Sk-Late-Known-Value-9137"
	g := newRig(t, Config{Masker: stubMasker{secret: secret, name: "API_KEY"}})
	router := NewRouter(RouterConfig{Recorder: g.rec, Bus: g.bus, Session: "s_test"})
	t.Cleanup(router.Close)
	if err := router.Attach(g.ctx, g.page, "t1"); err != nil {
		t.Fatal(err)
	}
	rg := &routerRig{rig: g, router: router}
	if _, err := router.AddRule(g.ctx, RuleSpec{URL: "*key=Sk-*", Do: DoBlock}); err != nil {
		t.Fatal(err)
	}
	rg.paused("P1", "https://app.test/api?key="+secret, "GET", "Fetch", nil)
	if a := rg.answer("P1"); a.Method != "Fetch.continueRequest" {
		t.Fatalf("a url pattern applied to a URL that holds a secret: %s", a.Method)
	}
	rg.paused("P2", "https://app.test/api?key=Sk-public", "GET", "Fetch", nil)
	if a := rg.answer("P2"); a.Method != "Fetch.failRequest" {
		t.Fatalf("the rule did not apply to an ordinary URL: %s", a.Method)
	}
	if _, err := router.AddRule(g.ctx, RuleSpec{Do: DoBlock, Types: []string{"fetch"}}); err != nil {
		t.Fatal(err)
	}
	rg.paused("P3", "https://app.test/api?key="+secret, "GET", "Fetch", nil)
	if a := rg.answer("P3"); a.Method != "Fetch.failRequest" {
		t.Fatalf("a rule without a url pattern did not apply: %s", a.Method)
	}
}
