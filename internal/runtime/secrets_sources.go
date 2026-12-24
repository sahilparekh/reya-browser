package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Secret sources (the secrets.source setting).
const (
	SourceVault     = "vault"
	SourceHost      = "host"
	SourceVaultHost = "vault+host"
	SourceOff       = "off"
)

// CodeSecretsOff: placeholders and the secret tool are turned off in this setup.
const CodeSecretsOff action.Code = "SECRETS_OFF"

// ---- off ----

// offSource refuses every placeholder.
type offSource struct{}

// ErrSecretsOff is the error every secret use returns when secrets are turned off.
func ErrSecretsOff() error {
	return action.New(CodeSecretsOff, "secrets are turned off in this setup",
		"Ask the user to sign in in the browser window, or to set secrets.source in the reya-browser config. Never ask for a password in chat.")
}

func (offSource) Expand(_ context.Context, _ vault.Use, text string) ([]SecretSegment, error) {
	if vault.HasPlaceholder(text) {
		return nil, ErrSecretsOff()
	}
	return []SecretSegment{{Literal: text}}, nil
}
func (offSource) Knows(_, _ string) bool                   { return false }
func (offSource) List(string) []vault.Meta                 { return nil }
func (offSource) Describe(_, _ string) (vault.Meta, error) { return vault.Meta{}, ErrSecretsOff() }
func (offSource) MaskString(s string) string               { return s }
func (offSource) MaskBytes(b []byte) []byte                { return b }
func (offSource) Hits([]byte) []vault.Hit                  { return nil }
func (offSource) scope(_, _ string) (domains, embed []vault.Pattern, ok bool) {
	return nil, nil, false
}
func (offSource) known(string) []vault.KnownScope { return nil }

// ---- host-supplied secrets ----

// HostSecret is one secret handed over by the program that runs reya-browser. It is kept in
// memory only.
type HostSecret struct {
	Name string `json:"name"`
	// Kind is password (default), username or api_key: values typed as they are.
	Kind  string `json:"kind,omitempty"`
	Value string `json:"value"`
	// Domains are the sites the value may be typed on (same patterns as vault records).
	Domains []string `json:"domains,omitempty"`
	// AnyDomain allows every site. It must be explicit, as for vault records: Domains is then
	// empty or ["*"].
	AnyDomain bool `json:"any_domain,omitempty"`
	// EmbedOrigins are extra origins allowed as ancestor frames of the field.
	EmbedOrigins []string `json:"embed_origins,omitempty"`
}

// String, GoString and LogValue never show the value.
func (h HostSecret) String() string       { return "host secret " + h.Name }
func (h HostSecret) GoString() string     { return h.String() }
func (h HostSecret) LogValue() slog.Value { return slog.StringValue(h.String()) }

type hostEntry struct {
	name    string
	kind    vault.Kind
	value   []byte
	domains []vault.Pattern
	embed   []vault.Pattern
	added   time.Time
	used    atomic.Int64 // unix nanos of the last use
	uses    atomic.Uint64
}

// retiredHost is a value that was replaced or forgotten: still masked, never typed, and with the
// scope it had, so that its own sites stay its own.
type retiredHost struct {
	vault.MaskEntry
	scopes []vault.KnownScope // each scope it was handed over with
}

func (e *hostEntry) scope() vault.KnownScope {
	return vault.KnownScope{Domains: e.domains, Embed: e.embed, Unguessable: vault.Unguessable(e.kind, e.value)}
}

func sameScope(a, b vault.KnownScope) bool {
	return slices.Equal(patternStrings(a.Domains), patternStrings(b.Domains)) && slices.Equal(patternStrings(a.Embed), patternStrings(b.Embed))
}

