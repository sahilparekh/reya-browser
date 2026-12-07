package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/vault"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// What was there before a value was known.
//
// A value is labelled where its text comes from one of the secret's own sites (strike.go).
// That rule takes the site's word for what the site shows. It holds only for what came into
// being after the value was known: until then no call was refused for holding the value and
// nothing was judged with it, so an agent could put lists of guesses wherever it liked, on
// the secret's own site too. It opens the site at an address that lists them, lets the site
// repeat the list in its page, then asks for the secret; a label on the address of the page
// that still stands there would say which guess is the value.
//
// What a session kept from before a value was known is hidden whole, by time (package
// epoch). What is live cannot be hidden that way: the page a tab shows is what the agent
// works with, and an honest agent opens the sign-in page first and asks for the secret
// second. So live things are stamped, and each value carries the count from which it is
// known (vault.Hit.Since). A live thing from before a value is shown exactly as before while
// it does not hold that value. Where it does hold it, it is no place of the secret's own,
// whatever site it is on (stalePlace): the result is withheld, the tab struck and a strike
// recorded, as for a value found on any other site. Nothing else about a thing from before
// is treated differently, so a miss shows nothing.
//
// The things stamped here are documents:
//
//   - a document counts from the moment it was committed, for as long as it lives; changes of
//     its address within the document (pushState, a fragment) are the same document;
//   - a document the browser loads again from the tab's history (a reload, back, forward, a
//     page restored from the back-forward cache) counts from where its history entry does:
//     its address and the form it sends again were written then;
//   - a document that loads no address of its own (an empty page a window was opened with, a
//     blob, a data address) counts from where the document that made it does, and so does a
//     page the browser prepared ahead and put in a tab's place;
//   - a new window counts from where the page that opened it does, until it loads something;
//   - a document an agent's call asks for by address counts from that call: the address was
//     in the call's arguments, judged with every value known then.
//
// A document reached from another (a link, a form, a redirect, a script) is new: what it was
// asked for is judged as the request leaves (typed.go). A request sent by a document from
// before a value, or into a tab while a window linked to it shows one, that holds the value
// is a guess sent on: the tab is struck and a strike recorded, as for a call whose arguments
// hold it. So a list planted in an old page cannot be carried to a new one by a click.
//
// Typing is the one thing that makes an old document new. A secret typed into a document
// from before it would otherwise make every later request of that document a strike (the
// form that submits it) and its own echo of the value unreadable. Before the first character
// goes in, everything the document holds that could be shown or sent is read (its address,
// title, history state, window name, referrer, the text and attributes of every frame, what
// its fields hold) and judged like the arguments of a call for every value newer than the
// document: a hit is a strike, the tab is closed and nothing is typed; with none, the
// document counts from that moment. What the read cannot see (a script's own variables,
// what the site stored) is the limit of the rule (docs/secrets.md).

// stalePlace is the place of a text found in a thing that existed before a value it holds
// was known. It names no site, so it is nobody's own (ownPlaces) and no site is struck with
// the tab.
const stalePlace = "before:"

// staleWait bounds the wait for the history entry of a document that has just been
// committed, for callers that may wait.
const staleWait = 3 * time.Second

// seen are the stored secrets whose whole value a text holds, user names left out, with, for
// each, the clock's count from which the newest of its values found there is known.
type seen struct {
	names []string // sorted; nil when there is none
	since map[string]uint64
}

// after returns the names of the secrets in v learned after a thing stamped stamp was made.
func (v seen) after(stamp uint64) []string {
	var out []string
	for _, n := range v.names {
		if epoch.Before(stamp, v.since[n]) {
			out = append(out, n)
		}
	}
	return out
}

// newest returns the newest count at which a value in v became known.
func (v seen) newest() uint64 {
	var out uint64
	for _, s := range v.since {
		out = max(out, s)
	}
	return out
}

