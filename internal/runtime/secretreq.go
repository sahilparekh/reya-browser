package runtime

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cookiestore"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Secret requests: an agent asks the person for a secret it does not have, and its call blocks
// until the person supplies the value through the operator channel (the operator token's
// routes, or `reya-browser secret provide` at the terminal), which no agent call can reach. The
// agent only ever learns that the secret was provided, by name. Every request and answer is
// written to the secret-use log; the events carry names, sites and the agent's own text, never
// a value.

// Events about secret requests.
const (
	EventSecretRequested = "secret.requested"
	EventSecretProvided  = "secret.provided"
)

// Defaults of secret requests.
const (
	// SecretRequestTTL is how long an unanswered request stays open.
	SecretRequestTTL = 30 * time.Minute
	// maxOpenRequests bounds the open requests of one session.
	maxOpenRequests = 3
	maxPurpose      = 300
	requestPoll     = 500 * time.Millisecond
)

// SecretRequest is an open request, as the operator sees it. The purpose and the sites were
// written by the agent: show them as such.
type SecretRequest struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Session   string `json:"session"`
	SessionID string `json:"session_id"`
	// Purpose and Sites are the agent's words, masked and shortened.
	Purpose string   `json:"purpose"`
	Sites   []string `json:"sites"`
	// PageSite is the site the session showed when the request was made (registrable domain).
	PageSite string `json:"page_site,omitempty"`
	// PageOrigin is the origin (scheme://host[:port]) of the page the session showed.
	PageOrigin string `json:"page_origin,omitempty"`
	// OwnSites are the requested sites that stand for exactly the page's origin over https (see
	// ownSite): only these are taken when the person names no sites.
	OwnSites []string `json:"own_sites"`
	// SitesMatchPage is false when a requested site is anything other than the page's own
	// origin over https: another host, a wildcard or dot pattern, plain http, another port.
	SitesMatchPage bool `json:"sites_match_page"`
	// PageSite, PageOrigin, OwnSites and SitesMatchPage are as they were when the request was
	// made, and an answer that names no sites is bound to them. PageMoved says the session's
	// page is no longer on PageOrigin; CurrentOrigin is where it is now ("" for no web page).
	PageMoved     bool      `json:"page_moved,omitempty"`
	CurrentOrigin string    `json:"current_origin,omitempty"`
	Agent         string    `json:"agent"`
	OpenedAt      time.Time `json:"opened_at"`
	ExpiresAt     time.Time `json:"expires_at"`
}

type openRequest struct {
	SecretRequest
	done chan struct{} // closed once the value was provided, or the request was cancelled
	// cancelled says why the request ended without an answer (guarded by hitlState.mu).
	cancelled string
	// taken: an answer is being stored. The request stays listed meanwhile, so a wait that
	// starts now still finds it; ended: done is closed (both guarded by hitlState.mu).
	taken, ended bool
}

// hitlState holds the secret-use log and the open requests of a Service.
type hitlState struct {
	once sync.Once
	log  *secretlog.Log

	mu   sync.Mutex
	reqs map[string]*openRequest
}

// SecretLog returns the secret-use log (nil when the service has no log directory).
func (s *Service) SecretLog() *secretlog.Log {
	s.hitl.once.Do(func() {
		if s.o.Dirs.Logs == "" {
			return
		}
		l, err := secretlog.Open(s.o.Dirs.Logs, secretlog.Options{Mask: s.Mask})
		if err != nil {
			s.log.Warn("the secret-use log cannot be opened", "err", err)
			return
		}
		s.hitl.log = l
	})
	return s.hitl.log
}

// logSecret appends to the secret-use log; a failure is logged (without the entry's text).
func (s *Service) logSecret(e secretlog.Entry) {
	if err := s.SecretLog().Append(e); err != nil {
		s.log.Warn("the secret-use log could not be written", "action", e.Action)
	}
}

// currentPageSite is the site of the page a session's active tab shows now ("" without one).
func (s *Service) currentPageSite(id string) string {
	if rt := s.runtimeOf(id); rt != nil {
		if b := rt.current(); b != nil {
			ls := b.Tabs.List()
			for _, t := range ls.Tabs {
				if t.Active {
					return pageSite(t.URL)
				}
			}
		}
	}
	if ss := s.findSession(id); ss != nil {
		return pageSite(ss.Info().URL)
	}
	return ""
}

