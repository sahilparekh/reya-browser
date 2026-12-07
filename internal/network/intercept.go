package network

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// The Fetch domain: only the Router sends these.
const (
	mFetchEnable          = "Fetch.enable"
	mFetchDisable         = "Fetch.disable"
	mFetchContinueRequest = "Fetch.continueRequest"
	mFetchContinueResp    = "Fetch.continueResponse"
	mFetchFulfillRequest  = "Fetch.fulfillRequest"
	mFetchFailRequest     = "Fetch.failRequest"
	mFetchContinueAuth    = "Fetch.continueWithAuth"
	evFetchRequestPaused  = "Fetch.requestPaused"
	evFetchAuthRequired   = "Fetch.authRequired"
)

// Interception stages.
const (
	StageRequest  = "request"
	StageResponse = "response"
)

// Rule actions.
const (
	DoBlock    = "block"
	DoMock     = "mock"
	DoModify   = "modify"
	DoDelay    = "delay"
	DoContinue = "continue"
)

// cdpResourceTypes maps our lower-case names to the protocol's.
var cdpResourceTypes = map[string]string{
	"document": "Document", "stylesheet": "Stylesheet", "image": "Image", "media": "Media", "font": "Font",
	"script": "Script", "texttrack": "TextTrack", "xhr": "XHR", "fetch": "Fetch", "prefetch": "Prefetch",
	"eventsource": "EventSource", "websocket": "WebSocket", "manifest": "Manifest", "signedexchange": "SignedExchange",
	"ping": "Ping", "cspviolationreport": "CSPViolationReport", "preflight": "Preflight", "fedcm": "FedCM", "other": "Other",
}

// Mock is a canned response.
type Mock struct {
	Status      int               `json:"status,omitempty"` // default 200
	Headers     map[string]string `json:"headers,omitempty"`
	Body        string            `json:"body,omitempty"`
	JSON        json.RawMessage   `json:"json,omitempty"` // sent compact, with content-type application/json
	ContentType string            `json:"content_type,omitempty"`
	// AllowOrigin adds CORS headers (and answers preflights) so a
	// cross-origin page can read the mock. "*" or an origin.
	AllowOrigin string `json:"allow_origin,omitempty"`
}

// Modify changes a request (request stage) or a response's status and
// headers (response stage).
type Modify struct {
	SetHeaders         map[string]string `json:"set_headers,omitempty"`
	RemoveHeaders      []string          `json:"remove_headers,omitempty"`
	URL                string            `json:"url,omitempty"`
	Method             string            `json:"method,omitempty"`
	PostData           *string           `json:"post_data,omitempty"`
	SetResponseHeaders map[string]string `json:"set_response_headers,omitempty"`
	Status             int               `json:"status,omitempty"`
}

// RuleSpec describes an interception rule.
type RuleSpec struct {
	URL     string   `json:"url"`              // substring, glob or /regex/; empty matches every URL
	Method  string   `json:"method,omitempty"` // csv
	Types   []string `json:"types,omitempty"`  // resource types or groups
	Stage   string   `json:"stage,omitempty"`  // request (default) or response
	Do      string   `json:"do"`
	Mock    *Mock    `json:"mock,omitempty"`
	Modify  *Modify  `json:"modify,omitempty"`
	DelayMS int      `json:"delay_ms,omitempty"`
	Times   int      `json:"times,omitempty"` // 0 means unlimited
	Tab     string   `json:"tab,omitempty"`   // only requests of this tab
}

// RuleInfo describes a rule for results.
type RuleInfo struct {
	ID            string   `json:"rule"`
	Spec          RuleSpec `json:"spec"`
	Hits          int      `json:"hits"`
	FetchPatterns int      `json:"fetch_patterns"`
	Warnings      []string `json:"warnings,omitempty"`
}

type rule struct {
	id      string
	spec    RuleSpec
	url     *URLMatcher
	methods map[string]bool
	types   map[string]bool
	hits    int
	warn    []string
	stamp   uint64 // the clock's count when the call that added the rule began (RouterConfig.Known)
}

// RequestPattern is a browser-side Fetch pattern: urlPattern uses * and ?
// wildcards; ResourceType is a protocol type ("Image") or empty; Stage is
// request or response.
type RequestPattern struct {
	URLPattern   string
	ResourceType string
	Stage        string
}

// Handler lets another package take part in interception through the single
// router: HTTP authentication answers, scratch responses.
type Handler struct {
	// Name identifies the handler in logs.
	Name string
	// Patterns are the requests to pause for this handler.
	Patterns []RequestPattern
	// Handle runs for paused requests that match Patterns, before any rule.
	// It answers the request through the Paused methods and returns true,
	// or returns false to leave it to the rules.
	Handle func(ctx context.Context, p *Paused) bool
	// Auth, if set, answers authentication challenges (it turns on
	// handleAuthRequests). Return ok=false to leave the challenge to the
	// next handler; the browser's default handling applies if none answers.
	Auth func(ctx context.Context, a *AuthChallenge) (resp AuthResponse, ok bool)
}

// AuthChallenge is a paused authentication request.
type AuthChallenge struct {
	Tab            string
	URL            string
	Source, Origin string // Source is Server or Proxy
	Scheme, Realm  string
	ResourceType   string
}

// AuthResponse answers a challenge: Response is Default, CancelAuth or
// ProvideCredentials (with Username and Password).
type AuthResponse struct {
	Response string
	Username string
	Password string
}

// MaxRules and MaxHandlers cap what one Router holds.
const (
	MaxRules    = 256
	MaxHandlers = 64
)