// with returns v and w together: the names of v, then those only w has.
func (v seen) with(w seen) seen {
	if len(w.names) == 0 {
		return v
	}
	if len(v.names) == 0 {
		return w
	}
	out := seen{names: slices.Clone(v.names), since: map[string]uint64{}}
	for n, s := range v.since {
		out.since[n] = s
	}
	for _, n := range w.names {
		if !slices.Contains(out.names, n) {
			out.names = append(out.names, n)
		}
		out.since[n] = max(out.since[n], w.since[n])
	}
	return out
}

// strictSeen returns the stored secrets whose whole value b holds, user names left out: the
// values whose presence is counted.
func (s *Service) strictSeen(b []byte) seen {
	if len(b) == 0 || s.secrets == nil {
		return seen{}
	}
	var out seen
	for _, h := range s.secrets.Hits(b) {
		if h.Open {
			continue
		}
		if out.since == nil {
			out.since = map[string]uint64{}
		}
		if at, dup := out.since[h.Name]; dup {
			out.since[h.Name] = max(at, h.Since)
			continue
		}
		out.since[h.Name] = h.Since
		out.names = append(out.names, h.Name)
	}
	sort.Strings(out.names)
	return out
}

// rawSeen is strictSeen for text that carries JSON (a raw event, an encoded result): it is
// also looked at with its string escapes undone, as the fields decoded from it are.
func (s *Service) rawSeen(raw []byte) seen {
	out := s.strictSeen(raw)
	if bytes.IndexByte(raw, '\\') >= 0 {
		out = out.with(s.strictSeen(unescapeJSON(raw)))
		sort.Strings(out.names)
	}
	return out
}

// docTime is the count a page target's document counts from (see the top of this file).
type docTime struct {
	mu sync.Mutex
	// stamp is the count the document the target shows now counts from; floor is the oldest
	// any of its documents had.
	stamp, floor uint64
	// gen counts the documents; loader is the current one's.
	gen    uint64
	loader string
	// looking counts the readings of the tab's history that are under way: until they are
	// in, the entry the document shows is not known. idle is closed when there is none.
	looking int
	idle    chan struct{}
	// entry is the history entry the document shows (0: not known), entries the count each
	// entry of the tab's history counts from, newest the newest entry seen.
	entry   int64
	entries map[int64]uint64
	newest  int64
	// inherit is set while the target's first document counts from where the target does (a
	// page prepared ahead of its use).
	inherit bool
	// asked is, by loader, the count at which the request for a document that is not there
	// yet was sent.
	asked map[string]uint64
	// calls are the agents' calls that are loading something into the target now, by a
	// number, with the count each began at.
	calls map[uint64]uint64
}

func newDocTime(stamp uint64, inherit bool) *docTime {
	return &docTime{stamp: stamp, floor: stamp, entries: map[int64]uint64{}, inherit: inherit}
}

// read returns the count the current document counts from and which document that is. known
// is false when the entry it shows is still being looked up after wait: the caller decides
// nothing from it, or takes the oldest count the target has had, which is what it gets.
func (d *docTime) read(wait time.Duration) (stamp, gen uint64, known bool) {
	lo, hi, gen := d.bounds(wait)
	return lo, gen, lo == hi
}

// bounds returns the counts between which the current document counts from, and which
// document that is. They are the same once the entry it shows is known. While the entry is
// still being looked up after wait, the document counts from no later than hi (what its
// commit told) and no earlier than lo (the oldest count the target has had): the entry can
// only turn out to be an older one.
func (d *docTime) bounds(wait time.Duration) (lo, hi, gen uint64) {
	d.mu.Lock()
	if ch := d.idle; ch != nil && wait > 0 {
		d.mu.Unlock()
		t := time.NewTimer(wait)
		select {
		case <-ch:
		case <-t.C:
		}
		t.Stop()
		d.mu.Lock()
	}
	defer d.mu.Unlock()
	if d.looking > 0 && d.floor < d.stamp {
		return d.floor, d.stamp, d.gen
	}
	return d.stamp, d.stamp, d.gen
}

func (d *docTime) lookLocked() {
	if d.looking == 0 {
		d.idle = make(chan struct{})
	}
	d.looking++
}