// HostSecrets is the in-memory store of host-supplied secrets. Every secret belongs to one
// session: set for it by session id ([HostSecrets.Set], the operator channel), or granted to an
// agent connection ([HostSecrets.Grant], the start-up hand-over) and attached to each session that
// connection holds when it uses it. Secrets feed the same placeholder resolution (scope and
// frame-chain checks) and masking as the vault, and every use is audited by name.
//
// Secrets are kept by session id, not by name: a name is free again once its session closes,
// and a hand-over meant for the old session must never reach a new one that takes the name.
// Lookups by name go through the live session that has the name now.
//
// Values that are replaced or forgotten stay in the mask table, in memory, until the process
// ends: a page, a log or another tab may still show them. They can no longer be typed.
type HostSecrets struct {
	mu        sync.RWMutex
	bySession map[string]map[string]*hostEntry // session id -> secrets
	byOwner   map[string]map[string]*hostEntry
	attached  map[string]map[string]bool // session id -> owners whose grants it received
	names     map[string]string          // live session id -> its name
	ids       map[string]string          // lower-cased name -> the live session id that has it
	retired   []retiredHost
	table     atomic.Pointer[vault.MaskTable]
	// masked are the values the table hides, by their hash, each with the clock's count from
	// which it is known; clock is told when the table comes to hide a value it did not
	// (rebuildLocked).
	masked map[[sha256.Size]byte]uint64
	clock  *epoch.Clock

	// audit receives one row per use or refusal (the vault's audit log when the vault is open).
	audit func(vault.AuditEntry) error
	log   *slog.Logger
}

func newHostSecrets(audit func(vault.AuditEntry) error, log *slog.Logger) *HostSecrets {
	h := &HostSecrets{bySession: map[string]map[string]*hostEntry{}, byOwner: map[string]map[string]*hostEntry{},
		attached: map[string]map[string]bool{}, names: map[string]string{}, ids: map[string]string{}, audit: audit, log: log}
	h.table.Store(vault.NewMaskTable(nil))
	return h
}

// ParseHostSecrets reads a hand-over document: a JSON list of {name, kind, value, domains,
// any_domain, embed_origins}. The caller should wipe data afterwards.
func ParseHostSecrets(data []byte) ([]HostSecret, error) {
	var list []HostSecret
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil {
		return nil, errors.New(`secrets: expected a JSON list of {"name", "kind", "value", "domains"}`)
	}
	return list, nil
}

// ValidateHostSecrets checks a hand-over list the way [HostSecrets.Grant] will, so a bad list is
// refused before anything is served. Errors name the entry, never its value.
func ValidateHostSecrets(list []HostSecret) error {
	entries, err := compileHost(list)
	wipeEntries(entries)
	return err
}

// compile validates a hand-over list. Errors name the entry, never its value.
func compileHost(list []HostSecret) (map[string]*hostEntry, error) {
	entries := make(map[string]*hostEntry, len(list))
	for i, s := range list {
		name, err := vault.NormalizeName(s.Name)
		if err != nil {
			return nil, fmt.Errorf("secrets: entry %d: invalid name", i)
		}
		kind := vault.KindPassword
		if s.Kind != "" {
			k, err := vault.ParseKind(s.Kind)
			if err != nil || (k != vault.KindPassword && k != vault.KindUsername && k != vault.KindAPIKey) {
				return nil, fmt.Errorf("secrets: %s: kind must be password, username or api_key", name)
			}
			kind = k
		}
		if s.Value == "" {
			return nil, fmt.Errorf("secrets: %s: empty value", name)
		}
		probe := vault.NewMaskTable([]vault.MaskEntry{{Name: name, Value: []byte(s.Value)}})
		if probe.MaskString(s.Value) == s.Value {
			return nil, fmt.Errorf("secrets: %s: the value is too short to be hidden in output; use at least 4 characters", name)
		}
		domains := s.Domains
		anyStar := false
		for _, d := range domains {
			if strings.TrimSpace(d) == "*" {
				anyStar = true
			}
		}
		switch {
		case s.AnyDomain && len(domains) > 0 && !(len(domains) == 1 && anyStar):
			return nil, fmt.Errorf("secrets: %s: any_domain cannot be combined with domains", name)
		case s.AnyDomain:
			domains = []string{"*"}
		case anyStar:
			return nil, fmt.Errorf(`secrets: %s: "*" allows every site; set "any_domain": true to mean it`, name)
		case len(domains) == 0:
			return nil, fmt.Errorf("secrets: %s: domains are required", name)
		}
		dom, err := vault.ParsePatterns(domains)
		if err != nil {
			return nil, fmt.Errorf("secrets: %s: invalid domains", name)
		}
		emb, err := vault.ParsePatterns(s.EmbedOrigins)
		if err != nil {
			return nil, fmt.Errorf("secrets: %s: invalid embed_origins", name)
		}
		if _, dup := entries[name]; dup {
			return nil, fmt.Errorf("secrets: %s is given twice", name)
		}
		entries[name] = &hostEntry{name: name, kind: kind, value: []byte(s.Value), domains: dom, embed: emb, added: time.Now()}
	}
	return entries, nil
}