// RouterConfig configures a Router.
type RouterConfig struct {
	// Recorder, if set, records which rule handled each request.
	Recorder *Recorder
	// Bus and Session receive network.stealth warnings (and
	// network.intercepted when there is no Recorder).
	Bus     events.Bus
	Session string
	// PausedTimeout bounds the handling of one paused request; on timeout or
	// error the request is continued. Zero means 10s.
	PausedTimeout time.Duration
	// MaxDelay caps a rule's delay. Zero means 60s.
	MaxDelay time.Duration
	Logger   *slog.Logger
	// BeforeChange, if set, runs before a mock or modify rule answers a
	// request, so the caller learns which requests carry content it wrote.
	// Returning false refuses the change: the request is failed
	// (BlockedByClient) instead. It is not called for block, delay or
	// continue rules, nor for handlers.
	BeforeChange func(ctx context.Context, c Change) bool
	// Known, if set, counts the changes to the set of values the service hides (package
	// epoch). A rule is stamped with the count its call began at, and a rule whose stamp is no
	// longer fresh is listed without what it was given (it still applies): what an agent wrote
	// into a rule before a value was known is not shown back to it after. Nil lists every rule
	// whole.
	Known *epoch.Clock
}

// Change is a request a mock or modify rule is about to answer.
type Change struct {
	Tab          string    // the tab whose target paused it ("" when unknown)
	TargetID     target.ID // the target that paused it
	URL          string
	ResourceType string // lower-case
	Stage        string
	Rule         string
	Do           string // DoMock or DoModify
}

// Router is the single owner of the Fetch domain on every target of a
// session. It keeps the browser-side pattern list to the union of what its
// rules and handlers need, so requests nobody wants are never paused, and
// answers every paused request exactly once (continuing it on any error).
type Router struct {
	cfg RouterConfig
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	push sync.Mutex // serializes sending state to targets

	mu       sync.Mutex
	closed   bool
	nextRule int
	rules    []*rule
	handlers []*Handler
	targets  map[target.SessionID]*routerTarget
	blocked  []string // Network.setBlockedURLs patterns (URLPattern syntax)
	legacy   []string // the same as legacy wildcard patterns
	stats    RouterStats
}

type routerTarget struct {
	t      Target
	tab    string
	remove []func()
	// Guarded by Router.push.
	enabled bool           // Fetch is enabled
	synced  bool           // pats and auth are what the browser last accepted
	pats    []fetchPattern // the patterns last sent with Fetch.enable
	auth    bool           // handleAuthRequests was last sent
	blockOn bool           // a blocked-URL list was sent
}

// RouterStats count interception.
type RouterStats struct {
	Paused    uint64 `json:"paused"`
	Blocked   uint64 `json:"blocked"`
	Mocked    uint64 `json:"mocked"`
	Modified  uint64 `json:"modified"`
	Delayed   uint64 `json:"delayed"`
	Continued uint64 `json:"continued"`
	Errors    uint64 `json:"errors"`
}

// NewRouter returns a Router. Attach every target of the session to it.
func NewRouter(cfg RouterConfig) *Router {
	if cfg.PausedTimeout <= 0 {
		cfg.PausedTimeout = 10 * time.Second
	}
	if cfg.MaxDelay <= 0 {
		cfg.MaxDelay = 60 * time.Second
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Router{cfg: cfg, log: log, ctx: ctx, cancel: cancel, targets: map[target.SessionID]*routerTarget{}}
}

// closeCallTimeout bounds each best-effort call made while closing.
const closeCallTimeout = 2 * time.Second

// Close stops routing. Requests being handled stop waiting (a delay is cut
// short) and are continued; Fetch is disabled and the blocked-URL list is
// cleared on every target, so nothing is left paused with nobody to answer.
func (r *Router) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	targets := r.targetListLocked()
	var removes []func()
	for _, rt := range r.targets {
		removes = append(removes, rt.remove...)
	}
	r.mu.Unlock()
	r.cancel()
	r.push.Lock()
	for _, rt := range targets {
		select {
		case <-rt.t.Done():
			continue
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), closeCallTimeout)
		if rt.enabled {
			if err := rt.t.Call(ctx, mFetchDisable, nil, nil); err != nil {
				r.log.Debug("network: disabling interception on close failed", "err", err)
			}
			rt.enabled = false
		}
		if rt.blockOn {
			if err := rt.t.Call(ctx, mSetBlockedURLs, map[string]any{"urlPatterns": []any{}}, nil); err != nil {
				r.log.Debug("network: clearing blocked URLs on close failed", "err", err)
			}
			rt.blockOn = false
		}
		cancel()
	}
	r.push.Unlock()
	for _, rm := range removes {
		rm()
	}
	r.wg.Wait()
}

// Attach adds a target. Its Fetch patterns and blocked URLs are applied
// before Attach returns, so call it before the target resumes.
func (r *Router) Attach(ctx context.Context, t Target, tab string) error {
	if tab == "" && t.TargetType() == "service_worker" {
		tab = "sw"
	}
	rt := &routerTarget{t: t, tab: tab}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return closedErr()
	}
	if _, ok := r.targets[t.ID()]; ok {
		r.mu.Unlock()
		return nil
	}
	r.targets[t.ID()] = rt
	r.mu.Unlock()
	removes := []func(){
		t.OnEvent(evFetchRequestPaused, func(ev cdp.Event) { r.onPaused(rt, ev) }),
		t.OnEvent(evFetchAuthRequired, func(ev cdp.Event) { r.onAuth(rt, ev) }),
	}
	r.mu.Lock()
	if r.closed {
		// Close ran meanwhile and saw no handlers to remove.
		r.mu.Unlock()
		for _, rm := range removes {
			rm()
		}
		return closedErr()
	}
	rt.remove = removes
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		select {
		case <-t.Done():
			r.mu.Lock()
			delete(r.targets, t.ID())
			r.mu.Unlock()
		case <-r.ctx.Done():
		}
	}()
	r.push.Lock()
	defer r.push.Unlock()
	if err := r.pushTarget(ctx, rt); err != nil {
		return err
	}
	return r.pushBlocked(ctx, rt)
}