func (d *docTime) lookedLocked() {
	if d.looking--; d.looking <= 0 {
		d.looking = 0
		if d.idle != nil {
			close(d.idle)
			d.idle = nil
		}
	}
}

// requested records that the request for the document loader names was sent at the count at.
// A redirected request is told again; the first telling counts.
func (d *docTime) requested(loader string, at uint64) {
	if loader == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if loader == d.loader {
		return // told late: the document is there, and counts from no later than its commit
	}
	if old, ok := d.asked[loader]; ok {
		at = min(at, old)
	} else if d.asked == nil || len(d.asked) >= 64 {
		d.asked = map[string]uint64{}
	}
	d.asked[loader] = at
}

// commit records that the target committed a document: now is the clock's count, web says
// whether the document loaded an address of its own (http, https), loader names it. It
// returns the document's number, or false when this is the document that was there already.
// The caller reads the tab's history and tells placed.
func (d *docTime) commit(now uint64, web bool, loader string) (gen uint64, isNew bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if loader != "" && loader == d.loader {
		return d.gen, false
	}
	prev := d.stamp
	if d.looking > 0 {
		prev = d.floor // the entry of the document before was never known
	}
	st := now
	if at, ok := d.asked[loader]; ok && loader != "" {
		st = min(st, at)
		delete(d.asked, loader)
	}
	if !web || d.inherit {
		st = min(st, prev)
	}
	for _, at := range d.calls {
		st = min(st, at)
	}
	d.inherit = false
	d.gen++
	d.loader, d.entry, d.stamp = loader, 0, st
	d.floor = min(d.floor, st)
	d.lookLocked()
	return d.gen, true
}

// moved records that document gen changed its address without changing documents (pushState,
// a fragment, a move in the history within the document). The caller reads the tab's history
// and tells placed.
func (d *docTime) moved() (gen uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lookLocked()
	return d.gen
}

// placed ends one reading of the tab's history for document gen: cur is the entry the tab
// shows and ids are all its entries; ok is false when they could not be read.
//
// An entry seen before is from then: the document that shows it (loaded again by a reload or
// a move in the history, or moved to it without loading) counts from where the entry does,
// since its address and what it sends again were written then. An entry newer than any seen
// is a new one and counts from where the document does. An entry that is neither was made
// while nobody looked, and counts from the oldest count the target has had; so does a
// document whose entry cannot be read.
func (d *docTime) placed(gen uint64, cur int64, ids []int64, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.lookedLocked()
	if d.gen != gen {
		return // the target has moved on: the reading for its new document tells
	}
	st := d.stamp
	switch at, seen := d.entries[cur]; {
	case !ok:
		st = min(st, d.floor)
	case seen:
		st = min(st, at)
	case cur <= d.newest:
		st = min(st, d.floor)
	}
	d.stamp, d.floor = st, min(d.floor, st)
	if !ok {
		d.entry = 0
		return
	}
	d.entry = cur
	d.entries[cur] = st
	for _, id := range ids {
		d.newest = max(d.newest, id)
	}
	for id := range d.entries {
		if !slices.Contains(ids, id) {
			delete(d.entries, id)
		}
	}
}

// newEntry reports whether cur is an entry newer than any seen for the target.
func (d *docTime) newEntry(cur int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, seen := d.entries[cur]
	return !seen && cur > d.newest
}

// current reports whether gen is still the target's document.
func (d *docTime) current(gen uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen == gen
}

// beginCall records that an agent's call, begun at the count at, is loading something into
// the target: a document committed until endCall counts from no later than the call does,
// since what the call asked for was judged with the values known when it began.
func (d *docTime) beginCall(id, at uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.calls == nil {
		d.calls = map[uint64]uint64{}
	}
	d.calls[id] = at
}

func (d *docTime) endCall(id uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.calls, id)
}

// renew makes document gen count from at: everything it held was judged like the arguments
// of a call (Browser.judgeBefore). It reports false, and changes nothing, when gen is no
// longer the target's document or the entry it shows is not known at the moment.
func (d *docTime) renew(gen, at uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gen != gen || d.looking > 0 {
		return false
	}
	if at > d.stamp {
		d.stamp = at
		if d.entry != 0 {
			d.entries[d.entry] = at
		}
	}
	return true
}