// Open records a live session: from now on its secrets can be set by its id and are found by its
// name. The runtime calls it as soon as the session is listed (while it starts), and
// [HostSecrets.Forget] once it is gone.
func (h *HostSecrets) Open(id, name string) {
	if id == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.names[id] = name
	if name != "" {
		h.ids[strings.ToLower(name)] = id
	}
}

// Set replaces the host secrets of one live session, by session id (the operator channel). A
// session that has closed (or an unknown id) is refused with SESSION_NOT_FOUND, so a hand-over
// that races a close never outlives the session it was meant for.
func (h *HostSecrets) Set(id string, list []HostSecret) error {
	if id == "" || id == "*" {
		return errors.New("secrets: a session id is required")
	}
	entries, err := compileHost(list)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, live := h.names[id]; !live {
		wipeEntries(entries)
		return action.New(session.CodeNotFound, "secrets: no open session has this id",
			"List the sessions and hand the secrets over to one that is open.")
	}
	h.warnWeak(entries)
	h.retireLocked(h.bySession[id])
	if len(entries) == 0 {
		delete(h.bySession, id)
	} else {
		h.bySession[id] = entries
	}
	h.rebuildLocked()
	return nil
}

// warnWeak logs one line for each secret handed over whose value is easy to guess (never the
// value): hiding such a value from an agent that guesses is not promised.
func (h *HostSecrets) warnWeak(entries map[string]*hostEntry) {
	if h.log == nil {
		return
	}
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if why := vault.WeakOf(entries[n].kind, entries[n].value); why != "" {
			h.log.Warn(vault.WeakWarning(n, why))
		}
	}
}

// Grant hands secrets to an agent connection (by its lease owner id): each session that owner
// holds receives them when it uses it (see [HostSecrets.Attach]). A second grant replaces the
// first for sessions not yet attached.
func (h *HostSecrets) Grant(owner string, list []HostSecret) error {
	if owner == "" {
		return errors.New("secrets: an owner is required")
	}
	entries, err := compileHost(list)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.warnWeak(entries)
	h.retireLocked(h.byOwner[owner])
	if len(entries) == 0 {
		delete(h.byOwner, owner)
	} else {
		h.byOwner[owner] = entries
	}
	h.rebuildLocked()
	return nil
}

// Revoke drops an owner's grant (its connection ended). Sessions keep what they received until
// they close.
func (h *HostSecrets) Revoke(owner string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if old := h.byOwner[owner]; old != nil {
		h.retireLocked(old)
		delete(h.byOwner, owner)
		h.rebuildLocked()
	}
}

// Attach gives a live session (by id) the secrets granted to owner, the agent that holds its
// lease. Names the session already has keep their value.
func (h *HostSecrets) Attach(owner, id string) {
	if owner == "" || id == "" {
		return
	}
	h.mu.RLock()
	g, done := h.byOwner[owner], h.attached[id][owner]
	h.mu.RUnlock()
	if len(g) == 0 || done {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, live := h.names[id]; !live {
		return
	}
	g = h.byOwner[owner]
	if h.attached[id] == nil {
		h.attached[id] = map[string]bool{}
	}
	if h.attached[id][owner] {
		return
	}
	h.attached[id][owner] = true
	m := h.bySession[id]
	if m == nil {
		m = map[string]*hostEntry{}
		h.bySession[id] = m
	}
	for n, e := range g {
		if m[n] == nil {
			m[n] = &hostEntry{name: e.name, kind: e.kind, value: append([]byte(nil), e.value...), domains: e.domains,
				embed: e.embed, added: time.Now()}
		}
	}
}

// Forget drops the host secrets of a session, by id, and the session's claim on its name; it is
// called when the session closes. A later Set for the id is refused.
func (h *HostSecrets) Forget(id string) {
	if id == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if name, ok := h.names[id]; ok {
		// A new session may already have the name; only this session's claim goes.
		if k := strings.ToLower(name); h.ids[k] == id {
			delete(h.ids, k)
		}
		delete(h.names, id)
	}
	delete(h.attached, id)
	if old := h.bySession[id]; old != nil {
		h.retireLocked(old)
		delete(h.bySession, id)
		h.rebuildLocked()
	}
}

// resolveLocked turns a session reference into the live session id: an id as it is, a name
// through the session that has it now. h.mu is held.
func (h *HostSecrets) resolveLocked(ref string) string {
	if _, ok := h.names[ref]; ok {
		return ref
	}
	return h.ids[strings.ToLower(ref)]
}

// Close wipes every value, retired ones included.
func (h *HostSecrets) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, m := range h.bySession {
		wipeEntries(m)
		delete(h.bySession, k)
	}
	for k, m := range h.byOwner {
		wipeEntries(m)
		delete(h.byOwner, k)
	}
	for _, e := range h.retired {
		clear(e.Value)
	}
	h.retired = nil
	h.table.Store(vault.NewMaskTable(nil))
}

