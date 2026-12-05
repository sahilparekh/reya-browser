package page

import (
	"strings"
	"testing"
)

// Decide: a strategy votes only when it finds exactly one element; the winner needs enough
// agreement and a clear lead.
func TestFindDecide(t *testing.T) {
	one := func(s string, w int, c string) Vote {
		return Vote{Strategy: s, Weight: w, Matches: 1, Cands: []string{c}}
	}
	none := func(s string, w int) Vote { return Vote{Strategy: s, Weight: w} }
	many := func(s string, w int, cs ...string) Vote {
		return Vote{Strategy: s, Weight: w, Matches: len(cs), Cands: cs}
	}
	for _, tc := range []struct {
		name    string
		votes   []Vote
		primary string
		verdict string
		winner  string
		by      string
	}{
		{"all agree", []Vote{one(ByTestID, 3, "a"), one(ByRole, 3, "a"), one(ByCSS, 2, "a")}, ByTestID, VerdictExact, "a", "testid role css"},
		{"test id gone", []Vote{none(ByTestID, 3), one(ByRole, 3, "a"), one(ByLabel, 2, "a")}, ByTestID, VerdictFallback, "a", "role label"},
		{"only a weak one left", []Vote{none(ByTestID, 3), none(ByRole, 3), one(ByXPath, 1, "a")}, ByTestID, VerdictNotFound, "", ""},
		{"only one strategy known", []Vote{one(ByXPath, 1, "a")}, ByXPath, VerdictExact, "a", "xpath"},
		{"split", []Vote{one(ByTestID, 3, "a"), one(ByRole, 3, "b")}, ByTestID, VerdictAmbiguous, "", ""},
		{"clear lead", []Vote{one(ByTestID, 3, "a"), one(ByRole, 3, "a"), one(ByText, 2, "b")}, ByTestID, VerdictExact, "a", "testid role"},
		{"two of each", []Vote{many(ByRole, 3, "a", "b"), many(ByText, 2, "a", "b")}, ByRole, VerdictAmbiguous, "", ""},
		{"nothing", []Vote{none(ByRole, 3), none(ByText, 1)}, ByRole, VerdictNotFound, "", ""},
		{"did not run", []Vote{{Strategy: ByTestID, Weight: 3, Matches: -1}, one(ByRole, 3, "a")}, ByTestID, VerdictFallback, "a", "role"},
	} {
		d := Decide(tc.votes, tc.primary)
		if d.Verdict != tc.verdict || d.Winner != tc.winner || strings.Join(d.By, " ") != tc.by {
			t.Errorf("%s: got %s %q by %v, want %s %q by %s", tc.name, d.Verdict, d.Winner, d.By, tc.verdict, tc.winner, tc.by)
		}
	}
}

// Strategies built from one recorded fact count once: a test id and the CSS path and XPath made
// from it do not outvote an independent strategy.
func TestFindFamilies(t *testing.T) {
	q := FindQuery{TestAttr: "data-testid", CSS: `button[data-testid="save"]`, XPath: `//*[@data-testid="save"]`,
		Selector: "text=Save", Text: "Save"}
	for s, want := range map[string]string{ByTestID: "attr:data-testid", ByCSS: "attr:data-testid", ByXPath: "attr:data-testid",
		BySelector: "text", ByText: "text"} {
		if got := q.family(s); got != want {
			t.Errorf("family(%s) = %s, want %s", s, got, want)
		}
	}
	for css, want := range map[string]string{"#go": "attr:id", "form#x > input:nth-of-type(2)": "path", `input[name="q"]`: "attr:name",
		`main > div[aria-label="Close"]`: "attr:aria-label", `input[type="email"]`: "path", "button": "path"} {
		if got := cssFamily(css); got != want {
			t.Errorf("cssFamily(%q) = %s, want %s", css, got, want)
		}
	}
	for x, want := range map[string]string{`//*[@id="go"]`: "attr:id", `//*[@id="main"]/form[1]/input[2]`: "path",
		`//button[normalize-space()="Save"]`: "text", `//input[@name="q"]`: "attr:name", `/html[1]/body[1]`: "path"} {
		if got := xpathFamily(x); got != want {
			t.Errorf("xpathFamily(%q) = %s, want %s", x, got, want)
		}
	}
	fam := func(v Vote, f string) Vote { v.Family = f; return v }
	one := func(s string, w int, c string) Vote {
		return Vote{Strategy: s, Weight: w, Matches: 1, Cands: []string{c}}
	}
	d := Decide([]Vote{fam(one(ByTestID, 3, "a"), "attr:data-testid"), fam(one(ByCSS, 2, "a"), "attr:data-testid"),
		fam(one(ByXPath, 1, "a"), "attr:data-testid"), fam(one(ByRole, 3, "b"), "role")}, ByTestID)
	if d.Verdict != VerdictAmbiguous || d.Winner != "" {
		t.Errorf("one family against another: %+v", d)
	}
	if !sameName("Sign  in", "sign in") || sameName("Delete account", "Save") || !sameName("Invoices of ops@app.test", "Invoices of…") {
		t.Error("sameName")
	}
}