// sameAddress compares two addresses of a document without their fragments.
func sameAddress(a, b string) bool {
	cut := func(s string) string {
		if i := strings.IndexByte(s, '#'); i >= 0 {
			s = s[:i]
		}
		return strings.TrimSpace(s)
	}
	return cut(a) == cut(b)
}

// historyTries are the waits between readings of a tab's history that does not show the
// document just committed yet, or that the browser will not tell at the moment.
var historyTries = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 160 * time.Millisecond,
	300 * time.Millisecond, 500 * time.Millisecond, 800 * time.Millisecond}

// readHistory reads the history of the tab s belongs to for document gen of d, until settled
// says the reading (the entry the tab shows, and that entry's address) is the one to keep.
// The browser refuses to tell a tab's history for a moment while it puts a new page in the
// tab's place ("not attached to an active page"), and may not show a commit in it at once:
// it is asked again a few times, for as long as gen is the tab's document. ok is false when
// no reading came through.
func readHistory(d *docTime, s *cdp.Session, gen uint64, settled func(cur int64, at string) bool) (cur int64, ids []int64, ok bool) {
	for try := 0; ; try++ {
		c, list, at, err := historyEntries(s)
		if err == nil {
			cur, ids, ok = c, list, true
			if settled == nil || settled(c, at) {
				return cur, ids, ok
			}
		}
		if try >= len(historyTries) || !d.current(gen) {
			return cur, ids, ok
		}
		select {
		case <-s.Done():
			return cur, ids, ok
		case <-time.After(historyTries[try]):
		}
	}
}

// docCommitted is told when the page of lt committed a document at address u (shown is the
// address it stands for when u is the browser's own error page), named loader.
func (rt *Session) docCommitted(lt *liveTarget, s *cdp.Session, u, shown, loader string) {
	d := lt.doc
	if d == nil {
		return
	}
	gen, isNew := d.commit(rt.svc.known.Now(), webAddress(u), loader)
	if !isNew {
		return
	}
	if shown == "" {
		shown = u
	}
	go func() {
		// The entry is the tab's current one once the browser has recorded the commit. A new
		// entry says so by itself. An entry seen before is taken at once when it has the
		// document's address (a reload, a move in the history); when it has another, the
		// history may not show the commit yet, and it is read again a few times.
		cur, ids, ok := readHistory(d, s, gen, func(cur int64, at string) bool {
			return d.newEntry(cur) || sameAddress(at, shown)
		})
		d.placed(gen, cur, ids, ok)
	}()
}

// docMoved is told when the page of lt changed its address without changing documents.
func (rt *Session) docMoved(lt *liveTarget, s *cdp.Session) {
	d := lt.doc
	if d == nil {
		return
	}
	gen := d.moved()
	go func() {
		cur, ids, ok := readHistory(d, s, gen, nil)
		d.placed(gen, cur, ids, ok)
	}()
}

// historyEntries reads the history of the tab s belongs to: the entry it shows, every entry,
// and the address of the one it shows. The browser answers it, not the page.
func historyEntries(s *cdp.Session) (cur int64, ids []int64, at string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var res struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID  int64  `json:"id"`
			URL string `json:"url"`
		} `json:"entries"`
	}
	if err := s.Call(ctx, "Page.getNavigationHistory", nil, &res); err != nil {
		return 0, nil, "", err
	}
	if res.CurrentIndex < 0 || res.CurrentIndex >= len(res.Entries) {
		return 0, nil, "", errors.New("the tab has no current history entry")
	}
	for _, e := range res.Entries {
		ids = append(ids, e.ID)
	}
	e := res.Entries[res.CurrentIndex]
	return e.ID, ids, e.URL, nil
}

