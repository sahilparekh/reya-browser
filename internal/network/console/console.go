// Package console captures a session's browser log and, in the opt-in debug
// mode, console API calls and uncaught exceptions.
//
// In the stealth modes only the Log domain (messages the browser itself
// generates: failed loads, CSP, mixed content, deprecations, interventions)
// and the Audits domain (issues: CORS, cookies, …) are enabled. Neither
// serializes page objects, so pages cannot notice them. console.* calls and
// exceptions need the Runtime domain, which pages can detect; that is debug
// mode, turned on through cdp.Session.EnableDebugDomains and only allowed
// when the session's stealth policy is off. A session that ever ran in debug
// mode stays marked degraded.
package console

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// Error codes owned by this package.
const (
	// CodeDebugRequired: console.* calls and exceptions were asked for in a stealth mode.
	CodeDebugRequired action.Code = "CONSOLE_DEBUG_REQUIRED"
	// CodeBadFilter: a filter parameter does not parse.
	CodeBadFilter action.Code = "CONSOLE_BAD_FILTER"
	// CodeClosed: capture stopped with the session.
	CodeClosed action.Code = "CONSOLE_CLOSED"
)

// Sources.
const (
	SourceBrowser   = "browser"   // the Log domain
	SourceConsole   = "console"   // console.* calls (debug mode)
	SourceException = "exception" // uncaught exceptions and rejections (debug mode)
	SourceIssue     = "issue"     // the Audits domain
)

// Levels, most severe first.
const (
	LevelError   = "error"
	LevelWarning = "warning"
	LevelInfo    = "info"
	LevelVerbose = "verbose"
)

var levelRank = map[string]int{LevelError: 3, LevelWarning: 2, LevelInfo: 1, LevelVerbose: 0, "debug": 0}

// StealthNote is the header of console results in a stealth mode.
const StealthNote = `stealth mode: console.* calls and uncaught exceptions are not captured (that would let pages detect the session); only the browser's own messages (failed loads, CSP, mixed content, deprecations) and issues are listed`

// Target is what capture needs from a target session. *cdp.Session
// implements it.
type Target interface {
	Call(ctx context.Context, method string, params, result any) error
	OnEvent(method string, fn func(cdp.Event)) (remove func())
	ID() target.SessionID
	TargetType() string
	Done() <-chan struct{}
}

var _ Target = (*cdp.Session)(nil)

// debugTarget is implemented by *cdp.Session: the sanctioned path to the
// debug domains.
type debugTarget interface {
	EnableDebugDomains(ctx context.Context, asyncStackDepth int) error
	DisableDebugDomains(ctx context.Context) error
}

// Masker hides secret values; the vault's mask table implements it.
type Masker interface {
	MaskString(s string) string
}

// Redactor hides sensitive URL parts (userinfo, token parameters) in URLs
// and in URLs inside free text. The network package's Redactor implements
// it. Each method returns the rewritten value and how many values it hid.
type Redactor interface {
	URL(u string) (string, int)
	Text(s string) (string, int)
}

// Frame is one stack frame.
type Frame struct {
	Function string `json:"function,omitempty"`
	URL      string `json:"url"`
	Line     int    `json:"line"`
	Col      int    `json:"col"`
}

// Entry is one console line.
type Entry struct {
	// Private marks a line captured while a person had the session under a private pause:
	// lists and notices for agents leave it out.
	Private bool `json:"-"`
	// stamp is the clock's count read before the line was judged (Config.Known).
	stamp      uint64
	ID         string    `json:"id"` // "c7"
	Seq        uint64    `json:"seq"`
	Tab        string    `json:"tab,omitempty"`
	Target     string    `json:"target"`
	Source     string    `json:"source"`
	Level      string    `json:"level"`
	Category   string    `json:"category,omitempty"` // the Log source (network, security, …) or the issue code
	Text       string    `json:"text"`
	URL        string    `json:"url,omitempty"`
	Line       int       `json:"line,omitempty"`
	Col        int       `json:"col,omitempty"`
	TS         time.Time `json:"ts"`
	Stack      []Frame   `json:"stack,omitempty"`
	RequestRef string    `json:"request_ref,omitempty"` // the network entry ("r9")
	Truncated  bool      `json:"truncated,omitempty"`
}