func wipeEntries(m map[string]*hostEntry) {
	for _, e := range m {
		clear(e.value)
	}
}

// retireLocked keeps the values of entries that are being dropped for masking only, then wipes
// the entries.
func (h *HostSecrets) retireLocked(m map[string]*hostEntry) {
	for _, e := range m {
		sc := e.scope()
		i := slices.IndexFunc(h.retired, func(r retiredHost) bool { return r.Name == e.name && bytes.Equal(r.Value, e.value) })
		if i < 0 {
			h.retired = append(h.retired, retiredHost{MaskEntry: vault.MaskEntry{Name: e.name,
				Value: append([]byte(nil), e.value...), Open: e.kind == vault.KindUsername}, scopes: []vault.KnownScope{sc}})
		} else if r := &h.retired[i]; !slices.ContainsFunc(r.scopes, func(k vault.KnownScope) bool { return sameScope(k, sc) }) {
			r.scopes = append(r.scopes, sc)
		}
	}
	wipeEntries(m)
}

func (h *HostSecrets) rebuildLocked() {
	es := make([]vault.MaskEntry, 0, len(h.retired))
	for _, r := range h.retired {
		es = append(es, r.MaskEntry)
	}
	for _, m := range h.bySession {
		for _, e := range m {
			es = append(es, vault.MaskEntry{Name: e.name, Value: e.value, Open: e.kind == vault.KindUsername})
		}
	}
	for _, m := range h.byOwner {
		for _, e := range m {
			es = append(es, vault.MaskEntry{Name: e.name, Value: e.value, Open: e.kind == vault.KindUsername})
		}
	}
	// What was captured before the table knew a value was judged without it, so the clock is
	// moved around the moment a new value goes in: before it is stored, and after. A rebuild
	// that only drops values, or hands the same ones to another session, moves nothing. The
	// test is on the set of values the table holds, never on anything that was captured.
	//
	// Each value keeps the count from which it is known, and the table tells it with every
	// hit: a document, a history entry or a name from before that count is no place where
	// the value is labelled (stale.go).
	now := make(map[[sha256.Size]byte]uint64, len(es))
	var (
		since uint64
		end   func()
	)
	for i := range es {
		k := sha256.Sum256(es[i].Value)
		at, had := h.masked[k]
		if !had {
			if first, again := now[k]; again {
				at = first
			} else {
				if end == nil {
					since, end = h.clock.Learn()
				}
				at = since
			}
		}
		now[k] = at
		es[i].Since = at
	}
	h.masked = now
	if end != nil {
		defer end()
	}
	h.table.Store(vault.NewMaskTable(es))
}

// entry returns a live session's entry for name; session is its id or name.
func (h *HostSecrets) entry(session, name string) *hostEntry {
	n, err := vault.NormalizeName(name)
	if err != nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	id := h.resolveLocked(session)
	if id == "" {
		return nil
	}
	return h.bySession[id][n]
}

func (h *HostSecrets) Knows(session, name string) bool { return h.entry(session, name) != nil }

