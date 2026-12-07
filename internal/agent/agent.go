// Package agent adapts the tool registry to the browser engine: every built-in tool gets a
// handler that maps its arguments onto the engine's options, runs it on the caller's session
// under the session manager's lease rules, and turns what happened into one result envelope
// with the notices of every layer (sessions, tabs, page, network, console).
//
// Transports (MCP, REST, the CLI) build an [Agent] once, bind its handlers with
// [Agent.Registry], put the caller's identity in the context with [WithCaller], and render each
// result with [Agent.Render], which masks every vault value as its last step.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Agent holds the tool handlers of one Service.
type Agent struct {
	svc       *runtime.Service
	maxTokens int
	handlers  map[string]tools.Handler

	// served is the registry a replay run falls back on when no transport dispatcher is in the
	// context (a run called in-process).
	servedOnce sync.Once
	served     *tools.Registry
	servedErr  error

	// router is a front's routing to its nodes (SetRouter); nil runs every call here.
	router *cluster.Router
}

// New returns the tool adapters for svc.
func New(svc *runtime.Service) *Agent {
	a := &Agent{svc: svc, maxTokens: svc.Config().MCP.MaxTokens}
	if a.maxTokens <= 0 {
		a.maxTokens = 3000
	}
	a.handlers = map[string]tools.Handler{
		"open": a.open, "snapshot": a.snapshot, "click": a.click, "fill": a.fill, "act": a.act,
		"batch": a.batch, "wait": a.wait, "read": a.read, "eval": a.eval,
		"tabs": a.tabs, "dialog": a.dialog, "downloads": a.downloads,
		"network": a.network, "console": a.console, "events": a.events,
		"session": a.session, "profile": a.profile, "secret": a.secret,
		"screenshot": a.screenshot,
		"human":      a.human,
		"record":     a.record,
	}
	for name, h := range a.handlers {
		// Every call is logged in the session's action log, refusals included.
		// A call whose arguments hold a stored value is refused first (gate.go), and logged
		// without them.
		logged := func(h tools.Handler) tools.Handler { return a.recordCalls(name, h) }
		a.handlers[name] = a.routed(name, a.guardInput(logged, a.guardPlaceholders(name, h)))
	}
	return a
}

// Service returns the engine the agent runs on.
func (a *Agent) Service() *runtime.Service { return a.svc }

// Registry returns the built-in tools bound to the agent's handlers.
func (a *Agent) Registry() (*tools.Registry, error) { return tools.Default().Bind(a.handlers) }

// Render renders a result and masks every vault value in it. Transports must use it for
// everything they send.
//
// A result made by a call that began before the service learned a value it hides is not
// rendered: masked now, it would show where the value stood in what the call read or was
// given. The result becomes the SECRETS_CHANGED error in its place, the same whatever it held.
// The clock is looked at after the last mask, so no change slips between the two.
func (a *Agent) Render(r *tools.Result, mode tools.Mode) string {
	out := a.svc.Mask(tools.Render(r, mode))
	if r != nil && r.Stamp != 0 && !a.svc.Known().Fresh(r.Stamp) {
		*r = *changedResult(r)
		return a.svc.Mask(tools.Render(r, mode))
	}
	return out
}

// callStamp is the count of the service's clock of known values for one call (package epoch).
type callStamp struct {
	// began is the count read when the call came in, before its arguments were judged. What
	// the call stores of them (its log entry, a route rule, a saved script) carries it.
	began uint64
	// at is the count the call's result is held to: began, unless the call itself waited for
	// a value to become known and built its result after that (rebase).
	at atomic.Uint64
}

type stampKey struct{}

// rebase says the call's result is built from here on only: a call that waits for a secret to
// be provided is overtaken by that change by design, and what it answers with after the wait
// holds nothing it captured before.
func (a *Agent) rebase(ctx context.Context) {
	if cs, ok := ctx.Value(stampKey{}).(*callStamp); ok {
		cs.at.Store(a.svc.Known().Now())
	}
}

