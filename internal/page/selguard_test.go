package page

import "testing"

// While the evaluate guard is up, only selectors that name elements reach the page: no
// attribute value test on any attribute, no value-dependent pseudo-class, no XPath, and
// nothing the check does not recognise.
func TestGuardedQuery(t *testing.T) {
	safe := []string{
		"#pw", "input", "*", "input#pw.big", "form > input + button ~ a", "div p", "a, b , c",
		"[data-testid]", "input[ name ]", "button:first-child", "li:nth-child(2n+1)", "li:nth-of-type( odd )",
		"input:not(.x)", "div:has(> img)", "form:is(.a, #b) input:focus", "a:where(:hover, :visited)",
		`#a\:b`, `.\31 23`, "input:checked", "INPUT:DISABLED", "émoji-tag",
		`input[type="password"]`, "button[type=submit]", "input[name=email]", `[data-testid='go']`, `[ID = "x"]`,
		`form:has(input[name="pw"]) button`,
	}
	unsafe := []string{
		`#pw[value^="R"]`, `[value="x"]`, `[value=x]`, `[value~=x]`, `[lang|=en]`, `[a$="x"]`, `[a*="x"]`,
		`[a="x" i]`, `[type="x" i]`, `[name^="a"]`, `[type*=pass]`, `[data-testid|=a]`, `[aria-label="x"]`,
		`[placeholder="x"]`, `[class="x"]`, `[data-value="x"]`, `[name="unterminated]`, `div:has([value^="a"])`, `p:not([data-x="y"])`,
		`input:is(:not([value*="a"]))`, `:placeholder-shown`, `input:valid`, `input:invalid`,
		`input:in-range`, `input:out-of-range`, `input:autofill`, `p:lang(en)`, `p:dir(ltr)`,
		`li:nth-child(2n of [value^=a])`, `p::before`, `svg|rect`, `[*|href]`, `p /* x */`,
		`a:unknown-state`, `a:matches-text(x)`, "", "  ", "div,", "div >", `p:is(`,
	}
	for _, sel := range safe {
		if why := guardedQuery(spec{kind: kindCSS, sel: sel}); why != "" {
			t.Errorf("%q refused: %s", sel, why)
		}
	}
	for _, sel := range unsafe {
		if why := guardedQuery(spec{kind: kindCSS, sel: sel}); why == "" {
			t.Errorf("%q taken under the guard", sel)
		}
	}
	for _, x := range []string{"//input", "/html/body", "(//a)[1]"} {
		if guardedQuery(spec{kind: kindXPath, sel: x}) == "" {
			t.Errorf("XPath %q taken under the guard", x)
		}
	}
	for _, k := range []targetKind{kindRef, kindText, kindRole} {
		if why := guardedQuery(spec{kind: k}); why != "" {
			t.Errorf("kind %d refused: %s", k, why)
		}
	}
}
