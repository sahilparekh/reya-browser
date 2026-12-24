package runtime

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Values found outside a secret's own sites.
//
// Masking replaces a stored value by [secret:NAME] wherever it shows. That reaction answers a
// question: "does this text hold the value?". On the sites a secret belongs to, the question is
// the site's to ask (it shows what it was given), and the label is the answer the feature
// exists to give. Anywhere else the text may be the agent's to write: a page on a site the
// agent controls, a script result, an address, can list ten thousand guesses, and a label on
// one of them names the value. So a whole value is labelled only when every place its text came
// from is one of the secret's own sites (ownPlaces): the sites its scope names, or, for a secret
// allowed on every site, the sites the service typed it on. A place is the document a text was
// read from, the document that sent a request, the address a response came from: each text is
// judged by its own, whatever tab it was found through. With each text go the places above it:
// the documents that hold its frame, the windows linked to its tab by an opener, and the
// documents that sent its site a form nobody read in the tab (steer.go). Those can send the
// document anywhere, so that what the site then shows is their words; they have to be places
// the secret may be shown under too (its own sites, or the ones it may be typed inside). A
// value found in any other place is not labelled:
//
//   - the result is withheld whole, with one error that is the same whatever was found, where,
//     and under which name (SECRET_OUTPUT_WITHHELD);
//   - the tab is struck: it is closed and answers no more calls, its address and title are
//     shown as withheld, and its network and console entries are hidden, those already
//     captured too; the places that are not the secret's own are
//     struck with it (any tab showing one is struck, in later sessions of a kept profile too) and
//     count as sites a secret reached;
//   - a strike is recorded against the secret, in the secret-use log and in a count that
//     outlives sessions and the service; at secrets.guess_limit strikes the secret is locked
//     and is typed nowhere until an operator unlocks it.
//
// A tab under the secret rules is no exception. The rules follow such a tab wherever it goes,
// but what it shows on another site, what a frame of another site shows inside it, and what a
// site that was sent the value shows or sends back are that site's to write.
//
// What one strike tells an agent is one bit: the value is among the texts that context held.
// It never tells which one, because nothing of the context is shown afterwards. A wrong guess
// tells one bit too and costs nothing, which no rule here changes: a value drawn from a set
// small enough to list is found by listing it (docs/secrets.md, Guessing).
//
// Nothing here looks at part of a value. Only whole values, in the spellings masking knows,
// are looked for, so no reaction depends on how a text begins or ends.
//
// Not a strike: a value found in a place that is the secret's own, in a tab under the secret
// rules or on a page no agent script ran on (the site shows a value it was given: the tab and
// site come under the secret rules and the value is labelled); what a page of the secret's own
// site sends to another site (the request is the page's own doing, and the site it goes to
// counts as one a secret reached); a user name, and the user name of a basic-auth pair
// (labelled everywhere, never counted); a one-time code (labelled everywhere, never counted).
//
// A strike all the same: a value found in what a tab returned when the tab can no longer be
// read (it closed, or stopped answering) and the page it last showed is not known to be the
// secret's own; and a value found in traffic or text whose place cannot be told (a target
// whose page is not known, a download no frame is known for).

// swTab is the tab name of traffic that belongs to no tab: service and shared workers.
const swTab = "sw"

// withheldText stands for a text that is not shown because of what it held or where it came
// from. It is the same for every such text.
const withheldText = "[withheld]"

// Where a strike was seen, for the count and the log.
const (
	strikeOutput  = "output"
	strikeInput   = "input"
	strikeRequest = "request"
	strikeLog     = "log"
	// strikeBefore: in a document that was there before the value was known, or in what such
	// a document sent, showed or logged (stale.go).
	strikeBefore = "before"
	// strikeWritten: in a name or a setting an agent gave (written.go).
	strikeWritten = "name"
	// strikeCookie: in what the network log shows of a request's cookies, their names
	// (network.CookieSetter).
	strikeCookie = "cookie"
)

// codeTable holds the one-time codes typed in live sessions, by session: a code is not a stored
// value, so no source masks it. Codes are labelled wherever they show and never counted.
type codeTable struct {
	mu      sync.Mutex
	byOwner map[string]map[string]string // session id -> code -> secret name
	table   atomic.Pointer[vault.MaskTable]
}

func newCodeTable() *codeTable {
	c := &codeTable{byOwner: map[string]map[string]string{}}
	c.table.Store(vault.NewMaskTable(nil))
	return c
}

func (c *codeTable) add(owner, name, value string) {
	if value == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.byOwner[owner]
	if m == nil {
		m = map[string]string{}
		c.byOwner[owner] = m
	}
	if m[value] == name {
		return
	}
	m[value] = name
	c.rebuildLocked()
}

func (c *codeTable) drop(owner string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byOwner[owner]; !ok {
		return
	}
	delete(c.byOwner, owner)
	c.rebuildLocked()
}

func (c *codeTable) rebuildLocked() {
	var es []vault.MaskEntry
	for _, m := range c.byOwner {
		for v, n := range m {
			es = append(es, vault.MaskEntry{Name: n, Value: []byte(v), Open: true})
		}
	}
	sort.Slice(es, func(i, j int) bool {
		if es[i].Name != es[j].Name {
			return es[i].Name < es[j].Name
		}
		return bytes.Compare(es[i].Value, es[j].Value) < 0
	})
	c.table.Store(vault.NewMaskTable(es))
}

// outMasker is the sources' masker followed by the typed one-time codes. Before either, a
// name or a setting an agent gave that holds a stored value is replaced whole (written.go):
// no label is ever put inside one.
type outMasker struct {
	inner   textMasker
	codes   *codeTable
	written *Service // nil: no such texts are kept
}

