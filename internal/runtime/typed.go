package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Secret sites: the sites a secret was typed on (secrets.eval_guard).
//
// A value typed into a page does not stay in the field it was typed into. A form sent with GET
// puts it in the next page's address; pages keep drafts of their forms in session or local
// storage, IndexedDB, cookies or window.name; servers echo it back. Script on any later page of
// the site can read it there and return it in a form no masker recognises. So, with the site
// rule (the default), the evaluate guard is keyed to the site and the session, not to the
// document the value was typed into:
//
//   - A site holds a secret from the moment a secret is typed on it (into a field of a frame of
//     the site, or of a frame under it: every site of the field's frame chain), by fill, act
//     type, a one-time code or a prompt answer; and from the moment the session is seen to send
//     a known value to it (a request whose address or body holds one) or shows it in a tab's
//     address, title or history state.
//   - It holds it for the rest of the session. Every tab that is on such a site or can reach one
//     (reach.go: its frames, and the tabs linked to it by an opener) is guarded: no eval, no
//     selector that tests what elements hold, no response-changing route, no copy, cut or drag
//     of selected text (see ClipboardGuard).
//   - A kept profile stores its sites beside it (secretSitesFile, no values), and its later
//     sessions start with them, since the site's storage still holds what it kept. An operator
//     sees and clears them with `reya-browser profile secret-sites`. A throwaway profile's
//     storage goes with it, and so do its sites.
//
// A site is a registrable domain (siteOf), the unit of reach and of the scripted-site marks:
// subdomains share cookies set for the domain and can reach each other's documents.
//
// With secrets.eval_guard = document, the sites are still recorded (and stored), but the
// evaluate guard follows only the documents and history entries that hold a secret (guard.go).

// secretSitesFile holds a kept profile's secret sites, beside it.
const secretSitesFile = "secret-sites.json"

// Values of secrets.eval_guard.
const (
	EvalGuardSite     = "site"
	EvalGuardDocument = "document"
)

// siteRule reports whether the evaluate guard is keyed to sites (the default).
func (s *Service) siteRule() bool { return s.cfg.Secrets.EvalGuard != EvalGuardDocument }

// noteTyped records that a secret is typed on sites (none known: every site).
func (rt *Session) noteTyped(sites map[string]bool) {
	rt.markTypedSince()
	rt.typedHere.Store(true)
	if len(sites) == 0 {
		rt.typed.setAllWhy("a secret was typed in a frame whose site could not be told")
		return
	}
	rt.typed.addWhy(sites, nil, "a secret was typed there")
}

// markTypedSince notes the moment the session's first secret is about to be typed.
func (rt *Session) markTypedSince() {
	if rt.typedSince.Load() == nil {
		now := time.Now()
		rt.typedSince.CompareAndSwap(nil, &now)
	}
}

// heldSince returns the moment from which a page of the session may hold a typed secret: when
// its first secret was about to be typed. It is the zero time when the session's profile brought
// secret sites along, or when the moment is not known.
func (rt *Session) heldSince() time.Time {
	if t := rt.typedSince.Load(); t != nil && !rt.typedCarried.Load() {
		return *t
	}
	return time.Time{}
}

// holdsTyped reports whether the session has typed a secret, or its profile carries sites that
// held one.
func (rt *Session) holdsTyped() bool { return rt.typedHere.Load() || !rt.typed.empty() }