// changedResult is the result a call's own result is replaced by when a value became known
// while the call ran. It keeps the tab the call was for (an id the service chose) and the
// event cursor, and nothing the call read or was given.
func changedResult(res *tools.Result) *tools.Result {
	out := errResult(action.New(vault.CodeSecretsChanged,
		"this call's result is not shown: a secret was added, changed or provided while the call ran. What the call did was done. Every call such a change overtakes is answered this way, whatever it returned",
		vault.Hint(vault.CodeSecretsChanged)))
	if res != nil {
		out.Tab, out.Cursor = res.Tab, res.Cursor
	}
	return out
}

type callerKey struct{}

// gatedKey marks the context of a result the gate has judged (gate.go).
type gatedKey struct{}

// genKey carries the service's strike count when a call began.
type genKey struct{}

// WithCaller attaches the identity of the agent making calls to ctx.
func WithCaller(ctx context.Context, c session.Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerOf returns the caller attached to ctx, or one built from the call's owner.
func CallerOf(ctx context.Context, c *tools.Call) session.Caller {
	if v, ok := ctx.Value(callerKey{}).(session.Caller); ok && v.Owner != "" {
		return v
	}
	owner := "agent"
	if c != nil && c.Owner != "" {
		owner = c.Owner
	}
	return session.Caller{Owner: owner}
}

// ---- results ----

// fromAction converts a page engine result.
func fromAction(ar *action.Result) *tools.Result {
	if ar == nil {
		return &tools.Result{OK: true}
	}
	r := &tools.Result{OK: ar.OK && ar.Error == nil, URL: ar.URL, Title: ar.Title, Changed: ar.Changed, Error: ar.Error}
	if len(ar.Data) > 0 {
		r.Data = ar.Data
	}
	for _, n := range ar.Notices {
		r.Notices = append(r.Notices, tools.Notice{Type: n.Type, Text: n.Text})
	}
	if s := ar.Snapshot; s != nil {
		r.Snapshot = &tools.Snapshot{Kind: s.Mode, Refs: s.Refs, Text: s.Text, Truncated: s.Truncated}
	}
	return r
}

// errResult turns an engine error into a failed result.
func errResult(err error) *tools.Result { return tools.ErrorResult(err) }

func addTabNotices(r *tools.Result, ns []tabs.Notice) {
	for _, n := range ns {
		r.Notices = append(r.Notices, tools.Notice{Type: n.Type, Tab: n.Tab, Text: n.Text})
	}
}

func addActionNotices(r *tools.Result, ns []action.Notice) {
	for _, n := range ns {
		r.Notices = append(r.Notices, tools.Notice{Type: n.Type, Text: n.Text})
	}
}

func sessionNotices(ns []session.Notice) []tools.Notice {
	out := make([]tools.Notice, 0, len(ns))
	for _, n := range ns {
		out = append(out, tools.Notice{Type: n.Type, Text: n.Text})
	}
	return out
}

// finish completes a result: the session manager's notices go first, the event cursor is set,
// and every string is masked.
func (a *Agent) finish(ctx context.Context, c *tools.Call, r *tools.Result, sn []session.Notice, err error) (*tools.Result, error) {
	if err != nil && (r == nil || r.Error == nil) {
		er := errResult(err)
		if r != nil {
			er.Notices, er.Session, er.Tab = r.Notices, r.Session, r.Tab
			if action.CodeOf(err) == session.CodePaused {
				// What the call did before the pause stopped it (the steps that ran).
				er.Data, er.URL, er.Title, er.Changed = r.Data, r.URL, r.Title, r.Changed
			}
		}
		r = er
	}
	if r == nil {
		r = &tools.Result{OK: true}
	}
	// A call the client cancelled is reported as cancelled, not as whatever failure the
	// cancellation caused on the way (an element not found, a launch that stopped). An action
	// that completed stays a success.
	if r.Error != nil && r.Error.Code != action.CodeCancelled && errors.Is(ctx.Err(), context.Canceled) {
		r.Error = action.Cancelled()
	}
	if r.Error != nil {
		r.OK = false
	}
	sn = append(sn, a.svc.Manager().TakeNotices(CallerOf(ctx, c).Owner)...)
	if len(sn) > 0 {
		r.Notices = append(sessionNotices(sn), r.Notices...)
	}
	if r.Cursor == 0 {
		r.Cursor = a.svc.Bus().Head()
	}
	// What the result lists of sessions and profiles that agents gave (names, settings) is
	// told to the service before the result is judged and masked: a value is never labelled
	// inside such a text (written.go).
	if r.Data != nil {
		a.noteWritten(r.Data, 0)
	}
	// A result that was not judged for one session's tab (a list of sessions, a failure before
	// a session was found) and holds a stored value is judged by every session's tabs: where a
	// tab holds the value outside the secret's own sites, the result is withheld (gate.go).
	if ctx.Value(gatedKey{}) == nil {
		if names := a.resultNames(r, nil); len(names) > 0 && a.svc.SweepAll() {
			w := withheldResult(r)
			w.Cursor = r.Cursor
			r = w
		}
	}
	// A strike while the call ran (in any session: the call may have worked on several)
	// withholds its result whole, so that nothing shows where in it the value was.
	if g, ok := ctx.Value(genKey{}).(uint64); ok && a.svc.StrikeGen() != g && (r.Error == nil || r.Error.Code != vault.CodeOutputWithheld) {
		w := withheldResult(r)
		w.Cursor = r.Cursor
		r = w
	}
	a.maskResult(r)
	// A value that became known while the call ran: the result was read, or its arguments were
	// judged, without it, and the mask has just labelled it wherever it stood. Nothing of the
	// result is returned, whatever it holds (changedResult). The clock is looked at after the
	// mask; Render looks once more after its own.
	if cs, ok := ctx.Value(stampKey{}).(*callStamp); ok {
		if r.Stamp = cs.at.Load(); !a.svc.Known().Fresh(r.Stamp) {
			r = changedResult(r)
		}
	}
	return r, nil
}

// maskResult hides secret values in every string of r, then applies the cuts renderers asked for
// (see clip): masking always sees the whole text, so a value is never cut before it is masked.
// Data is masked by walking its decoded JSON: strings, map keys, and numbers by their text. If
// Data cannot be walked it is dropped and the result becomes an error: unmasked data never
// leaves.
func (a *Agent) maskResult(r *tools.Result) {
	m := func(s string) string { return applyCuts(a.svc.MaskClipped(s)) }
	r.Session, r.Tab = m(r.Session), m(r.Tab)
	r.URL, r.Title, r.Text = m(r.URL), m(r.Title), m(r.Text)
	for i := range r.Notices {
		r.Notices[i].Text, r.Notices[i].Tab, r.Notices[i].Type = m(r.Notices[i].Text), m(r.Notices[i].Tab), m(r.Notices[i].Type)
	}
	if r.Snapshot != nil {
		s := *r.Snapshot
		s.Text = m(s.Text)
		r.Snapshot = &s
	}
	if r.Error != nil {
		e := *r.Error
		e.Message, e.Hint = m(e.Message), m(e.Hint)
		r.Error = &e
	}
	for i := range r.Artifacts {
		ar := &r.Artifacts[i]
		ar.Path, ar.URI, ar.ID, ar.Kind, ar.MIME = m(ar.Path), m(ar.URI), m(ar.ID), m(ar.Kind), m(ar.MIME)
	}
	if r.Data != nil {
		d, err := a.maskData(r.Data)
		if err != nil {
			r.Data = nil
			r.OK = false
			r.Error = action.New(tools.CodeInternal, "the result could not be checked for secret values, so its data was dropped",
				"Retry; if it keeps failing, narrow the request.")
			return
		}
		r.Data = d
	}
}

// maskData returns a masked copy of a result's data as plain JSON values.
func (a *Agent) maskData(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var x any
	if err := dec.Decode(&x); err != nil {
		return nil, err
	}
	m := func(s string) string { return applyCuts(a.svc.MaskClipped(s)) }
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case string:
			return m(t)
		case json.Number:
			if s := string(t); m(s) != s {
				return m(s)
			}
			return t
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, val := range t {
				out[m(k)] = walk(val)
			}
			return out
		}
		return v
	}
	return walk(x), nil
}