func (m outMasker) MaskString(s string) string {
	if m.written != nil {
		s = m.written.withheldString(s)
	}
	return m.codes.table.Load().MaskString(m.inner.MaskString(s))
}
func (m outMasker) MaskBytes(b []byte) []byte {
	if m.written != nil {
		b = m.written.withheld(b)
	}
	return m.codes.table.Load().MaskBytes(m.inner.MaskBytes(b))
}

// strictNames returns the names of the stored secrets whose whole value b holds, user names
// left out: the values whose presence is counted. It is nil when there is none.
func (s *Service) strictNames(b []byte) []string {
	if len(b) == 0 || s.secrets == nil {
		return nil
	}
	var names []string
	add := func(hits []vault.Hit) {
		for _, h := range hits {
			if h.Open {
				continue
			}
			dup := false
			for _, n := range names {
				dup = dup || n == h.Name
			}
			if !dup {
				names = append(names, h.Name)
			}
		}
	}
	add(s.secrets.Hits(b))
	sort.Strings(names)
	return names
}

// rawNames is strictNames for text that carries JSON (a raw event): it is also looked at with
// its string escapes undone, as the fields decoded from it are.
func (s *Service) rawNames(raw []byte) []string {
	names := s.strictNames(raw)
	if bytes.IndexByte(raw, '\\') >= 0 {
		for _, n := range s.strictNames(unescapeJSON(raw)) {
			if i := sort.SearchStrings(names, n); i == len(names) || names[i] != n {
				names = append(names, n)
				sort.Strings(names)
			}
		}
	}
	return names
}

// unescapeJSON undoes JSON string escapes wherever they stand in b, without parsing it.
func unescapeJSON(b []byte) []byte {
	out := make([]byte, 0, len(b))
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
	u4 := func(i int) rune {
		if i+4 > len(b) {
			return -1
		}
		v := 0
		for _, c := range b[i : i+4] {
			d := hex(c)
			if d < 0 {
				return -1
			}
			v = v<<4 | d
		}
		return rune(v)
	}
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 >= len(b) {
			out = append(out, b[i])
			continue
		}
		i++
		switch b[i] {
		case 'n':
			out = append(out, '\n')
		case 't':
			out = append(out, '\t')
		case 'r':
			out = append(out, '\r')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'u':
			r := u4(i + 1)
			if r < 0 {
				out = append(out, '\\', 'u')
				continue
			}
			i += 4
			if r >= 0xd800 && r < 0xdc00 && i+6 < len(b)+0 && i+2 < len(b) && b[i+1] == '\\' && b[i+2] == 'u' {
				if lo := u4(i + 3); lo >= 0xdc00 && lo < 0xe000 {
					r = 0x10000 + (r-0xd800)<<10 + (lo - 0xdc00)
					i += 6
				}
			}
			out = append(out, string(r)...)
		default:
			out = append(out, b[i])
		}
	}
	return out
}

// GuessLimit is the configured number of strikes that locks a secret (0: never).
func (s *Service) GuessLimit() int { return s.cfg.Secrets.GuessLimit }

// Strikes returns the strike counter (nil without a data directory).
func (s *Service) Strikes() *secretlog.Strikes { return s.strikes }

// SecretLocked reports whether a secret is locked: its strikes reached secrets.guess_limit. A
// count that cannot be read locks every secret.
func (s *Service) SecretLocked(name string) bool {
	limit := s.cfg.Secrets.GuessLimit
	if limit <= 0 || s.strikes == nil {
		return false
	}
	n, err := s.strikes.Count(name)
	return err != nil || n >= limit
}

// lockedErr is the refusal to type a locked secret.
func lockedErr(name string) error {
	return action.New(vault.CodeLocked,
		"secret "+name+" is locked: its value was found, more times than this installation allows, outside the secret's own sites or in what a tool call sent. It is not typed until an operator unlocks it",
		"Ask the user: `reya-browser secret strikes` shows the counts and `reya-browser secret unlock "+name+"` clears this one. No tool can.")
}

// strike records one strike against each name: in the count, and in the secret-use log.
func (s *Service) strike(session, site, where string, names []string) {
	now := time.Now()
	limit := s.cfg.Secrets.GuessLimit
	for _, n := range names {
		count, err := 0, error(nil)
		if s.strikes != nil {
			count, err = s.strikes.Add(n, where, now)
		}
		act := secretlog.ActionStrike
		detail := "the whole value was found " + strikeWhere(where)
		switch {
		case err != nil:
			detail += "; the count could not be written, so every secret is locked until `reya-browser secret unlock '*'`"
			s.log.Warn("the strike count could not be written", "secret", n, "err", err)
		case limit > 0 && count >= limit:
			act = secretlog.ActionLocked
			detail += fmt.Sprintf("; strike %d of %d: the secret is locked until `reya-browser secret unlock %s`", count, limit, n)
		case limit > 0:
			detail += fmt.Sprintf("; strike %d of %d", count, limit)
		default:
			detail += fmt.Sprintf("; strike %d (secrets.guess_limit is 0: nothing locks)", count)
		}
		s.logSecret(secretlog.Entry{Time: now, Action: act, Name: n, Session: session, Site: site, Detail: detail})
	}
}