// Config configures a Capture.
type Config struct {
	Session string
	// Bus receives console.entry events. Nil publishes nothing.
	Bus events.Bus
	// MaxEntries caps retained lines (default 5000); MaxTextBytes caps one
	// line's text (default 8 KiB).
	MaxEntries   int
	MaxTextBytes int
	// Masker hides secrets in text and URLs, at capture and again in
	// results.
	Masker Masker
	// Redactor hides sensitive URL parts in URLs, stack frames and text at
	// capture. Nil uses a built-in redactor that hides userinfo and the
	// values of credential-like query and fragment parameters.
	Redactor Redactor
	// RequestRef maps a CDP requestId to a network entry id, so lines link
	// to requests. Nil leaves RequestRef empty.
	RequestRef func(cdpRequestID string) string
	// NoIssues skips the Audits domain.
	NoIssues bool
	// DebugStackDepth is the async stack depth for debug mode (0: none).
	DebugStackDepth int
	// EnableTimeout bounds the enables sent on attach; default 5s.
	EnableTimeout time.Duration
	Now           func() time.Time
	Logger        *slog.Logger
	// Private, if set, reports whether what is captured now is private to a person (a private
	// pause): such lines are marked and hidden from agents.
	Private func() bool
	// Guard, if set, is asked about every captured event before it is stored, with the tab the
	// target's lines belong to and the place they come from (the address of the document or
	// worker the target runs; "" when not known), which from returns when the guard needs it. A
	// true answer drops the event. It is called outside the capture's lock and must not block.
	Guard func(tab string, from func() []string, raw []byte) bool
	// Hide, if set, reports whether the lines of a tab are kept from agents from now on,
	// whatever they hold. It is called with the capture's lock held.
	Hide func(tab string) bool
	// Known, if set, counts the changes to the set of values the service hides (package
	// epoch). Every line is stamped with the count read before it was put to Guard, and a line
	// whose stamp is no longer fresh is kept from agents, whatever it holds. Nil keeps nothing
	// back.
	Known *epoch.Clock
}

// Capture records one session's console. Methods are safe for concurrent use.
type Capture struct {
	cfg Config
	now func() time.Time
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	debug    bool
	degraded bool
	seq      uint64
	entries  []*Entry
	head     int
	evicted  uint64
	evictMax uint64 // largest evicted seq
	targets  map[target.SessionID]*tgt
	changed  chan struct{}
	counts   map[string]uint64 // by level
}

type tgt struct {
	t      Target
	tab    string
	where  func() []string // the places the target's lines come from (see AttachFrom)
	remove []func()        // guarded by Capture.mu
	// st is the clock's count read before the event the target is handling now was judged.
	st atomic.Uint64

	dmu     sync.Mutex // serializes debug-domain changes on this target
	debugOn bool       // guarded by dmu
}

// New returns a Capture.
func New(cfg Config) *Capture {
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = 5000
	}
	if cfg.MaxTextBytes <= 0 {
		cfg.MaxTextBytes = 8 << 10
	}
	if cfg.EnableTimeout <= 0 {
		cfg.EnableTimeout = 5 * time.Second
	}
	if cfg.Redactor == nil {
		cfg.Redactor = defaultRedactor{}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Capture{cfg: cfg, now: now, log: log, ctx: ctx, cancel: cancel,
		targets: map[target.SessionID]*tgt{}, changed: make(chan struct{}), counts: map[string]uint64{}}
}

// Close stops capture. Stored lines stay readable.
func (c *Capture) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	var removes []func()
	for _, t := range c.targets {
		removes = append(removes, t.remove...)
	}
	close(c.changed)
	c.mu.Unlock()
	for _, rm := range removes {
		rm()
	}
	c.cancel()
	c.wg.Wait()
}

const (
	evLogEntry      = "Log.entryAdded"
	evIssue         = "Audits.issueAdded"
	evConsoleAPI    = "Runtime.consoleAPICalled"
	evException     = "Runtime.exceptionThrown"
	mLogEnable      = "Log.enable"
	mAuditsEnable   = "Audits.enable"
	defaultTextNote = "…"
)

// Attach starts capture on a target: Log.enable everywhere, Audits.enable on
// pages and frames (unless NoIssues), and the debug domains when debug mode
// is on.
func (c *Capture) Attach(ctx context.Context, t Target, tab string) error {
	return c.AttachFrom(ctx, t, tab, nil)
}

// from is what Config.Guard is given: the place the target's lines come from.
func (x *tgt) from() []string {
	if x.where == nil {
		return []string{""}
	}
	if at := x.where(); len(at) > 0 {
		return at
	}
	return []string{""}
}