// firstDoc returns the count kept for a page target that has just been found, before it
// runs: opener is the target that opened it ("" for none) and u the address the browser tells
// for it.
//
//   - A window a page opened counts from where its opener's document does: the opener wrote
//     the empty document it starts with and chose the address it loads first.
//   - An empty tab nobody opened from a page counts from now, or from where the calls that
//     are opening tabs at the moment began: the address a call loads into it was judged with
//     the values known then.
//   - Any other page (one the browser prepared ahead for a page of the session, one that was
//     there before the session looked) counts from the oldest document the session has: who
//     chose its address cannot be told, and it was one of them or nobody.
func (rt *Session) firstDoc(opener target.ID, u string) *docTime {
	now := rt.svc.known.Now()
	switch {
	case opener != "":
		var st uint64
		if v, ok := rt.live.Load(opener); ok {
			if d := v.(*liveTarget).doc; d != nil {
				st, _, _ = d.read(0)
			}
		}
		return newDocTime(min(st, now), false)
	case blankAddress(u) || !webAddress(u):
		d := newDocTime(now, false)
		for id, at := range rt.opens.all() {
			d.beginCall(id, at)
			d.stamp, d.floor = min(d.stamp, at), min(d.floor, at)
		}
		return d
	}
	return newDocTime(rt.oldestDoc(), true)
}

// oldestDoc returns the oldest count a document of the session's tabs counts from, or the
// count now when there is none: the count of a page nobody is known to have asked for.
func (rt *Session) oldestDoc() uint64 {
	out := rt.svc.known.Now()
	rt.live.Range(func(_, v any) bool {
		if d := v.(*liveTarget).doc; d != nil {
			st, _, _ := d.read(0)
			out = min(out, st)
		}
		return true
	})
	return out
}

// docFrom returns the count the document tab shows counts from: the older of the two it may
// count from while its history entry is looked up, and the oldest of the session's documents
// for a tab no document is known for.
func (rt *Session) docFrom(tab string) uint64 {
	if lt := rt.liveTab(tab); lt != nil && lt.doc != nil {
		st, _, _ := lt.doc.read(staleWait)
		return st
	}
	return rt.oldestDoc()
}

// callsNow are the agents' calls that are opening a tab now, by a number, with the count each
// began at.
type callsNow struct {
	mu   sync.Mutex
	next uint64
	at   map[uint64]uint64
}

func (c *callsNow) number() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	return c.next
}

func (c *callsNow) begin(at uint64) (id uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	if c.at == nil {
		c.at = map[uint64]uint64{}
	}
	c.at[c.next] = at
	return c.next
}

func (c *callsNow) end(id uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.at, id)
}

func (c *callsNow) all() map[uint64]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.at) == 0 {
		return nil
	}
	out := make(map[uint64]uint64, len(c.at))
	for id, at := range c.at {
		out[id] = at
	}
	return out
}

// Opening is told when a call of an agent is about to open a tab, and returns what to call
// when the tab is open and has loaded what the call asked for. The tab, and the document the
// call loads into it, count from no later than the call does: the address was in the call's
// arguments, judged with the values known when the call began.
func (rt *Session) Opening(ctx context.Context) (opened func()) {
	id := rt.opens.begin(rt.svc.known.From(ctx))
	return func() {
		rt.opens.end(id)
		rt.live.Range(func(_, v any) bool {
			if d := v.(*liveTarget).doc; d != nil {
				d.endCall(id)
			}
			return true
		})
	}
}

// Navigating is Opening for a call that loads something into tab: an address, a reload, a
// move in the tab's history.
func (rt *Session) Navigating(ctx context.Context, tab string) (done func()) {
	lt := rt.liveTab(tab)
	if lt == nil || lt.doc == nil {
		return func() {}
	}
	id, d := rt.opens.number(), lt.doc
	d.beginCall(id, rt.svc.known.From(ctx))
	return func() { d.endCall(id) }
}

