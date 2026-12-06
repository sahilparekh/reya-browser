package network

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Scopes of a list.
const (
	ScopeNav     = "nav"     // the tab since its last main-frame navigation
	ScopeAction  = "action"  // changed since the agent's previous command
	ScopeSession = "session" // everything retained
)

// Query holds list parameters as an agent or a CLI gives them. ParseQuery
// turns it into a Filter.
type Query struct {
	Scope string // nav (default), action or session
	// Tab is a tab id, or "all". Empty means ActiveTab, or all tabs when
	// that is empty too.
	Tab       string
	ActiveTab string
	// ActionSeq is the update cursor at the agent's previous command, used by
	// scope=action.
	ActionSeq uint64

	URL    string // substring, glob or /regex/ (see URLMatcher)
	Method string // csv: GET,POST
	Type   string // csv of resource types or groups (api, static, all); !x hides successful x. Default !static.
	Status string // 200, 2xx, 400-599, 2xx-3xx, !2xx, failed, pending, aborted, download; csv
	Since  string // RFC3339, -30s, or a cursor n123
	Until  string
	After  string // cursor n123: entries changed after it
	Before string // cursor n123: entries last changed before it
	Q      string // case-insensitive text in URL, stored bodies and messages; /re/ for a regex

	HasBody *bool
	Limit   int // tail: the last Limit matches; default 50
	// Internal includes the browser's own traffic (internal pages,
	// extensions, the new-tab page), hidden by default.
	Internal bool
}

// DefaultListLimit is the default Query.Limit.
const DefaultListLimit = 50

// MaxListLimit caps Query.Limit.
const MaxListLimit = 1000

// Filter is a compiled query. The zero Filter matches every entry except
// the browser's own traffic (see Internal).
type Filter struct {
	Scope     string
	Tab       string // "" means all tabs
	ActionSeq uint64

	URL     *URLMatcher
	Methods map[string]bool
	Types   map[string]bool // include only these (nil: all)
	Hide    map[string]bool // hide successful entries of these types
	Status  *StatusMatcher

	Since, Until       time.Time
	SinceSeq, UntilSeq uint64 // since/until given as cursors (update sequence)
	After, Before      uint64

	HasBody *bool
	// Internal includes browser-internal entries (Entry.Internal), which
	// are hidden otherwise.
	Internal bool
	Q        string
	QRe      *regexp.Regexp

	Limit int

	// desc describes the filter for a list header: "type !static".
	desc []string
}

// resourceTypes are the lower-cased CDP resource types.
var resourceTypes = map[string]bool{
	"document": true, "stylesheet": true, "image": true, "media": true, "font": true, "script": true,
	"texttrack": true, "xhr": true, "fetch": true, "prefetch": true, "eventsource": true, "websocket": true,
	"manifest": true, "signedexchange": true, "ping": true, "cspviolationreport": true, "preflight": true,
	"fedcm": true, "other": true,
}

// typeGroups are the named groups of resource types.
var typeGroups = map[string][]string{
	"api":    {"xhr", "fetch"},
	"static": {"image", "font", "stylesheet", "script", "media"},
}