// AttachFrom is Attach with the places the target's lines come from: where returns the address
// of the document (or worker) the target runs at the moment it is asked, "" when that is not
// known, and after it the other places whose doing what that document does may be, as the
// caller names them. Config.Guard is given them.
func (c *Capture) AttachFrom(ctx context.Context, t Target, tab string, where func() []string) error {
	if tab == "" && t.TargetType() == "service_worker" {
		tab = "sw"
	}
	x := &tgt{t: t, tab: tab, where: where}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return action.New(CodeClosed, "console capture for this session has stopped", "Open a new session.")
	}
	if _, ok := c.targets[t.ID()]; ok {
		c.mu.Unlock()
		return nil
	}
	c.targets[t.ID()] = x
	c.mu.Unlock()

	on := func(fn func(*tgt, cdp.Event)) func(cdp.Event) {
		return func(ev cdp.Event) {
			// The clock is read before the event is judged: the line made of it carries this
			// count, never a later one (Config.Known).
			x.st.Store(c.cfg.Known.Now())
			if g := c.cfg.Guard; g != nil && len(ev.Params) > 0 && g(x.tab, x.from, ev.Params) {
				return
			}
			fn(x, ev)
		}
	}
	removes := []func(){
		t.OnEvent(evLogEntry, on(c.onLog)),
		t.OnEvent(evIssue, on(c.onIssue)),
		t.OnEvent(evConsoleAPI, on(c.onConsoleAPI)),
		t.OnEvent(evException, on(c.onException)),
	}
	c.mu.Lock()
	if c.closed {
		// Close ran meanwhile and saw no handlers to remove.
		c.mu.Unlock()
		for _, rm := range removes {
			rm()
		}
		return action.New(CodeClosed, "console capture for this session has stopped", "Open a new session.")
	}
	x.remove = removes
	c.wg.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.wg.Done()
		select {
		case <-t.Done():
			c.mu.Lock()
			delete(c.targets, t.ID())
			c.mu.Unlock()
		case <-c.ctx.Done():
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, c.cfg.EnableTimeout)
	defer cancel()
	var auditsErr error
	var wg sync.WaitGroup
	page := t.TargetType() == "page" || t.TargetType() == "iframe"
	if page && !c.cfg.NoIssues {
		wg.Add(1)
		go func() {
			defer wg.Done()
			auditsErr = t.Call(ctx, mAuditsEnable, nil, nil)
		}()
	}
	err := t.Call(ctx, mLogEnable, nil, nil)
	wg.Wait()
	if auditsErr != nil {
		c.log.Debug("console: issues unavailable on target", "target", string(t.ID()), "err", auditsErr)
	}
	if err != nil {
		return err
	}
	return c.syncDebug(ctx, x)
}

// syncDebug brings one target's debug domains in line with the session's
// debug mode. SetDebug publishes the mode before it walks the targets, so a
// target attached during SetDebug is either walked or sees the new mode
// here; x.dmu keeps the two from interleaving on one target.
func (c *Capture) syncDebug(ctx context.Context, x *tgt) error {
	dt, ok := x.t.(debugTarget)
	if !ok {
		return nil
	}
	x.dmu.Lock()
	defer x.dmu.Unlock()
	c.mu.Lock()
	want := c.debug
	c.mu.Unlock()
	if want == x.debugOn {
		return nil
	}
	return c.setTargetDebugLocked(ctx, x, dt, want)
}

// setTargetDebugLocked switches one target; the caller holds x.dmu.
func (c *Capture) setTargetDebugLocked(ctx context.Context, x *tgt, dt debugTarget, on bool) error {
	var err error
	if on {
		err = dt.EnableDebugDomains(ctx, c.cfg.DebugStackDepth)
	} else {
		err = dt.DisableDebugDomains(ctx)
	}
	if err != nil {
		return err
	}
	x.debugOn = on
	if on {
		c.mu.Lock()
		c.degraded = true
		c.mu.Unlock()
	}
	return nil
}

// Status reports whether debug mode is on, and whether the session is
// degraded (debug mode was on at some point).
func (c *Capture) Status() (debug, degraded bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.debug, c.degraded
}

// SetDebug turns debug mode on or off on every attached target and on targets
// attached later. Turning it on needs the session's stealth policy to be
// off; otherwise the policy's error is returned and nothing changes. The
// returned notice tells the agent the session is now detectable.
func (c *Capture) SetDebug(ctx context.Context, on bool) (string, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return "", action.New(CodeClosed, "console capture for this session has stopped", "Open a new session.")
	}
	prev := c.debug
	c.debug = on // published first: targets attached from now on follow it
	targets := make([]*tgt, 0, len(c.targets))
	for _, t := range c.targets {
		targets = append(targets, t)
	}
	c.mu.Unlock()

	var firstErr error
	done, capable := 0, 0
	for _, x := range targets {
		dt, ok := x.t.(debugTarget)
		if !ok {
			continue
		}
		capable++
		x.dmu.Lock()
		var err error
		if x.debugOn != on {
			err = c.setTargetDebugLocked(ctx, x, dt, on)
		}
		x.dmu.Unlock()
		if err != nil {
			select {
			case <-x.t.Done():
				continue // the target went away meanwhile
			default:
			}
			if firstErr == nil {
				firstErr = err
			}
			if on && done == 0 {
				break // refused by the policy: change nothing
			}
			continue
		}
		done++
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if on && firstErr != nil && done == 0 {
		c.debug = prev
		return "", firstErr
	}
	c.publishLocked("console.debug", 0, "", map[string]any{"on": on, "degraded": c.degraded})
	if on && capable == 0 {
		return "debug capture will start on the next target attached; the session becomes detectable then", nil
	}
	if on {
		return fmt.Sprintf("STEALTH_DEGRADED: debug capture is on for session %s; pages can detect it", c.cfg.Session), firstErr
	}
	return "", firstErr
}

