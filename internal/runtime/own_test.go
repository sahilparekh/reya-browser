package runtime

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/tabs"
)

// ownService is a service with three stored secrets: one allowed on one site, one on two, and
// one allowed everywhere.
func ownService(t *testing.T) *Service {
	t.Helper()
	v := scratchVault(t)
	putVault(t, v, "ONE", "One-Site-Value-7Kq2", []string{"app.test"}, nil)
	putVault(t, v, "TWO", "Two-Site-Value-9Zr4", []string{"app.test", "idp.test"}, nil)
	putVault(t, v, "ANY", "Any-Site-Value-3Xw8", []string{"*"}, nil)
	s := strikeService(t, t.TempDir(), 0)
	s.secrets = &vaultSource{v: v}
	s.masker = outMasker{inner: s.secrets, codes: s.codes}
	return s
}

// A stored value is labelled only on the secret's own sites: the origins its scope names. A
// secret allowed everywhere names none, so its own sites are the ones it was typed on. A place
// that is not known, or no place at all, is nobody's own, and one place that is not a secret's
// own makes the whole text not its own.
func TestOwnPlaces(t *testing.T) {
	rt := &Session{svc: ownService(t)}
	for _, c := range []struct {
		names  []string
		places []string
		want   bool
	}{
		{[]string{"ONE"}, []string{"https://app.test/settings?x=1"}, true},
		{[]string{"ONE"}, []string{"https://app.test"}, true},
		{[]string{"ONE"}, []string{"blob:https://app.test/0b9a"}, true},
		{[]string{"ONE"}, []string{"wss://app.test/socket"}, true},
		{[]string{"ONE"}, []string{"https://evil.test/"}, false},
		{[]string{"ONE"}, []string{"https://app.test.evil.test/"}, false},
		{[]string{"ONE"}, []string{"https://idp.test/"}, false},
		{[]string{"ONE"}, []string{"https://app.test/", "https://evil.test/frame"}, false},
		{[]string{"ONE"}, []string{"about:blank"}, false},
		{[]string{"ONE"}, []string{"data:text/html,x"}, false},
		{[]string{"ONE"}, []string{unknownPlace}, false},
		{[]string{"ONE"}, []string{"null"}, false},
		{[]string{"ONE"}, []string{""}, false},
		{[]string{"ONE"}, nil, false},
		{nil, []string{"https://app.test/"}, false},
		{[]string{"NOPE"}, []string{"https://app.test/"}, false},
		{[]string{"TWO"}, []string{"https://idp.test/welcome"}, true},
		{[]string{"TWO"}, []string{"https://app.test/", "https://idp.test/"}, true},
		{[]string{"ONE", "TWO"}, []string{"https://app.test/"}, true},
		{[]string{"ONE", "TWO"}, []string{"https://idp.test/"}, false},
		{[]string{"ANY"}, []string{"https://app.test/"}, false},
		{[]string{"ANY"}, []string{"https://evil.test/"}, false},
	} {
		if got := rt.ownPlaces(c.names, c.places); got != c.want {
			t.Errorf("ownPlaces(%v, %q) = %v, want %v", c.names, c.places, got, c.want)
		}
	}
	// Typed on a site, the secret allowed everywhere has that site for its own, and no other.
	rt.noteTypedOn("ANY", []string{"https://login.app.test", "https://top.test"})
	for place, want := range map[string]bool{
		"https://app.test/":       true,
		"https://login.app.test/": true,
		"https://top.test/":       false, // the page around the frame the field is in
		"https://evil.test/":      false,
		unknownPlace:              false,
	} {
		if got := rt.ownPlaces([]string{"ANY"}, []string{place}); got != want {
			t.Errorf("after typing: ownPlaces(ANY, %q) = %v, want %v", place, got, want)
		}
	}
	// What was typed where makes no site the own of a secret whose scope names its sites.
	rt.noteTypedOn("ONE", []string{"https://idp.test"})
	if rt.ownPlaces([]string{"ONE"}, []string{"https://idp.test/"}) {
		t.Error("a site outside a secret's scope became its own")
	}
}