// AddRule validates and adds a rule, then updates every target's patterns.
func (r *Router) AddRule(ctx context.Context, spec RuleSpec) (RuleInfo, error) {
	ru, err := compileRule(spec)
	if err != nil {
		return RuleInfo{}, err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return RuleInfo{}, closedErr()
	}
	if len(r.rules) >= MaxRules {
		r.mu.Unlock()
		return RuleInfo{}, action.New(CodeRuleInvalid, fmt.Sprintf("too many interception rules (the limit is %d)", MaxRules),
			"Remove rules you no longer need with network(action=unroute), or merge them into a glob or /regex/.")
	}
	r.nextRule++
	ru.id = "q" + strconv.Itoa(r.nextRule)
	ru.stamp = r.cfg.Known.From(ctx)
	r.rules = append(r.rules, ru)
	info := r.infoLocked(ru)
	r.mu.Unlock()
	if err := r.pushAll(ctx); err != nil {
		return info, err
	}
	return info, nil
}

// RemoveRule removes a rule by id, or every rule for "all".
func (r *Router) RemoveRule(ctx context.Context, id string) error {
	r.mu.Lock()
	if id == "all" {
		r.rules = nil
	} else {
		i := slices.IndexFunc(r.rules, func(x *rule) bool { return x.id == id })
		if i < 0 {
			r.mu.Unlock()
			return action.New(CodeRuleNotFound, "no interception rule "+id,
				"List the rules with network(action=routes) and use an id from it.")
		}
		r.rules = slices.Delete(r.rules, i, i+1)
	}
	r.mu.Unlock()
	return r.pushAll(ctx)
}

// Rules lists the rules in the order they are tried.
func (r *Router) Rules() []RuleInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RuleInfo, len(r.rules))
	for i, ru := range r.rules {
		out[i] = r.infoLocked(ru)
	}
	return out
}

// Stats returns the interception counters.
func (r *Router) Stats() RouterStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

func (r *Router) infoLocked(ru *rule) RuleInfo {
	if !r.cfg.Known.Fresh(ru.stamp) {
		// Only what the service chose is listed: the id, what the rule does, and its counts.
		return RuleInfo{ID: ru.id, Spec: RuleSpec{Do: ru.spec.Do}, Hits: ru.hits, FetchPatterns: len(ru.patterns()),
			Warnings: []string{StaleRuleNote}}
	}
	return RuleInfo{ID: ru.id, Spec: ru.spec, Hits: ru.hits, FetchPatterns: len(ru.patterns()), Warnings: ru.warn}
}

// StaleRuleNote stands for what a rule was given, when the rule was added before the service
// learned a value it hides. It is the same for every such rule.
const StaleRuleNote = "added before a secret was added, changed or provided: the rule still applies, and what it was given is no longer shown; remove it and add it again to see it"

// BlockAssets adds a request-stage block rule for resource kinds (image,
// font, media, stylesheet, …): only those types pause, and they are failed
// at once, which is exact even for URLs without an extension.
func (r *Router) BlockAssets(ctx context.Context, kinds []string) (RuleInfo, error) {
	if len(kinds) == 0 {
		return RuleInfo{}, action.New(CodeRuleInvalid, "block_assets needs at least one kind",
			"Pass kinds such as image, font, media or stylesheet.")
	}
	return r.AddRule(ctx, RuleSpec{Types: kinds, Do: DoBlock})
}

//go:embed adhosts.txt
var adHostsText string

