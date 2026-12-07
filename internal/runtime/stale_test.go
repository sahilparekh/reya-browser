package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// docAt fails the test unless d counts from want, with its entry known.
func docAt(t *testing.T, d *docTime, want uint64, when string) {
	t.Helper()
	st, _, known := d.read(0)
	if !known || st != want {
		t.Fatalf("%s: the document counts from %d (known %v), want %d", when, st, known, want)
	}
}

// load commits a document on d and tells the history entry it shows.
func load(d *docTime, now uint64, web bool, loader string, entry int64, entries ...int64) uint64 {
	gen, _ := d.commit(now, web, loader)
	d.placed(gen, entry, append(entries, entry), true)
	return gen
}

// A document counts from its commit, or from the request for it when that was told, or from
// the agent's call that is loading it. A document with no address of its own counts from
// where the one before it did.
func TestDocumentCountsFromItsCommitItsRequestOrItsCall(t *testing.T) {
	d := newDocTime(4, false)
	load(d, 8, true, "A", 10)
	docAt(t, d, 8, "a document committed at 8")
	if _, isNew := d.commit(9, true, "A"); isNew {
		t.Fatal("the document that is there already was taken for a new one")
	}
	docAt(t, d, 8, "the same document told again")

	// The request for the next one was sent at 10 (told twice: a redirect), the answer came
	// at 14.
	d.requested("B", 10)
	d.requested("B", 12)
	load(d, 14, true, "B", 11, 10)
	docAt(t, d, 10, "a document whose request was sent at 10")

	// A call that began at 6 is loading a page: the address was in its arguments, judged
	// then. Once the call is over the next document counts from its own commit again.
	d.beginCall(1, 6)
	load(d, 16, true, "C", 12, 10, 11)
	docAt(t, d, 6, "a document a call begun at 6 loaded")
	d.endCall(1)
	load(d, 18, true, "D", 13, 10, 11, 12)
	docAt(t, d, 18, "a document loaded after the call ended")

	// An empty page, a blob, a data address: written by the document before it.
	load(d, 20, false, "E", 14, 10, 11, 12, 13)
	docAt(t, d, 18, "a document with no address of its own")

	// The first document of a page the browser prepared ahead counts from where the page
	// does; the one after it does not.
	p := newDocTime(4, true)
	load(p, 22, true, "A", 30)
	docAt(t, p, 4, "the first document of a page prepared ahead")
	load(p, 24, true, "B", 31, 30)
	docAt(t, p, 24, "its next document")
}

// A document the browser loads again from the tab's history counts from where its entry
// does: a reload, a move back or forward. An entry that was never seen and is not new, and a
// history that cannot be read, count from the oldest count the tab has had.
func TestDocumentLoadedAgainCountsFromItsHistoryEntry(t *testing.T) {
	d := newDocTime(2, false)
	load(d, 4, true, "A", 100)
	load(d, 8, true, "B", 101, 100)
	docAt(t, d, 8, "the second page")

	load(d, 12, true, "C", 100, 101) // back
	docAt(t, d, 4, "the first page, gone back to at 12")
	load(d, 14, true, "D", 101, 100) // forward
	docAt(t, d, 8, "the second page, gone forward to at 14")
	load(d, 16, true, "E", 101, 100) // reload
	docAt(t, d, 8, "the second page, loaded again at 16")
	load(d, 18, true, "F", 102, 100, 101) // a link
	docAt(t, d, 18, "a new page")

	// An entry the tab has, older than the newest seen, that nobody saw made.
	load(d, 20, true, "G", 50, 100, 101, 102)
	docAt(t, d, 2, "an entry nobody saw made")

	// A history that cannot be read.
	gen, _ := d.commit(22, true, "H")
	d.placed(gen, 0, nil, false)
	docAt(t, d, 2, "a document whose entry cannot be read")

	// An entry that left the history is forgotten: its number counts for nothing later.
	e := newDocTime(2, false)
	load(e, 4, true, "A", 100)
	load(e, 8, true, "B", 101)       // 100 is gone from the history
	load(e, 12, true, "C", 100, 101) // and is shown again
	docAt(t, e, 2, "an entry that had left the history")
}

// A change of address within a document (pushState, a fragment) is the same document: it
// counts from where it did, whatever entry it makes.
func TestAddressChangedWithinADocumentIsTheSameDocument(t *testing.T) {
	d := newDocTime(2, false)
	gen := load(d, 4, true, "A", 100)
	if g := d.moved(); g != gen {
		t.Fatalf("a move within the document changed documents: %d, was %d", g, gen)
	}
	d.placed(gen, 101, []int64{100, 101}, true)
	docAt(t, d, 4, "after pushState")
	// The entry it made is as old as the document: a later page that goes back to it is too.
	load(d, 10, true, "B", 102, 100, 101)
	load(d, 12, true, "C", 101, 100, 102)
	docAt(t, d, 4, "the pushed entry, gone back to")
}