// observeRequest is the recorder's request hook: a request whose address, headers (Referer,
// Cookie, Authorization, the page's own) or body holds a known value takes the value to the
// request's site, which then holds the secret; so does a WebSocket's address, handshake or a
// message sent over it. Redirect hops are requests of their own, so a redirect whose Location
// carries a value covers the site it leads to.
//
// A request that carries a stored value is also judged by where it comes from (strike.go):
// what the sending document wrote (the address, its headers, the body) by that document and,
// for a redirected request, the address that redirected it; the cookies by the address they go
// to, whose own they are. A request from a place that is not the secret's own is a guess sent
// out, or a value that reached that place unseen. One-time codes and user names are not looked
// for there.
func (rt *Session) observeRequest(q network.RequestSeen) {
	// A form nobody read that loads a document: what the site it goes to shows in the tab
	// from now on may repeat it, so its senders go with that site's texts there (steer.go).
	if q.Document && q.BodyUnknown && q.Tab != "" && q.Tab != swTab {
		if site, ok := siteOf(q.URL); ok && site != "" {
			if len(q.From) == 0 {
				rt.steer.form(q.Tab, site, "")
			}
			for _, p := range q.From {
				rt.steer.form(q.Tab, site, placeOrigin(p))
			}
		}
	}
	// A request that loads a page's document: the document counts from when its request was
	// sent, not from when the answer came (stale.go).
	if q.Document && q.Loader != "" && q.Frame != "" {
		if v, ok := rt.live.Load(target.ID(q.Frame)); ok {
			if d := v.(*liveTarget).doc; d != nil {
				d.requested(q.Loader, q.Stamp)
			}
		}
	}
	holds, sent, cookies := rt.requestSeen(q)
	judge := func(sn seen, from []string, where string) {
		if len(sn.names) == 0 || rt.struck.tab(q.Tab) {
			return
		}
		places, judged := capturePlaces(from)
		if !judged {
			return
		}
		if q.Tab != "" && q.Tab != swTab && rt.ownSeen(q.Tab, places, sn, where == strikeRequest) {
			return
		}
		rt.judgeLater(q.Tab, places, where, sn)
	}
	// What the sending document wrote is judged with the document's age too: a request sent
	// by a document from before a value (or into a tab a window from before it can send
	// anywhere) that holds the value is a guess written in advance and sent on. The cookies
	// are the browser's to add, whoever sends: they are judged by place alone. What the
	// capture's guard dropped was judged there (logGuard), by the same places: it is not
	// judged twice, but where it went is noted below all the same.
	if !q.Dropped {
		judge(sent, q.From, strikeRequest)
		judge(cookies, []string{q.URL}, strikeLog)
	}
	if !holds || !rt.holdsTyped() {
		return
	}
	if s, ok := siteOf(q.URL); ok && s != "" {
		rt.typed.addWhy(map[string]bool{s: true}, nil, "the session sent a secret there")
	}
}

// requestHolds reports whether a request carries a known value in a form masking recognises,
// and the names of the stored secrets (user names left out) whose values it carries: in what
// the sender wrote (names) and in its cookies (cookieNames). Header values are checked as sent
// and percent-decoded; a body as sent and, when it is gzip or deflate, decompressed. Raw
// deflate has no header to tell it by, so it is tried on every body here, named by
// Content-Encoding or not: a body that is none decompresses to nothing that holds a value. A
// compressed body too large to decompress is looked at by nobody, so it counts as holding a
// value: the site it goes to is one a secret reached.
func (rt *Session) requestHolds(q network.RequestSeen) (held bool, names, cookieNames []string) {
	held, sent, cookies := rt.requestSeen(q)
	return held, sent.names, cookies.names
}

// requestSeen is requestHolds that also tells from which count each value found is known.
func (rt *Session) requestSeen(q network.RequestSeen) (held bool, names, cookieNames seen) {
	into := &names
	look := func(b []byte) {
		if len(b) == 0 {
			return
		}
		if !bytes.Equal(rt.svc.MaskBytes(b), b) {
			held = true
			*into = into.with(rt.svc.strictSeen(b))
		}
	}
	holds := func(s string) {
		if s == "" {
			return
		}
		look([]byte(s))
		if d, err := url.QueryUnescape(s); err == nil && d != s {
			look([]byte(d))
		}
		if d, err := url.PathUnescape(s); err == nil && d != s {
			look([]byte(d))
		}
	}
	holds(q.URL)
	for _, h := range q.Headers {
		into = &names
		if strings.EqualFold(h.Name, "cookie") {
			into = &cookieNames
		}
		holds(h.Value)
	}
	into = &names
	if len(q.Body) == 0 {
		return held, names, cookieNames
	}
	look(q.Body)
	// A body the page compressed itself is looked at decompressed.
	enc := ""
	for _, h := range q.Headers {
		if strings.EqualFold(h.Name, "content-encoding") {
			enc = h.Value
		}
	}
	in, _, ok := network.Inflate(q.Body, enc, 0)
	if !ok {
		in, _, ok = network.Inflate(q.Body, "deflate", 0)
	}
	if ok {
		look(in)
	} else if network.InflatesPast(q.Body, enc, 0) {
		held = true
	}
	return held, names, cookieNames
}