// The places of a captured event: the agent's own doing says nothing, a place that is not told
// is not known, and an event that is the agent's own doing alone is not judged.
func TestCapturePlaces(t *testing.T) {
	for _, c := range []struct {
		from   []string
		want   []string
		judged bool
	}{
		{[]string{"https://app.test/a"}, []string{"https://app.test/a"}, true},
		{[]string{"https://app.test/a", "https://app.test/a", "https://evil.test/r"}, []string{"https://app.test/a", "https://evil.test/r"}, true},
		{[]string{""}, []string{unknownPlace}, true},
		{nil, []string{unknownPlace}, true},
		{[]string{"https://app.test/a", ""}, []string{"https://app.test/a", unknownPlace}, true},
		{[]string{agentPlace, "https://evil.test/r"}, []string{"https://evil.test/r"}, true},
		{[]string{agentPlace}, nil, false},
		{[]string{agentPlace, ""}, []string{unknownPlace}, true},
	} {
		got, judged := capturePlaces(c.from)
		if !slices.Equal(got, c.want) || judged != c.judged {
			t.Errorf("capturePlaces(%q) = %q, %v; want %q, %v", c.from, got, judged, c.want, c.judged)
		}
	}
}

// A request's cookies are the destination's own, and everything else it carries is the
// sender's: the secrets found are told apart.
func TestRequestHoldsTellsCookiesApart(t *testing.T) {
	rt := &Session{svc: ownService(t)}
	held, names, cookies := rt.requestHolds(network.RequestSeen{
		URL: "https://app.test/api?k=One-Site-Value-7Kq2",
		Headers: []network.Header{
			{Name: "Cookie", Value: "sid=1; key=Two-Site-Value-9Zr4"},
			{Name: "X-Plain", Value: "nothing stored"},
		},
	})
	if !held || !slices.Equal(names, []string{"ONE"}) || !slices.Equal(cookies, []string{"TWO"}) {
		t.Errorf("held=%v names=%v cookies=%v, want ONE in what the sender wrote and TWO in the cookies", held, names, cookies)
	}
	held, names, cookies = rt.requestHolds(network.RequestSeen{
		URL:     "https://app.test/api",
		Headers: []network.Header{{Name: "cookie", Value: "a=1"}, {Name: "Authorization", Value: "Bearer Two-Site-Value-9Zr4"}},
		Body:    []byte("x=One-Site-Value-7Kq2"),
	})
	if !held || !slices.Equal(names, []string{"TWO", "ONE"}) || len(cookies) != 0 {
		t.Errorf("held=%v names=%v cookies=%v, want both in what the sender wrote", held, names, cookies)
	}
}