// observeMode maps the tool's observe values onto the page engine's.
func observeMode(o string, def string) (mode string, note *tools.Notice) {
	switch o {
	case "":
		return def, nil
	case "snapshot":
		return "full", nil
	case "screenshot":
		return def, &tools.Notice{Type: "observe", Text: "actions observe the page as text; call screenshot when you need its pixels"}
	}
	return o, nil
}

// budget returns the token budget for observations.
func (a *Agent) budget(n int) int {
	if n > 0 {
		return n
	}
	return a.maxTokens
}

// progress reports progress on a long call every second until stop is called.
func progress(c *tools.Call, what string, total time.Duration) (stop func()) {
	if c == nil || c.Progress == nil {
		return func() {}
	}
	done := make(chan struct{})
	start := time.Now()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				el := time.Since(start)
				c.Report(el.Seconds(), total.Seconds(), fmt.Sprintf("%s — %ds", what, int(el.Seconds())))
			}
		}
	}()
	return func() { close(done) }
}

// notImplemented is a NOT_IMPLEMENTED error for one action or parameter.
func notImplemented(what, hint string) error {
	return action.New(tools.CodeNotImplemented, what+" is not implemented in this build", hint)
}

// invalid is an INVALID_PARAMS error.
func invalid(msg, hint string) error { return action.New(tools.CodeInvalidParams, msg, hint) }