// currentPageOrigin is currentPageSite's origin (see pageOrigin).
func (s *Service) currentPageOrigin(id string) string {
	if rt := s.runtimeOf(id); rt != nil {
		if b := rt.current(); b != nil {
			ls := b.Tabs.List()
			for _, t := range ls.Tabs {
				if t.Active {
					return pageOrigin(t.URL)
				}
			}
		}
	}
	if ss := s.findSession(id); ss != nil {
		return pageOrigin(ss.Info().URL)
	}
	return ""
}

// pageOrigin is scheme://host[:port] of a web address, the port left out when it is the
// scheme's default, or "" for anything but http and https.
func pageOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	h, err := cookiestore.NormalizeHost(u.Hostname())
	if err != nil || h == "" {
		return ""
	}
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	if p := u.Port(); p != "" && !(u.Scheme == "https" && p == "443") && !(u.Scheme == "http" && p == "80") {
		h += ":" + p
	}
	return u.Scheme + "://" + h
}

// ownSite reports whether a requested site pattern stands for exactly the page's origin, and
// only when that origin is https: the same host, no wildcard or leading dot (which reach other
// hosts), no http:// (which opts the secret into plain http), and no port or the page's own
// (a pattern without a port allows every port, so it counts only for a page on the default
// one). Anything broader is a site the person must be warned about and confirm.
func ownSite(d, origin string) bool {
	o, err := url.Parse(origin)
	if err != nil || o.Scheme != "https" || o.Hostname() == "" {
		return false
	}
	d = strings.ToLower(strings.TrimSpace(d))
	if d == "" || strings.HasPrefix(d, "*") || strings.HasPrefix(d, ".") {
		return false
	}
	if i := strings.Index(d, "://"); i >= 0 {
		if d[:i] != "https" {
			return false
		}
		d = d[i+3:]
	}
	if strings.ContainsAny(d, "/?#@*") {
		return false
	}
	u, err := url.Parse("https://" + d)
	if err != nil || u.Hostname() == "" {
		return false
	}
	h, err := cookiestore.NormalizeHost(u.Hostname())
	ph, perr := cookiestore.NormalizeHost(o.Hostname())
	if err != nil || perr != nil || h != ph {
		return false
	}
	pagePort := o.Port()
	if pagePort == "443" {
		pagePort = ""
	}
	port := u.Port()
	if port == "443" && pagePort == "" {
		port = ""
	}
	return port == pagePort
}

// ownSites returns the sites that are the page's own origin (see ownSite).
func ownSites(sites []string, origin string) []string {
	out := []string{}
	for _, d := range sites {
		if ownSite(d, origin) {
			out = append(out, d)
		}
	}
	return out
}

// pageSite is the registrable domain of an address or origin, or "" when it has none.
func pageSite(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return cookiestore.Registrable(u.Hostname())
}