// noteHeldTabs covers the tabs whose address or title holds a known value, and the tabs ever
// linked to tab whose history state does (read in an isolated world, which the page cannot see),
// with their sites. It returns false when such a state could not be read.
func (b *Browser) noteHeldTabs(ctx context.Context, tab string) bool {
	rt := b.rt
	held := map[string]string{}
	defer func() { b.coverTabs(held) }()
	for _, t := range b.Tabs.List().Tabs {
		if rt.svc.Mask(t.URL) == t.URL && rt.svc.Mask(t.Title) == t.Title {
			continue
		}
		// A stored value in the address or title is judged like one in the page, by the
		// address it is listed with (strike.go): the tab is covered here only when that
		// allows it.
		if _, ok := rt.listedSeen(t); !ok {
			continue
		}
		held[t.ID] = "it showed a secret in its address or title"
		if s, ok := siteOf(t.URL); ok && s != "" {
			rt.typed.addWhy(map[string]bool{s: true}, nil, "a tab showed a secret in its address or title")
		}
	}
	ok := true
	for _, t := range b.coverGroup(tab) {
		st, err := b.historyState(ctx, t)
		if err != nil {
			ok = false
			continue
		}
		if st == "" || rt.svc.Mask(st) == st {
			continue
		}
		if sn := rt.svc.strictSeen([]byte(st)); len(sn.names) > 0 && !rt.judge(t, nil, strikeOutput, sn) {
			continue
		}
		held[t] = "it kept a secret in its history state"
		if u := b.tabURL(t); u != "" {
			if s, sok := siteOf(u); sok && s != "" {
				rt.typed.addWhy(map[string]bool{s: true}, nil, "a tab kept a secret in its history state")
				continue
			}
		}
		ok = false
	}
	return ok
}

// tabURL returns the address of a tab as the tab layer last saw it.
func (b *Browser) tabURL(tab string) string {
	for _, t := range b.Tabs.List().Tabs {
		if t.ID == tab {
			return t.URL
		}
	}
	return ""
}

// maxStateChars bounds the history state read for the guard.
const maxStateChars = 1 << 20

// historyState returns a tab's history.state as JSON ("" for none), read in an isolated world
// of its main frame. A tab with a dialog open cannot answer: that is an error.
func (b *Browser) historyState(ctx context.Context, tab string) (string, error) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return "", nil // the tab is gone
	}
	if b.Tabs.Blocked(tab) != nil {
		return "", errBlocked
	}
	if b.inst.Worlds == nil {
		return "", errBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, frameReadTimeout)
	defer cancel()
	ro, err := b.inst.Worlds.Call(ctx, tg.Session(), cdproto.FrameID(""),
		`function(n){try{const s=history.state;if(s===null||s===undefined)return '';const j=JSON.stringify(s);return typeof j==='string'?j.slice(0,n):String(s).slice(0,n)}catch(e){return '?'}}`,
		[]any{maxStateChars}, worlds.CallOptions{ReturnByValue: true})
	if err != nil {
		return "", err
	}
	if ro == nil {
		return "", errBlocked
	}
	var s string
	if err := json.Unmarshal(ro.Value, &s); err != nil {
		return "", err
	}
	if s == "?" {
		return "", errBlocked // a state that cannot be turned into text cannot be checked
	}
	return s, nil
}

var errBlocked = errors.New("the page could not be read")