// ParseQuery compiles q. now resolves relative times. Errors carry
// CodeBadFilter.
func ParseQuery(q Query, now time.Time) (*Filter, error) {
	f := &Filter{ActionSeq: q.ActionSeq}
	switch s := strings.ToLower(strings.TrimSpace(q.Scope)); s {
	case "", ScopeNav:
		f.Scope = ScopeNav
	case ScopeAction, ScopeSession:
		f.Scope = s
	default:
		return nil, badFilter("scope %q is not one of nav, action, session", q.Scope)
	}
	f.desc = append(f.desc, "scope "+f.Scope)

	switch tab := strings.TrimSpace(q.Tab); {
	case strings.EqualFold(tab, "all"):
		f.desc = append(f.desc, "tab all")
	case tab != "":
		f.Tab = tab
	default:
		f.Tab = q.ActiveTab
	}
	if f.Tab != "" {
		f.desc = append(f.desc, "tab "+f.Tab)
	}

	m, err := CompileURL(q.URL)
	if err != nil {
		return nil, err
	}
	f.URL = m
	if q.URL != "" {
		f.desc = append(f.desc, "url "+q.URL)
	}

	if s := strings.TrimSpace(q.Method); s != "" {
		f.Methods = map[string]bool{}
		for _, part := range strings.Split(s, ",") {
			p := strings.ToUpper(strings.TrimSpace(part))
			if p == "" {
				continue
			}
			if !isToken(p) {
				return nil, badFilter("method %q is not an HTTP method", part)
			}
			f.Methods[p] = true
		}
		f.desc = append(f.desc, "method "+s)
	}

	typ := strings.TrimSpace(q.Type)
	if typ == "" {
		typ = "!static"
	}
	if err := f.parseTypes(typ); err != nil {
		return nil, err
	}
	f.desc = append(f.desc, "type "+typ)

	if s := strings.TrimSpace(q.Status); s != "" {
		sm, err := ParseStatus(s)
		if err != nil {
			return nil, err
		}
		f.Status = sm
		f.desc = append(f.desc, "status "+s)
	}

	if f.Since, f.SinceSeq, err = parseTimeOrCursor("since", q.Since, now); err != nil {
		return nil, err
	}
	if f.Until, f.UntilSeq, err = parseTimeOrCursor("until", q.Until, now); err != nil {
		return nil, err
	}
	if f.After, err = parseCursor("after", q.After); err != nil {
		return nil, err
	}
	if f.Before, err = parseCursor("before", q.Before); err != nil {
		return nil, err
	}
	f.HasBody = q.HasBody
	if f.Internal = q.Internal; f.Internal {
		f.desc = append(f.desc, "browser-internal included")
	}

	if s := q.Q; s != "" {
		if len(s) > maxPatternLen {
			return nil, badFilter("q is %d bytes long; the limit is %d", len(s), maxPatternLen)
		}
		if len(s) >= 2 && strings.HasPrefix(s, "/") && strings.HasSuffix(s, "/") {
			re, err := regexp.Compile("(?i)" + s[1:len(s)-1])
			if err != nil {
				return nil, badFilter("q regex %s does not compile: %v", s, err)
			}
			f.QRe = re
		} else {
			f.Q = strings.ToLower(s)
		}
		f.desc = append(f.desc, "q "+s)
	}

	switch {
	case q.Limit < 0:
		return nil, badFilter("limit %d is negative", q.Limit)
	case q.Limit == 0:
		f.Limit = DefaultListLimit
	default:
		f.Limit = min(q.Limit, MaxListLimit)
	}
	return f, nil
}

func (f *Filter) parseTypes(s string) error {
	for _, part := range strings.Split(s, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		if p == "" {
			continue
		}
		var names []string
		switch {
		case p == "all":
			if neg {
				return badFilter("type !all would hide everything")
			}
			continue
		case typeGroups[p] != nil:
			names = typeGroups[p]
		case resourceTypes[p]:
			names = []string{p}
		default:
			return badFilter("type %q is not a resource type or group (api, static, all, document, xhr, fetch, script, …)", part)
		}
		for _, n := range names {
			if neg {
				if f.Hide == nil {
					f.Hide = map[string]bool{}
				}
				f.Hide[n] = true
			} else {
				if f.Types == nil {
					f.Types = map[string]bool{}
				}
				f.Types[n] = true
			}
		}
	}
	return nil
}

func isToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return s != ""
}

// parseCursor parses "n123" (or "123").
func parseCursor(name, s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(s, "n"), 10, 64)
	if err != nil {
		return 0, badFilter("%s %q is not a cursor such as n123", name, s)
	}
	return n, nil
}

func parseTimeOrCursor(name, s string, now time.Time) (time.Time, uint64, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return time.Time{}, 0, nil
	case strings.HasPrefix(s, "n"):
		n, err := parseCursor(name, s)
		return time.Time{}, n, err
	case strings.HasPrefix(s, "-"):
		d, err := time.ParseDuration(s)
		if err != nil {
			return time.Time{}, 0, badFilter("%s %q is not a relative time such as -30s or -5m", name, s)
		}
		return now.Add(d), 0, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, 0, badFilter("%s %q is not RFC3339, a relative time (-30s) or a cursor (n123)", name, s)
	}
	return t, 0, nil
}

// StatusMatcher matches the status forms of a filter.
type StatusMatcher struct {
	pos, neg []statusTerm
}

type statusTerm struct {
	lo, hi  int // inclusive HTTP status range
	failed  bool
	pending bool
	state   string // aborted or download
}