func strikeWhere(where string) string {
	switch where {
	case strikeInput:
		return "in the arguments of a tool call, which was refused"
	case strikeRequest:
		return "in a request sent from outside the secret's own sites; the tab answers no more calls"
	case strikeLog:
		return "in what a page or worker outside the secret's own sites sent, received or logged; it is hidden"
	case strikeBefore:
		return "in a page that was open before the value was known to the service (in its address, in what it showed, or in what it sent or logged), where a list of guesses could have been put in advance; the result was withheld and the tab answers no more calls"
	case strikeWritten:
		return "in a name or a setting an agent gave (a session, a profile, a client, a pause reason, a site it visited); it is shown as withheld from now on"
	case strikeCookie:
		return "in the name of a cookie a request carried; a script can give a cookie any name, so a name is never one of a secret's own places; the request is hidden and the tab answers no more calls"
	}
	return "in what a tab showed outside the secret's own sites; the result was withheld and the tab answers no more calls"
}

// InputStrike records a strike for a tool call whose arguments held the values of names. Many
// values of one secret in one call are one strike.
func (s *Service) InputStrike(session string, names []string) {
	s.strike(session, "", strikeInput, names)
}

// StrictNames returns the names of the stored secrets whose whole value text holds (user names
// and one-time codes left out), or nil.
func (s *Service) StrictNames(text string) []string {
	if text == "" {
		return nil
	}
	return s.strictNames([]byte(text))
}

// UnlockSecret clears the strikes of name ("*": of every secret) for an operator, and records
// it. It returns the names cleared.
func (s *Service) UnlockSecret(name string) ([]string, error) {
	if s.strikes == nil {
		return nil, nil
	}
	cleared, err := s.strikes.Clear(name)
	for _, n := range cleared {
		s.logSecret(secretlog.Entry{Time: time.Now(), Action: secretlog.ActionUnlocked, Name: n, Detail: "an operator cleared its strikes"})
	}
	return cleared, err
}

// ---- held and struck contexts ----

func heldKey(session, tab string) string { return session + "\x00" + tab }

// noteHeld records that a tab is under the secret rules, for readers that can take no lock
// (the event bus, capture hooks).
func (rt *Session) noteHeld(tab string) {
	if tab != "" {
		rt.svc.held.Store(heldKey(rt.id, tab), struct{}{})
	}
}

// heldFast reports whether tab is known to be under the secret rules. It takes no lock and asks
// the browser nothing, so it may say no for a tab that is (one that has only just come to show
// a site a secret reached): callers that get no ask verdict.
func (rt *Session) heldFast(tab string) bool {
	_, ok := rt.svc.held.Load(heldKey(rt.id, tab))
	return ok
}

// dropHeld forgets the session's tabs.
func (rt *Session) dropHeld() {
	prefix := heldKey(rt.id, "")
	rt.svc.held.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), prefix) {
			rt.svc.held.Delete(k)
		}
		return true
	})
	rt.svc.typing.Delete(rt.id)
}

// struckState is what of a session answers nothing more (see the top of this file).
type struckState struct {
	mu    sync.Mutex
	tabs  map[string]bool
	sites map[string]bool
	loose bool // traffic that belongs to no tab
}

func (st *struckState) tab(tab string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if tab == "" || tab == swTab {
		return st.loose
	}
	return st.tabs[tab]
}

func (st *struckState) site(site string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.sites[site]
}

func (st *struckState) anySite(sites map[string]bool) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for s := range sites {
		if st.sites[s] {
			return true
		}
	}
	return false
}

func (st *struckState) mark(tab string, sites map[string]bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if tab == "" || tab == swTab {
		st.loose = true
	} else {
		if st.tabs == nil {
			st.tabs = map[string]bool{}
		}
		st.tabs[tab] = true
	}
	for s := range sites {
		if s == "" {
			continue
		}
		if st.sites == nil {
			st.sites = map[string]bool{}
		}
		st.sites[s] = true
	}
}

func (st *struckState) unmarkSites(sites ...string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range sites {
		if s == "*" {
			st.sites = nil
			return
		}
		delete(st.sites, s)
	}
}

// hideLog is the capture hooks' Hide: the entries of a struck tab are kept from agents.
func (rt *Session) hideLog(tab string) bool { return rt.struck.tab(tab) }

// withheldErr is the one error for everything withheld here. It says nothing of what was found.
func withheldErr() error {
	return action.New(vault.CodeOutputWithheld,
		"this result is withheld: a stored secret's value was found outside the secret's own sites, or this tab was closed to reads after that happened. Nothing of the tab is shown from now on, the event is recorded for the user, and repeated events lock the secret",
		vault.Hint(vault.CodeOutputWithheld))
}

// WithheldError is the error a result is replaced by when a stored value was found in a place
// that is not one of its secret's own sites.
func WithheldError() error { return withheldErr() }

// bumpStrike moves the counts on: something was withheld for what it held.
func (rt *Session) bumpStrike() {
	rt.strikeGen.Add(1)
	rt.svc.strikeGen.Add(1)
}

// StrikeGen is Session.StrikeGen over every session, for callers that do not know which
// session their work touched.
func (s *Service) StrikeGen() uint64 { return s.strikeGen.Load() }

// StrikeGen counts the strikes of this session. A caller that reads it before and after its
// work knows whether what it built must be withheld whole.
func (rt *Session) StrikeGen() uint64 { return rt.strikeGen.Load() }

// tabStruck reports whether tab answers no more calls: it was struck, or it shows a struck site
// (which strikes it).
func (b *Browser) tabStruck(ctx context.Context, tab string) bool {
	rt := b.rt
	if rt.struck.tab(tab) {
		return true
	}
	rt.struck.mu.Lock()
	none := len(rt.struck.sites) == 0
	rt.struck.mu.Unlock()
	if none || tab == "" {
		return false
	}
	sites, ok := b.tabSitesWithin(ctx, tab, guardReadTimeout)
	if !ok || !rt.struck.anySite(sites) {
		return false
	}
	rt.struck.mark(tab, nil)
	b.coverTabs(map[string]string{tab: "it showed a site where a stored secret's value was found"})
	return true
}