func cleanText(s string, n int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

// Codes of secret requests.
const (
	// CodeSecretExists: the name belongs to a secret that exists already; a request only ever
	// creates a new one.
	CodeSecretExists action.Code = "SECRET_EXISTS"
	// CodeRequestClosed: the request is no longer open (answered, expired, or its session closed).
	CodeRequestClosed action.Code = "SECRET_REQUEST_CLOSED"
)

// maxOpenTotal bounds the open requests of the whole service.
const maxOpenTotal = 20

// requestSites checks the sites an agent names: each one a host (or *.host) that is a site of
// its own, never a public suffix, a bare wildcard or empty. They come back with the host in its
// ASCII form (A-label, punycode), so a person shown them sees xn--pple-43d.com, not a lookalike
// of apple.com written in other scripts.
func requestSites(sites []string) ([]string, error) {
	out := []string{}
	for _, d := range sites {
		d = strings.ToLower(cleanText(d, 200))
		n, h, err := asciiSite(d)
		if d == "" || err != nil || h == "" || cookiestore.IsPublicSuffix(h) {
			return nil, action.New(vault.CodeScopeInvalid,
				fmt.Sprintf("%q is not a site a secret can be used on", d),
				"Name each site by its own host, such as app.example.com; never a bare *, *.com or com.")
		}
		if !slices.Contains(out, n) && len(out) < 10 {
			out = append(out, n)
		}
	}
	return out, nil
}

// asciiSite rewrites a site pattern ([scheme://][*. or .]host[:port]) with its host in ASCII
// form, and returns that host. Anything else (a path, a query, a login, a wildcard elsewhere) is
// not a site.
func asciiSite(d string) (pattern, host string, err error) {
	scheme, rest := "", d
	if i := strings.Index(d, "://"); i >= 0 {
		scheme, rest = d[:i+3], d[i+3:]
		if s := d[:i]; s != "http" && s != "https" {
			return "", "", fmt.Errorf("scheme %q", s)
		}
	}
	if strings.ContainsAny(rest, "/?#@\\ ") {
		return "", "", fmt.Errorf("not a host")
	}
	prefix := ""
	switch {
	case strings.HasPrefix(rest, "*."):
		prefix, rest = "*.", rest[2:]
	case strings.HasPrefix(rest, "."):
		prefix, rest = ".", rest[1:]
	}
	name, port := rest, ""
	if h, p, err := net.SplitHostPort(rest); err == nil {
		name, port = h, p
	}
	if strings.Contains(name, "*") || name == "" {
		return "", "", fmt.Errorf("not a host")
	}
	h, err := cookiestore.NormalizeHost(name)
	if err != nil || h == "" {
		return "", "", fmt.Errorf("not a host")
	}
	shown := h
	if strings.Contains(h, ":") {
		shown = "[" + h + "]"
	}
	pattern = scheme + prefix + shown
	if port != "" {
		pattern += ":" + port
	}
	return pattern, h, nil
}

// matchesPage reports whether every site is exactly the page's origin over https (see
// ownSite). A session with no web page, or one on plain http, matches nothing.
func matchesPage(sites []string, origin string) bool {
	if origin == "" || len(sites) == 0 {
		return false
	}
	for _, d := range sites {
		if !ownSite(d, origin) {
			return false
		}
	}
	return true
}

// originSite is the site pattern that names exactly an origin: its host (and port when not the
// default) for https, the same with http:// for plain http.
func originSite(origin string) string {
	if h, ok := strings.CutPrefix(origin, "https://"); ok {
		return h
	}
	return origin
}

// secretExists reports whether name is a secret already, in the vault or among the host's.
func (s *Service) secretExists(name string) bool {
	if s.vault != nil {
		if _, err := s.vault.Describe(name); err == nil {
			return true
		}
	}
	return s.host != nil && s.host.HasName(name)
}

// RequestSecret opens a request (or joins the open one for the same session and name) and
// publishes secret.requested for a new one. ref is the session (by id or name). A name that
// exists already is refused: a request only creates new secrets, so the person never re-scopes
// or replaces one by answering an agent.
func (s *Service) RequestSecret(c session.Caller, ref, name, purpose string, sites []string) (SecretRequest, bool, error) {
	n, err := vault.NormalizeName(name)
	if err != nil {
		return SecretRequest{}, false, err
	}
	ss := s.findSession(ref)
	if ss == nil {
		return SecretRequest{}, false, action.New(session.CodeNotFound, "a secret is requested for a session, and there is none",
			"Open the sign-in page first (open), then request the secret.")
	}
	if s.secretExists(n) {
		return SecretRequest{}, false, action.New(CodeSecretExists,
			fmt.Sprintf("%s exists but is not available here", n),
			"Ask the operator to make it usable for this session and site with the secret commands; a request cannot change an existing secret.")
	}
	list, err := requestSites(sites)
	if err != nil {
		return SecretRequest{}, false, err
	}
	info := ss.Info()
	page := s.currentPageSite(info.ID)
	origin := s.currentPageOrigin(info.ID)
	if len(list) == 0 {
		if page == "" || origin == "" {
			return SecretRequest{}, false, action.New(vault.CodeScopeInvalid, "no site was named, and the session shows no web page",
				"Name the sites the secret is for (domains), or open the sign-in page first.")
		}
		list = []string{originSite(origin)}
	}
	now := time.Now()
	s.hitl.mu.Lock()
	if s.hitl.reqs == nil {
		s.hitl.reqs = map[string]*openRequest{}
	}
	if same, err := s.admitLocked(info.ID, info.Name, n, now); same != nil || err != nil {
		s.hitl.mu.Unlock()
		if err != nil {
			return SecretRequest{}, false, err
		}
		return *same, false, nil
	}
	var b [5]byte
	_, _ = rand.Read(b[:])
	req := SecretRequest{ID: "sr_" + hex.EncodeToString(b[:]), Name: n, Session: info.Name, SessionID: info.ID,
		Purpose: s.Mask(cleanText(purpose, maxPurpose)), PageSite: page, PageOrigin: origin, Agent: c.Owner,
		OpenedAt: now.UTC(), ExpiresAt: now.Add(SecretRequestTTL).UTC(), Sites: []string{}}
	for _, d := range list {
		req.Sites = append(req.Sites, s.Mask(d))
	}
	req.OwnSites = ownSites(req.Sites, origin)
	req.SitesMatchPage = matchesPage(req.Sites, origin)
	s.hitl.reqs[req.ID] = &openRequest{SecretRequest: req, done: make(chan struct{})}
	s.hitl.mu.Unlock()
	s.publish(info.ID, EventSecretRequested, map[string]any{"request_id": req.ID, "name": n, "purpose": req.Purpose,
		"sites": req.Sites, "page_site": req.PageSite, "session": info.Name})
	s.logSecret(secretlog.Entry{Action: secretlog.ActionRequested, Name: n, Session: info.Name, Site: req.PageSite})
	return req, true, nil
}

// admitLocked drops expired requests and says whether a new request for name on the session
// may open: same is the session's open request for that name (joined, not opened again); the
// error is the per-session or service-wide limit. s.hitl.mu is held.
func (s *Service) admitLocked(sessionID, sessionName, name string, now time.Time) (same *SecretRequest, err error) {
	open, total := 0, 0
	for id, r := range s.hitl.reqs {
		if now.After(r.ExpiresAt) {
			delete(s.hitl.reqs, id)
			continue
		}
		total++
		if r.SessionID == sessionID {
			if r.Name == name {
				out := r.SecretRequest
				return &out, nil
			}
			open++
		}
	}
	if open >= maxOpenRequests || total >= maxOpenTotal {
		return nil, action.New(vault.CodeRequestLimit,
			fmt.Sprintf("too many secret requests are open (%d for session %q, %d in all)", open, sessionName, total),
			"Wait for the person to answer those first.")
	}
	return nil, nil
}

func (s *Service) publish(session, typ string, data map[string]any) {
	if s.bus == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	s.bus.Publish(events.Event{Session: session, Type: typ, Data: raw})
}

// WaitSecret blocks until the request is answered, available (known gives whether the session
// can use the secret now, however it got there), or the time is up (SECRET_REQUEST_TIMEOUT; the
// request stays open). A request cancelled meanwhile (its session closed) ends the wait with
// SECRET_REQUEST_CLOSED.
func (s *Service) WaitSecret(ctx context.Context, req SecretRequest, timeout time.Duration, known func() bool) error {
	s.hitl.mu.Lock()
	r := s.hitl.reqs[req.ID]
	s.hitl.mu.Unlock()
	if r == nil {
		if known() {
			return nil
		}
		return action.New(CodeRequestClosed, "the request for "+req.Name+" is no longer open", "Request it again.")
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(requestPoll)
	defer tick.Stop()
	for {
		if known() {
			s.closeRequest(req.ID, "")
			return nil
		}
		select {
		case <-r.done:
			s.hitl.mu.Lock()
			why := r.cancelled
			s.hitl.mu.Unlock()
			if why != "" {
				return action.New(CodeRequestClosed, "the request for "+req.Name+" was cancelled: "+why, "")
			}
			return nil
		case <-tick.C:
		case <-timer.C:
			s.logSecret(secretlog.Entry{Action: secretlog.ActionRequestTimeout, Name: req.Name, Session: req.Session, Site: req.PageSite})
			return action.New(vault.CodeRequestTimeout,
				fmt.Sprintf("nobody provided %s within %s; the request stays open until %s", req.Name, timeout.Round(time.Second),
					req.ExpiresAt.Local().Format("15:04")),
				"Call the request again to keep waiting; never ask for the value in chat.")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// closeRequest drops an open request and wakes its waiters; why says it was cancelled.
func (s *Service) closeRequest(id, why string) *openRequest {
	s.hitl.mu.Lock()
	defer s.hitl.mu.Unlock()
	r := s.hitl.reqs[id]
	if r != nil {
		s.endRequestLocked(r, why)
	}
	return r
}

// endRequestLocked drops r and wakes its waiters, once; why says it was cancelled.
func (s *Service) endRequestLocked(r *openRequest, why string) {
	if s.hitl.reqs[r.ID] == r {
		delete(s.hitl.reqs, r.ID)
	}
	if !r.ended {
		r.ended = true
		r.cancelled = why
		close(r.done)
	}
}

// cancelRequests cancels the open requests of a session that closed: nobody can answer them.
func (s *Service) cancelRequests(sessionID string) {
	s.hitl.mu.Lock()
	var ids []string
	for id, r := range s.hitl.reqs {
		if r.SessionID == sessionID {
			ids = append(ids, id)
		}
	}
	s.hitl.mu.Unlock()
	for _, id := range ids {
		s.closeRequest(id, "the session closed")
	}
}

// SecretRequests lists the open requests, oldest first. It is for the operator.
func (s *Service) SecretRequests() []SecretRequest {
	now := time.Now()
	s.hitl.mu.Lock()
	out := make([]SecretRequest, 0, len(s.hitl.reqs))
	for id, r := range s.hitl.reqs {
		if now.After(r.ExpiresAt) {
			delete(s.hitl.reqs, id)
			continue
		}
		out = append(out, r.SecretRequest)
	}
	s.hitl.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].OpenedAt.Before(out[j].OpenedAt) })
	for i := range out {
		// The page may have moved on since the request. What the request was made on stays
		// what an answer without sites is bound to; the person is told where the page is now.
		if s.findSession(out[i].SessionID) != nil {
			if cur := s.currentPageOrigin(out[i].SessionID); cur != out[i].PageOrigin {
				out[i].PageMoved, out[i].CurrentOrigin = true, cur
			}
		}
	}
	return out
}

// ProvideSecret answers a request with the person's value: it is handed to the session (when the
// host source is on) or stored in the vault, for domains. Without domains it is scoped to the
// requested sites that are the page's own site, and to nothing else: any other site must be
// named by the person. A name that exists already is refused (a request never replaces or
// re-scopes a secret), as is a request that has expired or was answered already: of two answers
// at once exactly one is taken. The value is copied where it is kept; the caller wipes its own
// buffer. It is for the operator channel only.
func (s *Service) ProvideSecret(id string, value []byte, domains []string) (SecretRequest, string, error) {
	if len(value) == 0 {
		return SecretRequest{}, "", action.New(vault.CodeValueInvalid, "the value is empty", "")
	}
	// Take the request: from here on no other answer can.
	now := time.Now()
	s.hitl.mu.Lock()
	r := s.hitl.reqs[id]
	if r != nil && (r.taken || r.ended) {
		r = nil
	}
	if r != nil {
		r.taken = true
	}
	s.hitl.mu.Unlock()
	if r == nil {
		return SecretRequest{}, "", action.New(CodeRequestClosed, "there is no open secret request "+id,
			"List the open requests (`reya-browser secret provide` without arguments).")
	}
	end := func(why string) {
		s.hitl.mu.Lock()
		s.endRequestLocked(r, why)
		s.hitl.mu.Unlock()
	}
	// putBack leaves the request open after a refused answer (unless its session has gone).
	putBack := func() {
		if s.findSession(r.SessionID) == nil {
			end("the session closed")
			return
		}
		s.hitl.mu.Lock()
		r.taken = false
		s.hitl.mu.Unlock()
	}
	if now.After(r.ExpiresAt) {
		end("it expired")
		return SecretRequest{}, "", action.New(CodeRequestClosed, "the request "+id+" has expired", "The agent must ask again.")
	}
	if s.secretExists(r.Name) {
		putBack()
		return SecretRequest{}, "", action.New(CodeSecretExists, r.Name+" exists already; a request cannot replace or re-scope it",
			"Change it with `reya-browser secret add` (vault) or the host's secrets hand-over, then let the agent carry on.")
	}
	if len(domains) == 0 {
		// Only the page's own origin over https is taken without being named: a broader
		// pattern, another host or plain http needs the person to name it. That origin is the
		// one the request was made on, as the person was shown it; if the session's page has
		// moved since, the agent may have taken it elsewhere between the listing and this
		// answer, and the answer must name its sites.
		if cur := s.currentPageOrigin(r.SessionID); s.findSession(r.SessionID) != nil && cur != r.PageOrigin {
			putBack()
			where := cur
			if where == "" {
				where = "no web page"
			}
			return SecretRequest{}, "", action.New(vault.CodeScopeInvalid,
				fmt.Sprintf("the session's page has moved from %s to %s since %s was requested, so no site is taken without being named",
					cmp.Or(r.PageOrigin, "no web page"), s.Mask(where), r.Name),
				"Check what the session shows, then answer again naming the sites the value may be typed on (domains, or --domains).")
		}
		domains = r.OwnSites
	}
	list, err := requestSites(domains)
	if err == nil && len(list) == 0 {
		err = action.New(vault.CodeScopeInvalid, "no confirmed site for "+r.Name,
			"Name the sites the value may be typed on; none of the requested sites is exactly the page's own https origin.")
	}
	if err != nil {
		putBack()
		return SecretRequest{}, "", err
	}
	store := ""
	switch {
	case s.host != nil:
		err = s.host.Add(r.SessionID, HostSecret{Name: r.Name, Value: string(value), Domains: list})
		store = "host"
	case s.vault != nil:
		ds := slices.Clone(list)
		_, err = s.vault.Put(vault.PutRequest{Name: r.Name, Value: value, Scope: vault.ScopeUpdate{Domains: &ds}, Actor: vault.ActorCLI})
		store = "vault"
	default:
		err = action.New(CodeSecretsOff, "this service has no place to keep the value",
			`Set secrets.source to "host" or "vault+host", or add the secret with `+"`reya-browser secret add`"+` and restart the service.`)
	}
	if err != nil {
		putBack()
		return SecretRequest{}, "", err
	}
	end("")
	s.publish(r.SessionID, EventSecretProvided, map[string]any{"request_id": id, "name": r.Name, "session": r.Session, "sites": list})
	s.logSecret(secretlog.Entry{Action: secretlog.ActionProvided, Name: r.Name, Session: r.Session, Site: r.PageSite, Detail: store})
	out := r.SecretRequest
	out.Sites = list
	return out, store, nil
}

// HasName reports whether any session or owner holds a host secret of this name.
func (h *HostSecrets) HasName(name string) bool {
	n, err := vault.NormalizeName(name)
	if err != nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, m := range h.bySession {
		if m[n] != nil {
			return true
		}
	}
	for _, m := range h.byOwner {
		if m[n] != nil {
			return true
		}
	}
	return false
}

// Add hands one more secret to a live session (by id), replacing one of the same name. A session
// that has closed is refused with SESSION_NOT_FOUND.
func (h *HostSecrets) Add(id string, sec HostSecret) error {
	entries, err := compileHost([]HostSecret{sec})
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, live := h.names[id]; !live {
		wipeEntries(entries)
		return action.New(session.CodeNotFound, "secrets: no open session has this id",
			"The session closed; the agent must open a new one and ask again.")
	}
	next := make(map[string]*hostEntry, len(h.bySession[id])+1)
	for k, e := range h.bySession[id] {
		next[k] = e
	}
	for k, e := range entries {
		if old := next[k]; old != nil {
			h.retireLocked(map[string]*hostEntry{k: old})
		}
		next[k] = e
	}
	h.bySession[id] = next
	h.rebuildLocked()
	return nil
}

// logUse writes the secret-use log rows of one placeholder expansion: each secret typed, or the
// names a refusal concerned, with the site of the field's frame.
func (rt *Session) logUse(origins []string, text string, segs []SecretSegment, err error) {
	site := ""
	if len(origins) > 0 {
		site = origins[0]
	}
	if err == nil {
		for _, sg := range segs {
			if sg.Secret {
				rt.svc.logSecret(secretlog.Entry{Action: secretlog.ActionUsed, Name: sg.Name, Session: rt.name, Site: site})
			}
		}
		return
	}
	parts, perr := vault.ParsePlaceholders(text)
	if perr != nil {
		return
	}
	for _, p := range parts {
		if p.Kind != vault.PartLiteral {
			rt.svc.logSecret(secretlog.Entry{Action: secretlog.ActionRefused, Name: p.Name, Session: rt.name, Site: site,
				Detail: string(action.CodeOf(err))})
		}
	}
}
