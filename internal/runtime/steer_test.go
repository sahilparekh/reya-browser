package runtime

import (
	"slices"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// A tab counts what the tabs linked to it by an opener show while they are linked, in any of
// their frames, and keeps counting it after they moved on or closed. It does not count what
// it shows itself, nor what a tab showed before the two were linked and no longer shows.
func TestSteerSet(t *testing.T) {
	var s steerSet
	of := func(tab string) []string {
		t.Helper()
		got, known := s.of(tab)
		if !known {
			t.Fatalf("the windows linked to %s are not known", tab)
		}
		return got
	}
	s.show("t1", "page1", "https://old.test")
	s.show("t1", "page1", "https://evil.test")
	s.show("t1", "frame1", "https://ads.test")
	if got := of("t1"); len(got) != 0 {
		t.Fatalf("a tab with no linked window counts %q", got)
	}
	s.link("t2", "t1") // t1 opened t2
	if got, want := of("t2"), []string{"https://ads.test", "https://evil.test"}; !slices.Equal(got, want) {
		t.Errorf("the window counts %q, want %q", got, want)
	}
	if got := of("t1"); len(got) != 0 {
		t.Errorf("the opener counts %q before its window shows anything", got)
	}
	s.show("t2", "page2", "https://app.test")
	if got, want := of("t1"), []string{"https://app.test"}; !slices.Equal(got, want) {
		t.Errorf("the opener counts %q, want %q", got, want)
	}
	// The opener moves on and its frame goes away: what they showed stays counted.
	s.show("t1", "page1", "https://app.test")
	s.gone("t1", "frame1")
	s.gone("t1", "page1")
	if got, want := of("t2"), []string{"https://ads.test", "https://app.test", "https://evil.test"}; !slices.Equal(got, want) {
		t.Errorf("after the opener moved on the window counts %q, want %q", got, want)
	}
	// A third tab linked to one of them counts both, and both count it.
	s.show("t3", "page3", "https://third.test")
	s.link("t3", "t2")
	if got, want := of("t3"), []string{"https://app.test"}; !slices.Equal(got, want) {
		t.Errorf("a tab linked later counts %q, want %q (what the others show now)", got, want)
	}
	if got := of("t1"); !slices.Contains(got, "https://third.test") {
		t.Errorf("the first tab does not count the tab linked to its window: %q", got)
	}
	// A tab linked to a window that is not known, or to more origins than are kept.
	s.unknown("t9")
	if _, known := s.of("t9"); known {
		t.Error("a tab linked to a window that is not known counts as known")
	}
	s.link("ta", "tb")
	for i := range maxSteer + 2 {
		s.show("tb", "p", "https://h"+string(rune('a'+i%26))+string(rune('a'+i/26))+".test")
	}
	if _, known := s.of("ta"); known {
		t.Error("a tab linked to more origins than are kept counts as known")
	}
}

// A place above a text's own (a document that holds its frame, a window linked to its tab) has
// to be one of the secret's own sites or one it may be typed inside; the text's own place has
// to be one of its own sites.
func TestOwnPlacesAbove(t *testing.T) {
	s := ownService(t)
	putVault(t, s.secrets.(*vaultSource).v, "FRAMED", "Framed-Site-Value-5Hd1", []string{"pay.test"}, []string{"shop.test"})
	rt := &Session{svc: s}
	for _, c := range []struct {
		name   string
		places []string
		want   bool
	}{
		{"ONE", []string{"https://app.test/a", abovePlace + "https://app.test/top"}, true},
		{"ONE", []string{"https://app.test/a", abovePlace + "https://evil.test/top"}, false},
		{"ONE", []string{"https://app.test/a", abovePlace + unknownPlace}, false},
		{"FRAMED", []string{"https://pay.test/card", abovePlace + "https://shop.test/checkout"}, true},
		{"FRAMED", []string{"https://pay.test/card", abovePlace + "https://shop.test"}, true},
		{"FRAMED", []string{"https://shop.test/checkout"}, false}, // allowed above the field, not as the text's own place
		{"FRAMED", []string{"https://pay.test/card", abovePlace + "https://other.test/"}, false},
	} {
		if got := rt.ownPlaces([]string{c.name}, c.places); got != c.want {
			t.Errorf("ownPlaces(%s, %q) = %v, want %v", c.name, c.places, got, c.want)
		}
	}
	// The windows linked to a tab go with every text of the tab.
	rt.steer.link("t1", "t2")
	rt.steer.show("t2", "p", "https://evil.test")
	if got, want := rt.withLinked("t1", []string{"https://app.test/a"}), []string{"https://app.test/a", abovePlace + "https://evil.test"}; !slices.Equal(got, want) {
		t.Errorf("withLinked = %q, want %q", got, want)
	}
	if got := rt.withLinked("t3", []string{"https://app.test/a"}); len(got) != 1 {
		t.Errorf("a tab with no linked window: %q", got)
	}
	rt.steer.unknown("t4")
	if got := rt.withLinked("t4", []string{"https://app.test/a"}); rt.ownPlaces([]string{"ONE"}, got) {
		t.Errorf("a tab linked to a window that is not known is the secret's own: %q", got)
	}
}

// A stored value is not typed in a tab that a window of a site outside the secret's scope can
// send anywhere. Sites the secret is allowed on or inside do not stand in the way, and a
// secret allowed everywhere is typed where the linked windows show only the field's own site.
func TestLinkedRefusal(t *testing.T) {
	s := ownService(t)
	putVault(t, s.secrets.(*vaultSource).v, "FRAMED", "Framed-Site-Value-5Hd1", []string{"pay.test"}, []string{"shop.test"})
	rt := &Session{svc: s}
	rt.steer.link("pop", "opener")
	rt.steer.show("opener", "p", "https://portal.test")
	rt.steer.link("own", "ownOpener")
	rt.steer.show("ownOpener", "p", "https://idp.test")
	rt.steer.link("pay", "shop")
	rt.steer.show("shop", "p", "https://shop.test")
	for _, c := range []struct {
		name, tab, field string
		refused          bool
	}{
		{"ONE", "alone", "https://app.test", false},
		{"ONE", "pop", "https://app.test", true},
		{"TWO", "own", "https://app.test", false},
		{"ONE", "own", "https://app.test", true},
		{"FRAMED", "pay", "https://pay.test", false},
		{"ANY", "pop", "https://app.test", true},
		{"ANY", "alone", "https://app.test", false},
	} {
		err := rt.linkedRefusal(c.name, c.tab, []string{c.field})
		if (err != nil) != c.refused {
			t.Errorf("%s in tab %s: refused = %v, want %v (%v)", c.name, c.tab, err != nil, c.refused, err)
		}
		if err != nil && action.CodeOf(err) != vault.CodeFrameDenied {
			t.Errorf("%s in tab %s: code %s", c.name, c.tab, action.CodeOf(err))
		}
	}
	// A secret allowed everywhere: a linked window on the field's own site, or on a site the
	// secret was typed on before, does not stand in the way.
	rt.steer.link("a", "b")
	rt.steer.show("b", "p", "https://www.app.test")
	if err := rt.linkedRefusal("ANY", "a", []string{"https://app.test"}); err != nil {
		t.Errorf("a secret allowed everywhere, linked window on the field's site: %v", err)
	}
	rt.noteTypedOn("ANY", []string{"https://portal.test"})
	if err := rt.linkedRefusal("ANY", "pop", []string{"https://app.test"}); err != nil {
		t.Errorf("a secret allowed everywhere, linked window on a site it was typed on: %v", err)
	}
}

// A form nobody read (files, a body the browser did not tell) that a document sent a site in a
// tab goes with the texts of that site in that tab from then on, as a place above them: the
// site's pages may repeat it. It does not go with other sites' texts, nor with other tabs, and
// a stored value is not typed on that site in that tab unless the sender is a place the secret
// may be shown under.
func TestFormNobodyRead(t *testing.T) {
	s := ownService(t)
	putVault(t, s.secrets.(*vaultSource).v, "FRAMED", "Framed-Site-Value-5Hd1", []string{"pay.test"}, []string{"shop.test"})
	rt := &Session{svc: s}
	rt.steer.form("t1", "app.test", "https://evil.test")
	rt.steer.form("t1", "app.test", "https://app.test")
	rt.steer.form("t1", "pay.test", "https://shop.test")
	rt.steer.form("t2", "app.test", "")
	if got, known := rt.steer.senders("t1", map[string]bool{"app.test": true}); !known || !slices.Equal(got, []string{"https://app.test", "https://evil.test"}) {
		t.Errorf("senders = %q (known %v)", got, known)
	}
	if got, known := rt.steer.senders("t3", map[string]bool{"app.test": true}); !known || len(got) != 0 {
		t.Errorf("another tab: senders = %q (known %v)", got, known)
	}
	if _, known := rt.steer.senders("t2", map[string]bool{"app.test": true}); known {
		t.Error("a sender that cannot be told counts as known")
	}
	own := []string{"https://app.test/preview"}
	if got := rt.withLinked("t1", own); !slices.Contains(got, abovePlace+"https://evil.test") || rt.ownPlaces([]string{"ONE"}, got) {
		t.Errorf("the site's text in the tab: %q", got)
	}
	if got := rt.withLinked("t1", []string{"https://www.app.test/other"}); rt.ownPlaces([]string{"ONE"}, got) {
		t.Errorf("another page of the site in the tab is the secret's own: %q", got)
	}
	if got := rt.withLinked("t1", []string{"https://idp.test/a"}); len(got) != 1 {
		t.Errorf("another site's text in the tab: %q", got)
	}
	if got := rt.withLinked("t3", own); len(got) != 1 || !rt.ownPlaces([]string{"ONE"}, got) {
		t.Errorf("the site's text in another tab: %q", got)
	}
	if got := rt.withLinked("t2", own); rt.ownPlaces([]string{"ONE"}, got) {
		t.Errorf("a form from a sender that cannot be told leaves the text the secret's own: %q", got)
	}
	// A sender the secret may be shown under does not stand in the way.
	if got := rt.withLinked("t1", []string{"https://pay.test/card"}); !rt.ownPlaces([]string{"FRAMED"}, got) {
		t.Errorf("a form from a place the secret may be typed inside: %q", got)
	}
	for _, c := range []struct {
		name, tab, field string
		refused          bool
	}{
		{"ONE", "t1", "https://app.test", true},
		{"ONE", "t3", "https://app.test", false},
		{"ONE", "t2", "https://app.test", true},
		{"TWO", "t1", "https://idp.test", false},
		{"FRAMED", "t1", "https://pay.test", false},
		{"ANY", "t1", "https://app.test", true},
	} {
		err := rt.linkedRefusal(c.name, c.tab, []string{c.field})
		if (err != nil) != c.refused {
			t.Errorf("%s in tab %s on %s: refused = %v, want %v (%v)", c.name, c.tab, c.field, err != nil, c.refused, err)
		}
		if err != nil && action.CodeOf(err) != vault.CodeFrameDenied {
			t.Errorf("%s in tab %s: code %s", c.name, c.tab, action.CodeOf(err))
		}
	}
}

// While a verdict asked for on the side is not in, nothing of its tab is labelled on what is
// already known, and a verdict asked for directly waits for it.
func TestJudging(t *testing.T) {
	var j judging
	if j.on("t1") {
		t.Fatal("a tab nobody judges counts as being judged")
	}
	j.wait("t1", time.Minute) // returns at once
	j.begin("t1")
	j.begin("t1")
	if !j.on("t1") || j.on("t2") {
		t.Fatal("the tab being judged is not the one told")
	}
	done := make(chan struct{})
	go func() {
		j.wait("t1", time.Minute)
		close(done)
	}()
	j.end("t1")
	select {
	case <-done:
		t.Fatal("the wait ended with a verdict still out")
	case <-time.After(50 * time.Millisecond):
	}
	j.end("t1")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end when the last verdict was in")
	}
	if j.on("t1") {
		t.Error("the tab still counts as being judged")
	}
	j.begin("t1")
	start := time.Now()
	j.wait("t1", 30*time.Millisecond)
	if time.Since(start) > 5*time.Second {
		t.Error("the wait has no end")
	}
	j.end("t1")

	// A tab under the secret rules whose page is the secret's own is labelled on what is
	// known, except while a verdict on it is waited for.
	s := ownService(t)
	rt := &Session{svc: s}
	rt.noteHeld("t1")
	own := []string{"https://app.test/settings"}
	if !rt.ownFast("t1", own, []string{"ONE"}) {
		t.Fatal("a tab under the secret rules on the secret's own site is not labelled")
	}
	rt.judging.begin("t1")
	if rt.ownFast("t1", own, []string{"ONE"}) {
		t.Error("a tab is labelled while a verdict on it is not in")
	}
	rt.judging.end("t1")
	if !rt.ownFast("t1", own, []string{"ONE"}) {
		t.Error("the tab is not labelled after the verdict is in")
	}
}
