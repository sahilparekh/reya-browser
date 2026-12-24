package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// SecretSegment is one piece of expanded text: a literal, or a secret value to type in one go.
// Value is a private copy; wipe it with [WipeSecretSegments] when done.
type SecretSegment struct {
	Literal string
	Name    string
	Secret  bool
	Value   []byte
	// Kind is page.SecretCode for a one-time code, another word for another known kind, ""
	// when the source does not know.
	Kind string
}

// WipeSecretSegments zeroes the secret values of segs.
func WipeSecretSegments(segs []SecretSegment) {
	for i := range segs {
		clear(segs[i].Value)
		segs[i].Value = nil
	}
}

// SecretSource resolves <secret>NAME</secret> placeholders for sessions and masks the values it
// holds. The built-in vault is the only source today; adapters reach secrets only through this
// interface, so another source can be added without touching them. A source never returns a value
// through anything but Expand.
type SecretSource interface {
	// Expand resolves the placeholders in text for one use: the session, the tab and the frame
	// chain of the field the text lands in (its own frame first). Every placeholder is checked
	// against its secret's scope and audited by name. Text without placeholders comes back as one
	// literal segment.
	Expand(ctx context.Context, u vault.Use, text string) ([]SecretSegment, error)
	// Knows reports whether the source holds name for a session (by session name).
	Knows(session, name string) bool
	// List returns the metadata of the secrets a session may use, never values.
	List(session string) []vault.Meta
	// Describe returns one secret's metadata.
	Describe(session, name string) (vault.Meta, error)
	// MaskString and MaskBytes replace every value the source holds (and its encodings).
	MaskString(s string) string
	MaskBytes(b []byte) []byte
	// Hits reports where the source's values (and their encodings) occur in b.
	Hits(b []byte) []vault.Hit
	// scope returns the site patterns a session's secret may be used under.
	scope(session, name string) (domains, embed []vault.Pattern, ok bool)
	// known returns the scope of every value the source masks under name, whichever session
	// it was given to, replaced and forgotten ones included. A scope that cannot be told is empty.
	known(name string) []vault.KnownScope
}

// ---- vault ----

// vaultSource resolves placeholders from the built-in vault.
type vaultSource struct {
	v   *vault.Vault // nil: no vault yet, or it could not be opened (err)
	err error
}

func (s *vaultSource) unavailable() error {
	if s.err != nil {
		return action.Wrap(s.err, CodeVaultUnavailable, "the secrets vault is not available in this process",
			"Ask the user to check `reya-browser doctor`; another reya-browser process may hold the vault.")
	}
	return action.New(vault.CodeUnknown, "no secrets are stored yet",
		"Ask the user to add it with `reya-browser secret add NAME --domains SITE`, then retry; never ask for the value in chat.")
}

func (s *vaultSource) Expand(ctx context.Context, u vault.Use, text string) ([]SecretSegment, error) {
	if !vault.HasPlaceholder(text) {
		return []SecretSegment{{Literal: text}}, nil
	}
	if s.v == nil {
		if _, err := vault.ParsePlaceholders(text); err != nil {
			return nil, err
		}
		return nil, s.unavailable()
	}
	segs, err := s.v.Expand(ctx, vault.ExpandRequest{Use: u, Text: text})
	if err != nil {
		return nil, err
	}
	defer vault.WipeSegments(segs)
	out := make([]SecretSegment, 0, len(segs))
	for _, sg := range segs {
		if !sg.IsSecret() {
			out = append(out, SecretSegment{Literal: sg.Literal})
			continue
		}
		var val []byte
		if err := sg.Secret.WithValue(func(b []byte) error {
			val = append([]byte(nil), b...)
			return nil
		}); err != nil {
			WipeSecretSegments(out)
			return nil, err
		}
		kind := "stored" // the vault knows what each entry is
		if sg.TOTP {
			kind = page.SecretCode
		}
		out = append(out, SecretSegment{Name: sg.Name, Secret: true, Value: val, Kind: kind})
	}
	return out, nil
}

func (s *vaultSource) Knows(_, name string) bool {
	if s.v == nil {
		return false
	}
	_, err := s.v.Describe(name)
	return err == nil
}

func (s *vaultSource) List(string) []vault.Meta {
	if s.v == nil {
		return nil
	}
	ms, _ := s.v.List(0, 1000)
	return ms
}

func (s *vaultSource) Describe(_, name string) (vault.Meta, error) {
	if s.v == nil {
		return vault.Meta{}, s.unavailable()
	}
	return s.v.Describe(name)
}