func (c *Capture) mask(s string) string {
	if c.cfg.Masker == nil || s == "" {
		return s
	}
	return c.cfg.Masker.MaskString(s)
}

// redURL masks and redacts a URL.
func (c *Capture) redURL(u string) string {
	if u == "" {
		return u
	}
	v, _ := c.cfg.Redactor.URL(c.mask(u))
	return v
}

// redText masks free text and redacts the URLs in it.
func (c *Capture) redText(s string) string {
	if s == "" {
		return s
	}
	v, _ := c.cfg.Redactor.Text(c.mask(s))
	return v
}

// maskEntry masks a copy of e again for results, catching secrets the
// Masker learned after capture.
func (c *Capture) maskEntry(e *Entry) Entry {
	x := *e
	x.Text, x.URL, x.Category = c.mask(x.Text), c.mask(x.URL), c.mask(x.Category)
	if len(x.Stack) > 0 {
		st := make([]Frame, len(x.Stack))
		for i, f := range x.Stack {
			f.URL, f.Function = c.mask(f.URL), c.mask(f.Function)
			st[i] = f
		}
		x.Stack = st
	}
	return x
}

// addLocked redacts and stores e, then wakes waiters. Text is redacted
// before it is cut, so a cut never leaves part of a secret.
func (c *Capture) addLocked(x *tgt, e *Entry) {
	e.stamp = x.st.Load()
	e.Text = c.redText(e.Text)
	e.URL = c.redURL(e.URL)
	e.Category = c.mask(e.Category)
	if len(e.Text) > c.cfg.MaxTextBytes {
		e.Text, e.Truncated = truncate(e.Text, c.cfg.MaxTextBytes), true
	}
	c.seq++
	e.Seq = c.seq
	e.ID = "c" + strconv.FormatUint(c.seq, 10)
	if e.TS.IsZero() {
		e.TS = c.now()
	}
	e.Private = c.cfg.Private != nil && c.cfg.Private()
	c.entries = append(c.entries, e)
	c.counts[e.Level]++
	for len(c.entries)-c.head > c.cfg.MaxEntries {
		old := c.entries[c.head]
		c.entries[c.head] = nil
		c.head++
		c.evicted++
		c.evictMax = old.Seq
	}
	if c.head > 1024 && c.head*2 > len(c.entries) {
		c.entries = append([]*Entry(nil), c.entries[c.head:]...)
		c.head = 0
	}
	text := e.Text
	if len(text) > 200 {
		text = truncate(text, 200)
	}
	c.publishLocked("console.entry", e.stamp, e.Tab, map[string]any{"id": e.ID, "level": e.Level, "source": e.Source, "text": text})
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *Capture) publishLocked(typ string, stamp uint64, tab string, data any) {
	if c.cfg.Bus == nil {
		return
	}
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	c.cfg.Bus.Publish(events.Event{Session: c.cfg.Session, Tab: tab, Type: typ, Data: b, Stamp: stamp})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

var decodeOpts = jsonv2.AllowInvalidUTF8(true)

type cdpStack struct {
	CallFrames []struct {
		FunctionName string  `json:"functionName"`
		URL          string  `json:"url"`
		LineNumber   float64 `json:"lineNumber"`
		ColumnNumber float64 `json:"columnNumber"`
	} `json:"callFrames"`
}

func (c *Capture) frames(s *cdpStack) []Frame {
	if s == nil {
		return nil
	}
	var out []Frame
	for _, f := range s.CallFrames {
		if len(out) == 8 {
			break
		}
		out = append(out, Frame{Function: c.mask(f.FunctionName), URL: c.redURL(f.URL), Line: int(f.LineNumber) + 1, Col: int(f.ColumnNumber) + 1})
	}
	return out
}

func epochMS(ms float64, now time.Time) time.Time {
	if ms <= 0 {
		return now
	}
	return time.UnixMilli(int64(ms))
}

func (c *Capture) onLog(x *tgt, ev cdp.Event) {
	var p struct {
		Entry struct {
			Source           string    `json:"source"`
			Level            string    `json:"level"`
			Text             string    `json:"text"`
			Timestamp        float64   `json:"timestamp"`
			URL              string    `json:"url"`
			LineNumber       float64   `json:"lineNumber"`
			StackTrace       *cdpStack `json:"stackTrace"`
			NetworkRequestID string    `json:"networkRequestId"`
		} `json:"entry"`
	}
	if jsonv2.Unmarshal(ev.Params, &p, decodeOpts) != nil {
		return
	}
	le := p.Entry
	level := le.Level
	if _, ok := levelRank[level]; !ok {
		level = LevelInfo
	}
	e := &Entry{
		Tab: x.tab, Target: x.t.TargetType(), Source: SourceBrowser, Level: level, Category: le.Source,
		Text: le.Text, URL: le.URL, Line: int(le.LineNumber), TS: epochMS(le.Timestamp, c.now()),
		Stack: c.frames(le.StackTrace),
	}
	if le.NetworkRequestID != "" && c.cfg.RequestRef != nil {
		e.RequestRef = c.cfg.RequestRef(le.NetworkRequestID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.addLocked(x, e)
	}
}

func (c *Capture) onIssue(x *tgt, ev cdp.Event) {
	var p struct {
		Issue struct {
			Code    string       `json:"code"`
			Details jsonv2.Value `json:"details"`
		} `json:"issue"`
	}
	if jsonv2.Unmarshal(ev.Params, &p, decodeOpts) != nil || p.Issue.Code == "" {
		return
	}
	var details any
	_ = json.Unmarshal(p.Issue.Details, &details)
	reqID, u := findString(details, "requestId", 0), findString(details, "url", 0)
	text := strings.TrimSuffix(p.Issue.Code, "Issue")
	if reason := issueReason(details); reason != "" {
		text += ": " + reason
	}
	e := &Entry{Tab: x.tab, Target: x.t.TargetType(), Source: SourceIssue, Level: LevelWarning, Category: p.Issue.Code, Text: text, URL: u}
	if reqID != "" && c.cfg.RequestRef != nil {
		e.RequestRef = c.cfg.RequestRef(reqID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.addLocked(x, e)
	}
}

// issueReason picks the most telling string out of issue details: a
// *Reason, *Error or violatedDirective value.
func issueReason(v any) string {
	var found string
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if found != "" || depth > 8 {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok && (strings.HasSuffix(k, "Reason") || strings.HasSuffix(k, "Error") || k == "violatedDirective" || k == "corsError") {
					found = s
					return
				}
			}
			for _, val := range x {
				walk(val, depth+1)
			}
		case []any:
			for _, val := range x {
				walk(val, depth+1)
			}
		}
	}
	walk(v, 0)
	return found
}

func findString(v any, key string, depth int) string {
	if depth > 8 {
		return ""
	}
	switch x := v.(type) {
	case map[string]any:
		if s, ok := x[key].(string); ok {
			return s
		}
		for _, val := range x {
			if s := findString(val, key, depth+1); s != "" {
				return s
			}
		}
	case []any:
		for _, val := range x {
			if s := findString(val, key, depth+1); s != "" {
				return s
			}
		}
	}
	return ""
}

// RemoteObject is the subset of a page value used to print it.
type remoteObject struct {
	Type                string         `json:"type"`
	Subtype             string         `json:"subtype"`
	ClassName           string         `json:"className"`
	Value               jsonv2.Value   `json:"value"`
	UnserializableValue string         `json:"unserializableValue"`
	Description         string         `json:"description"`
	Preview             *objectPreview `json:"preview"`
}

type objectPreview struct {
	Overflow   bool   `json:"overflow"`
	Subtype    string `json:"subtype"`
	Properties []struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"properties"`
}

// previewMax is the length (in UTF-16 units) the browser shortens a value in an object preview
// to: a longer string is given as its first and last characters around an ellipsis, a longer
// description as its start.
const previewMax = 100

// shortened stands for a preview value the browser may have shortened.
const shortened = "(long value, not shown)"

// previewValue returns a property's value from an object preview, or shortened when it is as
// long as a value the browser cut. A value the browser cut is cut before anything here sees it
// whole, so its start or its end could be the start or the end of a secret that masking, which
// knows whole values only, would let through. The rule looks at the length alone.
func previewValue(v string) string {
	if len(utf16.Encode([]rune(v))) >= previewMax {
		return shortened
	}
	return v
}

// formatArg prints a value from its value, description or preview only (no
// further round trips).
func formatArg(o remoteObject) string {
	switch {
	case o.Type == "string":
		var s string
		if json.Unmarshal(o.Value, &s) == nil {
			return s
		}
	case o.UnserializableValue != "":
		return o.UnserializableValue
	case o.Type == "undefined":
		return "undefined"
	case o.Subtype == "null":
		return "null"
	case len(o.Value) > 0 && (o.Type == "number" || o.Type == "boolean"):
		return string(o.Value)
	case o.Preview != nil && (o.Type == "object") && o.Subtype != "error":
		var parts []string
		arr := o.Subtype == "array" || o.Preview.Subtype == "array"
		for _, p := range o.Preview.Properties {
			v := previewValue(p.Value)
			if p.Type == "string" && v != shortened {
				v = strconv.Quote(v)
			}
			if arr {
				parts = append(parts, v)
			} else {
				parts = append(parts, p.Name+": "+v)
			}
		}
		if o.Preview.Overflow {
			parts = append(parts, "…")
		}
		if arr {
			return "[" + strings.Join(parts, ", ") + "]"
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	if o.Description != "" {
		return o.Description
	}
	if len(o.Value) > 0 {
		return string(o.Value)
	}
	return o.Type
}

var consoleLevels = map[string]string{
	"error": LevelError, "assert": LevelError, "warning": LevelWarning, "warn": LevelWarning,
	"debug": LevelVerbose, "trace": LevelVerbose,
}

func (c *Capture) onConsoleAPI(x *tgt, ev cdp.Event) {
	var p struct {
		Type       string         `json:"type"`
		Args       []remoteObject `json:"args"`
		Timestamp  float64        `json:"timestamp"`
		StackTrace *cdpStack      `json:"stackTrace"`
	}
	if jsonv2.Unmarshal(ev.Params, &p, decodeOpts) != nil {
		return
	}
	level := consoleLevels[p.Type]
	if level == "" {
		level = LevelInfo
	}
	parts := make([]string, 0, len(p.Args))
	size := 0
	for _, a := range p.Args {
		s := formatArg(a)
		size += len(s) + 1
		parts = append(parts, s)
		if size > c.cfg.MaxTextBytes {
			break
		}
	}
	e := &Entry{Tab: x.tab, Target: x.t.TargetType(), Source: SourceConsole, Level: level, Category: p.Type,
		Text: strings.Join(parts, " "), TS: epochMS(p.Timestamp, c.now()), Stack: c.frames(p.StackTrace)}
	if len(e.Stack) > 0 {
		e.URL, e.Line, e.Col = e.Stack[0].URL, e.Stack[0].Line, e.Stack[0].Col
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.addLocked(x, e)
	}
}

func (c *Capture) onException(x *tgt, ev cdp.Event) {
	var p struct {
		Timestamp float64 `json:"timestamp"`
		Details   struct {
			Text         string        `json:"text"`
			LineNumber   float64       `json:"lineNumber"`
			ColumnNumber float64       `json:"columnNumber"`
			URL          string        `json:"url"`
			StackTrace   *cdpStack     `json:"stackTrace"`
			Exception    *remoteObject `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if jsonv2.Unmarshal(ev.Params, &p, decodeOpts) != nil {
		return
	}
	d := p.Details
	text := d.Text
	if d.Exception != nil {
		desc := formatArg(*d.Exception)
		first, _, _ := strings.Cut(desc, "\n")
		if first != "" && !strings.Contains(text, first) {
			text = strings.TrimSpace(text + " " + first)
		}
	}
	e := &Entry{Tab: x.tab, Target: x.t.TargetType(), Source: SourceException, Level: LevelError, Text: text,
		URL: d.URL, Line: int(d.LineNumber) + 1, Col: int(d.ColumnNumber) + 1, TS: epochMS(p.Timestamp, c.now()),
		Stack: c.frames(d.StackTrace)}
	if e.URL == "" && len(e.Stack) > 0 {
		e.URL, e.Line, e.Col = e.Stack[0].URL, e.Stack[0].Line, e.Stack[0].Col
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.addLocked(x, e)
	}
}

// Query selects console lines.
type Query struct {
	Level  string // minimum level: error, warning (default), info, verbose (or debug)
	Source string // csv of browser, console, exception, issue; empty or "all" for every source
	// Tab is a tab id or "all"; empty means ActiveTab (or all when empty).
	Tab, ActiveTab string
	// Scope: nav (default; lines since NavStart), or session.
	Scope    string
	NavStart time.Time
	Since    string // RFC3339, -30s or a cursor n12
	After    string // cursor n12
	Q        string // case-insensitive text; /re/ for a regex
	Limit    int    // default 50; the last Limit matches
}

// Gap reports lines a cursor-based read missed.
type Gap struct {
	Dropped uint64 `json:"dropped"`
	Hint    string `json:"hint"`
}

// Result is the answer to List or Wait.
type Result struct {
	Entries []Entry `json:"entries"`
	Total   int     `json:"total"`
	Cursor  string  `json:"cursor"`
	// Hidden counts the retained lines that are no longer listed because they were captured
	// before the service learned a value it hides: every line from before, whatever it holds
	// and whatever the filter.
	Hidden int      `json:"hidden,omitempty"`
	Notes  []string `json:"notes,omitempty"`
	Gap    *Gap     `json:"gap,omitempty"`
	Debug  bool     `json:"debug"`
}

type filter struct {
	minRank  int
	sources  map[string]bool
	tab      string
	since    time.Time
	sinceSeq uint64
	after    uint64
	q        string
	re       *regexp.Regexp
	limit    int
}

func badFilter(format string, args ...any) error {
	return action.New(CodeBadFilter, fmt.Sprintf(format, args...),
		"level accepts error, warning, info, verbose; source accepts browser, console, exception, issue; since accepts RFC3339, -30s or a cursor n12")
}

func (c *Capture) compile(q Query) (*filter, error) {
	f := &filter{}
	lvl := strings.ToLower(strings.TrimSpace(q.Level))
	if lvl == "" {
		lvl = LevelWarning
	}
	rank, ok := levelRank[lvl]
	if !ok {
		return nil, badFilter("level %q is not error, warning, info or verbose", q.Level)
	}
	f.minRank = rank
	debug, _ := c.Status()
	if s := strings.ToLower(strings.TrimSpace(q.Source)); s != "" && s != "all" {
		f.sources = map[string]bool{}
		for _, p := range strings.Split(s, ",") {
			p = strings.TrimSpace(p)
			switch p {
			case SourceBrowser, SourceIssue:
			case SourceConsole, SourceException:
				if !debug {
					return nil, action.New(CodeDebugRequired, "source="+p+" needs debug mode; in stealth mode console.* calls and exceptions are not captured",
						"Use source=browser or source=issue: the browser's own messages and issues are captured in every mode.")
				}
			case "":
				continue
			default:
				return nil, badFilter("source %q is not browser, console, exception or issue", p)
			}
			f.sources[p] = true
		}
	}
	switch tab := strings.TrimSpace(q.Tab); {
	case strings.EqualFold(tab, "all"):
	case tab != "":
		f.tab = tab
	default:
		f.tab = q.ActiveTab
	}
	switch strings.ToLower(strings.TrimSpace(q.Scope)) {
	case "", "nav":
		f.since = q.NavStart
	case "session":
	default:
		return nil, badFilter("scope %q is not nav or session", q.Scope)
	}
	if s := strings.TrimSpace(q.Since); s != "" {
		switch {
		case strings.HasPrefix(s, "n"):
			n, err := strconv.ParseUint(s[1:], 10, 64)
			if err != nil {
				return nil, badFilter("since %q is not a cursor such as n12", s)
			}
			f.sinceSeq = n
		case strings.HasPrefix(s, "-"):
			d, err := time.ParseDuration(s)
			if err != nil {
				return nil, badFilter("since %q is not a relative time such as -30s", s)
			}
			f.since = c.now().Add(d)
		default:
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return nil, badFilter("since %q is not RFC3339, -30s or n12", s)
			}
			f.since = t
		}
	}
	if s := strings.TrimSpace(q.After); s != "" {
		n, err := strconv.ParseUint(strings.TrimPrefix(s, "n"), 10, 64)
		if err != nil {
			return nil, badFilter("after %q is not a cursor such as n12", s)
		}
		f.after = n
	}
	if s := q.Q; s != "" {
		if len(s) > 4096 {
			return nil, badFilter("q is too long")
		}
		if len(s) >= 2 && strings.HasPrefix(s, "/") && strings.HasSuffix(s, "/") {
			re, err := regexp.Compile("(?i)" + s[1:len(s)-1])
			if err != nil {
				return nil, badFilter("q regex does not compile: %v", err)
			}
			f.re = re
		} else {
			f.q = strings.ToLower(s)
		}
	}
	switch {
	case q.Limit < 0:
		return nil, badFilter("limit %d is negative", q.Limit)
	case q.Limit == 0:
		f.limit = 50
	default:
		f.limit = min(q.Limit, 1000)
	}
	return f, nil
}