// typedGuard is the site rule of the evaluate guard: it refuses script on a covered tab (one
// that has held a secret, cover.go), and on a tab that is on, or linked by an opener to a tab on,
// a site that held a secret in this session (or in an earlier session of its kept profile).
// Unsure means refused.
func (b *Browser) typedGuard(ctx context.Context, tab string) error {
	rt := b.rt
	if !rt.holdsTyped() && !b.anyCovered() {
		return nil
	}
	if !b.noteHeldTabs(ctx, tab) {
		return siteBlocked("")
	}
	return b.coverAtGuard(ctx, tab)
}

// siteBlocked is the refusal of the site rule for site ("" when the tab's sites could not be
// told, "*" when every site holds a secret).
func siteBlocked(site string) error {
	var why string
	switch site {
	case "":
		why = "a secret was typed in this session, and this tab's sites could not be told, so scripts are refused here"
	case "*":
		why = "a secret was typed in this session on a site that could not be told, so scripts are refused on every tab for the rest of the session"
	default:
		why = "a secret reached " + site + " in this session (or an earlier session of this profile), and this tab is on that site or linked to a tab on it (a frame of it, or a tab linked by an opener), so scripts are refused here for the rest of the session"
	}
	return action.New(vault.CodeEvaluateBlocked, why,
		"The block lasts for the session because the site's pages and storage may keep the value. "+
			"Here, snapshot, read (once no field holds the secret), refs from a snapshot, role= and text= targets, click, fill and wait still work. "+
			"For scripts, open a new tab with tabs(action=new) on a site no secret has reached, or use a new session.")
}

// ClipboardGuard is the page engine's guard for input that moves text through the clipboard or
// by dragging. op is copy, cut, drag or paste.
//
//   - copy, cut and drag (of selected text or a form field) are refused on a tab where script is
//     refused (EvaluateGuard): they would move a value the page holds out of the guard's reach.
//   - paste is refused in a session that has typed a secret (or whose profile carries sites
//     that held one), on every tab, since what the clipboard holds cannot be told; and in every
//     headed session, whose clipboard is the person's own and may hold a secret they copied.
func (rt *Session) ClipboardGuard(tab string) func(context.Context, string) error {
	return func(ctx context.Context, op string) error {
		if op == "paste" {
			switch {
			case rt.holdsTyped():
				return action.New(vault.CodeEvaluateBlocked,
					"a secret was typed in this session, so pasting is refused: the clipboard may hold it",
					"Type the text with fill or act type instead.")
			case !rt.headless:
				return action.New(vault.CodeEvaluateBlocked,
					"this session has a window, and its clipboard is the user's own, so pasting is refused: it may hold a secret",
					"Type the text with fill or act type instead.")
			}
			return nil
		}
		b := rt.current()
		if b == nil {
			return action.New(session.CodeCrashed, "the session has no running browser", "Retry in a moment.")
		}
		gerr := b.EvaluateGuard(ctx, tab)
		if gerr == nil {
			return nil
		}
		what := map[string]string{"copy": "copying", "cut": "cutting", "drag": "dragging selected text or a form field"}[op]
		if what == "" {
			what = op
		}
		reason := action.AsError(gerr).Message
		return action.New(vault.CodeEvaluateBlocked,
			what+" is refused: "+reason+"; the clipboard or a drop could carry the secret out of it",
			"Use click, fill and act type; to move text, type it with fill.")
	}
}

// ---- kept profiles ----