func (h *HostSecrets) Expand(_ context.Context, u vault.Use, text string) ([]SecretSegment, error) {
	parts, err := vault.ParsePlaceholders(text)
	if err != nil {
		return nil, err
	}
	var out []SecretSegment
	for _, p := range parts {
		if p.Kind == vault.PartLiteral {
			out = append(out, SecretSegment{Literal: p.Text})
			continue
		}
		e := h.entry(u.Session, p.Name)
		var refusal error
		switch {
		case e == nil:
			refusal = action.New(vault.CodeUnknown, "no secret with that name",
				"Ask the user to hand it over to this session, then retry; never ask for the value in chat.")
		case p.Kind == vault.PartTOTP || p.Field != "":
			refusal = action.New(vault.CodeKindMismatch, e.name+" is a plain value; use it without a field or totp",
				"Use the secret as it is.")
		default:
			refusal = CheckFrameChain(e.name, e.domains, e.embed, u.Origins)
		}
		name := p.Name
		if e != nil {
			name = e.name
		}
		h.record(u, name, refusal)
		if refusal != nil {
			WipeSecretSegments(out)
			return nil, refusal
		}
		e.used.Store(time.Now().UnixNano())
		e.uses.Add(1)
		out = append(out, SecretSegment{Name: e.name, Secret: true, Value: append([]byte(nil), e.value...)})
	}
	return out, nil
}

// matchPatterns is the vault's rule: Matched by any pattern wins; else Insecure if a pattern
// matched only over plain http; else NoMatch.
func matchPatterns(ps []vault.Pattern, o vault.Origin) vault.MatchResult {
	best := vault.NoMatch
	for _, p := range ps {
		switch p.Match(o) {
		case vault.Matched:
			return vault.Matched
		case vault.Insecure:
			best = vault.Insecure
		}
	}
	return best
}

// CheckFrameChain applies the vault's frame-chain rule to a secret scope: the field's own frame
// (origins[0]) must be on one of domains, and every ancestor frame on one of domains or embed;
// plain http only where a pattern allows it. It returns the vault's error codes.
func CheckFrameChain(name string, domains, embed []vault.Pattern, origins []string) error {
	if len(origins) == 0 {
		return action.New(vault.CodeDomainDenied, "the target frame's origin is unknown", vault.Hint(vault.CodeDomainDenied))
	}
	target, err := vault.ParseOrigin(origins[0])
	if err != nil {
		return action.New(vault.CodeDomainDenied, name+" cannot be used in a frame with an opaque or unsupported origin",
			vault.Hint(vault.CodeDomainDenied))
	}
	switch matchPatterns(domains, target) {
	case vault.Insecure:
		return action.New(vault.CodeInsecureOrigin, name+" is not allowed over plain http on "+target.String(), vault.Hint(vault.CodeInsecureOrigin))
	case vault.NoMatch:
		return action.New(vault.CodeDomainDenied, fmt.Sprintf("%s is not allowed on %s", name, target.String()),
			vault.Hint(vault.CodeDomainDenied))
	}
	for _, s := range origins[1:] {
		o, err := vault.ParseOrigin(s)
		if err != nil {
			return action.New(vault.CodeFrameDenied, name+" cannot be used inside a frame with an opaque or unsupported origin",
				vault.Hint(vault.CodeFrameDenied))
		}
		r := matchPatterns(domains, o)
		if r != vault.Matched {
			if er := matchPatterns(embed, o); er > r {
				r = er
			}
		}
		switch r {
		case vault.Insecure:
			return action.New(vault.CodeInsecureOrigin, name+" is not allowed inside a plain http page "+o.String(), vault.Hint(vault.CodeInsecureOrigin))
		case vault.NoMatch:
			return action.New(vault.CodeFrameDenied, fmt.Sprintf("%s's field is embedded in %s, which is not allowed", name, o.String()),
				vault.Hint(vault.CodeFrameDenied))
		}
	}
	return nil
}