func (f *filter) match(e *Entry) bool {
	if levelRank[e.Level] < f.minRank {
		return false
	}
	if f.sources != nil && !f.sources[e.Source] {
		return false
	}
	if f.tab != "" && e.Tab != f.tab {
		return false
	}
	if !f.since.IsZero() && e.TS.Before(f.since) {
		return false
	}
	if e.Seq <= f.sinceSeq || e.Seq <= f.after {
		return false
	}
	if f.re != nil && !f.re.MatchString(e.Text) && !f.re.MatchString(e.URL) {
		return false
	}
	if f.q != "" && !strings.Contains(strings.ToLower(e.Text), f.q) && !strings.Contains(strings.ToLower(e.URL), f.q) {
		return false
	}
	return true
}

// List returns the last Limit lines matching q (with After set: the first
// Limit after the cursor).
func (c *Capture) List(q Query) (Result, error) {
	f, err := c.compile(q)
	if err != nil {
		return Result{}, err
	}
	return c.list(f), nil
}

func (c *Capture) list(f *filter) Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := Result{Cursor: "n" + strconv.FormatUint(c.seq, 10), Debug: c.debug}
	// Match against the masked view, so q= cannot probe for a secret the
	// Masker learned after capture.
	var matched []*Entry
	for _, e := range c.entries[c.head:] {
		if e.Private {
			continue
		}
		if !c.cfg.Known.Fresh(e.stamp) {
			res.Hidden++ // judged without a value masking would now label: no longer shown
			continue
		}
		if c.cfg.Hide != nil && c.cfg.Hide(e.Tab) {
			continue
		}
		if f.q != "" || f.re != nil {
			if x := c.maskEntry(e); !f.match(&x) {
				continue
			}
		} else if !f.match(e) {
			continue
		}
		matched = append(matched, e)
	}
	res.Total = len(matched)
	if len(matched) > f.limit {
		if f.after > 0 {
			matched = matched[:f.limit]
			res.Cursor = "n" + strconv.FormatUint(matched[len(matched)-1].Seq, 10)
			res.Notes = append(res.Notes, "more lines follow; read again with after="+res.Cursor)
		} else {
			matched = matched[len(matched)-f.limit:]
		}
	}
	res.Entries = make([]Entry, len(matched))
	for i, e := range matched {
		res.Entries[i] = c.maskEntry(e)
	}
	if f.after > 0 && f.after < c.evictMax {
		d := c.evictMax - f.after
		res.Gap = &Gap{Dropped: d, Hint: fmt.Sprintf("%d lines after the cursor were dropped from retention", d)}
	}
	if res.Hidden > 0 {
		res.Notes = append(res.Notes, epoch.Note(res.Hidden, "console line"))
	}
	if !c.debug {
		res.Notes = append(res.Notes, StealthNote)
	}
	return res
}