// What a tab sends is judged by the places the capture tells with it. From the secret's own
// site it is stored; from another site it is dropped with one strike, in a tab under the secret
// rules as in any other; cookies are judged by where they go.
func TestRequestsAreJudgedByWhereTheyComeFrom(t *testing.T) {
	s := ownService(t)
	count := func() int {
		t.Helper()
		n, err := s.strikes.Count("ONE")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	settle := func(want int, when string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for count() != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d strikes, want %d", when, count(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		if n := count(); n != want {
			t.Fatalf("%s: %d strikes, want %d", when, n, want)
		}
	}
	raw := []byte(`{"request":{"url":"https://x.test/k?q=One-Site-Value-7Kq2"}}`)
	n := 0
	held := func() *Session {
		n++
		rt := &Session{svc: s, id: "s_own" + strconv.Itoa(n)}
		s.held.Store(heldKey(rt.id, "t1"), struct{}{})
		return rt
	}

	// From the own site, in a tab under the rules: stored, no strike.
	rt := held()
	rt.noteTyped(map[string]bool{"app.test": true})
	if rt.logGuard("t1", at("https://app.test/login"), raw) {
		t.Error("an event from the secret's own site was dropped")
	}
	rt.observeRequest(network.RequestSeen{Tab: "t1", From: []string{"https://app.test/login"}, URL: "https://third.test/collect?v=One-Site-Value-7Kq2"})
	settle(0, "requests from the own site")
	if !slices.Contains(rt.SecretSites(), "third.test") {
		t.Errorf("the site the value was sent to is not one a secret reached: %v", rt.SecretSites())
	}

	// From another site, in a tab under the rules: dropped, one strike for the burst.
	rt = held()
	for i := 0; i < 3; i++ {
		if !rt.logGuard("t1", at("https://evil.test/list"), raw) {
			t.Error("an event from another site that holds the value was stored")
		}
	}
	settle(1, "events from another site")
	if !rt.hideLog("t1") {
		t.Error("the tab's entries are still listed after the strike")
	}

	// A request the own site's page was redirected into by another site.
	rt = held()
	if !rt.logGuard("t1", at("https://app.test/login", "https://evil.test/r"), raw) {
		t.Error("a redirected request whose address another site wrote was stored")
	}
	settle(2, "a request another site redirected")

	// A place that is not known.
	rt = held()
	if !rt.logGuard("t1", at(""), raw) {
		t.Error("an event from a place that is not known was stored")
	}
	settle(3, "an event from no known place")

	// The request hook judges the same way: what the sender wrote by the sender, the cookies by
	// the address they go to.
	rt = held()
	rt.observeRequest(network.RequestSeen{Tab: "t1", From: []string{"https://evil.test/p"}, URL: "https://app.test/api",
		Headers: []network.Header{{Name: "Cookie", Value: "k=One-Site-Value-7Kq2"}}})
	settle(3, "the own site's cookie on a request another site's page made")
	rt.observeRequest(network.RequestSeen{Tab: "t1", From: []string{"https://app.test/p"}, URL: "https://evil.test/img",
		Headers: []network.Header{{Name: "Cookie", Value: "g=One-Site-Value-7Kq2"}}})
	settle(4, "another site's cookie holding the value")
	rt = held()
	rt.observeRequest(network.RequestSeen{Tab: "t1", From: []string{"https://evil.test/p"}, URL: "https://app.test/search?q=One-Site-Value-7Kq2"})
	settle(5, "a request another site's page sent to the own site")

	// The navigation an agent asked for in an empty tab: what the browser adds for the
	// destination is nobody's guess.
	rt = &Session{svc: s}
	if rt.logGuard("t9", at(agentPlace), raw) {
		t.Error("the agent's own navigation was dropped")
	}
	rt.observeRequest(network.RequestSeen{Tab: "t9", From: []string{agentPlace}, URL: "https://app.test/",
		Headers: []network.Header{{Name: "Authorization", Value: "Bearer One-Site-Value-7Kq2"}}})
	settle(5, "the agent's own navigation")
}