// TabStruck reports whether a tab of the session answers no more calls (see tabStruck).
func (b *Browser) TabStruck(ctx context.Context, tab string) bool { return b.tabStruck(ctx, tab) }

// Shown returns text that came from the page of tab as an agent may see it: masked, when no
// stored value is in it or the page is one the values found may be shown on (verdict);
// withheld otherwise, with the tab struck and a strike recorded (see the top of this file).
// Text that holds a value and belongs to no tab (tab "": a download no frame is known for) is
// judged like a place that is nobody's own: a page can start one from a frame too deep to
// place. It asks the browser for the tab's page when a value is found, so it must not be
// called with a lock held; callers that hold one use shownFast.
func (b *Browser) Shown(tab, text string) string { return b.ShownFrom(tab, nil, text) }

// ShownFrom is Shown for text whose documents are known: from are their addresses, as they
// were read together with the text (a document of a captured page, a frame of another site,
// the address a tab is listed with). An empty address stands for the page the tab shows now,
// and so does no address at all.
func (b *Browser) ShownFrom(tab string, from []string, text string) string {
	rt := b.rt
	if text == "" {
		return text
	}
	if tab != "" && rt.struck.tab(tab) {
		return withheldText
	}
	sn := rt.svc.strictSeen([]byte(text))
	if sn.names == nil {
		return rt.svc.Mask(text)
	}
	if rt.judge(tab, readPlaces(from), strikeOutput, sn) {
		return rt.svc.Mask(text)
	}
	return withheldText
}

// ShownAt is Shown for the address and the title a tab is listed with: at is that address,
// which the tab layer read together with them.
func (b *Browser) ShownAt(tab, at, text string) string {
	return b.ShownFrom(tab, listedAt(at), text)
}