// Wait returns as soon as a line matching q arrives after q.After, or when
// ctx ends (with an empty result and the same cursor).
func (c *Capture) Wait(ctx context.Context, q Query) (Result, error) {
	f, err := c.compile(q)
	if err != nil {
		return Result{}, err
	}
	for {
		c.mu.Lock()
		ch, closed := c.changed, c.closed
		c.mu.Unlock()
		res := c.list(f)
		if len(res.Entries) > 0 || res.Gap != nil || closed {
			return res, nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return res, nil
		}
	}
}

// Notice returns the one-line console notice for an action result: errors
// logged after cursor after, and the cursor to pass next time.
//
//	console: 1 error — c7 Failed to load resource (r9)
func (c *Capture) Notice(after uint64) (string, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []*Entry
	for _, e := range c.entries[c.head:] {
		if e.Seq > after && e.Level == LevelError && !e.Private && c.cfg.Known.Fresh(e.stamp) && (c.cfg.Hide == nil || !c.cfg.Hide(e.Tab)) {
			errs = append(errs, e)
		}
	}
	if len(errs) == 0 {
		return "", c.seq
	}
	noun := "error"
	if len(errs) > 1 {
		noun = "errors"
	}
	e := errs[len(errs)-1]
	text := truncate(c.mask(e.Text), 120)
	line := fmt.Sprintf("console: %d %s — %s %s", len(errs), noun, e.ID, text)
	if e.RequestRef != "" {
		line += " (" + e.RequestRef + ")"
	}
	return line, c.seq
}