// While the entry of a document just committed is looked up, the document counts from
// somewhere between the oldest count of its tab and its commit. A reader that may wait gets
// the answer; one that may not is told that it is not known.
func TestDocumentIsBetweenTwoCountsWhileItsEntryIsLookedUp(t *testing.T) {
	d := newDocTime(2, false)
	load(d, 4, true, "A", 100)
	gen, _ := d.commit(10, true, "B")
	if lo, hi, _ := d.bounds(0); lo != 2 || hi != 10 {
		t.Fatalf("bounds while looking: %d..%d, want 2..10", lo, hi)
	}
	if st, _, known := d.read(0); known || st != 2 {
		t.Fatalf("read while looking: %d known %v, want 2 and not known", st, known)
	}
	if d.renew(gen, 12) {
		t.Fatal("a document whose entry is not known was renewed")
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		d.placed(gen, 101, []int64{100, 101}, true)
	}()
	if lo, hi, _ := d.bounds(5 * time.Second); lo != 10 || hi != 10 {
		t.Fatalf("bounds after the wait: %d..%d, want 10..10", lo, hi)
	}
	// A reading that comes in for a document that is gone tells nothing: the one for the
	// document that took its place does.
	old, _ := d.commit(14, true, "C")
	gen, _ = d.commit(16, true, "D")
	d.placed(old, 102, []int64{100, 101, 102}, true)
	if _, _, known := d.read(0); known {
		t.Fatal("a reading for the document before settled the next one")
	}
	d.placed(gen, 103, []int64{100, 101, 103}, true)
	docAt(t, d, 16, "the next document")
	// A wait that runs out takes the older count.
	d.commit(18, true, "E")
	if st, _, known := d.read(20 * time.Millisecond); known || st != 2 {
		t.Fatalf("read after a wait that ran out: %d known %v, want 2 and not known", st, known)
	}
}

// Typing renews a document that was judged whole: it counts from then, and so does its
// history entry (the page loaded again shows what was typed into it). A document is never
// made older, and never renewed in another's name.
func TestRenewedDocumentCountsFromItsJudging(t *testing.T) {
	d := newDocTime(2, false)
	gen := load(d, 4, true, "A", 100)
	if d.renew(gen+1, 10) {
		t.Fatal("a document was renewed under another's number")
	}
	if !d.renew(gen, 10) {
		t.Fatal("the document was not renewed")
	}
	docAt(t, d, 10, "after the renewal")
	if !d.renew(gen, 6) {
		t.Fatal("renewing with an older count failed")
	}
	docAt(t, d, 10, "after a renewal with an older count")
	load(d, 14, true, "B", 100) // reload
	docAt(t, d, 10, "the renewed page, loaded again")
}

func TestSeenTellsTheValuesNewerThanAStamp(t *testing.T) {
	v := seen{names: []string{"A", "B", "C"}, since: map[string]uint64{"A": 0, "B": 6, "C": 10}}
	for _, c := range []struct {
		stamp uint64
		want  string
	}{{0, "B,C"}, {4, "B,C"}, {6, "C"}, {8, "C"}, {10, ""}, {12, ""}} {
		if got := strings.Join(v.after(c.stamp), ","); got != c.want {
			t.Errorf("after(%d) = %q, want %q", c.stamp, got, c.want)
		}
	}
	if v.newest() != 10 {
		t.Errorf("newest = %d", v.newest())
	}
	w := seen{names: []string{"C", "D"}, since: map[string]uint64{"C": 12, "D": 4}}
	both := v.with(w)
	if strings.Join(both.names, ",") != "A,B,C,D" || both.since["C"] != 12 || both.since["D"] != 4 || both.since["B"] != 6 {
		t.Errorf("with: %+v", both)
	}
	if got := (seen{}).with(w); !slices.Equal(got.names, w.names) {
		t.Errorf("nothing with w: %+v", got)
	}
	if got := v.with(seen{}); !slices.Equal(got.names, v.names) {
		t.Errorf("v with nothing: %+v", got)
	}
	if v.since["C"] != 10 {
		t.Error("with changed its receiver")
	}
	// A value known from the start has nothing from before it.
	if epoch.Before(0, 0) || !epoch.Before(4, 6) || epoch.Before(6, 6) {
		t.Error("Before")
	}
}