// record audits one use or refusal by name.
func (h *HostSecrets) record(u vault.Use, name string, refusal error) {
	ev, result := vault.AuditUse, "ok"
	if refusal != nil {
		ev, result = vault.AuditRefuse, string(action.CodeOf(refusal))
	}
	origin := ""
	if len(u.Origins) > 0 {
		origin = u.Origins[0]
	}
	row := vault.AuditEntry{TS: time.Now(), Event: ev, Name: name, Session: u.Session, Tab: u.Tab, Actor: u.Actor,
		Action: u.Action, FrameOrigin: origin, Result: result, Detail: "host"}
	if len(u.Origins) > 0 {
		row.TopOrigin = u.Origins[len(u.Origins)-1]
	}
	if h.audit != nil {
		if err := h.audit(row); err != nil {
			h.log.Warn("the audit row of a host secret could not be written", "code", action.CodeOf(err))
		}
	} else {
		h.log.Info("host secret", "event", string(ev), "session", u.Session, "origin", origin, "result", result)
	}
}

func (h *HostSecrets) meta(e *hostEntry) vault.Meta {
	m := vault.Meta{Name: e.name, Kind: e.kind, Domains: patternStrings(e.domains), EmbedOrigins: patternStrings(e.embed),
		Note: "handed over by the host program", CreatedAt: e.added, UpdatedAt: e.added, UseCount: e.uses.Load(), Readable: true}
	for _, p := range e.domains {
		if p.IsAny() {
			m.AnyDomain = true
		}
	}
	if t := e.used.Load(); t > 0 {
		lu := time.Unix(0, t)
		m.LastUsedAt = &lu
	}
	return m
}

func patternStrings(ps []vault.Pattern) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.String())
	}
	return out
}