// Counts returns the number of lines captured per level since capture began.
func (c *Capture) Counts() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]uint64, len(c.counts))
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}

// Line renders one entry as text:
//
//	c7 error browser t1 Failed to load resource: … (r9) app.test/api/x
func Line(e Entry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s", e.ID, e.Level, e.Source)
	if e.Tab != "" {
		b.WriteString(" " + e.Tab)
	}
	b.WriteString(" " + strings.ReplaceAll(e.Text, "\n", " ⏎ "))
	if e.RequestRef != "" {
		b.WriteString(" (" + e.RequestRef + ")")
	}
	if e.Source == SourceException || e.Source == SourceConsole {
		if e.URL != "" {
			u := e.URL
			if i := strings.LastIndexByte(u, '/'); i >= 0 && i < len(u)-1 {
				u = u[i+1:]
			}
			fmt.Fprintf(&b, " @ %s:%d:%d", u, e.Line, e.Col)
		}
		if len(e.Stack) > 1 {
			fmt.Fprintf(&b, " (+%d frames)", len(e.Stack)-1)
		}
	} else if e.URL != "" {
		u := e.URL
		if _, rest, ok := strings.Cut(u, "://"); ok {
			u = rest
		}
		b.WriteString(" " + u)
	}
	return b.String()
}