// before tells, for a tab, the secrets in a text that became known after the tab's document
// was made. While the document's entry is looked up, a value between the two counts is not
// decided for a caller that may not wait, and is taken for newer by one that waited.
func TestBeforeTellsTheSecretsNewerThanTheDocument(t *testing.T) {
	s := ownService(t)
	rt := &Session{svc: s, id: "s_before"}
	d := newDocTime(2, false)
	rt.tabLive.Store("t1", &liveTarget{doc: d})
	sn := func(since uint64) seen { return seen{names: []string{"ONE"}, since: map[string]uint64{"ONE": since}} }
	check := func(when string, v seen, wait time.Duration, want string, wantKnown bool) {
		t.Helper()
		names, known := rt.before("t1", v, wait, false)
		if strings.Join(names, ",") != want || known != wantKnown {
			t.Errorf("%s: %v known %v, want %q known %v", when, names, known, want, wantKnown)
		}
	}
	load(d, 4, true, "A", 100)
	check("a value learned after the document", sn(6), 0, "ONE", true)
	check("a value learned before the document", sn(4), 0, "", true)
	check("a value known from the start", sn(0), 0, "", true)
	check("no value", seen{}, 0, "", true)
	if names, known := rt.before("t9", sn(6), 0, false); names != nil || !known {
		t.Errorf("a tab no document is known for: %v known %v", names, known)
	}
	if names, known := rt.before("t1", sn(6), 0, true); strings.Join(names, ",") != "ONE" || !known {
		t.Errorf("as a sender: %v known %v", names, known)
	}

	// The next document, committed at 10, its entry still looked up: 2..10.
	d.commit(10, true, "B")
	check("looking, a value newer than both counts", sn(12), 0, "ONE", true)
	check("looking, a value older than both counts", sn(2), 0, "", true)
	check("looking, a value between, no wait", sn(6), 0, "", false)
	check("looking, a value between, after a wait", sn(6), 20*time.Millisecond, "ONE", true)
}

// judge does not label a value found in a document from before it, on the secret's own site
// or anywhere: the tab is struck and one strike is recorded, however often it is asked. A
// value the document is not older than is judged by place as ever.
func TestValueInADocumentFromBeforeItIsAStrikeOnce(t *testing.T) {
	s := ownService(t)
	rt := &Session{svc: s, id: "s_stale"}
	for _, tab := range []string{"t1", "t2"} {
		s.held.Store(heldKey(rt.id, tab), struct{}{})
		d := newDocTime(2, false)
		load(d, 4, true, "A", 100)
		rt.tabLive.Store(tab, &liveTarget{doc: d})
	}
	rt.noteTyped(map[string]bool{"app.test": true})
	own := []string{"https://app.test/page"}
	one := func(since uint64) seen { return seen{names: []string{"ONE"}, since: map[string]uint64{"ONE": since}} }

	if !rt.judge("t1", own, strikeOutput, one(4)) {
		t.Fatal("a value the document is not older than was not labelled on the secret's own site")
	}
	ownStrikes(t, s, 0, "a value known before the document")
	if rt.judge("t1", own, strikeOutput, one(6)) {
		t.Fatal("a value newer than the document was labelled in it")
	}
	ownStrikes(t, s, 1, "a value newer than the document")
	if !rt.struck.tab("t1") {
		t.Error("the tab was not struck")
	}
	if rt.struck.site("app.test") {
		t.Error("the secret's own site was struck with the tab")
	}
	if rt.judge("t1", own, strikeOutput, one(6)) {
		t.Fatal("the struck tab was labelled the second time")
	}
	ownStrikes(t, s, 1, "the same tab asked again")
	// Another tab of the same site, as old, that is asked about no value: nothing.
	if !rt.judge("t2", own, strikeOutput, one(4)) {
		t.Fatal("the other tab is not labelled")
	}
	ownStrikes(t, s, 1, "the other tab")
	if w := strikeWhereOf(t, s, "ONE"); w != strikeBefore {
		t.Errorf("the strike is recorded as seen in %q, want %q", w, strikeBefore)
	}
}

// strikeWhereOf returns where the last strike against name was seen.
func strikeWhereOf(t *testing.T, s *Service, name string) string {
	t.Helper()
	ls, err := s.strikes.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range ls {
		if c.Name == name {
			return c.Where
		}
	}
	return ""
}