// List describes a live session's secrets; session is its id or name.
func (h *HostSecrets) List(session string) []vault.Meta {
	h.mu.RLock()
	m := h.bySession[h.resolveLocked(session)]
	es := make([]*hostEntry, 0, len(m))
	for _, e := range m {
		es = append(es, e)
	}
	h.mu.RUnlock()
	out := make([]vault.Meta, 0, len(es))
	for _, e := range es {
		out = append(out, h.meta(e))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Granted returns the metadata of the secrets granted to an agent connection (see
// [HostSecrets.Grant]), never values: they reach every session that agent uses, so they are
// listed before it holds one.
func (h *HostSecrets) Granted(owner string) []vault.Meta {
	h.mu.RLock()
	es := make([]*hostEntry, 0, len(h.byOwner[owner]))
	for _, e := range h.byOwner[owner] {
		es = append(es, e)
	}
	h.mu.RUnlock()
	out := make([]vault.Meta, 0, len(es))
	for _, e := range es {
		out = append(out, h.meta(e))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (h *HostSecrets) Describe(session, name string) (vault.Meta, error) {
	e := h.entry(session, name)
	if e == nil {
		return vault.Meta{}, action.New(vault.CodeUnknown, "no secret with that name", "")
	}
	return h.meta(e), nil
}

// Scope returns the patterns a session's secret may be used under.
func (h *HostSecrets) scope(session, name string) (domains, embed []vault.Pattern, ok bool) {
	e := h.entry(session, name)
	if e == nil {
		return nil, nil, false
	}
	return e.domains, e.embed, true
}

func (h *HostSecrets) known(name string) []vault.KnownScope {
	n, err := vault.NormalizeName(name)
	if err != nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []vault.KnownScope
	for _, sets := range []map[string]map[string]*hostEntry{h.bySession, h.byOwner} {
		for _, m := range sets {
			if e := m[n]; e != nil {
				out = append(out, e.scope())
			}
		}
	}
	for _, r := range h.retired {
		if r.Name == n {
			out = append(out, r.scopes...)
		}
	}
	return out
}

func (h *HostSecrets) Hits(b []byte) []vault.Hit {
	if len(b) == 0 {
		return nil
	}
	_, hits := h.table.Load().Mask(b)
	return hits
}

func (h *HostSecrets) MaskString(s string) string {
	if s == "" {
		return s
	}
	return h.table.Load().MaskString(s)
}

func (h *HostSecrets) MaskBytes(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	return h.table.Load().MaskBytes(b)
}

// maskUnion replaces the union of every source's hits in b: overlapping occurrences form one
// region, replaced by the marker of each secret that extends it, as the vault's table does
// within one table.
func maskUnion(b []byte, sets ...[]vault.Hit) []byte {
	var all []vault.Hit
	for _, s := range sets {
		all = append(all, s...)
	}
	if len(all) == 0 {
		return b
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Start != all[j].Start {
			return all[i].Start < all[j].Start
		}
		return all[i].End > all[j].End
	})
	out := make([]byte, 0, len(b)+16*len(all))
	cur, regEnd, last := 0, -1, ""
	for _, hh := range all {
		if hh.Start < 0 || hh.End > len(b) || hh.Start >= hh.End {
			continue
		}
		if hh.Start < regEnd {
			if hh.End > regEnd {
				if hh.Name != last {
					out = append(out, vault.Marker(hh.Name)...)
					last = hh.Name
				}
				regEnd, cur = hh.End, hh.End
			}
			continue
		}
		out = append(out, b[cur:hh.Start]...)
		out = append(out, vault.Marker(hh.Name)...)
		last, regEnd, cur = hh.Name, hh.End, hh.End
	}
	return append(out, b[cur:]...)
}

// ---- vault and host together ----

// layered resolves each placeholder from the host store when it holds the name for the session
// (a host value shadows a vault value of the same name, in that session only), else from the
// vault.
type layered struct {
	host  *HostSecrets
	vault *vaultSource
}

func (l *layered) Expand(ctx context.Context, u vault.Use, text string) ([]SecretSegment, error) {
	if !vault.HasPlaceholder(text) {
		return []SecretSegment{{Literal: text}}, nil
	}
	parts, err := vault.ParsePlaceholders(text)
	if err != nil {
		return nil, err
	}
	hostN, total := 0, 0
	for _, p := range parts {
		if p.Kind == vault.PartLiteral {
			continue
		}
		total++
		if l.host.Knows(u.Session, p.Name) {
			hostN++
		}
	}
	switch hostN {
	case 0:
		return l.vault.Expand(ctx, u, text)
	case total:
		return l.host.Expand(ctx, u, text)
	}
	// Mixed: placeholder by placeholder, each from its own source, in order. The first refusal
	// stops before any later value is fetched.
	var out []SecretSegment
	for _, p := range parts {
		if p.Kind == vault.PartLiteral {
			out = append(out, SecretSegment{Literal: p.Text})
			continue
		}
		var src SecretSource = l.vault
		if l.host.Knows(u.Session, p.Name) {
			src = l.host
		}
		segs, err := src.Expand(ctx, u, placeholder(p))
		if err != nil {
			WipeSecretSegments(out)
			return nil, err
		}
		out = append(out, segs...)
	}
	return out, nil
}

// placeholder writes a parsed placeholder back as text.
func placeholder(p vault.Part) string {
	if p.Kind == vault.PartTOTP {
		return "<totp>" + p.Name + "</totp>"
	}
	n := p.Name
	if p.Field != "" {
		n += "." + p.Field
	}
	return "<secret>" + n + "</secret>"
}

func (l *layered) Knows(session, name string) bool {
	return l.host.Knows(session, name) || l.vault.Knows(session, name)
}

func (l *layered) List(session string) []vault.Meta {
	out := l.host.List(session)
	for _, m := range l.vault.List(session) {
		if !l.host.Knows(session, m.Name) {
			out = append(out, m)
		}
	}
	return out
}

func (l *layered) Describe(session, name string) (vault.Meta, error) {
	if l.host.Knows(session, name) {
		return l.host.Describe(session, name)
	}
	return l.vault.Describe(session, name)
}

// MaskString and MaskBytes mask the union of both sources' matches on the original text, so a
// value of one source that contains a value of the other is hidden whole.
func (l *layered) MaskString(s string) string {
	if s == "" {
		return s
	}
	b := []byte(s)
	out := maskUnion(b, l.host.Hits(b), l.vault.Hits(b))
	if len(out) == len(b) && string(out) == s {
		return s
	}
	return string(out)
}

func (l *layered) MaskBytes(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	return maskUnion(b, l.host.Hits(b), l.vault.Hits(b))
}

func (l *layered) Hits(b []byte) []vault.Hit { return append(l.host.Hits(b), l.vault.Hits(b)...) }

func (l *layered) scope(session, name string) (domains, embed []vault.Pattern, ok bool) {
	if d, e, ok := l.host.scope(session, name); ok {
		return d, e, true
	}
	return l.vault.scope(session, name)
}

func (l *layered) known(name string) []vault.KnownScope {
	return append(l.host.known(name), l.vault.known(name)...)
}
