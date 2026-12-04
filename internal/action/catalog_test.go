package action

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCatalogHasHints(t *testing.T) {
	desc := Describe("@e4", "button", "Save")
	all := []*Error{
		InvalidArgs("click", "button", "must be left", "left"),
		ElementNotFound("#x", nil), ElementNotFound("#x", []string{`@e1 button "Save"`}),
		AmbiguousTarget("button", 3, []string{"@e1", "@e2"}),
		StaleRemoved("@e4"), StaleNavigated("@e4", "https://a.test/"), StaleUnknown("@e99"),
		NotVisible(desc, "zero size"), NotStable(desc, 500), NotEnabled(desc, nil), NotEnabled(desc, []string{"Email"}),
		Covered(desc, "@e4", `@e9 button "Accept"`, "@e9", `region "Cookies"`), Covered(desc, "", "another element", "", ""),
		NotEditable(desc, "<body>"), ClearFailed(desc, 3), TypeVerifyFailed(desc, "12", 0), TypeVerifyFailed(desc, "12", 2),
		NotASelect(desc, "@e4", "combobox"), OptionNotFound("x", desc, []string{"a", "b"}), OptionNotFound("x", desc, nil),
		NotCheckable(desc), CheckFailed(desc, "unchecked", ""), CheckFailed(desc, "unchecked", "@e5"),
		KeyUnknown("Entr", []string{"Enter"}), KeyUnknown("Entr", nil), SelectAllRefused("the page body"),
		NavigationFailed("https://a.test/", "net::ERR_NAME_NOT_RESOLVED"), NavigationFailed("https://a.test/", "net::ERR_CONNECTION_REFUSED"),
		NavigationTimeout("https://a.test/", 30), RedirectLoop("https://a.test/", 3, "https://a.test/login"), NoHistory("back"),
		WaitTimeout(`text "Done"`, 5000, "https://a.test/", "A"), DocumentChanged(), FrameDetached("@e4"), TargetClosed("t1"),
		EvalError("ReferenceError: x is not defined", true), EvalError("boom", false), EvalTimeout(300), MainWorldDisabled(),
		BatchAborted(2, "click", StaleRemoved("@e4")), SecretDocumentScripted(""), SecretDocumentScripted("t2"),
		SecretSiteCleaned([]string{"app.test"}, map[string]string{"t1": "t3"}, []string{"t2"}), SecretSiteCleanFailed([]string{"app.test"}, "a tab did not reload"), SecretSiteCleanFailed(nil, "x"),
	}
	known := map[Code]bool{}
	for _, c := range PageCodes {
		if known[c] {
			t.Errorf("duplicate code %s", c)
		}
		known[c] = true
	}
	for i, e := range all {
		if e.Code == "" || e.Message == "" || e.Hint == "" {
			t.Errorf("%d: incomplete error %+v", i, e)
		}
		if !known[e.Code] {
			t.Errorf("%d: code %s not in PageCodes", i, e.Code)
		}
		if strings.HasSuffix(e.Hint, "..") {
			t.Errorf("%d: hint %q", i, e.Hint)
		}
	}
}

func TestResultHelpers(t *testing.T) {
	r := Fail("click", StaleRemoved("@e4"))
	if r.OK || r.Error.Code != CodeStaleRef || r.Tool != "click" {
		t.Fatalf("%+v", r)
	}
	if e := AsError(fmt.Errorf("wrapped: %w", NotCheckable("x"))); e.Code != CodeNotCheckable {
		t.Errorf("AsError lost the code: %+v", e)
	}
	if e := AsError(errors.New("plain")); e.Code != CodePageError || e.Hint == "" {
		t.Errorf("AsError of a plain error: %+v", e)
	}
	r.AddNotice("ref_rebound", "x", nil)
	r.Set("k", 1)
	if len(r.Notices) != 1 || r.Data["k"] != 1 {
		t.Errorf("%+v", r)
	}
	if d := Describe("@e1", "button", strings.Repeat("x", 100)); len(d) > 80 {
		t.Errorf("Describe does not clip: %q", d)
	}
}

func TestProxyCodesHaveHints(t *testing.T) {
	known := map[Code]bool{}
	for _, c := range append(slicesClone(PageCodes), ProxyCodes...) {
		if known[c] {
			t.Errorf("duplicate code %s", c)
		}
		known[c] = true
	}
	for i, e := range []*Error{
		ProxyInvalid("credentials are written out"), ProxyAuthFailed("http://***@proxy.test:8080"),
		ProxyUnreachable("http://proxy.test:8080", "connection refused"), ProxyCheckFailed("http://proxy.test:8080", "status 403"),
	} {
		if e.Code == "" || e.Message == "" || e.Hint == "" || !known[e.Code] {
			t.Errorf("%d: incomplete or unlisted error %+v", i, e)
		}
	}
}

func slicesClone(c []Code) []Code { return append([]Code(nil), c...) }