// AdHosts returns the embedded list of ad and tracker hosts.
func AdHosts() []string {
	var out []string
	for _, l := range strings.Split(adHostsText, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// SetBlockedURLs replaces the list of URLs the browser blocks outright
// (Network.setBlockedURLs: no pause, the load fails with
// ERR_BLOCKED_BY_CLIENT). patterns use the URLPattern syntax
// ("*://*.example.com/*"); ads adds the embedded ad-host list. An empty list
// with ads=false clears it.
func (r *Router) SetBlockedURLs(ctx context.Context, patterns []string, ads bool) (int, error) {
	var list, legacy []string
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.ContainsAny(p, "\r\n") || len(p) > maxPatternLen {
			return 0, action.New(CodeRuleInvalid, "blocked URL pattern is malformed", "Use patterns such as *://*.example.com/*.")
		}
		list = append(list, p)
		legacy = append(legacy, urlPatternToWildcard(p))
	}
	if ads {
		for _, h := range AdHosts() {
			list = append(list, "*://*."+h+"/*", "*://"+h+"/*")
			legacy = append(legacy, "*."+h+"/*", "*://"+h+"/*")
		}
	}
	r.mu.Lock()
	r.blocked, r.legacy = list, legacy
	targets := r.targetListLocked()
	r.mu.Unlock()
	r.push.Lock()
	defer r.push.Unlock()
	var firstErr error
	for _, rt := range targets {
		if err := r.pushBlocked(ctx, rt); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return len(list), firstErr
}

// urlPatternToWildcard approximates a URLPattern with the legacy wildcard
// form.
func urlPatternToWildcard(p string) string {
	return strings.ReplaceAll(p, ":*", "*")
}

func (r *Router) pushBlocked(ctx context.Context, rt *routerTarget) error {
	r.mu.Lock()
	list, legacy := slices.Clone(r.blocked), slices.Clone(r.legacy)
	r.mu.Unlock()
	if rt.t.TargetType() == "service_worker" || rt.t.TargetType() == "shared_worker" {
		return nil
	}
	type bp struct {
		URLPattern string `json:"urlPattern"`
		Block      bool   `json:"block"`
	}
	pats := make([]bp, len(list))
	for i, p := range list {
		pats[i] = bp{URLPattern: p, Block: true}
	}
	if len(list) == 0 && !rt.blockOn {
		return nil
	}
	err := rt.t.Call(ctx, mSetBlockedURLs, map[string]any{"urlPatterns": pats}, nil)
	if err != nil && action.CodeOf(err) == cdp.CodeProtocolError {
		// Browsers older than the pattern form only take wildcard urls.
		err = rt.t.Call(ctx, mSetBlockedURLs, map[string]any{"urls": legacy}, nil)
	}
	if err == nil {
		rt.blockOn = len(list) > 0
	}
	return err
}

// Register adds a handler and updates every target's patterns. The returned
// func removes it.
func (r *Router) Register(ctx context.Context, h *Handler) (unregister func(context.Context) error, err error) {
	if h == nil || (h.Handle == nil && h.Auth == nil) {
		return nil, action.New(CodeRuleInvalid, "a handler needs Handle or Auth", "")
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, closedErr()
	}
	if len(r.handlers) >= MaxHandlers {
		r.mu.Unlock()
		return nil, action.New(CodeRuleInvalid, fmt.Sprintf("too many interception handlers (the limit is %d)", MaxHandlers),
			"Unregister handlers that are done before registering more.")
	}
	r.handlers = append(r.handlers, h)
	r.mu.Unlock()
	unregister = func(ctx context.Context) error {
		r.mu.Lock()
		r.handlers = slices.DeleteFunc(r.handlers, func(x *Handler) bool { return x == h })
		r.mu.Unlock()
		return r.pushAll(ctx)
	}
	return unregister, r.pushAll(ctx)
}

func (r *Router) targetListLocked() []*routerTarget {
	out := make([]*routerTarget, 0, len(r.targets))
	for _, rt := range r.targets {
		out = append(out, rt)
	}
	slices.SortFunc(out, func(a, b *routerTarget) int { return strings.Compare(string(a.t.ID()), string(b.t.ID())) })
	return out
}

func (r *Router) pushAll(ctx context.Context) error {
	r.push.Lock()
	defer r.push.Unlock()
	r.mu.Lock()
	targets := r.targetListLocked()
	r.mu.Unlock()
	var firstErr error
	for _, rt := range targets {
		if err := r.pushTarget(ctx, rt); err != nil && firstErr == nil {
			select {
			case <-rt.t.Done(): // gone meanwhile: not an error
			default:
				firstErr = err
			}
		}
	}
	return firstErr
}

type fetchPattern struct {
	URLPattern   string `json:"urlPattern,omitempty"`
	ResourceType string `json:"resourceType,omitempty"`
	RequestStage string `json:"requestStage,omitempty"`
}

// pushTarget sends the current pattern union to one target. The caller holds
// r.push.
func (r *Router) pushTarget(ctx context.Context, rt *routerTarget) error {
	r.mu.Lock()
	var pats []fetchPattern
	seen := map[fetchPattern]bool{}
	add := func(p RequestPattern) {
		fp := fetchPattern{URLPattern: p.URLPattern, ResourceType: p.ResourceType, RequestStage: "Request"}
		if fp.URLPattern == "" {
			fp.URLPattern = "*"
		}
		if p.Stage == StageResponse {
			fp.RequestStage = "Response"
		}
		if !seen[fp] {
			seen[fp] = true
			pats = append(pats, fp)
		}
	}
	auth := false
	for _, h := range r.handlers {
		for _, p := range h.Patterns {
			add(p)
		}
		auth = auth || h.Auth != nil
	}
	for _, ru := range r.rules {
		if ru.spec.Tab != "" && ru.spec.Tab != rt.tab {
			continue
		}
		for _, p := range ru.patterns() {
			add(p)
		}
	}
	r.mu.Unlock()
	if len(pats) == 0 && !auth {
		if !rt.enabled {
			return nil
		}
		if err := rt.t.Call(ctx, mFetchDisable, nil, nil); err != nil {
			return err
		}
		rt.enabled = false
		return nil
	}
	if pats == nil {
		pats = []fetchPattern{}
	}
	// Pushes are serialised by r.push and each one sends the state current
	// when it runs, so the browser always ends on the latest union; one that
	// would resend what the browser already has is skipped.
	if rt.enabled && rt.synced && rt.auth == auth && slices.Equal(rt.pats, pats) {
		return nil
	}
	params := map[string]any{"patterns": pats}
	if auth {
		params["handleAuthRequests"] = true
	}
	rt.synced = false // unknown until the browser accepts the new list
	if err := rt.t.Call(ctx, mFetchEnable, params, nil); err != nil {
		return err
	}
	rt.enabled, rt.synced, rt.pats, rt.auth = true, true, pats, auth
	return nil
}

func compileRule(spec RuleSpec) (*rule, error) {
	invalid := func(format string, args ...any) error {
		return action.New(CodeRuleInvalid, fmt.Sprintf(format, args...),
			"A rule needs do=block|mock|modify|delay|continue, a url glob or /regex/, and mock{status,body|json} for do=mock.")
	}
	ru := &rule{spec: spec}
	m, err := CompileURL(spec.URL)
	if err != nil {
		return nil, invalid("url: %s", errMessage(err))
	}
	ru.url = m
	if spec.Method != "" {
		ru.methods = map[string]bool{}
		for _, p := range strings.Split(spec.Method, ",") {
			p = strings.ToUpper(strings.TrimSpace(p))
			if p == "" {
				continue
			}
			if !isToken(p) {
				return nil, invalid("method %q is not an HTTP method", p)
			}
			ru.methods[p] = true
		}
	}
	if len(spec.Types) > 0 {
		f := &Filter{}
		if err := f.parseTypes(strings.Join(spec.Types, ",")); err != nil || f.Hide != nil {
			return nil, invalid("types %v: use resource types such as image, font, document, xhr, fetch", spec.Types)
		}
		ru.types = f.Types
	}
	switch spec.Stage {
	case "", StageRequest:
		ru.spec.Stage = StageRequest
	case StageResponse:
	default:
		return nil, invalid("stage %q is not request or response", spec.Stage)
	}
	if spec.Times < 0 {
		return nil, invalid("times %d is negative", spec.Times)
	}
	switch spec.Do {
	case DoBlock, DoContinue:
	case DoMock:
		mk := spec.Mock
		if mk == nil {
			return nil, invalid("do=mock needs mock")
		}
		if mk.Status != 0 && (mk.Status < 100 || mk.Status > 599) {
			return nil, invalid("mock status %d is not 100-599", mk.Status)
		}
		if len(mk.JSON) > 0 && !json.Valid(mk.JSON) {
			return nil, invalid("mock json is not valid JSON")
		}
		if err := checkHeaders(mk.Headers); err != nil {
			return nil, invalid("mock headers: %v", err)
		}
		if strings.ContainsAny(mk.AllowOrigin+mk.ContentType, "\r\n") {
			return nil, invalid("allow_origin and content_type must be single lines")
		}
	case DoModify:
		md := spec.Modify
		if md == nil {
			return nil, invalid("do=modify needs modify")
		}
		if md.Status != 0 && (md.Status < 100 || md.Status > 599) {
			return nil, invalid("modify status %d is not 100-599", md.Status)
		}
		if err := checkHeaders(md.SetHeaders); err != nil {
			return nil, invalid("modify set_headers: %v", err)
		}
		if err := checkHeaders(md.SetResponseHeaders); err != nil {
			return nil, invalid("modify set_response_headers: %v", err)
		}
		if md.Method != "" && !isToken(strings.ToUpper(md.Method)) {
			return nil, invalid("modify method %q is not an HTTP method", md.Method)
		}
		if ru.spec.Stage == StageRequest && (md.Status != 0 || len(md.SetResponseHeaders) > 0) {
			return nil, invalid("status and set_response_headers need stage=response")
		}
		if ru.spec.Stage == StageResponse && (md.URL != "" || md.Method != "" || md.PostData != nil || len(md.SetHeaders) > 0 || len(md.RemoveHeaders) > 0) {
			return nil, invalid("url, method, post_data and request headers need stage=request")
		}
	case DoDelay:
		if spec.DelayMS <= 0 || spec.DelayMS > 60_000 {
			return nil, invalid("delay_ms %d is not 1-60000", spec.DelayMS)
		}
	default:
		return nil, invalid("do %q is not block, mock, modify, delay or continue", spec.Do)
	}
	ru.warn = ruleWarnings(ru)
	return ru, nil
}

func checkHeaders(h map[string]string) error {
	for k, v := range h {
		if k == "" || !isHeaderName(k) {
			return fmt.Errorf("%q is not a header name", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("the value of %s has a line break", k)
		}
	}
	return nil
}

func isHeaderName(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte("()<>@,;:\\\"/[]?={}", c) >= 0 {
			return false
		}
	}
	return true
}

func ruleWarnings(ru *rule) []string {
	var w []string
	switch {
	case ru.types == nil && ru.url.Empty():
		w = append(w, "the rule pauses every request, which slows every page; narrow url or types")
	case ru.types == nil && ru.url.IsRegexp():
		w = append(w, "a /regex/ rule without types pauses every request in the browser (regexes cannot be sent as browser patterns), which slows every page; add types or use a glob")
	}
	if ru.spec.Do == DoMock && (ru.types == nil || ru.types["document"]) && !looksLikeAPI(ru) {
		w = append(w, "STEALTH: a mocked document is detectable by pages (its navigation timing has no network protocol); limit types to xhr,fetch if you can")
	} else if ru.spec.Do == DoMock && ru.types != nil && !onlyAPI(ru.types) {
		w = append(w, "STEALTH: mocked subresources other than xhr/fetch show in resource timing without a network protocol")
	}
	return w
}

func looksLikeAPI(ru *rule) bool { return ru.types != nil && onlyAPI(ru.types) }

func onlyAPI(types map[string]bool) bool {
	for t := range types {
		if t != "xhr" && t != "fetch" && t != "preflight" {
			return false
		}
	}
	return true
}

// patterns returns the browser-side patterns that pause what the rule might
// match.
func (ru *rule) patterns() []RequestPattern {
	up := ru.url.browserPattern()
	if ru.types == nil {
		return []RequestPattern{{URLPattern: up, Stage: ru.spec.Stage}}
	}
	types := make([]string, 0, len(ru.types)+1)
	for t := range ru.types {
		types = append(types, t)
	}
	if ru.spec.Do == DoMock && ru.spec.Mock.AllowOrigin != "" && !ru.types["preflight"] {
		types = append(types, "preflight")
	}
	slices.Sort(types)
	out := make([]RequestPattern, 0, len(types))
	for _, t := range types {
		out = append(out, RequestPattern{URLPattern: up, ResourceType: cdpResourceTypes[t], Stage: ru.spec.Stage})
	}
	return out
}

// Paused is one paused request handed to a Handler. Headers are the raw
// values (handlers may need them); never log them.
type Paused struct {
	Tab             string
	RequestID       string // the Fetch id, to answer with
	NetworkID       string // the Network requestId, to find the entry
	URL             string
	Method          string
	Headers         []Header
	PostData        string // base64, when the browser sent it
	ResourceType    string // lower-case
	Stage           string
	ResponseStatus  int
	ResponseHeaders []Header

	t        Target
	answered atomic.Bool
	tried    []string // rule ids already applied; guarded by Router.mu
}

// Continue lets the request go on unchanged.
func (p *Paused) Continue(ctx context.Context) error {
	return p.answer(ctx, mFetchContinueRequest, map[string]any{"requestId": p.RequestID})
}

// Fail fails the request with a network error reason (BlockedByClient,
// Failed, Aborted, …).
func (p *Paused) Fail(ctx context.Context, reason string) error {
	return p.answer(ctx, mFetchFailRequest, map[string]any{"requestId": p.RequestID, "errorReason": reason})
}

// Fulfill answers the request with a response.
func (p *Paused) Fulfill(ctx context.Context, status int, headers []Header, body []byte) error {
	params := map[string]any{
		"requestId": p.RequestID, "responseCode": status,
		"responseHeaders": nameValues(headers), "body": base64.StdEncoding.EncodeToString(body),
	}
	return p.answer(ctx, mFetchFulfillRequest, params)
}

func (p *Paused) answer(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return err // nothing sent: the fallback continue still answers
	}
	if !p.answered.CompareAndSwap(false, true) {
		return action.New(CodeRuleInvalid, "the paused request was already answered", "")
	}
	return p.t.Call(ctx, method, params, nil)
}

type nv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func nameValues(hs []Header) []nv {
	out := make([]nv, len(hs))
	for i, h := range hs {
		out[i] = nv{Name: h.Name, Value: h.Value}
	}
	return out
}

type requestPaused struct {
	RequestID string `json:"requestId"`
	Request   struct {
		URL      string       `json:"url"`
		Method   string       `json:"method"`
		Headers  jsonv2.Value `json:"headers"`
		PostData string       `json:"postData"`
		Entries  []struct {
			Bytes string `json:"bytes"`
		} `json:"postDataEntries"`
	} `json:"request"`
	ResourceType        string `json:"resourceType"`
	ResponseErrorReason string `json:"responseErrorReason"`
	ResponseStatusCode  int    `json:"responseStatusCode"`
	ResponseHeaders     []nv   `json:"responseHeaders"`
	NetworkID           string `json:"networkId"`
}

func (r *Router) onPaused(rt *routerTarget, ev cdp.Event) {
	var ev2 requestPaused
	if !decode(ev, &ev2) || ev2.RequestID == "" {
		return
	}
	p := &Paused{
		Tab: rt.tab, RequestID: ev2.RequestID, NetworkID: ev2.NetworkID, URL: ev2.Request.URL,
		Method: ev2.Request.Method, Headers: parseHeaders(ev2.Request.Headers),
		ResourceType: strings.ToLower(ev2.ResourceType), Stage: StageRequest, t: rt.t,
	}
	if ev2.ResponseStatusCode > 0 || ev2.ResponseErrorReason != "" {
		p.Stage = StageResponse
		p.ResponseStatus = ev2.ResponseStatusCode
		for _, h := range ev2.ResponseHeaders {
			p.ResponseHeaders = append(p.ResponseHeaders, Header{Name: h.Name, Value: h.Value})
		}
	}
	if ev2.Request.PostData != "" {
		p.PostData = base64.StdEncoding.EncodeToString([]byte(ev2.Request.PostData))
	}
	r.mu.Lock()
	r.stats.Paused++
	closed := r.closed
	if !closed {
		r.wg.Add(1)
	}
	r.mu.Unlock()
	if closed {
		// Never leave a request hanging.
		ctx, cancel := context.WithTimeout(context.Background(), closeCallTimeout)
		defer cancel()
		_ = p.Continue(ctx)
		return
	}
	go func() {
		defer r.wg.Done()
		r.handlePaused(p)
	}()
}

// handlePaused routes one paused request and guarantees one answer: when
// routing ends, fails, panics or overruns PausedTimeout (or the router
// closes), an unanswered request is continued. A handler that answers after
// that gets an "already answered" error; the deadline is the router's, not
// the handler's.
func (r *Router) handlePaused(p *Paused) {
	// The deadline follows the router's context, so Close cuts delays and
	// slow handlers short. The handlers' own context is cancelled only after
	// the router has claimed the answer, so a handler woken by it cannot
	// slip an answer in first.
	deadline, dcancel := context.WithTimeout(r.ctx, r.cfg.PausedTimeout)
	defer dcancel()
	hctx, hcancel := context.WithCancel(context.WithoutCancel(r.ctx))
	defer hcancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if rec := recover(); rec != nil {
				r.log.Error("network: interception handler panicked", "panic", fmt.Sprint(rec))
			}
		}()
		r.route(hctx, p)
	}()
	select {
	case <-done:
	case <-deadline.Done():
	}
	claimed := p.answered.CompareAndSwap(false, true)
	hcancel()
	if !claimed {
		return
	}
	cctx, ccancel := context.WithTimeout(context.Background(), closeCallTimeout)
	defer ccancel()
	// Counted before the answer is sent, so whoever sees the answer sees the
	// count too.
	r.count(func(s *RouterStats) { s.Continued++ })
	if err := p.t.Call(cctx, mFetchContinueRequest, map[string]any{"requestId": p.RequestID}, nil); err != nil {
		r.count(func(s *RouterStats) { s.Continued-- })
		r.log.Debug("network: continuing a paused request failed", "err", err)
	}
}