func TestUnescapePercent(t *testing.T) {
	for in, want := range map[string]string{
		"a%20b":      "a b",
		"a+b":        "a b",
		"%41%6a%4A":  "AjJ",
		"100%":       "100%",
		"%zz%4":      "%zz%4",
		"q=%2B1&r=2": "q=+1&r=2",
		"":           "",
	} {
		if got := string(unescapePercent([]byte(in))); got != want {
			t.Errorf("unescapePercent(%q) = %q, want %q", in, got, want)
		}
	}
}

// The browser refuses to tell a tab's history for a moment while it puts a new page in the
// tab's place. The history is asked for again, so that the page a sign-in lands on is not
// taken for one from before because of that moment.
func TestHistoryIsAskedForAgainWhenTheBrowserRefuses(t *testing.T) {
	was := historyTries
	historyTries = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { historyTries = was })
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := fake.Attach(ctx, conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	const method = "Page.getNavigationHistory"
	history := func(cur int, entries ...[2]any) map[string]any {
		es := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			es = append(es, map[string]any{"id": e[0], "url": e[1]})
		}
		return map[string]any{"currentIndex": cur, "entries": es}
	}
	d := newDocTime(2, false)
	gen, _ := d.commit(4, true, "A")

	// Refused twice, then told.
	fake.RespondError(method, -32000, "Not attached to an active page")
	fake.RespondError(method, -32000, "Not attached to an active page")
	fake.Respond(method, history(1, [2]any{7, "https://app.test/a"}, [2]any{9, "https://app.test/b"}))
	cur, ids, ok := readHistory(d, s, gen, nil)
	if !ok || cur != 9 || !slices.Equal(ids, []int64{7, 9}) {
		t.Fatalf("after two refusals: %d %v %v", cur, ids, ok)
	}
	if n := fake.Count(method); n != 3 {
		t.Errorf("the history was asked for %d times, want 3", n)
	}

	// A history that does not show the commit yet is read again until it does.
	fake.Respond(method, history(0, [2]any{7, "https://app.test/a"}))
	fake.Respond(method, history(1, [2]any{7, "https://app.test/a"}, [2]any{9, "https://app.test/b"}))
	cur, _, ok = readHistory(d, s, gen, func(cur int64, at string) bool { return at == "https://app.test/b" })
	if !ok || cur != 9 {
		t.Fatalf("after a reading that lagged: %d %v", cur, ok)
	}

	// Refused every time: the tries end, and nothing was read.
	before := fake.Count(method)
	fake.Handle(method, func(cdptest.Request) (any, error) {
		return nil, &cdptest.Error{Code: -32000, Message: "Not attached to an active page"}
	})
	if _, _, ok := readHistory(d, s, gen, nil); ok {
		t.Fatal("a history that was never told counts as read")
	}
	if n := fake.Count(method) - before; n != len(historyTries)+1 {
		t.Errorf("the history was asked for %d times, want %d", n, len(historyTries)+1)
	}

	// The tab moved on to another document: the reading for this one stops.
	d.commit(6, true, "B")
	before = fake.Count(method)
	if _, _, ok := readHistory(d, s, gen, nil); ok {
		t.Fatal("read for a document that is gone")
	}
	if n := fake.Count(method) - before; n != 1 {
		t.Errorf("the history was asked for %d times for a document that is gone, want 1", n)
	}
}

// writtenService is a service that keeps the names agents give it, with its data in dir.
func writtenService(t *testing.T, dir string) *Service {
	t.Helper()
	v := scratchVault(t)
	putVault(t, v, "ONE", "One-Site-Value-7Kq2", []string{"app.test"}, nil)
	putVault(t, v, "TWO", "Two-Site-Value-9Zr4", []string{"app.test"}, nil)
	s := strikeService(t, dir, 0)
	s.o.Dirs.Data = dir
	s.known = epoch.New()
	s.secrets = &vaultSource{v: v}
	s.masker = outMasker{inner: s.secrets, codes: s.codes, written: s}
	return s
}