// A kept profile stores, with its secret sites, the names of the secrets typed on each, never a
// value: its next session knows where a secret allowed everywhere may be labelled. An operator's
// clearing of one site leaves what is stored of the others.
func TestTypedNamesOfKeptProfile(t *testing.T) {
	store, err := profile.Open(profile.Options{Root: filepath.Join(t.TempDir(), "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("p1", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	svc := ownService(t)
	b, err := store.Acquire("p1", "session s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	rt := &Session{svc: svc}
	stop, err := svc.loadTyped(rt, b)
	if err != nil {
		t.Fatal(err)
	}
	rt.noteTyped(map[string]bool{"app.test": true, "idp.test": true})
	rt.noteTypedOn("ANY", []string{"https://app.test"})
	rt.noteTypedOn("TWO", []string{"https://idp.test"})
	file := filepath.Join(store.Root(), "p1", secretSitesFile)
	data, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(data), `"ANY"`) || strings.Contains(string(data), "Any-Site-Value") {
		t.Fatalf("stored: %s %v", data, err)
	}
	stop()
	b.Release()

	b, err = store.Acquire("p1", "session s_bbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	next := &Session{svc: svc}
	stop, err = svc.loadTyped(next, b)
	if err != nil {
		t.Fatal(err)
	}
	if !next.ownPlaces([]string{"ANY"}, []string{"https://app.test/settings"}) {
		t.Error("the next session does not know the site the secret was typed on")
	}
	if next.ownPlaces([]string{"ANY"}, []string{"https://idp.test/"}) || next.ownPlaces([]string{"ANY"}, []string{"https://evil.test/"}) {
		t.Error("the next session labels the secret on a site it was not typed on")
	}
	stop()
	b.Release()

	if r, err := ClearSecretSites(store, "p1", "idp.test"); err != nil || !slices.Equal(r.Left, []string{"app.test"}) {
		t.Fatalf("clear = %+v %v", r, err)
	}
	if data, err := os.ReadFile(file); err != nil || !strings.Contains(string(data), `"ANY"`) || strings.Contains(string(data), `"TWO"`) {
		t.Errorf("after clearing one site: %s %v", data, err)
	}
	// A name that is none is not read as nothing.
	if _, err := parseSitesDoc([]byte(`{"version":1,"sites":{"app.test":{"typed":["not a name"]}}}`), "secret-sites"); err == nil {
		t.Error("a typed entry that is not a secret's name was accepted")
	}
}

// ownStrikes waits for the strikes against ONE to come to want and stay there.
func ownStrikes(t *testing.T, s *Service, want int, when string) {
	t.Helper()
	count := func() int {
		n, err := s.strikes.Count("ONE")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for deadline := time.Now().Add(5 * time.Second); count() != want && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if n := count(); n != want {
		t.Fatalf("%s: %d strikes, want %d", when, n, want)
	}
}

// A request the capture's guard dropped was judged there, by the places it was sent from. The
// request hook does not judge it a second time, but the request left all the same: the site
// the value went to is one a secret reached.
func TestDroppedRequestIsJudgedOnceAndCoversWhereItWent(t *testing.T) {
	s := ownService(t)
	rt := &Session{svc: s, id: "s_dropped"}
	s.held.Store(heldKey(rt.id, "t1"), struct{}{})
	rt.noteTyped(map[string]bool{"app.test": true})
	rt.observeRequest(network.RequestSeen{Tab: "t1", From: []string{"https://evil.test/p"}, Dropped: true,
		URL: "https://third.test/collect?v=One-Site-Value-7Kq2"})
	ownStrikes(t, s, 0, "a request the guard dropped and judged")
	if !slices.Contains(rt.SecretSites(), "third.test") {
		t.Errorf("the site a dropped request took the value to is not one a secret reached: %v", rt.SecretSites())
	}
	// The same request, not dropped, is judged here.
	rt.observeRequest(network.RequestSeen{Tab: "t1", From: []string{"https://evil.test/p"},
		URL: "https://third.test/collect?v=One-Site-Value-7Kq2"})
	ownStrikes(t, s, 1, "the same request when the guard let it through")
}

// The title a tab is listed with is judged by the address the browser told it with. That is
// not always the address the tab is listed with: the two are told by different parts of the
// browser, and for a moment after a page arrives one is ahead of the other.
func TestListedTitleIsJudgedByTheAddressItWasToldWith(t *testing.T) {
	s := ownService(t)
	n := 0
	held := func() *Session {
		n++
		rt := &Session{svc: s, id: "s_title" + strconv.Itoa(n)}
		s.held.Store(heldKey(rt.id, "t1"), struct{}{})
		rt.noteTyped(map[string]bool{"app.test": true})
		return rt
	}
	own := "https://app.test/result?k=One-Site-Value-7Kq2"

	// The tab went on from the secret's own site to another; the title it has is still the
	// last page's, told with that page's address. Nothing of the next page holds the value.
	rt := held()
	texts, ok := rt.listedSeen(tabs.TabInfo{ID: "t1", URL: "https://evil.test/partner", Title: "app.test/result?k=One-Site-Value-7Kq2", TitleAt: own})
	if !ok || len(texts) != 1 {
		t.Errorf("the last page's title, told with its own address: ok=%v texts=%d", ok, len(texts))
	}
	ownStrikes(t, s, 0, "the own site's title listed beside the next page's address")

	// The other way round: another site's page told its title ahead of its address. The
	// title is that page's words, whatever address the tab is still listed with.
	rt = held()
	if _, ok := rt.listedSeen(tabs.TabInfo{ID: "t1", URL: "https://app.test/home", Title: "is it One-Site-Value-7Kq2", TitleAt: "https://evil.test/list"}); ok {
		t.Error("another site's title was passed off as the own site's")
	}
	ownStrikes(t, s, 1, "another site's title listed beside the own site's address")

	// Told together, they are judged together as ever.
	rt = held()
	if _, ok := rt.listedSeen(tabs.TabInfo{ID: "t1", URL: own, Title: "Result", TitleAt: own}); !ok {
		t.Error("the own site's address was not its own")
	}
	if _, ok := rt.listedSeen(tabs.TabInfo{ID: "t1", URL: own, Title: "One-Site-Value-7Kq2"}); !ok {
		t.Error("a title told with no address was not judged by the tab's")
	}
	ownStrikes(t, s, 1, "the own site's address and title")
	rt = held()
	if _, ok := rt.listedSeen(tabs.TabInfo{ID: "t1", URL: "https://evil.test/list", Title: "One-Site-Value-7Kq2", TitleAt: "https://evil.test/list"}); ok {
		t.Error("another site's title was its own")
	}
	ownStrikes(t, s, 2, "another site's address and title")
}

// The name of a cookie is the text of whoever set the cookie, and a script an agent ran on a
// site can set one under any name: a list of guesses, which the browser then sends with every
// request to the site. What the log shows of a request's cookies is their names, so the
// capture tells it as coming from the address the request goes to and from a place that is
// nobody's own. A stored value found there is dropped and counted once, on the secret's own
// site and in a tab under the secret rules too; the cookies themselves, whose values the log
// does not show, are the destination's own as before; and names that hold no value are kept.
func TestValueInACookieNameIsNobodysOwn(t *testing.T) {
	s := ownService(t)
	count := func() int {
		t.Helper()
		n, err := s.strikes.Count("ONE")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	settle := func(want int, when string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for count() != want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		if n := count(); n != want {
			t.Fatalf("%s: %d strikes, want %d", when, n, want)
		}
	}
	rt := &Session{svc: s, id: "s_cookie1"}
	s.held.Store(heldKey(rt.id, "t1"), struct{}{})
	rt.noteTyped(map[string]bool{"app.test": true})
	own := at("https://app.test")
	names := at("https://app.test", network.CookieSetter)

	// The cookies themselves, a value in one of their values: the destination's own.
	if rt.logGuard("t1", own, []byte(`["sid=1; key=One-Site-Value-7Kq2"]`)) {
		t.Error("the own site's cookies were dropped for a value one of them holds")
	}
	// What is shown of cookies that hold no value: kept.
	if rt.logGuard("t1", names, []byte(`["sid=[redacted]; g1+g2+g3=[redacted]"]`)) {
		t.Error("the names of cookies that hold no value were dropped")
	}
	settle(0, "cookies of the own site without a value in a name")
	if rt.hideLog("t1") {
		t.Error("the tab's entries are hidden although nothing was counted")
	}
	// A value in a name: dropped, one strike for the burst, and the tab's log is hidden.
	for i := 0; i < 3; i++ {
		if !rt.logGuard("t1", names, []byte(`["sid=[redacted]; g1+One-Site-Value-7Kq2+g3=[redacted]"]`)) {
			t.Error("the names of the cookies were stored with a value in one of them")
		}
	}
	settle(1, "a value in the name of a cookie sent to the own site")
	if got := strikeWhereOf(t, s, "ONE"); got != strikeCookie {
		t.Errorf("the strike is of kind %q, want %q", got, strikeCookie)
	}
	if !rt.hideLog("t1") {
		t.Error("the tab's entries are still listed after the strike")
	}
	// Traffic of no tab (a worker) is judged the same way.
	rt = &Session{svc: s, id: "s_cookie2"}
	rt.noteTyped(map[string]bool{"app.test": true})
	if !rt.logGuard(swTab, names, []byte(`["g1+One-Site-Value-7Kq2=[redacted]"]`)) {
		t.Error("a worker's request was stored with a value in a cookie's name")
	}
	settle(2, "a value in the name of a cookie a worker's request carried")
}