// loadTyped reads a kept profile's secret sites into the session and keeps them written there
// from now on. It returns a function that stops the writing, for when the session lets go of
// the profile.
func (s *Service) loadTyped(rt *Session, b *profile.Binding) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	data, err := b.ReadState(secretSitesFile)
	if err != nil {
		return nil, err
	}
	d, err := parseSitesDoc(data, "secret-sites")
	if err != nil {
		return nil, action.Wrap(err, session.CodeConfigInvalid, err.Error(),
			"Ask the user to clear the profile's secret sites with `reya-browser profile secret-sites "+b.Name()+" --clear '*'`.")
	}
	struck := map[string]bool{}
	for k, e := range d.Sites {
		if e.Struck {
			struck[k] = true
		}
		for _, n := range e.Typed {
			rt.typedNames.add(n, k)
		}
		d.Sites[k] = marksSite{} // only the sites are kept
	}
	if len(struck) > 0 {
		rt.struck.mu.Lock()
		rt.struck.sites = struck
		rt.struck.mu.Unlock()
	}
	rt.typed.load(d)
	if len(d.Sites) > 0 || !rt.typed.empty() {
		rt.typedCarried.Store(true)
	}
	rt.typedStore.mu.Lock()
	rt.typedStore.b = b
	rt.typedStore.mu.Unlock()
	rt.typed.setChanged(rt.typedChanged)
	return func() {
		rt.typedStore.mu.Lock()
		rt.typedStore.b = nil
		rt.typedStore.mu.Unlock()
	}, nil
}

// saveTyped writes the session's secret sites beside its profile: the sites, and for each the
// names of the secrets typed there. Never a value.
func (rt *Session) saveTyped() {
	rt.typedStore.mu.Lock()
	defer rt.typedStore.mu.Unlock()
	b := rt.typedStore.b
	if b == nil {
		return
	}
	sites, all := rt.typed.list()
	d := marksDoc{Version: 1, All: all, Sites: map[string]marksSite{}}
	for _, s := range sites {
		d.Sites[s] = marksSite{Struck: rt.struck.site(s), Typed: rt.typedNames.names(s)}
	}
	var err error
	if !d.All && len(d.Sites) == 0 {
		err = b.RemoveState(secretSitesFile)
	} else {
		var raw []byte
		if raw, err = d.encode(); err == nil {
			err = b.WriteState(secretSitesFile, raw)
		}
	}
	if err != nil {
		rt.svc.log.Warn("could not store the profile's secret sites", "session", rt.id, "err", err)
		rt.typedStore.failed = err.Error()
	}
}

// typedNotice returns, once, a notice about secret sites that could not be written beside the
// profile.
func (rt *Session) typedNotice() *action.Notice {
	rt.typedStore.mu.Lock()
	defer rt.typedStore.mu.Unlock()
	if rt.typedStore.failed == "" {
		return nil
	}
	n := &action.Notice{Type: "secret.sites_unsaved", Text: rt.svc.Mask(
		"the sites a secret was typed on could not be written beside the profile (" + rt.typedStore.failed +
			"); the profile's next session may allow scripts there. Tell the user.")}
	rt.typedStore.failed = ""
	return n
}

// SecretSites returns the sites that held a secret in the session ("*" first when every site
// does).
func (rt *Session) SecretSites() []string {
	sites, all := rt.typed.list()
	if all {
		return append([]string{"*"}, sites...)
	}
	return sites
}

// ProfileSiteState names the state files kept beside a profile about the sites in its data (the
// scripted-site marks and the secret sites): a copy of the profile's data must take them along.
func ProfileSiteState() []string { return []string{scriptedFile, secretSitesFile} }

// ListSecretSites returns the secret sites stored beside a kept profile that no session holds,
// for an operator ("*" first when every site is listed).
func ListSecretSites(store *profile.Store, profileName string) ([]string, error) {
	b, err := store.Acquire(profileName, "operator")
	if err != nil {
		return nil, err
	}
	defer b.Release()
	data, err := b.ReadState(secretSitesFile)
	if err != nil {
		return nil, err
	}
	d, err := parseSitesDoc(data, "secret-sites")
	if err != nil {
		return nil, err
	}
	var t taintSet
	t.load(d)
	sites, all := t.list()
	if all {
		sites = append([]string{"*"}, sites...)
	}
	return sites, nil
}

// ClearSecretSites removes sites ("*" for all of them) from the secret sites of a kept profile
// that no session holds, for an operator: never an agent's tool. A file that cannot be read is
// replaced only with "*".
func ClearSecretSites(store *profile.Store, profileName string, sites ...string) (UnmarkReport, error) {
	return clearSitesFile(store, profileName, secretSitesFile, "secret-sites", sites...)
}