// liveTab returns the page target tab shows, or nil when none is known.
func (rt *Session) liveTab(tab string) *liveTarget {
	if tab == "" || tab == swTab {
		return nil
	}
	if b := rt.current(); b != nil && b.Tabs != nil {
		// The tab layer knows which target a tab shows now (the browser may have put one
		// page in another's place). It is not waited for: the tab layer asks for texts to
		// be masked while it holds its own lock, and that asking comes through here.
		if tg, free := b.Tabs.TargetIfFree(tab); free && tg != nil {
			if v, ok := rt.live.Load(tg.ID()); ok {
				return v.(*liveTarget)
			}
		}
	}
	if v, ok := rt.tabLive.Load(tab); ok {
		return v.(*liveTarget)
	}
	return nil
}

// before returns the secrets in sn that became known after the document tab shows was made:
// for those the document is no place of their own. known is false when that cannot be told
// yet (the document has just been committed) and the caller may not wait: it decides nothing
// then and has the text judged on the side. A tab no document is known for answers nothing
// here: the rules of place decide alone (a tab that cannot be read is nobody's own).
//
// sender is set for what the tab sends: a window linked to the tab by an opener can send it
// anywhere, so the oldest document among them counts.
func (rt *Session) before(tab string, sn seen, wait time.Duration, sender bool) (names []string, known bool) {
	if len(sn.names) == 0 {
		return nil, true
	}
	tabs := []string{tab}
	if sender {
		tabs = append(tabs, rt.steer.linked(tab)...)
	}
	known = true
	for _, t := range tabs {
		lt := rt.liveTab(t)
		if lt == nil || lt.doc == nil {
			continue
		}
		// While the document's history entry is being looked up, the count it counts from
		// lies between two (docTime.bounds). A value older than both is not newer than the
		// document whatever the entry turns out to be, and one newer than both is. Only a
		// value between them waits for the answer: a caller that may not wait decides
		// nothing, and one that waited takes the older count.
		lo, hi, _ := lt.doc.bounds(wait)
		old := sn.after(lo)
		if wait <= 0 && len(old) != len(sn.after(hi)) {
			known = false
			old = sn.after(hi)
		}
		for _, n := range old {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	sort.Strings(names)
	return names, known
}

// judge is verdict for text whose values are known with their counts: a value newer than the
// document it was found in is not labelled there (stalePlace), and the rest is judged by
// place as ever.
func (rt *Session) judge(tab string, from []string, where string, sn seen) bool {
	rt.judging.wait(tab, 2*guardReadTimeout)
	return rt.judgeNow(tab, from, where, sn)
}

// judgeNow is judge without the wait for the verdicts asked for on the side.
func (rt *Session) judgeNow(tab string, from []string, where string, sn seen) bool {
	if old, _ := rt.before(tab, sn, staleWait, where == strikeRequest); len(old) > 0 {
		at := slices.Clone(from)
		if len(at) == 0 {
			at = []string{pagePlace}
		}
		rt.verdictNow(tab, append(at, stalePlace), strikeBefore, old)
		return false
	}
	return rt.verdictNow(tab, from, where, sn.names)
}

// ownSeen is ownFast for values known with their counts: it also asks that the document of
// tab is not from before one of them. sender is as for before. A no means "not known".
func (rt *Session) ownSeen(tab string, places []string, sn seen, sender bool) bool {
	if old, known := rt.before(tab, sn, 0, sender); !known || len(old) > 0 {
		return false
	}
	return rt.ownFast(tab, places, sn.names)
}

// typedAt remembers, by secret, the newest count from which a value of it typed in this
// session is known, for ownTyped.
func (rt *Session) noteTypedAt(name string, since uint64) {
	for {
		v, loaded := rt.typedAt.LoadOrStore(name, since)
		if !loaded || v.(uint64) >= since || rt.typedAt.CompareAndSwap(name, v, since) {
			return
		}
	}
}

// ownTyped is ownFast for one secret typed in tab's page: it also asks that the document is
// not from before the value typed.
func (rt *Session) ownTyped(tab string, places []string, name string) bool {
	if lt := rt.liveTab(tab); lt != nil && lt.doc != nil {
		st, _, known := lt.doc.read(0)
		if !known {
			return false
		}
		if v, ok := rt.typedAt.Load(name); ok && epoch.Before(st, v.(uint64)) {
			return false
		}
	}
	return rt.ownFast(tab, places, []string{name})
}

// ---- typing into a document from before ----

// maxDocText bounds what is read of one tab to judge it (UTF-16 units).
const maxDocText = 8 << 20

// docTextTimeout bounds that read.
const docTextTimeout = 10 * time.Second

// docTextScript returns everything a document holds that could be shown or sent on: its
// address, referrer, window name, title and history state, the text of the document (scripts
// and hidden parts included), every attribute, what its form controls hold, and the same for
// open shadow trees. It answers "!" when that is more than n units and "?" when it cannot be
// read.
const docTextScript = `function(n){
const out=[];let size=0;
const add=(s)=>{if(s===null||s===undefined)return;if(typeof s!=='string')s=String(s);if(!s)return;size+=s.length+1;if(size>n)throw new Error('big');out.push(s)};
try{
add(location.href);add(document.referrer);add(self.name);add(document.title);
const st=history.state;if(st!==null&&st!==undefined){const j=JSON.stringify(st);add(typeof j==='string'?j:String(st))}
const walk=(root)=>{
const top=root.documentElement||root;add(top.textContent);
for(const el of root.querySelectorAll('*')){
if(el.attributes){for(const a of el.attributes){if(a.value)add(a.value)}}
const tag=el.localName;
if(tag==='input'||tag==='textarea'||tag==='select'||tag==='output'){try{add(el.value)}catch(e){}}
if(el.shadowRoot)walk(el.shadowRoot);
}};
walk(document);
return out.join('\n');
}catch(e){return e&&e.message==='big'?'!':'?'}
}`

var errDocTooLarge = errors.New("the page is too large to check")

// docText reads what the documents of tab hold (docTextScript), every frame, with the
// address and title the tab is listed with.
func (b *Browser) docText(ctx context.Context, tab string) ([]byte, error) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil, err
	}
	if b.Tabs.Blocked(tab) != nil || b.inst.Worlds == nil {
		return nil, errBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, docTextTimeout)
	defer cancel()
	var out bytes.Buffer
	for _, t := range b.Tabs.List().Tabs {
		if t.ID == tab {
			out.WriteString(t.URL + "\n" + t.Title + "\n")
		}
	}
	left := maxDocText
	for _, t := range b.frameRoots(tab, tg) {
		var res struct {
			FrameTree frameNode `json:"frameTree"`
		}
		if err := t.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
			return nil, err
		}
		var walk func(n *frameNode, depth int) error
		walk = func(n *frameNode, depth int) error {
			if n == nil || depth > 64 {
				return errBlocked
			}
			out.WriteString(n.Frame.URL + "\n")
			ro, err := b.inst.Worlds.Call(ctx, t.Session(), cdproto.FrameID(n.Frame.ID), docTextScript, []any{left},
				worlds.CallOptions{ReturnByValue: true})
			if err != nil {
				return err
			}
			if ro == nil {
				return errBlocked
			}
			var s string
			if err := json.Unmarshal(ro.Value, &s); err != nil {
				return err
			}
			switch s {
			case "!":
				return errDocTooLarge
			case "?", "":
				return errBlocked
			}
			left -= len(s)
			out.WriteString(s + "\n")
			for i := range n.ChildFrames {
				if err := walk(&n.ChildFrames[i], depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if err := walk(&res.FrameTree, 0); err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}

// beforeRefused is the refusal to type a secret into a page from before it when the page
// could not be judged first. It says nothing of what the page holds.
func beforeRefused(err error) error {
	why := "it could not be read whole to be checked first"
	if errors.Is(err, errDocTooLarge) {
		why = "it is too large to be checked first"
	}
	return action.New(action.CodeTextRefused,
		"the secret was not typed: this page, or a window linked to it, was open before the secret was known, and "+why,
		"Open the page again in a new tab with tabs(action=new) and type there.")
}

// beforeChanged is the refusal when the page moved on while it was being judged.
func beforeChanged() error {
	return action.New(vault.CodeTargetChanged,
		"the page changed while it was checked before the secret was typed; nothing was typed",
		vault.Hint(vault.CodeTargetChanged))
}

// unescapePercent undoes percent escapes wherever they stand in b, and takes a plus sign for
// the space a form writes it for.
func unescapePercent(b []byte) []byte {
	hex := func(c byte) int {
		switch {
		case c >= '0' && c <= '9':
			return int(c - '0')
		case c >= 'a' && c <= 'f':
			return int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			return int(c-'A') + 10
		}
		return -1
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		switch {
		case b[i] == '+':
			out = append(out, ' ')
		case b[i] == '%' && i+2 < len(b) && hex(b[i+1]) >= 0 && hex(b[i+2]) >= 0:
			out = append(out, byte(hex(b[i+1])<<4|hex(b[i+2])))
			i += 2
		default:
			out = append(out, b[i])
		}
	}
	return out
}

// typedSeen returns the stored values among segs, as strictSeen tells them, and remembers
// for each secret the count its value is known from.
func (rt *Session) typedSeen(segs []SecretSegment) seen {
	var typed seen
	for _, sg := range segs {
		if !sg.Secret || sg.Kind == page.SecretCode {
			continue
		}
		sn := rt.svc.strictSeen(sg.Value)
		rt.noteTypedAt(sg.Name, sn.newest())
		typed = typed.with(sn)
	}
	return typed
}

// judgeBefore is asked before the stored secrets in segs are typed into tab. A document of
// the tab, or of a tab linked to it by an opener, that is from before one of those values is
// read whole and judged like the arguments of a call, for every value newer than the
// document: a hit is a strike, the tab is closed and the error says the result is withheld,
// and nothing is typed. With no hit the document counts from now on: what it holds was
// judged, and what it sends or shows of the value afterwards is what was typed into it.
// A document that cannot be read is not typed into.
func (b *Browser) judgeBefore(ctx context.Context, tab string, segs []SecretSegment) error {
	rt := b.rt
	at := rt.svc.known.Now()
	newest := rt.typedSeen(segs).newest()
	if newest == 0 {
		return nil
	}
	type old struct {
		tab        string
		d          *docTime
		gen, stamp uint64
	}
	var olds []old
	for _, t := range append([]string{tab}, rt.steer.linked(tab)...) {
		lt := rt.liveTab(t)
		if lt == nil || lt.doc == nil {
			continue
		}
		st, gen, known := lt.doc.read(staleWait)
		if !known {
			return beforeChanged()
		}
		if epoch.Before(st, newest) {
			olds = append(olds, old{t, lt.doc, gen, st})
		}
	}
	for _, o := range olds {
		text, err := b.docText(ctx, o.tab)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return beforeRefused(err)
		}
		sn := rt.svc.rawSeen(text)
		if bytes.IndexByte(text, '%') >= 0 || bytes.IndexByte(text, '+') >= 0 {
			sn = sn.with(rt.svc.strictSeen(unescapePercent(text)))
		}
		if names := sn.after(o.stamp); len(names) > 0 {
			rt.verdict(o.tab, []string{pagePlace, stalePlace}, strikeBefore, names)
			return withheldErr()
		}
	}
	for _, o := range olds {
		if !o.d.renew(o.gen, at) {
			return beforeChanged()
		}
	}
	return nil
}

// promptBefore is judgeBefore for a prompt's answer: a prompt holds its page until it is
// answered, so the page cannot be read, and a secret is not typed into one from before it.
func (rt *Session) promptBefore(tab string, segs []SecretSegment) error {
	newest := rt.typedSeen(segs).newest()
	if newest == 0 {
		return nil
	}
	for _, t := range append([]string{tab}, rt.steer.linked(tab)...) {
		lt := rt.liveTab(t)
		if lt == nil || lt.doc == nil {
			continue
		}
		if st, _, known := lt.doc.read(staleWait); !known || epoch.Before(st, newest) {
			return action.New(action.CodeTextRefused,
				"the secret was not typed: this page, or a window linked to it, was open before the secret was known, and a page that waits on a prompt cannot be checked first",
				"Dismiss the prompt, open the page again in a new tab with tabs(action=new) and type there.")
		}
	}
	return nil
}