// Render renders a result as text within maxTokens (0: 2000); the oldest
// lines go first when it does not fit.
func Render(res Result, maxTokens int) string {
	if maxTokens <= 0 {
		maxTokens = 2000
	}
	budget := maxTokens * 4
	lines := make([]string, len(res.Entries))
	for i, e := range res.Entries {
		lines[i] = Line(e)
	}
	head := fmt.Sprintf("# %d of %d · cursor %s\n", len(lines), res.Total, res.Cursor)
	for _, n := range res.Notes {
		head += "# " + n + "\n"
	}
	if res.Gap != nil {
		head += "# " + res.Gap.Hint + "\n"
	}
	size := len(head)
	for _, l := range lines {
		size += len(l) + 1
	}
	start := 0
	for start < len(lines) && size > budget {
		size -= len(lines[start]) + 1
		start++
	}
	var b strings.Builder
	b.WriteString(head)
	if start > 0 {
		fmt.Fprintf(&b, "# %d older lines omitted to fit the budget\n", start)
	}
	for _, l := range lines[start:] {
		if len(l) > 1000 {
			l = truncate(l, 1000) + defaultTextNote
		}
		b.WriteString(l + "\n")
	}
	out := b.String()
	if len(out) > budget {
		out = truncate(out, budget)
	}
	return out
}