func writtenStrikes(t *testing.T, s *Service, name string) int {
	t.Helper()
	n, err := s.strikes.Count(name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A name an agent gave that holds a stored value is never shown with a label inside it: it
// is shown as withheld, whole, and counted against the secret once, however often it is
// shown. A name that holds no value is shown as given.
func TestNameThatHoldsAValueIsWithheldAndCountedOnce(t *testing.T) {
	s := writtenService(t, t.TempDir())
	hit, miss := "job-One-Site-Value-7Kq2-x", "job-One-Site-Value-7Kq3-x"
	s.Wrote(hit, miss, "abc") // "abc" is too short to hold a value
	list := "sessions: " + hit + ", " + miss
	got := s.Mask(list)
	if want := "sessions: " + withheldText + ", " + miss; got != want {
		t.Fatalf("masked list = %q, want %q", got, want)
	}
	if n := writtenStrikes(t, s, "ONE"); n != 1 {
		t.Fatalf("%d strikes after the first list, want 1", n)
	}
	// Shown again, given again, in bytes and in JSON: the same, and nothing more is counted.
	s.Wrote(hit)
	if got := string(s.MaskBytes([]byte(`{"name":"` + hit + `"}`))); got != `{"name":"`+withheldText+`"}` {
		t.Errorf("masked JSON = %q", got)
	}
	_ = s.Mask(list)
	if n := writtenStrikes(t, s, "ONE"); n != 1 {
		t.Fatalf("%d strikes after the list was shown again, want 1", n)
	}
	if n := writtenStrikes(t, s, "TWO"); n != 0 {
		t.Fatalf("%d strikes against a secret no name holds", n)
	}
	// The value outside a name is labelled as ever.
	if got := s.Mask("typed One-Site-Value-7Kq2 here"); got != "typed [secret:ONE] here" {
		t.Errorf("the value outside a name: %q", got)
	}
	// What the gate looks through has the name taken out: it is not held against a tab.
	if raw := s.DropWritten([]byte(`{"name":"` + hit + `"}`)); s.strictNames(raw) != nil {
		t.Errorf("the name is left in what the gate judges: %s", raw)
	}
	// A name that holds two secrets counts once against each; two names that hold one
	// count once each (each is a guess of its own).
	s.Wrote("x One-Site-Value-7Kq2 y Two-Site-Value-9Zr4 z", "other-One-Site-Value-7Kq2")
	_ = s.Mask("anything")
	if a, b := writtenStrikes(t, s, "ONE"), writtenStrikes(t, s, "TWO"); a != 2 || b != 1 {
		t.Errorf("strikes after more names: ONE %d, TWO %d, want 2 and 1", a, b)
	}
	if w := strikeWhereOf(t, s, "ONE"); w != strikeWritten {
		t.Errorf("the strike is recorded as seen in %q, want %q", w, strikeWritten)
	}
}

// A name given before a value is known is judged when the value becomes known, before the
// next output is masked.
func TestNameIsJudgedWhenAValueBecomesKnown(t *testing.T) {
	s := writtenService(t, t.TempDir())
	name := "n-Late-Value-55Qq81-x"
	s.Wrote(name)
	if got := s.Mask("list: " + name); got != "list: "+name {
		t.Fatalf("a name that holds no value yet is shown as %q", got)
	}
	if n := writtenStrikes(t, s, "LATE"); n != 0 {
		t.Fatalf("%d strikes before the value is known", n)
	}
	_, end := s.known.Learn()
	putVault(t, s.secrets.(*vaultSource).v, "LATE", "Late-Value-55Qq81", []string{"app.test"}, nil)
	end()
	if got := s.Mask("list: " + name); got != "list: "+withheldText {
		t.Fatalf("after the value is known the name is shown as %q", got)
	}
	if n := writtenStrikes(t, s, "LATE"); n != 1 {
		t.Fatalf("%d strikes after the value is known, want 1", n)
	}
	_ = s.Mask("list: " + name)
	if n := writtenStrikes(t, s, "LATE"); n != 1 {
		t.Fatalf("%d strikes after the list was shown again, want 1", n)
	}
}

// The strike for what a profile is listed with is recorded once for the profile, in every
// run of the service: the file beside the data holds names only.
func TestProfileNameStrikeIsRecordedOnceAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	name := "p-One-Site-Value-7Kq2"
	for run := 1; run <= 3; run++ {
		s := writtenService(t, dir)
		s.WroteProfile(name, name, "notes with One-Site-Value-7Kq2 in them")
		if got := s.Mask("profiles: " + name); got != "profiles: "+withheldText {
			t.Fatalf("run %d: the profile is listed as %q", run, got)
		}
		if n := writtenStrikes(t, s, "ONE"); n != 1 {
			t.Fatalf("run %d: %d strikes, want 1", run, n)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, writtenFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "One-Site-Value") && !strings.Contains(string(b), `"`+name+`"`) {
		t.Errorf("the file holds more than names:\n%s", b)
	}
	if !strings.Contains(string(b), `"ONE"`) {
		t.Errorf("the file does not name the secret:\n%s", b)
	}
	if fi, err := os.Stat(filepath.Join(dir, writtenFile)); err != nil || fi.Mode().Perm()&0o077 != 0 {
		if err != nil || !strings.Contains(os.Getenv("OS"), "Windows") {
			t.Errorf("the file is readable by others: %v %v", fi.Mode(), err)
		}
	}
}