// ParseStatus parses a comma-separated list of 200, 2xx, 400-599, 2xx-3xx,
// failed and pending, each optionally negated with !.
func ParseStatus(s string) (*StatusMatcher, error) {
	m := &StatusMatcher{}
	for _, part := range strings.Split(s, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimSpace(strings.TrimPrefix(p, "!"))
		if p == "" {
			continue
		}
		t, err := parseStatusTerm(p)
		if err != nil {
			return nil, err
		}
		if neg {
			m.neg = append(m.neg, t)
		} else {
			m.pos = append(m.pos, t)
		}
	}
	if len(m.pos) == 0 && len(m.neg) == 0 {
		return nil, badFilter("status %q is empty", s)
	}
	return m, nil
}

func parseStatusTerm(p string) (statusTerm, error) {
	switch p {
	case "failed":
		return statusTerm{failed: true}, nil
	case "pending":
		return statusTerm{pending: true}, nil
	case "aborted", "canceled", "cancelled":
		return statusTerm{state: StateAborted}, nil
	case "download", "downloads":
		return statusTerm{state: StateDownload}, nil
	}
	lo, hi, isRange := strings.Cut(p, "-")
	a, err := parseStatusBound(lo, false)
	if err != nil {
		return statusTerm{}, err
	}
	if !isRange {
		b, _ := parseStatusBound(lo, true)
		return statusTerm{lo: a, hi: b}, nil
	}
	b, err := parseStatusBound(hi, true)
	if err != nil {
		return statusTerm{}, err
	}
	if b < a {
		return statusTerm{}, badFilter("status range %q is backwards", p)
	}
	return statusTerm{lo: a, hi: b}, nil
}

// parseStatusBound parses 200 or 2xx; for 2xx, upper picks 299 over 200.
func parseStatusBound(s string, upper bool) (int, error) {
	if len(s) == 3 && s[0] >= '1' && s[0] <= '5' && s[1:] == "xx" {
		base := int(s[0]-'0') * 100
		if upper {
			return base + 99, nil
		}
		return base, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 100 || n > 599 || len(s) != 3 {
		return 0, badFilter("status %q is not 100-599, a class such as 2xx, failed, pending, aborted or download", s)
	}
	return n, nil
}

func (t statusTerm) match(e *Entry) bool {
	switch {
	case t.failed:
		return e.State == StateFailed
	case t.pending:
		return e.State == StatePending
	case t.state != "":
		return e.State == t.state
	}
	return e.Status >= t.lo && e.Status <= t.hi
}

// Match reports whether e's status matches.
func (m *StatusMatcher) Match(e *Entry) bool {
	if m == nil {
		return true
	}
	for _, t := range m.neg {
		if t.match(e) {
			return false
		}
	}
	if len(m.pos) == 0 {
		return true
	}
	for _, t := range m.pos {
		if t.match(e) {
			return true
		}
	}
	return false
}

// matchMeta checks everything except scope, cursors and q. The URL is matched as results show
// it, masked again with m (see renderMask): an entry stored before a value became known shows
// it as [secret:NAME], and a url pattern must not tell, through which entries it lists, what
// the stored URL holds there. The other fields are matched as exact values the agent is shown
// whole (method, type, status, tab), never as text it could probe part of.
func (f *Filter) matchMeta(e *Entry, m Masker) bool {
	if e.Private {
		return false
	}
	if e.Internal && !f.Internal {
		return false
	}
	if f.Tab != "" && e.Tab != f.Tab {
		return false
	}
	if f.URL != nil && !f.URL.Empty() && !f.URL.Match(renderMask(m, e.URL)) {
		return false
	}
	if f.Methods != nil && !f.Methods[e.Method] {
		return false
	}
	if f.Types != nil && !f.Types[e.Type] {
		return false
	}
	if f.Hide != nil && f.Hide[e.Type] && !e.Failed() {
		return false
	}
	if !f.Status.Match(e) {
		return false
	}
	if !f.Since.IsZero() && e.Start.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && e.Start.After(f.Until) {
		return false
	}
	if f.SinceSeq > 0 && e.UpdSeq <= f.SinceSeq {
		return false
	}
	if f.UntilSeq > 0 && e.UpdSeq > f.UntilSeq {
		return false
	}
	if f.HasBody != nil {
		has := e.RespBody != nil && (e.RespBody.State == BodyStored || e.RespBody.State == BodyLazy)
		if has != *f.HasBody {
			return false
		}
	}
	return true
}

// Describe returns the filter's header terms, such as "scope nav · type !static".
func (f *Filter) Describe() string { return strings.Join(f.desc, " · ") }