// readPlaces are the places of text the page engine or the tab layer read: an address that
// is empty stands for the page the tab shows now.
func readPlaces(from []string) []string {
	if len(from) == 0 {
		return nil
	}
	out := make([]string, 0, len(from))
	for _, p := range from {
		switch rest, above := strings.CutPrefix(p, abovePlace); {
		case above && placeOrigin(rest) == "":
			p = abovePlace + unknownPlace
		case above:
		case strings.TrimSpace(p) == "":
			p = pagePlace
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// withLinked returns places with the origins the tabs linked to tab by an opener have shown,
// and the origins that sent a site among places a form nobody read in the tab (steer.go), as
// places above. The first go with every text of the tab, the others with the texts of that
// site.
func (rt *Session) withLinked(tab string, places []string) []string {
	if tab == "" || tab == swTab {
		return places
	}
	origins, known := rt.steer.of(tab)
	sites := map[string]bool{}
	for _, p := range places {
		if s, ok := siteOf(placeOrigin(p)); ok && s != "" {
			sites[s] = true
		}
	}
	posted, told := rt.steer.senders(tab, sites)
	origins, known = append(origins, posted...), known && told
	if len(origins) == 0 && known {
		return places
	}
	out := slices.Clone(places)
	for _, o := range origins {
		if p := abovePlace + o; !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if !known {
		out = append(out, abovePlace+unknownPlace)
	}
	return out
}

// shownFast is Shown for callers that hold a lock: it decides from what is already known, and
// when that is not enough withholds the text and has the tab judged on the side.
func (rt *Session) shownFast(tab, text string) string { return rt.shownFastAt(tab, "", nil, text) }

// shownFastAt is shownFast for text whose document is known (the frame that opened a dialog,
// the address a tab opened with): at is its address, "" for the page the tab shows now, and
// above the origins of the frames that hold its frame.
func (rt *Session) shownFastAt(tab, at string, above []string, text string) string {
	if text == "" {
		return text
	}
	if tab != "" && rt.struck.tab(tab) {
		return withheldText
	}
	sn := rt.svc.strictSeen([]byte(text))
	if sn.names == nil {
		return rt.svc.Mask(text)
	}
	var from []string
	if placeOrigin(at) != "" {
		from = []string{at}
	}
	if len(above) > 0 {
		if from == nil {
			from = []string{pagePlace}
		}
		for _, a := range above {
			p := abovePlace + unknownPlace
			if placeOrigin(a) != "" {
				p = abovePlace + a
			}
			if !slices.Contains(from, p) {
				from = append(from, p)
			}
		}
	}
	if tab != "" && rt.ownSeen(tab, from, sn, false) {
		return rt.svc.Mask(text)
	}
	rt.judgeLater(tab, from, strikeOutput, sn)
	return withheldText
}

// ownFast reports, from what is known without asking the browser, that values of names found
// in what came from places of tab (none: the page the tab shows now) may be labelled: the tab
// is under the secret rules and every place is one of the secrets' own. A no means "not
// known", and the caller asks verdict.
func (rt *Session) ownFast(tab string, places []string, names []string) bool {
	if !rt.heldFast(tab) || rt.judging.on(tab) {
		return false
	}
	if len(places) == 0 {
		places = []string{pagePlace}
	}
	at := make([]string, 0, len(places))
	for _, p := range places {
		if p == pagePlace {
			if p = rt.pageNow(tab); p == "" {
				return false
			}
		}
		at = append(at, p)
	}
	at = rt.withLinked(tab, at)
	sites, known := sitesOfPlaces(at)
	return known && !rt.struck.anySite(sites) && rt.ownPlaces(names, at)
}

// capturePlaces are the places of a captured event. A place that is not known, or none at
// all, is nobody's own. judged is false when the event is the agent's own doing alone (the
// navigation an agent asked for in an empty tab): the address it carries was judged as tool
// input, and what the browser adds to it (the credentials it keeps for the destination) is
// nobody's guess.
func capturePlaces(from []string) (places []string, judged bool) {
	agent := false
	for _, p := range from {
		switch {
		case p == agentPlace:
			agent = true
		case strings.TrimSpace(p) == "" || p == pagePlace:
			if !slices.Contains(places, unknownPlace) {
				places = append(places, unknownPlace)
			}
		case !slices.Contains(places, p):
			places = append(places, p)
		}
	}
	if len(places) == 0 {
		if agent {
			return nil, false
		}
		places = []string{unknownPlace}
	}
	return places, true
}

// logGuard is the capture hooks' Guard: an event or a body that holds a stored value is stored
// only when it comes from a tab under the secret rules and from places the values found may be
// shown on; otherwise it is dropped and judged. Traffic that belongs to no tab is never stored
// with a value in it: it is dropped, and judged unless it comes from a site a secret reached
// that is such a place. The places are the ones the capture tells with the event, as they
// were when it happened: a page that sends a list of guesses and moves on to another site is
// judged by where it was.
func (rt *Session) logGuard(tab string, from func() []string, raw []byte) bool {
	if rt.svc.secrets == nil {
		return false
	}
	sn := rt.svc.rawSeen(raw)
	names := sn.names
	if names == nil {
		return false
	}
	if rt.struck.tab(tab) {
		return true // hidden anyway
	}
	var at []string
	if from != nil {
		at = from()
	}
	places, judged := capturePlaces(at)
	if !judged {
		return false
	}
	if tab == "" || tab == swTab {
		// Traffic that belongs to no tab is judged by the place it runs on. When that cannot
		// be told it is nobody's own: a page can put its requests where no tab is found for
		// them (workers started by workers, many deep). On one of the secret's own sites that
		// a secret reached it is dropped and not counted, never stored with a label: a worker
		// that serves pages repeats what they ask for, and who asked is told with the page's
		// own request, not with the worker's. A label here would show, at the price of the one
		// strike that request cost, which of the guesses in it was the value.
		if sites, ok := sitesOfPlaces(places); ok && rt.reachedAll(sites) && !rt.struck.anySite(sites) && rt.ownPlaces(names, places) {
			return true
		}
	} else if rt.ownSeen(tab, places, sn, false) {
		return false
	}
	// What the log shows of a request's cookies is the text of whoever set them, and that is
	// not told: it is nobody's own, and a value found in it is never labelled.
	where := strikeLog
	if slices.Contains(places, network.CookieSetter) {
		where = strikeCookie
	}
	rt.judgeLater(tab, places, where, sn)
	return true
}

// logHolds is the network capture's Holds: whether logGuard would find a stored value in raw.
func (rt *Session) logHolds(raw []byte) bool {
	return rt.svc.secrets != nil && rt.svc.rawNames(raw) != nil
}

// reachedAll reports whether a typed secret reached every one of the sites.
func (rt *Session) reachedAll(sites map[string]bool) bool {
	if len(sites) == 0 {
		return false
	}
	for s := range sites {
		if rt.typed.hit(map[string]bool{s: true}) == "" {
			return false
		}
	}
	return true
}

// verdict judges a stored value found in what tab showed, sent or logged. from are the places
// the text came from, as addresses (the document it was read from, the document that sent a
// request, the address a response came from); none, or pagePlace among them, means the page
// the tab shows now. It returns true when the value may be shown as a label: every place is
// one of the own sites of every secret found (ownPlaces), and the tab is under the secret
// rules or comes under them now because no agent script ran on those sites. Otherwise the tab
// is struck, with the places that are not the secrets' own, and a strike is recorded; a tab
// already struck is not struck again. Verdicts of a session run one at a time, so a burst
// from one tab is one strike.
//
// A tab under the secret rules is judged like any other: what a covered tab shows after it
// was taken to another site, what a frame of another site shows inside it, and what a site
// that was sent the value shows or sends back are that site's to write, and a label there
// would say which of a list of guesses is the value.
//
// A tab that cannot be read any more (it closed, its page stopped answering, the browser is
// gone) is judged by the page it was last known to show, and is struck with a strike when none
// is known. Were nothing counted there, a page that closes or hangs its tab as it answers would
// turn every withheld result into a free answer.
func (rt *Session) verdict(tab string, from []string, where string, names []string) bool {
	rt.judging.wait(tab, 2*guardReadTimeout)
	return rt.verdictNow(tab, from, where, names)
}

// verdictNow is verdict without the wait for the verdicts asked for on the side.
func (rt *Session) verdictNow(tab string, from []string, where string, names []string) bool {
	rt.verdictMu.Lock()
	defer rt.verdictMu.Unlock()
	if rt.struck.tab(tab) {
		return false
	}
	b := rt.current()
	loose := tab == swTab || tab == "" // traffic that belongs to no tab
	if len(from) == 0 {
		from = []string{pagePlace}
	}
	var ctx context.Context
	if b != nil && !loose {
		c, cancel := context.WithTimeout(context.Background(), 2*guardReadTimeout)
		defer cancel()
		ctx = c
		if b.tabStruck(ctx, tab) {
			return false
		}
	}
	var places []string
	for _, p := range from {
		switch {
		case p == agentPlace:
			continue
		case p != pagePlace:
		case loose:
			p = unknownPlace
		default:
			p = unknownPlace
			if b != nil {
				if at, ok := b.pagePlace(ctx, tab, guardReadTimeout); ok {
					p = at
					rt.notePlace(tab, at)
				}
			}
			if p == unknownPlace {
				if at := rt.lastPlace(tab); at != "" {
					p = at
				}
			}
		}
		if !slices.Contains(places, p) {
			places = append(places, p)
		}
	}
	if len(places) == 0 {
		places = []string{unknownPlace}
	}
	places = rt.withLinked(tab, places)
	sites, sited := sitesOfPlaces(places)
	held := false
	switch {
	case loose:
		held = sited && rt.reachedAll(sites)
	case b == nil:
		held = rt.heldFast(tab)
	default:
		held = rt.heldFast(tab)
		if !held {
			if on, err := b.secretRules(ctx, tab); err == nil && on {
				held = true
			}
		}
	}
	if sited && !rt.struck.anySite(sites) && rt.ownPlaces(names, places) && (held || rt.taint.hit(sites) == "") {
		if !held {
			rt.typed.addWhy(sites, nil, "it showed a stored secret it is allowed to hold")
			if !loose && b != nil {
				b.coverTabs(map[string]string{tab: "it showed a stored secret"})
			}
		}
		return true
	}
	// The sites struck are the ones that are not the secrets' own; when all of them are (an
	// agent's script ran there), all of them.
	var bad []string
	for _, p := range places {
		if !rt.ownPlaces(names, []string{p}) {
			bad = append(bad, p)
		}
	}
	if len(bad) > 0 {
		sites, _ = sitesOfPlaces(bad)
	}
	rt.struck.mark(tab, sites)
	rt.bumpStrike()
	if len(sites) > 0 {
		rt.typed.addWhy(sites, nil, "a stored secret's value was found there")
	}
	if !loose && b != nil {
		b.coverTabs(map[string]string{tab: "a stored secret's value was found in it"})
	}
	rt.saveTyped()
	first := ""
	for s := range sites {
		if first == "" || s < first {
			first = s
		}
	}
	if first == "" && (where == strikeBefore || where == strikeCookie) {
		// No site is struck for a page from before a value, or for a cookie's name on the
		// secret's own site: the log names the page's site, or the one the request went to.
		for _, p := range places {
			if s, ok := siteOf(placeOrigin(p)); ok && s != "" && !strings.HasPrefix(p, abovePlace) {
				first = s
				break
			}
		}
	}
	rt.svc.strike(rt.name, first, where, names)
	return false
}

// ---- a secret's own sites ----

// Places that are not addresses.
const (
	// pagePlace stands for the page a tab shows at the moment it is judged.
	pagePlace = "page:"
	// agentPlace stands for a place that is the agent's own doing (the empty page of a tab
	// the agent opened and ran no script in, from which only the agent's own navigation is
	// sent): what an agent sends is judged where it sends it, as tool input.
	agentPlace = "agent:"
	// unknownPlace stands for a place that cannot be told. It is nobody's own.
	unknownPlace = "unknown:"
	// abovePlace marks a place a text did not come from, but whose document could send the
	// one it came from anywhere: a document that holds the frame the text was read in, a
	// window linked to the tab by an opener (steer.go). The address follows the mark. Such a
	// place has to be one the secret may be shown under: one of its own sites, or one it may
	// be typed inside (the frames allowed above its field).
	abovePlace = "above:"
)

// placeOrigin returns the origin (scheme, host and port as written) of a place given as an
// origin or an address, "" when it has none that a site can be told from. A WebSocket's
// address counts with the page origin of the same host.
func placeOrigin(p string) string {
	p = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p), abovePlace))
	if len(p) > 5 && strings.EqualFold(p[:5], "blob:") {
		p = p[5:]
	}
	switch {
	case len(p) > 6 && strings.EqualFold(p[:6], "wss://"):
		p = "https://" + p[6:]
	case len(p) > 5 && strings.EqualFold(p[:5], "ws://"):
		p = "http://" + p[5:]
	}
	return originOf(p)
}

// sitesOfPlaces returns the sites of places. ok is false when there is none, or one of them
// has no site.
func sitesOfPlaces(places []string) (map[string]bool, bool) {
	if len(places) == 0 {
		return nil, false
	}
	sites := map[string]bool{}
	ok := true
	for _, p := range places {
		o := placeOrigin(p)
		s, known := siteOf(o)
		if o == "" || !known || s == "" {
			ok = false
			continue
		}
		sites[s] = true
	}
	return sites, ok && len(sites) > 0
}

// typedOn records, by secret name, the sites the service typed the secret on: the site of the
// frame that holds the field. Names and sites only, never a value.
type typedOn struct {
	mu sync.Mutex
	m  map[string]map[string]bool // name -> sites
}

func (t *typedOn) add(name, site string) bool {
	if name == "" || site == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]map[string]bool{}
	}
	if t.m[name] == nil {
		t.m[name] = map[string]bool{}
	}
	if t.m[name][site] {
		return false
	}
	t.m[name][site] = true
	return true
}