// isRef reports whether target is an @ref.
func isRef(t string) bool { return strings.HasPrefix(strings.TrimSpace(t), "@") }

// Text cut by a renderer is cut only after masking: clip marks the cut, and maskResult masks the
// whole text first, then applies it. The marks use private-use characters, which are removed from
// page text before marking so a page cannot forge one.
const (
	cutOpen  = '\uE000'
	cutMid   = '\uE001'
	cutClose = '\uE002'
)

var cutChars = strings.NewReplacer(string(cutOpen), "", string(cutMid), "", string(cutClose), "")

// clip marks s to be shortened to n runes once it has been masked.
func clip(s string, n int) string {
	s = cutChars.Replace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string(cutOpen) + strconv.Itoa(n) + string(cutMid) + s + string(cutClose)
}

// applyCuts performs the cuts clip marked. Run it after masking.
func applyCuts(s string) string {
	if !strings.ContainsRune(s, cutOpen) {
		return s
	}
	var b strings.Builder
	for {
		i := strings.IndexRune(s, cutOpen)
		if i < 0 {
			break
		}
		rest := s[i+len(string(cutOpen)):]
		j := strings.IndexRune(rest, cutMid)
		k := strings.IndexRune(rest, cutClose)
		if j < 0 || k < 0 || k < j {
			b.WriteString(s[:i])
			s = rest
			continue
		}
		n, err := strconv.Atoi(rest[:j])
		body := rest[j+len(string(cutMid)) : k]
		b.WriteString(s[:i])
		if r := []rune(body); err == nil && len(r) > n {
			b.WriteString(string(r[:n]) + "…")
		} else {
			b.WriteString(body)
		}
		s = rest[k+len(string(cutClose)):]
	}
	b.WriteString(s)
	return cutChars.Replace(b.String())
}

// Disconnect ends what a caller leaves behind when its connection closes: every session it
// holds the lease on is closed. Sessions others hold, or that were released, stay open.
func (a *Agent) Disconnect(ctx context.Context, c session.Caller) {
	if a.router != nil {
		a.router.Disconnect(ctx, c)
	}
	if h := a.svc.HostSecrets(); h != nil {
		h.Revoke(c.Owner)
	}
	mgr := a.svc.Manager()
	for _, s := range mgr.List(c).Sessions {
		if s.Lease == nil || s.Lease.Owner != c.Owner {
			continue
		}
		_, _, _ = a.svc.CloseSession(ctx, c, s.Name, false)
	}
	_ = mgr.TakeNotices(c.Owner)
}
