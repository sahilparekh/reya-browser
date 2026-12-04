package agent

import (
	"strings"
	"testing"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/runtime"
	"github.com/reya-ai/reya-browser/internal/tabs"
)

func TestBindEl(t *testing.T) {
	for _, fn := range []string{"el => el.value", "(el) => el.id", "async (a, b) => 1", "function(el){ return el }", "() => 1"} {
		if bindEl(fn) != fn {
			t.Errorf("%q: a function expression must be passed through", fn)
		}
	}
	if got := bindEl("el.value"); !strings.Contains(got, "function(el){return (el.value") || !strings.Contains(got, ".call(this,this)") {
		t.Errorf("expression: %q", got)
	}
	if got := bindEl("const v = el.value;\nreturn v"); !strings.Contains(got, "function(el){const v") || strings.Contains(got, "return (const") {
		t.Errorf("statements: %q", got)
	}
}

func TestPatternsAndMatchers(t *testing.T) {
	if pagePattern("a.b", "equals") != `/^a\.b$/` || pagePattern("*/x", "glob") != "*/x" ||
		pagePattern("/ab+/i", "regex") != "/ab+/i" || pagePattern("ab+", "regex") != "/ab+/" || pagePattern("a?b", "") != `/a\?b/` {
		t.Error("pagePattern")
	}
	cases := []struct {
		v, match, s string
		want        bool
	}{
		{"done", "", "all done", true},
		{"done", "equals", "all done", false},
		{"https://*.test/x", "glob", "https://app.test/x", true},
		{"https://*.test/x", "glob", "https://app.test/y", false},
		{"/^Wel+come$/", "regex", "Wellcome", true},
		{"/welcome/i", "regex", "WELCOME back", true},
		{"done", "not_contains", "all done", true}, // the caller inverts not_*
	}
	for _, c := range cases {
		m, err := matcher(c.v, c.match)
		if err != nil {
			t.Fatalf("%v: %v", c, err)
		}
		if m(c.s) != c.want {
			t.Errorf("%q %s %q = %v", c.v, c.match, c.s, !c.want)
		}
	}
	if _, err := matcher("(", "regex"); action.CodeOf(err) != "INVALID_PARAMS" {
		t.Errorf("bad regex: %v", err)
	}
}

func TestCutText(t *testing.T) {
	if got := cutText("line one\nline two\nline three", 20); got != "line one\nline two" {
		t.Errorf("cut = %q", got)
	}
	if got := cutText("ééééé", 3); got != "ééé" {
		t.Errorf("rune cut = %q", got)
	}
	if got := cutText("short", 10); got != "short" {
		t.Errorf("no cut = %q", got)
	}
}

func TestRenderTabs(t *testing.T) {
	opener := "t1"
	out := renderTabs(tabs.TabsResult{Active: "t2", Follow: "auto", Tabs: []tabs.TabInfo{
		{ID: "t1", Kind: "page", Title: "Home", URL: "https://a.test/"},
		{ID: "t2", Kind: "popup", Opener: &opener, Title: "Sign in", URL: "https://idp.test/", Active: true, Dialog: "confirm"},
	}})
	want := "active t2 · follow auto\n  t1 page · Home · https://a.test/\n* t2 popup (from t1) · Sign in · https://idp.test/ · dialog confirm waiting"
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
}

func TestSecretErrors(t *testing.T) {
	r := nameField(&action.Result{Error: action.New("SECRET_DOMAIN_DENIED", "APP_PASS may not be used on evil.test", "")}, "@e7")
	if r.Error.Message != "field @e7: APP_PASS may not be used on evil.test" {
		t.Errorf("message = %q", r.Error.Message)
	}
	other := &action.Result{Error: action.New("ELEMENT_NOT_FOUND", "no element", "")}
	if nameField(other, "@e7").Error.Message != "no element" {
		t.Error("only secret errors are renamed")
	}
	for code, want := range map[action.Code]bool{
		"SECRET_FRAME_DENIED": true, "VAULT_LOCKED": true, runtime.CodeSecretsOff: true, "ELEMENT_NOT_FOUND": false, "WAIT_TIMEOUT": false,
	} {
		if secretRefusal(action.New(code, "x", "")) != want {
			t.Errorf("secretRefusal(%s) != %v", code, want)
		}
	}
}

func TestSmallHelpers(t *testing.T) {
	if v, err := parseViewport(" 1280X800 "); err != nil || v.Width != 1280 || v.Height != 800 {
		t.Errorf("viewport: %+v %v", v, err)
	}
	for _, bad := range []string{"1280", "100x100", "axb", "9000x800"} {
		if _, err := parseViewport(bad); action.CodeOf(err) != "INVALID_PARAMS" {
			t.Errorf("%q accepted", bad)
		}
	}
	if m, n := observeMode("", "diff"); m != "diff" || n != nil {
		t.Error("default observe")
	}
	if m, _ := observeMode("snapshot", "diff"); m != "full" {
		t.Error("snapshot observe")
	}
	if m, n := observeMode("screenshot", "diff"); m != "diff" || n == nil {
		t.Error("screenshot observe must fall back with a notice")
	}
	if !isRef(" @e3") || isRef("button") || applyCuts(clip("héllo", 2)) != "hé…" || applyCuts(clip("ab", 5)) != "ab" ||
		applyCuts("x"+clip("abcdef", 3)+"y"+clip("\uE000zz", 9)) != "xabc…yzz" {
		t.Error("isRef/clip")
	}
	if !looksLikePaths([]string{"/tmp/a", "~/b"}) || looksLikePaths([]string{"red"}) || looksLikePaths(nil) {
		t.Error("looksLikePaths")
	}
	if modeName(true) == modeName(false) {
		t.Error("modeName")
	}
}