func (t *typedOn) has(name, site string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[name][site]
}

// names returns the secrets typed on site, sorted.
func (t *typedOn) names(site string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for n, sites := range t.m {
		if sites[site] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// noteTypedOn records that the secret name is being typed into a field whose frame chain is
// origins (the field's own frame first).
func (rt *Session) noteTypedOn(name string, origins []string) {
	if len(origins) == 0 {
		return
	}
	if s, ok := siteOf(origins[0]); ok && rt.typedNames.add(name, s) {
		rt.saveTyped()
	}
}

// ownPlaces reports whether every place is on the own sites of every one of the secrets: the
// places a value of theirs may be shown as a label. A secret's own sites are the ones its scope
// names (an origin its domain patterns match). A secret allowed on every site names none: its
// own sites are the ones the service typed it on, in this session or an earlier one of a kept
// profile. No place is nobody's own.
//
// A secret this session was not given (a host secret of another session, or a value that was
// forgotten or deleted and is still masked) has its own sites all the same: its site showing it
// is no guess. That holds only for values nobody can find by guessing (inEveryScope).
func (rt *Session) ownPlaces(names []string, places []string) bool {
	if len(places) == 0 || len(names) == 0 {
		return false
	}
	src := rt.svc.secrets
	if src == nil {
		return false
	}
	for _, n := range names {
		in := func(k vault.KnownScope) bool { return rt.inScope(n, k, places) }
		if d, embed, ok := src.scope(rt.name, n); ok {
			if !in(vault.KnownScope{Domains: d, Embed: embed}) {
				return false
			}
		} else if !inEveryScope(src.known(n), true, in) {
			return false
		}
	}
	return true
}

// inScope reports whether every place is one of the own sites the scope k gives the secret n.
func (rt *Session) inScope(n string, k vault.KnownScope, places []string) bool {
	every := anySite(k.Domains)
	for _, pl := range places {
		origin := placeOrigin(pl)
		if origin == "" {
			return false
		}
		if every {
			if s, ok := siteOf(origin); !ok || s == "" || !rt.typedNames.has(n, s) {
				return false
			}
			continue
		}
		o, err := vault.ParseOrigin(origin)
		if err != nil {
			return false
		}
		if matchPatterns(k.Domains, o) == vault.Matched {
			continue
		}
		// A place above the text's own may also be one the secret is typed inside.
		if !strings.HasPrefix(pl, abovePlace) || matchPatterns(k.Embed, o) != vault.Matched {
			return false
		}
	}
	return true
}

// notePlace remembers the page a tab was last read to show, for a verdict made when the tab
// can no longer be read.
func (rt *Session) notePlace(tab, at string) { rt.places.Store(tab, at) }

func (rt *Session) lastPlace(tab string) string {
	if v, ok := rt.places.Load(tab); ok {
		return v.(string)
	}
	return rt.pageNow(tab)
}

// ---- the typing window ----

// While a secret is being typed, and for typingGrace after the action that typed it, what the
// session's pages send and log is kept from agents (as under a private pause): a page that
// sends what a field holds on every key, or logs it, would otherwise show the value's starts in
// the network log, the console and the event stream. The rule is by time alone: nothing is
// compared with the value. One kind of request stays in the network log: the one that loads a
// tab's own page (a form sent by the call that typed, a link followed), which a page does not
// make on every key. A page that sends or shows part of a value later is not covered by the
// rule (docs/secrets.md, What never reaches the model).
const (
	typingGrace = time.Second
	typingMax   = 2 * time.Minute
)

// typingOpen opens the window: a secret is about to be typed.
func (rt *Session) typingOpen() {
	rt.typingUntil.Store(time.Now().Add(typingMax).UnixNano())
	rt.svc.typing.Store(rt.id, &rt.typingUntil)
}

// TypingDone closes the window typingGrace from now, if one is open: the action that typed has
// returned.
func (rt *Session) TypingDone() {
	if u := rt.typingUntil.Load(); u != 0 {
		if end := time.Now().Add(typingGrace).UnixNano(); end < u {
			rt.typingUntil.Store(end)
		}
	}
}

func (rt *Session) typingNow() bool {
	u := rt.typingUntil.Load()
	return u != 0 && time.Now().UnixNano() < u
}

// typingNow is the same for the event bus, which knows a session by its id and takes no lock.
func (s *Service) typingNow(session string) bool {
	v, ok := s.typing.Load(session)
	if !ok {
		return false
	}
	u := v.(*atomic.Int64).Load()
	return u != 0 && time.Now().UnixNano() < u
}

// ---- the gate's helpers ----

// RawNames is StrictNames for text that carries JSON (an encoded result, the arguments of a
// call): it is also looked at with its string escapes undone.
func (s *Service) RawNames(raw []byte) []string {
	if len(raw) == 0 || s.secrets == nil {
		return nil
	}
	return s.rawNames(raw)
}

// Judge decides about stored values found in raw, the encoded result a call on tab is about
// to return: true when they may be shown as labels (the tab's page is one of the secrets' own
// places, and is not from before one of the values: judge), false when the result must be
// withheld (the tab is struck, now or before). With no tab to judge by, or no value, the
// result is returned.
func (b *Browser) Judge(tab string, raw []byte) bool {
	if tab == "" || len(raw) == 0 || b.rt.svc.secrets == nil {
		return true
	}
	sn := b.rt.svc.rawSeen(raw)
	if len(sn.names) == 0 {
		return true
	}
	if b.rt.struck.tab(tab) {
		return false
	}
	return b.rt.judge(tab, nil, strikeOutput, sn)
}

// listedAt is the place of the address a tab is listed with: that address itself. An address
// that names no site stands for the tab's page.
func listedAt(u string) []string {
	if placeOrigin(u) == "" {
		return nil
	}
	return []string{u}
}

// titleAt is the address the title a tab is listed with is judged by: the one the browser
// told the title with (tabs.TabInfo.TitleAt), which for a moment after a page arrives is not
// the address the tab is listed with. A title judged by the tab's address then would be the
// last page's title held against the next page, or the next page's passed off as the last's.
func titleAt(t tabs.TabInfo) string {
	if t.TitleAt != "" {
		return t.TitleAt
	}
	return t.URL
}

// listedSeen judges what the address and the title a tab is listed with hold, each by the
// address it was told with, and reports whether all of it may be shown as labels. held are
// the texts of the two that hold a stored value.
func (rt *Session) listedSeen(t tabs.TabInfo) (held []string, ok bool) {
	for _, s := range []string{t.URL, t.Title} {
		if s != "" && rt.svc.strictNames([]byte(s)) != nil {
			held = append(held, s)
		}
	}
	// Told together, the two are one text with one verdict.
	parts := [][2]string{{t.URL + "\n" + t.Title, t.URL}}
	if at := titleAt(t); !sameAddress(at, t.URL) {
		parts = [][2]string{{t.URL, t.URL}, {t.Title, at}}
	}
	ok = true
	for _, p := range parts {
		if sn := rt.svc.strictSeen([]byte(p[0])); sn.names != nil && !rt.judge(t.ID, listedAt(p[1]), strikeOutput, sn) {
			ok = false
		}
	}
	return held, ok
}

// SweepTabs judges every open tab by what its own address and title hold: a result may list
// them, whatever tab the call was for.
func (b *Browser) SweepTabs() {
	rt := b.rt
	if rt.svc.secrets == nil {
		return
	}
	for _, t := range b.Tabs.List().Tabs {
		if (t.URL == "" && t.Title == "") || rt.struck.tab(t.ID) {
			continue
		}
		rt.listedSeen(t)
	}
}

// HeldTabTexts returns the address and the title of every open tab but skip that hold a stored
// value. A result may list the session's tabs whatever tab the call was for; each tab is
// judged by its own address and title (as SweepTabs does), so what another tab is listed with
// is not held against the tab the call was for. shown are the texts of the tabs that may show
// the value as a label. struck are those of the tabs that were struck, for that or for
// anything else: they were counted against their own tab, once, and a result that lists such
// a tab is withheld whole while the tab is open (StruckOpen).
func (b *Browser) HeldTabTexts(skip string) (shown, struck []string) {
	rt := b.rt
	if rt.svc.secrets == nil {
		return nil, nil
	}
	for _, t := range b.Tabs.List().Tabs {
		if t.ID == skip {
			continue
		}
		if !rt.struck.tab(t.ID) {
			if held, ok := rt.listedSeen(t); ok {
				shown = append(shown, held...)
				continue
			}
		}
		for _, s := range []string{t.URL, t.Title} {
			if s != "" && rt.svc.strictNames([]byte(s)) != nil {
				struck = append(struck, s)
			}
		}
	}
	return shown, struck
}

// StruckOpen reports whether a struck tab of the session is still open: until it is closed, its
// address and title could be in any list of tabs.
func (b *Browser) StruckOpen() bool {
	rt := b.rt
	rt.struck.mu.Lock()
	n := len(rt.struck.tabs)
	rt.struck.mu.Unlock()
	if n == 0 {
		return false
	}
	for _, t := range b.Tabs.List().Tabs {
		if rt.struck.tab(t.ID) {
			return true
		}
	}
	return false
}

// SweepAll is SweepTabs for every running session, and reports whether a struck tab is open in
// any: for results that are not about one session.
func (s *Service) SweepAll() (struckOpen bool) {
	s.mu.Lock()
	rts := make([]*Session, 0, len(s.sessions))
	for _, rt := range s.sessions {
		rts = append(rts, rt)
	}
	s.mu.Unlock()
	for _, rt := range rts {
		if b := rt.current(); b != nil {
			b.SweepTabs()
			struckOpen = struckOpen || b.StruckOpen()
			b.CloseStruck()
		}
	}
	return struckOpen
}

// CloseStruck closes the session's struck tabs that are still open, so that nothing lists them
// any more. A verdict made inside a call leaves the closing to the end of the call (the page
// engine is still at work in the tab); one made on the side closes the tab itself.
func (b *Browser) CloseStruck() {
	rt := b.rt
	rt.struck.mu.Lock()
	n := len(rt.struck.tabs)
	rt.struck.mu.Unlock()
	if n == 0 {
		return
	}
	for _, t := range b.Tabs.List().Tabs {
		if !rt.struck.tab(t.ID) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := b.Tabs.CloseTab(ctx, t.ID, false); err != nil {
			rt.svc.log.Debug("a struck tab could not be closed", "tab", t.ID, "err", err)
		}
		cancel()
	}
}

// judgeLater is verdict for callers that cannot wait for it (they hold a lock, or run as the
// browser tells what a page does): the verdict is given on the side, and the tab, if it was
// struck, is closed there. Until it is in, the tab counts as being judged (judging): nothing
// of it is labelled on what is already known, and a verdict asked for directly waits. A value
// in what a page sends is found as the request leaves, before the page it asks for exists;
// what that page then shows is not labelled ahead of the verdict on the request.
func (rt *Session) judgeLater(tab string, from []string, where string, sn seen) {
	rt.judging.begin(tab)
	go func() {
		own := func() bool {
			defer rt.judging.end(tab)
			return rt.judgeNow(tab, from, where, sn)
		}()
		if own {
			return
		}
		if b := rt.current(); b != nil {
			b.CloseStruck()
		}
	}()
}

// judging counts, by tab, the verdicts asked for on the side that are not in yet.
type judging struct {
	mu   sync.Mutex
	n    map[string]int
	idle map[string]chan struct{} // closed when the tab's count is back to none
}

func (j *judging) begin(tab string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.n == nil {
		j.n, j.idle = map[string]int{}, map[string]chan struct{}{}
	}
	if j.n[tab] == 0 {
		j.idle[tab] = make(chan struct{})
	}
	j.n[tab]++
}

func (j *judging) end(tab string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.n[tab]--; j.n[tab] <= 0 {
		delete(j.n, tab)
		if ch := j.idle[tab]; ch != nil {
			close(ch)
			delete(j.idle, tab)
		}
	}
}

// on reports whether a verdict on tab is waited for.
func (j *judging) on(tab string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.n[tab] > 0
}

// wait returns when no verdict on tab is waited for, or after d.
func (j *judging) wait(tab string, d time.Duration) {
	j.mu.Lock()
	ch := j.idle[tab]
	j.mu.Unlock()
	if ch == nil {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	}
}