func (s *vaultSource) Hits(b []byte) []vault.Hit {
	if s.v == nil || len(b) == 0 {
		return nil
	}
	_, hits := s.v.Masker().Mask(b)
	return hits
}

func (s *vaultSource) scope(_, name string) (domains, embed []vault.Pattern, ok bool) {
	if s.v == nil {
		return nil, nil, false
	}
	m, err := s.v.Describe(name)
	if err != nil || !m.Readable {
		return nil, nil, false
	}
	ds := m.Domains
	if m.AnyDomain {
		ds = []string{"*"}
	}
	d, err1 := vault.ParsePatterns(ds)
	e, err2 := vault.ParsePatterns(m.EmbedOrigins)
	if err1 != nil || err2 != nil {
		return nil, nil, false
	}
	return d, e, true
}

func (s *vaultSource) known(name string) []vault.KnownScope {
	if s.v == nil {
		return nil
	}
	return s.v.KnownScopes(name)
}

func (s *vaultSource) MaskString(t string) string {
	if s.v == nil || t == "" {
		return t
	}
	return s.v.Masker().MaskString(t)
}

func (s *vaultSource) MaskBytes(b []byte) []byte {
	if s.v == nil || len(b) == 0 {
		return b
	}
	return s.v.Masker().MaskBytes(b)
}

// ---- page engine hooks ----

// expand resolves the placeholders in text for a field whose frame chain is origins (the
// field's own frame first). It returns nil segments when text holds no placeholder. Literal text
// that holds a stored value in clear is refused unless the field is within that secret's scope:
// an agent that learned a value must not be able to type it elsewhere.
func (rt *Session) expand(ctx context.Context, tab string, origins []string, act vault.Action, text string) ([]SecretSegment, error) {
	if !vault.HasPlaceholder(text) {
		if err := rt.checkPlaintext(origins, text); err != nil {
			return nil, err
		}
		return nil, nil
	}
	segs, err := rt.svc.secrets.Expand(ctx, vault.Use{Session: rt.name, Profile: rt.profile, Tab: tab, Origins: origins,
		Action: act, Actor: vault.ActorAgent}, text)
	rt.logUse(origins, text, segs, err)
	if err != nil {
		return nil, err
	}
	// A locked secret is typed nowhere (strike.go). The seed behind a one-time code counts
	// under its own name.
	for _, sg := range segs {
		if sg.Secret && rt.svc.SecretLocked(sg.Name) {
			WipeSecretSegments(segs)
			return nil, lockedErr(sg.Name)
		}
	}
	for _, sg := range segs {
		if !sg.Secret {
			if err := rt.checkPlaintext(origins, sg.Literal); err != nil {
				WipeSecretSegments(segs)
				return nil, err
			}
		}
	}
	// A stored value is not typed in a tab that a window of another site can send anywhere.
	for _, sg := range segs {
		if sg.Secret && sg.Kind != page.SecretCode {
			if err := rt.linkedRefusal(sg.Name, tab, origins); err != nil {
				WipeSecretSegments(segs)
				return nil, err
			}
		}
	}
	return segs, nil
}

// lockedIn returns the refusal for the first locked secret text names in a placeholder, or nil.
func (rt *Session) lockedIn(text string) error {
	if !vault.HasPlaceholder(text) {
		return nil
	}
	parts, err := vault.ParsePlaceholders(text)
	if err != nil {
		return nil // expand reports it
	}
	for _, p := range parts {
		if p.Kind != vault.PartLiteral && p.Name != "" && rt.svc.SecretLocked(p.Name) {
			return lockedErr(p.Name)
		}
	}
	return nil
}

// inEveryScope reports whether in holds for the scope of every value known under a name. It is
// asked for a value the session itself was not given (another session's, or one that was
// replaced or forgotten): which of the values was found is not told, so all have to agree. With
// hard, each also has to be one nobody can find by guessing: a session that was not given a
// secret gets no label for one it could be searching for.
func inEveryScope(ks []vault.KnownScope, hard bool, in func(vault.KnownScope) bool) bool {
	for _, k := range ks {
		if (hard && !k.Unguessable) || !in(k) {
			return false
		}
	}
	return len(ks) > 0
}