// route runs the handlers, then the rules, until one answers.
func (r *Router) route(ctx context.Context, p *Paused) {
	r.mu.Lock()
	handlers := slices.Clone(r.handlers)
	r.mu.Unlock()
	for _, h := range handlers {
		if h.Handle == nil || !h.matches(p) {
			continue
		}
		if h.Handle(ctx, p) {
			return
		}
	}
	for ctx.Err() == nil {
		ru := r.nextMatch(p)
		if ru == nil {
			return
		}
		if done := r.apply(ctx, ru, p); done {
			return
		}
	}
}

func (h *Handler) matches(p *Paused) bool {
	for _, pat := range h.Patterns {
		stage := pat.Stage
		if stage == "" {
			stage = StageRequest
		}
		if stage != p.Stage {
			continue
		}
		if pat.ResourceType != "" && !strings.EqualFold(pat.ResourceType, p.ResourceType) {
			continue
		}
		if wildcardMatch(pat.URLPattern, p.URL) {
			return true
		}
	}
	return false
}

// wildcardMatch matches the browser's urlPattern form: * any run, ? one
// character, backslash escapes.
func wildcardMatch(pattern, s string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	// Iterative matcher with backtracking on the last star.
	pi, si := 0, 0
	starP, starS := -1, 0
	for si < len(s) {
		if pi < len(pattern) {
			c := pattern[pi]
			switch {
			case c == '*':
				starP, starS = pi, si
				pi++
				continue
			case c == '?':
				pi++
				si++
				continue
			case c == '\\' && pi+1 < len(pattern):
				if pattern[pi+1] == s[si] {
					pi += 2
					si++
					continue
				}
			case c == s[si]:
				pi++
				si++
				continue
			}
		}
		if starP < 0 {
			return false
		}
		pi = starP + 1
		starS++
		si = starS
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// nextMatch returns the first rule that matches p and has not been tried on
// it yet, counting the hit.
func (r *Router) nextMatch(p *Paused) *rule {
	held := r.urlHoldsSecret(p.URL)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ru := range r.rules {
		if slices.Contains(p.tried, ru.id) || !ru.match(p, held) {
			continue
		}
		p.tried = append(p.tried, ru.id)
		ru.hits++
		if ru.spec.Times > 0 && ru.hits >= ru.spec.Times {
			r.rules = slices.DeleteFunc(r.rules, func(x *rule) bool { return x == ru })
			r.wg.Add(1)
			go func() {
				defer r.wg.Done()
				ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
				defer cancel()
				if err := r.pushAll(ctx); err != nil {
					r.log.Debug("network: shrinking fetch patterns failed", "err", err)
				}
			}()
		}
		return ru
	}
	return nil
}

// urlHoldsSecret reports whether a request's URL holds a value results mask.
func (r *Router) urlHoldsSecret(u string) bool {
	rec := r.cfg.Recorder
	return rec != nil && rec.masker != nil && u != "" && rec.masker.MaskString(u) != u
}

// match reports whether the rule applies to p. held says p's URL holds a value results mask: a
// rule with a url pattern then never applies, whatever the pattern. Whether a rule applied is
// seen (its hits, the request's outcome), so matching the pattern against such a URL would
// answer whether the hidden value holds what the pattern tests, a character at a time.
func (ru *rule) match(p *Paused, held bool) bool {
	if held && !ru.url.Empty() {
		return false
	}
	if ru.spec.Tab != "" && ru.spec.Tab != p.Tab {
		return false
	}
	if ru.spec.Stage != p.Stage {
		return false
	}
	if ru.types != nil && !ru.types[p.ResourceType] {
		preflight := p.ResourceType == "preflight" && ru.spec.Do == DoMock && ru.spec.Mock.AllowOrigin != ""
		if !preflight {
			return false
		}
	}
	if ru.methods != nil && !ru.methods[p.Method] && !(p.Method == "OPTIONS" && ru.spec.Do == DoMock && ru.spec.Mock.AllowOrigin != "") {
		return false
	}
	return ru.url.Match(p.URL)
}

func (r *Router) count(fn func(*RouterStats)) {
	r.mu.Lock()
	fn(&r.stats)
	r.mu.Unlock()
}

// apply runs one rule. It returns true when the request was answered. Each
// outcome is counted before its answer is sent, so whoever sees the answer
// sees the count too.
func (r *Router) apply(ctx context.Context, ru *rule, p *Paused) bool {
	r.note(p, ru)
	var err error
	switch ru.spec.Do {
	case DoContinue:
		return false
	case DoDelay:
		d := min(time.Duration(ru.spec.DelayMS)*time.Millisecond, r.cfg.MaxDelay)
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
		}
		r.count(func(s *RouterStats) { s.Delayed++ })
		return false
	case DoBlock:
		r.count(func(s *RouterStats) { s.Blocked++ })
		err = p.Fail(ctx, "BlockedByClient")
	case DoMock, DoModify:
		if f := r.cfg.BeforeChange; f != nil && !f(ctx, Change{Tab: p.Tab, TargetID: p.t.TargetID(), URL: p.URL, ResourceType: p.ResourceType,
			Stage: p.Stage, Rule: ru.id, Do: ru.spec.Do}) {
			r.count(func(s *RouterStats) { s.Blocked++ })
			err = p.Fail(ctx, "BlockedByClient")
			break
		}
		if ru.spec.Do == DoMock {
			r.count(func(s *RouterStats) { s.Mocked++ })
			err = r.fulfillMock(ctx, ru, p)
		} else {
			r.count(func(s *RouterStats) { s.Modified++ })
			err = r.modify(ctx, ru, p)
		}
	}
	if err != nil {
		r.count(func(s *RouterStats) { s.Errors++ })
		r.log.Debug("network: interception answer failed; continuing", "rule", ru.id, "err", err)
		if !p.answered.Load() {
			return false
		}
		// The answer was sent but rejected: continue so the page is not stuck.
		cctx, cancel := context.WithTimeout(context.Background(), closeCallTimeout)
		defer cancel()
		_ = p.t.Call(cctx, mFetchContinueRequest, map[string]any{"requestId": p.RequestID}, nil)
	}
	return true
}

func (r *Router) note(p *Paused, ru *rule) {
	if rec := r.cfg.Recorder; rec != nil {
		rec.NoteIntercept(p.NetworkID, ru.id, ru.spec.Do)
	} else if r.cfg.Bus != nil {
		b, _ := json.Marshal(map[string]any{"rule": ru.id, "do": ru.spec.Do})
		r.cfg.Bus.Publish(events.Event{Session: r.cfg.Session, Tab: p.Tab, Type: "network.intercepted", Data: b})
	}
	if ru.spec.Do == DoMock && p.ResourceType != "xhr" && p.ResourceType != "fetch" && p.ResourceType != "preflight" && r.cfg.Bus != nil {
		text := fmt.Sprintf("STEALTH: %s served by intercept rule %s is detectable", p.ResourceType, ru.id)
		b, _ := json.Marshal(map[string]any{"rule": ru.id, "type": p.ResourceType, "text": text})
		r.cfg.Bus.Publish(events.Event{Session: r.cfg.Session, Tab: p.Tab, Type: "network.stealth", Data: b})
	}
}

// corsHeaders are added to a mocked response.
func corsHeaders(origin string) []Header {
	hs := []Header{{Name: "Access-Control-Allow-Origin", Value: origin}}
	if origin != "*" {
		hs = append(hs, Header{Name: "Access-Control-Allow-Credentials", Value: "true"}, Header{Name: "Vary", Value: "Origin"})
	}
	return hs
}

// preflightHeaders answer a CORS preflight. With credentials a "*" in
// Allow-Headers is a literal name, not a wildcard, so the requested headers
// are echoed instead.
func preflightHeaders(origin string, req []Header) []Header {
	hs := corsHeaders(origin)
	method := headerValue(req, "access-control-request-method")
	allow := "GET, POST, PUT, PATCH, DELETE, OPTIONS"
	if method != "" && !strings.Contains(allow, strings.ToUpper(method)) {
		allow += ", " + strings.ToUpper(method)
	}
	hs = append(hs, Header{Name: "Access-Control-Allow-Methods", Value: allow})
	if rh := headerValue(req, "access-control-request-headers"); rh != "" {
		hs = append(hs, Header{Name: "Access-Control-Allow-Headers", Value: rh})
	}
	hs = append(hs, Header{Name: "Access-Control-Max-Age", Value: "600"})
	if origin != "*" {
		hs = append(hs, Header{Name: "Vary", Value: "Access-Control-Request-Headers"})
	}
	return hs
}

func (r *Router) fulfillMock(ctx context.Context, ru *rule, p *Paused) error {
	mk := ru.spec.Mock
	if mk.AllowOrigin != "" && p.Method == "OPTIONS" && headerValue(p.Headers, "access-control-request-method") != "" {
		return p.Fulfill(ctx, 204, preflightHeaders(mk.AllowOrigin, p.Headers), nil)
	}
	status := mk.Status
	if status == 0 {
		status = 200
	}
	var body []byte
	ct := mk.ContentType
	if len(mk.JSON) > 0 {
		var buf bytes.Buffer
		_ = json.Compact(&buf, mk.JSON)
		body = buf.Bytes()
		if ct == "" {
			ct = "application/json"
		}
	} else {
		body = []byte(mk.Body)
	}
	if ct == "" {
		ct = "text/plain; charset=utf-8"
	}
	keys := make([]string, 0, len(mk.Headers))
	for k := range mk.Headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var hs []Header
	hasCT := false
	for _, k := range keys {
		hs = append(hs, Header{Name: k, Value: mk.Headers[k]})
		hasCT = hasCT || strings.EqualFold(k, "content-type")
	}
	if !hasCT {
		hs = append(hs, Header{Name: "Content-Type", Value: ct})
	}
	if mk.AllowOrigin != "" {
		hs = append(hs, corsHeaders(mk.AllowOrigin)...)
	}
	return p.Fulfill(ctx, status, hs, body)
}

func applyHeaderChanges(hs []Header, set map[string]string, remove []string) []Header {
	out := make([]Header, 0, len(hs)+len(set))
	for _, h := range hs {
		drop := slices.ContainsFunc(remove, func(x string) bool { return strings.EqualFold(x, h.Name) })
		_, replaced := lookupFold(set, h.Name)
		if !drop && !replaced {
			out = append(out, h)
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, Header{Name: k, Value: set[k]})
	}
	return out
}

func lookupFold(m map[string]string, k string) (string, bool) {
	for mk, v := range m {
		if strings.EqualFold(mk, k) {
			return v, true
		}
	}
	return "", false
}

func (r *Router) modify(ctx context.Context, ru *rule, p *Paused) error {
	md := ru.spec.Modify
	if p.Stage == StageResponse {
		status := md.Status
		if status == 0 {
			status = p.ResponseStatus
		}
		hs := applyHeaderChanges(p.ResponseHeaders, md.SetResponseHeaders, nil)
		return p.answer(ctx, mFetchContinueResp, map[string]any{
			"requestId": p.RequestID, "responseCode": status, "responseHeaders": nameValues(hs),
		})
	}
	params := map[string]any{"requestId": p.RequestID}
	if md.URL != "" {
		params["url"] = md.URL
	}
	if md.Method != "" {
		params["method"] = strings.ToUpper(md.Method)
	}
	if md.PostData != nil {
		params["postData"] = base64.StdEncoding.EncodeToString([]byte(*md.PostData))
	}
	if len(md.SetHeaders) > 0 || len(md.RemoveHeaders) > 0 {
		params["headers"] = nameValues(applyHeaderChanges(p.Headers, md.SetHeaders, md.RemoveHeaders))
	}
	return p.answer(ctx, mFetchContinueRequest, params)
}

type authRequired struct {
	RequestID string `json:"requestId"`
	Request   struct {
		URL string `json:"url"`
	} `json:"request"`
	ResourceType  string `json:"resourceType"`
	AuthChallenge struct {
		Source string `json:"source"`
		Origin string `json:"origin"`
		Scheme string `json:"scheme"`
		Realm  string `json:"realm"`
	} `json:"authChallenge"`
}

func (r *Router) onAuth(rt *routerTarget, ev cdp.Event) {
	var p authRequired
	if !decode(ev, &p) || p.RequestID == "" {
		return
	}
	r.mu.Lock()
	closed := r.closed
	handlers := slices.Clone(r.handlers)
	if !closed {
		r.wg.Add(1)
	}
	r.mu.Unlock()
	ch := &AuthChallenge{
		Tab: rt.tab, URL: p.Request.URL, Source: p.AuthChallenge.Source, Origin: p.AuthChallenge.Origin,
		Scheme: p.AuthChallenge.Scheme, Realm: p.AuthChallenge.Realm, ResourceType: strings.ToLower(p.ResourceType),
	}
	answer := func(ctx context.Context, resp AuthResponse) {
		acr := map[string]any{"response": resp.Response}
		if resp.Response == "ProvideCredentials" {
			acr["username"], acr["password"] = resp.Username, resp.Password
		}
		if err := rt.t.Call(ctx, mFetchContinueAuth, map[string]any{"requestId": p.RequestID, "authChallengeResponse": acr}, nil); err != nil {
			r.log.Debug("network: answering an auth challenge failed", "err", err)
		}
	}
	if closed {
		ctx, cancel := context.WithTimeout(context.Background(), closeCallTimeout)
		defer cancel()
		answer(ctx, AuthResponse{Response: "Default"})
		return
	}
	go func() {
		defer r.wg.Done()
		ctx, cancel := context.WithTimeout(r.ctx, r.cfg.PausedTimeout)
		defer cancel()
		for _, h := range handlers {
			if h.Auth == nil || ctx.Err() != nil {
				continue
			}
			if resp, ok := h.Auth(ctx, ch); ok && ctx.Err() == nil {
				answer(ctx, resp)
				return
			}
		}
		// Default answer with its own short deadline, so it is sent even
		// after a timeout or Close.
		dctx, dcancel := context.WithTimeout(context.Background(), closeCallTimeout)
		defer dcancel()
		answer(dctx, AuthResponse{Response: "Default"})
	}()
}
