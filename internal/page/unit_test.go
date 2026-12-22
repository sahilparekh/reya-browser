package page

import (
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func TestParseTarget(t *testing.T) {
	cases := []struct {
		in   string
		kind targetKind
		sel  string
		role string
		name string
		ref  int
	}{
		{in: "@e12", kind: kindRef, ref: 12},
		{in: "e7", kind: kindRef, ref: 7},
		{in: "#save", kind: kindCSS, sel: "#save"},
		{in: "css=button.primary", kind: kindCSS, sel: "button.primary"},
		{in: "CSS= .x ", kind: kindCSS, sel: ".x"},
		{in: "xpath=//a", kind: kindXPath, sel: "//a"},
		{in: "//button[1]", kind: kindXPath, sel: "//button[1]"},
		{in: "(//button)[2]", kind: kindXPath, sel: "(//button)[2]"},
		{in: "text=Sign in", kind: kindText, name: "Sign in"},
		{in: `text="Sign in"`, kind: kindText, name: "Sign in"},
		{in: "role=button", kind: kindRole, role: "button"},
		{in: `role=button[name="Save draft"]`, kind: kindRole, role: "button", name: "Save draft"},
		{in: `role=link[name='Home']`, kind: kindRole, role: "link", name: "Home"},
	}
	for _, c := range cases {
		sp, err := parseTarget(c.in, -1)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if sp.kind != c.kind || sp.sel != c.sel || sp.role != c.role || sp.name != c.name || sp.ref != c.ref {
			t.Errorf("%q = %+v", c.in, sp)
		}
	}
	for _, bad := range []string{"", "  ", "css=", "text=", "role=[x"} {
		if _, err := parseTarget(bad, -1); action.CodeOf(err) != action.CodeInvalidArgs {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := (Locator{Target: "#a", Nth: intp(-1)}).spec(); action.CodeOf(err) != action.CodeInvalidArgs {
		t.Errorf("negative nth: %v", err)
	}
}

func TestTextMatcher(t *testing.T) {
	cases := []struct {
		pat, s string
		want   bool
	}{
		{"checkout", "https://shop.test/checkout?x=1", true},
		{"*/checkout", "https://shop.test/checkout", true},
		{"*/checkout", "https://shop.test/checkout/2", false},
		{"https://*.test/*", "https://a.test/b", true},
		{"/^Order #\\d+$/", "Order #42", true},
		{"/^order/i", "Order #42", true},
		{"/^order/", "Order #42", false},
		{"a.b", "axb", false},
	}
	for _, c := range cases {
		m, err := textMatcher("url", c.pat)
		if err != nil {
			t.Fatalf("%q: %v", c.pat, err)
		}
		if got := m(c.s); got != c.want {
			t.Errorf("%q on %q = %v", c.pat, c.s, got)
		}
	}
	if _, err := textMatcher("url", "/(/"); action.CodeOf(err) != action.CodeInvalidArgs {
		t.Errorf("bad regexp: %v", err)
	}
}

func TestNormalizeURL(t *testing.T) {
	ok := map[string]string{
		"example.com":          "https://example.com",
		"http://a.test/x":      "http://a.test/x",
		" https://a.test ":     "https://a.test",
		"about:blank":          "about:blank",
		"data:text/html,hello": "data:text/html,hello",
	}
	for in, want := range ok {
		got, err := normalizeURL(in)
		if err != nil || got != want {
			t.Errorf("%q = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "javascript:alert(1)", "chrome://settings", "ftp://x.test/", "file:///etc/passwd",
		"about:settings", "view-source:https://a.test", "blob:https://a.test/x", "https://"} {
		if _, err := normalizeURL(bad); action.CodeOf(err) != action.CodeInvalidArgs {
			t.Errorf("%q: %v", bad, err)
		}
	}
	// file: only with the page option.
	if got, err := normalizeURLOpt("file:///tmp/a.html", true); err != nil || got != "file:///tmp/a.html" {
		t.Errorf("file URL with the option: %q, %v", got, err)
	}
	if _, err := normalizeURLOpt("javascript:alert(1)", true); err == nil {
		t.Error("the file option let a javascript: URL through")
	}
	if pageKey("https://A.test/x/?q=1#f") != pageKey("https://a.test/x") {
		t.Error("pageKey ignores case of host, query, fragment and trailing slash")
	}
}

func TestSimilarity(t *testing.T) {
	if similarity("save", "save") != 1 {
		t.Error("identical")
	}
	if similarity("sign in", "sign up") <= similarity("sign in", "checkout") {
		t.Error("closer names score higher")
	}
	if similarity("", "x") != 0 && similarity("", "x") > 0.5 {
		t.Error("empty")
	}
}

func TestEvalForms(t *testing.T) {
	for in, want := range map[string]bool{
		"return document.title":               true,
		"var a=1;return a":                    true,
		"document.title":                      false,
		"el => el.value":                      false,
		"function(){return this.id}":          false,
		"x;\nreturn y":                        true,
		"returnValue":                         false,
		"var a = 1; return a":                 true,
		"function(){\n  return 1\n}":          false,
		"(n) => { return n }":                 false,
		"async function(){ var x; return x }": false,
		// A return inside a function of the script is that function's.
		"(() => 5)()":                                    false,
		"(() => {\n  return 5;\n})()":                    false,
		"(async () => {\n  return 5;\n})()":              false,
		"(function () {\n  return 5;\n})()":              false,
		"(function f(a, b) { var x;\n return a })(1, 2)": false,
		"!function(){;return 1}()":                       false,
		"[1,2].map(x => { if (x) { return x } })":        false,
		"({ m() { return 1 }, get n() { return 2 } })":   false,
		"(class { static m(a) { return a } }).m(3)":      false,
		// These have one of their own, whatever functions stand before it.
		"return 5;": true,
		"const f = () => { return 1 }; return f()":        true,
		"function f(){ return 1 }\nreturn f()":            true,
		"if (el) { return 1 } else { return 2 }":          true,
		"for (const a of [1]) { return a }":               true,
		"try { return 1 } catch (e) { return 2 }":         true,
		"var s = `a${(() => { return 1 })()}b`; return s": true,
		"var r = /[/}]{2}\\//; return r.source":           true,
		// The word where it is no statement.
		"'; return 1'":          false,
		"`; return ${1} `":      false,
		"x // ; return 1":       false,
		"x /*\n return 1 */":    false,
		"({return: 1}).return":  false,
		"a / 2; b / 3":          false,
		"/;return 1/.test('a')": false,
	} {
		if got := topLevelReturn(in); got != want {
			t.Errorf("%q = %v", in, got)
		}
	}
}

func TestFieldHelpers(t *testing.T) {
	if alnum("(555) 123-4567") != "5551234567" || foldSpace(" a \n b ") != "a b" {
		t.Error("normalizers")
	}
	for in, want := range map[string]bool{"true": true, "On": true, "0": false, "unchecked": false} {
		got, ok := parseBool(in)
		if !ok || got != want {
			t.Errorf("parseBool(%q) = %v %v", in, got, ok)
		}
	}
	if _, ok := parseBool("maybe"); ok {
		t.Error("maybe is not a bool")
	}
}