// OwnAddress reports whether address, given in a tool call to be opened, is one the values of
// names may be sent to: an http(s) address on a site of every one of them, that holds nothing
// of them in its host or login part. Only values that cannot be found by guessing count: what
// the page then shows is labelled, which would tell a guess of a shorter one apart, for free.
// A secret allowed on every site has no site of its own to be sent to.
func (s *Service) OwnAddress(address string, names []string) bool {
	if s.secrets == nil || len(names) == 0 {
		return false
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || len(s.strictNames([]byte(u.Host))) > 0 {
		return false
	}
	o, err := vault.ParseOrigin(u.Scheme + "://" + u.Host)
	if err != nil {
		return false
	}
	for _, n := range names {
		if !inEveryScope(s.secrets.known(n), true, func(k vault.KnownScope) bool {
			return !anySite(k.Domains) && matchPatterns(k.Domains, o) == vault.Matched
		}) {
			return false
		}
	}
	return true
}

// HoldsValue reports whether an address a call opens holds a stored value. In a new tab it is
// loaded once the tab is known to be the agent's: a request sent while the tab is still being
// opened is one of a tab nobody is known to have opened.
func (b *Browser) HoldsValue(address string) bool {
	return len(b.rt.svc.strictNames([]byte(address))) > 0
}

// NeedsOwnTab reports whether address holds stored values and the active tab shows a page that is
// not one of their own, or is linked to one. The browser does not tell a navigation the agent
// asked for from one the page starts, so the request would be judged as that page's: such an
// address is opened in a new tab.
func (b *Browser) NeedsOwnTab(address string) bool {
	names := b.rt.svc.strictNames([]byte(address))
	if len(names) == 0 {
		return false
	}
	tab := b.Tabs.ActiveTab()
	v, ok := b.rt.tabLive.Load(tab)
	if !ok {
		return true
	}
	var places []string
	for _, p := range b.rt.placesNow(b.inst.Targets, b.Tabs, v.(*liveTarget)) {
		if p != agentPlace {
			places = append(places, p)
		}
	}
	places = b.rt.withLinked(tab, places)
	return len(places) > 0 && !b.rt.ownPlaces(names, places)
}

func anySite(ps []vault.Pattern) bool {
	return slices.ContainsFunc(ps, func(p vault.Pattern) bool { return p.IsAny() })
}

// checkPlaintext refuses literal text that contains a known secret value (or a retired one) on
// a field outside that secret's scope.
func (rt *Session) checkPlaintext(origins []string, text string) error {
	if text == "" {
		return nil
	}
	src := rt.svc.secrets
	for _, h := range src.Hits([]byte(text)) {
		d, e, ok := src.scope(rt.name, h.Name)
		if ok && CheckFrameChain(h.Name, d, e, origins) == nil {
			continue
		}
		if !ok && inEveryScope(src.known(h.Name), !h.Open, func(k vault.KnownScope) bool {
			return CheckFrameChain(h.Name, k.Domains, k.Embed, origins) == nil
		}) {
			continue // another session's, on its own site
		}
		return action.New(vault.CodePlaintextDenied,
			fmt.Sprintf("the text holds the value of %s in clear, and this field is outside its sites", h.Name),
			"Use <secret>"+h.Name+"</secret> instead of the value; it is only typed on the sites it was given for.")
	}
	return nil
}

// current returns the session's running browser, or nil.
func (rt *Session) current() *Browser {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.cur
}

// secretGuard refuses text that holds a secret placeholder for a field of tab whose frame chain
// is origins when the agent's own code has run on one of those sites, or on a site of a tab
// linked to it (see taint.go).
func (rt *Session) secretGuard(ctx context.Context, tab string, origins []string, text string, prompt bool) error {
	if !vault.HasPlaceholder(text) {
		return nil
	}
	// A frame whose origin cannot be traced to a site (a sandboxed frame, a data: document)
	// could belong to anyone: no secret is typed into a chain that holds one.
	untraceable := func() error {
		return action.New(vault.CodeFrameDenied,
			"the field is in a frame whose origin cannot be traced to a site (a sandboxed or data: frame), so no secret is typed into it",
			"Open the page that frame shows in a tab of its own and fill the secret there, or type the value yourself.")
	}
	for _, o := range origins {
		if _, ok := siteOf(o); !ok {
			return untraceable()
		}
	}
	if !prompt {
		// The chain is built from frame addresses; the frames themselves tell an opaque one.
		// (While a prompt is open its page cannot be read: its chain above is all there is.)
		br := rt.current()
		if br == nil || !br.fieldFramesTraceable(ctx, tab, origins) {
			return untraceable()
		}
	}
	if rt.taint.empty() {
		return nil
	}
	br := rt.current()
	if br == nil {
		return action.SecretDocumentScripted("")
	}
	return rt.scripted(ctx, br, br.secretGuard(ctx, tab, origins), prompt)
}

// armed is the page engine's SecretArmed for one tab: once the field's document is recorded as
// holding the secret, the marks are checked again, just before the first character. A mock or
// modify route that answered a request between the first check and that record marked the site
// meanwhile; from the record on, the route guard refuses such answers for the document. The
// check and that guard exclude each other (armMu), so nothing falls between them: the sites are
// read first, without the lock (a call to the browser), and the lock is held only to compare
// them with the marks and to count the check (armGen), which sends a guard that was working
// meanwhile back to its start (taint.go).
func (rt *Session) armed(tab string) func(context.Context, page.FieldContext) error {
	return func(ctx context.Context, f page.FieldContext) error {
		if br := rt.current(); br != nil {
			if _, now := br.Tabs.TextDirective(tab); now {
				return directiveArmed()
			}
		}
		rt.markTypedSince()
		rt.armMu.Lock()
		if rt.taint.empty() {
			rt.armGen++
			rt.armMu.Unlock()
			return nil
		}
		rt.armMu.Unlock()
		br := rt.current()
		if br == nil {
			return action.SecretDocumentScripted("")
		}
		sites, err := br.secretSites(ctx, tab, f.Origins)
		if err == nil {
			rt.armMu.Lock()
			err = rt.secretVerdict(sites)
			rt.armGen++
			rt.armMu.Unlock()
		}
		if err == nil {
			return nil
		}
		return rt.scripted(ctx, br, err, false)
	}
}

// scripted turns the refusal of a secret on marked sites into what the scripted-sites mode asks
// for: the refusal itself, or the cleaning of those sites (auto mode).
func (rt *Session) scripted(ctx context.Context, br *Browser, err error, prompt bool) error {
	var se *scriptedErr
	if err == nil || !errors.As(err, &se) {
		return err
	}
	mode := rt.svc.scriptedMode()
	if mode == ScriptedRefuse && rt.profile != "" {
		// The mark outlives this session: a new session on the profile is refused too.
		site := se.sites[0]
		if site == "*" {
			site = "'*'"
		}
		return action.New(se.err.Code, se.err.Message,
			"Ask the user to clear the site's mark with `reya-browser profile unmark "+rt.profile+" "+site+"` once it is safe, or use another profile.")
	}
	// A prompt holds its page until it is answered: its site is not cleaned under it.
	if prompt || mode != ScriptedAuto {
		return err
	}
	res, cerr := rt.cleanSites(ctx, br, se.sites)
	if cerr != nil {
		rt.svc.log.Warn("cleaning a scripted site failed", "session", rt.id, "sites", se.sites, "err", cerr)
		why := cerr.Error()
		if moves := tabMoves(res.reopened); moves != "" {
			why += "; tab labels changed: " + moves
		}
		return action.SecretSiteCleanFailed(se.sites, rt.svc.Mask(why))
	}
	rt.svc.log.Info("cleaned scripted sites before a secret", "session", rt.id, "sites", se.sites)
	return action.SecretSiteCleaned(se.sites, res.reopened, res.closed)
}

// transform is the page engine's TextTransform for one tab: placeholders become secret
// segments, after the source checked the field's whole frame chain against the secret's scope.
// It runs for every field at the moment it is typed, so each field of a multi-field fill and
// each step of a batch is authorised on its own, against the frame it lands in. The page engine
// pins the typing to that field's document and frame chain and records the document as holding
// a secret (see EvaluateGuard).
func (rt *Session) transform(tab string) page.TextTransform {
	return func(ctx context.Context, f page.FieldContext, text string) ([]page.Segment, error) {
		act := vault.ActionFill
		if f.Tool == "type" {
			act = vault.ActionType
		}
		// A locked secret is refused first, whatever else stands in the way: the agent is told
		// that the user must act.
		if err := rt.lockedIn(text); err != nil {
			return nil, err
		}
		if err := rt.secretGuard(ctx, tab, f.Origins, text, false); err != nil {
			return nil, err
		}
		segs, err := rt.expand(ctx, tab, f.Origins, act, text)
		if err != nil {
			return nil, err
		}
		if segs == nil {
			return []page.Segment{{Text: text}}, nil
		}
		defer WipeSecretSegments(segs)
		// A page that was there before the secret was known is judged whole before the
		// secret goes into it (stale.go): what it holds may have been put there in advance.
		if br := rt.current(); br != nil {
			if err := br.judgeBefore(ctx, tab, segs); err != nil {
				return nil, err
			}
		}
		if br := rt.current(); br != nil {
			for _, sg := range segs {
				if sg.Secret {
					br.recordHeld(tab, f.Origins)
					// A secret is being typed: the page now holds it, and the route guard of
					// held secrets takes over from the hold a cleaning set.
					rt.routeHold.Store(false)
					break
				}
			}
		}
		out := make([]page.Segment, 0, len(segs))
		for _, sg := range segs {
			if !sg.Secret {
				out = append(out, page.Segment{Text: sg.Literal})
				continue
			}
			out = append(out, page.Segment{Text: string(sg.Value), Secret: true, Name: sg.Name, Kind: sg.Kind})
			// A one-time code is no stored value: it is masked from here on by itself.
			if sg.Kind == page.SecretCode {
				rt.svc.codes.add(rt.id, sg.Name, string(sg.Value))
			}
			// The site of the field's frame is one the secret was typed on.
			if sg.Kind != page.SecretCode {
				rt.noteTypedOn(sg.Name, f.Origins)
			}
			// What the page sends and logs while the value goes in is kept from agents.
			rt.typingOpen()
		}
		return out, nil
	}
}

// promptAnswerTimeout bounds resolving a prompt answer that holds a secret.
const promptAnswerTimeout = 10 * time.Second

// resolvePrompt expands placeholders in a prompt() answer. The runtime, not the page engine,
// types it, so it applies the same protection itself: the secret is authorised against the
// dialog's own frame chain, and just before the answer is handed back it checks that the dialog
// is still the pending one, on the same tab, from the same frames and page.
func (rt *Session) resolvePrompt(ctx context.Context, frames []string, text string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, promptAnswerTimeout)
	defer cancel()
	d, ok := tabs.DialogFromContext(ctx)
	if ok && len(d.Frames) > 0 {
		frames = d.Frames
	}
	if !ok || len(frames) == 0 {
		if vault.HasPlaceholder(text) {
			return "", action.New(vault.CodeFrameDenied, "the prompt's page could not be traced, so no secret is typed into it",
				"Answer it without a <secret> placeholder, or dismiss it.")
		}
		return text, nil
	}
	if err := rt.secretGuard(ctx, d.Tab, frames, text, true); err != nil {
		return "", err
	}
	segs, err := rt.expand(ctx, d.Tab, frames, vault.ActionType, text)
	if err != nil {
		return "", err
	}
	if segs == nil {
		return text, nil
	}
	defer WipeSecretSegments(segs)
	br := rt.current()
	if br == nil {
		return "", action.New(vault.CodeTargetChanged, "the browser went away while the prompt was answered", vault.Hint(vault.CodeTargetChanged))
	}
	cur, still := br.Tabs.PendingDialog(d.ID)
	if !still || ctx.Err() != nil || cur.Tab != d.Tab || cur.URL != d.URL || !slices.Equal(cur.Frames, d.Frames) {
		return "", action.New(vault.CodeTargetChanged, "the prompt changed or closed while the secret was prepared; nothing was typed",
			vault.Hint(vault.CodeTargetChanged))
	}
	// A page from before the secret cannot be judged while its prompt is open (stale.go).
	if err := rt.promptBefore(d.Tab, segs); err != nil {
		return "", err
	}
	// The answer reaches the page's script directly: the prompt's tab now holds it.
	br.markPrompt(d.Tab, d.Frames)
	var b strings.Builder
	for _, sg := range segs {
		if sg.Secret {
			if sg.Kind == page.SecretCode {
				rt.svc.codes.add(rt.id, sg.Name, string(sg.Value))
			} else {
				// The site of the prompt's frame is one the secret was typed on.
				rt.noteTypedOn(sg.Name, frames)
			}
			b.Write(sg.Value)
		} else {
			b.WriteString(sg.Literal)
		}
	}
	return b.String(), nil
}

// tabMoves lists reopened tabs as "t1 is now t4, …", in order of the old labels.
func tabMoves(reopened map[string]string) string {
	olds := make([]string, 0, len(reopened))
	for o := range reopened {
		olds = append(olds, o)
	}
	sort.Strings(olds)
	out := make([]string, 0, len(olds))
	for _, o := range olds {
		out = append(out, o+" is now "+reopened[o])
	}
	return strings.Join(out, ", ")
}
