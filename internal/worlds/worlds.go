// Package worlds runs our JavaScript in isolated worlds, never in the page's
// own world, without ever enabling the Runtime domain.
//
// Each browser connection gets one Registry with a world name that is random
// per session (10–16 lowercase letters), so pages cannot look for a fixed
// name. Worlds are created lazily, per frame, with Page.createIsolatedWorld,
// and cached with a generation counter: a cross-document navigation or a
// detach of the frame drops the entry (a same-document navigation keeps it),
// and a world whose creation raced with a navigation is not kept.
//
// Scripts run through a handle to the world's global object
// (Runtime.callFunctionOn with an objectId) rather than through a numeric
// context id. Object ids carry the renderer's identity, so after a
// navigation into another renderer process a stale handle fails instead of
// naming some other context there; the registry then creates the world again
// and retries.
//
// The Registry also installs itself as the connection policy's world
// validator: calls that name a context id must name one of our live isolated
// worlds, and init scripts and bindings must name our world, or the policy
// treats them as main-world calls.
//
// Main-world access exists only as an explicit escape hatch (CallMainWorld),
// which needs a cdp.GrantMainWorld in the context and is refused at the strict
// stealth level.
package worlds

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Name length bounds for RandomName.
const (
	MinNameLen = 10
	MaxNameLen = 16
)

// CodeEvalError means the script threw an exception.
const CodeEvalError action.Code = "EVAL_ERROR"

// maxAttempts bounds how often a call is retried after its world went stale.
const maxAttempts = 3

// RandomName returns 10–16 random lowercase letters from crypto/rand, for a
// world or binding name.
func RandomName() string {
	n := MinNameLen + randInt(MaxNameLen-MinNameLen+1)
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + randInt(26))
	}
	return string(b)
}

func randInt(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic("worlds: crypto/rand failed: " + err.Error())
	}
	return int(v.Int64())
}

var (
	worldNameRE   = regexp.MustCompile(`^[a-z]{10,16}$`)
	bindingNameRE = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)
)

// Options configures a Registry.
type Options struct {
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

// Registry owns the isolated worlds of one browser connection.
type Registry struct {
	conn *cdp.Conn
	name string
	log  *slog.Logger

	mu       sync.Mutex
	sessions map[target.SessionID]*sessionState
	closed   bool
	changed  chan struct{} // closed and replaced whenever the cache changes
	done     chan struct{}
	wg       sync.WaitGroup

	// navStarts is set once the browser has sent Page.frameStartedNavigating,
	// which tells same-document navigations apart. From then on
	// Page.frameStartedLoading, which Chrome also sends for same-document
	// navigations (history.pushState, fragment changes), no longer drops
	// worlds.
	navStarts atomic.Bool
}

type sessionState struct {
	s        *cdp.Session
	frames   map[cdproto.FrameID]*frameWorld
	contexts map[runtime.ExecutionContextID]cdproto.FrameID // live isolated worlds, for the validator
	bindings []string
	removers []func()
}

// frameWorld is the cache entry of one frame. A pointer identifies one
// lifetime of the frame; gen changes on every navigation.
type frameWorld struct {
	gen    uint64
	ctxID  runtime.ExecutionContextID
	handle runtime.RemoteObjectID
	// used is set once a world was created in the frame; only such frames
	// get their world (and bindings) back right after a navigation.
	used bool
}

// New returns the registry for conn with world name name (RandomName() if
// empty) and installs its validator on conn's policy. There must be one
// registry per connection.
func New(conn *cdp.Conn, name string, opts Options) (*Registry, error) {
	if name == "" {
		name = RandomName()
	}
	if !worldNameRE.MatchString(name) {
		return nil, fmt.Errorf("worlds: world name %q must be 10-16 lowercase letters", name)
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r := &Registry{conn: conn, name: name, log: log, sessions: map[target.SessionID]*sessionState{},
		changed: make(chan struct{}), done: make(chan struct{})}
	conn.Policy().SetWorldValidator(r.validate)
	return r, nil
}

// Name returns the world name. Init scripts (Page.addScriptToEvaluateOnNewDocument
// with worldName) must use it so that they run in the same world.
func (r *Registry) Name() string { return r.name }

// Close stops tracking. Afterwards the policy treats every named context and
// world as foreign, so nothing can slip through as "isolated".
func (r *Registry) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	close(r.done)
	var removers []func()
	for _, st := range r.sessions {
		removers = append(removers, st.removers...)
	}
	r.sessions = map[target.SessionID]*sessionState{}
	r.mu.Unlock()
	r.conn.Policy().SetWorldValidator(func(cdp.WorldCheck) bool { return false })
	for _, rm := range removers {
		rm()
	}
	r.wg.Wait()
}

func (r *Registry) notifyLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// validate is the policy's WorldValidator.
func (r *Registry) validate(c cdp.WorldCheck) bool {
	if c.WorldName != "" {
		return c.WorldName == r.name
	}
	if c.ContextID == 0 {
		return false // a uniqueContextId is never one we handed out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.sessions[target.SessionID(c.SessionID)]
	if st == nil {
		return false
	}
	_, ok := st.contexts[runtime.ExecutionContextID(c.ContextID)]
	return ok
}

// Track starts following frame navigations and detaches on s, and forgets
// its worlds when s ends. It makes no calls, so it may run from a target
// attach callback. Using a session tracks it implicitly.
func (r *Registry) Track(s *cdp.Session) {
	r.state(s)
}

// state returns the session's state, tracking it on first use. It returns
// nil once the registry is closed. The session's event handlers are in place
// before the state is published, so no navigation can slip between a world's
// creation and its invalidation.
func (r *Registry) state(s *cdp.Session) *sessionState {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	if st := r.sessions[s.ID()]; st != nil {
		r.mu.Unlock()
		return st
	}
	r.mu.Unlock()

	st := &sessionState{s: s, frames: map[cdproto.FrameID]*frameWorld{}, contexts: map[runtime.ExecutionContextID]cdproto.FrameID{}}
	rm := []func(){
		// A navigation that is about to replace the document: stop
		// accepting the world's context id now rather than when the new
		// document commits (a renderer swap can reuse ids before
		// Page.frameNavigated arrives). Same-document navigations keep
		// the document, and with it the world.
		s.OnEvent(page.FrameStartedNavigating.Method, func(ev cdp.Event) {
			r.navStarts.Store(true)
			var p page.EventFrameStartedNavigating
			if jsonv2.Unmarshal(ev.Params, &p, jsonv2.AllowInvalidUTF8(true)) == nil && !sameDocument(p.NavigationType) {
				r.invalidate(st, p.FrameID, invalidateLoading)
			}
		}),
		// Browsers older than Page.frameStartedNavigating only announce a
		// load. Chrome sends this for same-document navigations too, so
		// it is used only until the browser has shown it reports
		// navigation starts (each cross-document navigation reports its
		// start before its load).
		s.OnEvent(page.FrameStartedLoading.Method, func(ev cdp.Event) {
			if r.navStarts.Load() {
				return
			}
			var p page.EventFrameStartedLoading
			if jsonv2.Unmarshal(ev.Params, &p, jsonv2.AllowInvalidUTF8(true)) == nil {
				r.invalidate(st, p.FrameID, invalidateLoading)
			}
		}),
		s.OnEvent(page.FrameNavigated.Method, func(ev cdp.Event) {
			var p page.EventFrameNavigated
			if jsonv2.Unmarshal(ev.Params, &p, jsonv2.AllowInvalidUTF8(true)) == nil && p.Frame != nil {
				r.invalidate(st, p.Frame.ID, invalidateNavigated)
			}
		}),
		s.OnEvent(page.FrameDetached.Method, func(ev cdp.Event) {
			var p page.EventFrameDetached
			if jsonv2.Unmarshal(ev.Params, &p, jsonv2.AllowInvalidUTF8(true)) == nil {
				r.invalidate(st, p.FrameID, invalidateDetached)
			}
		}),
	}
	removeAll := func() {
		for _, f := range rm {
			f()
		}
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		removeAll()
		return nil
	}
	if other := r.sessions[s.ID()]; other != nil {
		r.mu.Unlock()
		removeAll()
		return other
	}
	st.removers = rm
	r.sessions[s.ID()] = st
	r.wg.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.wg.Done()
		select {
		case <-s.Done():
			r.mu.Lock()
			if r.sessions[s.ID()] == st {
				delete(r.sessions, s.ID())
				r.notifyLocked()
			}
			r.mu.Unlock()
		case <-r.done:
		}
	}()
	return st
}

// sameDocument reports whether a navigation of type t keeps the document.
func sameDocument(t page.FrameStartedNavigatingNavigationType) bool {
	return t == page.FrameStartedNavigatingNavigationTypeSameDocument ||
		t == page.FrameStartedNavigatingNavigationTypeHistorySameDocument
}

type invalidation int

const (
	invalidateLoading invalidation = iota
	invalidateNavigated
	invalidateDetached
)

// invalidate drops the frame's world. A detached frame's entry is removed;
// a loading or navigated frame's entry gets a new generation. Worlds are
// otherwise created lazily, on first use; but when the session has bindings
// and the frame had a world, it is recreated right after the navigation so
// the bindings stay reachable from the new document.
//
// The remaining window: a world created (on demand) after a frame started
// loading belongs to the old document, and its context id is accepted until
// Page.frameNavigated reports the new document.
func (r *Registry) invalidate(st *sessionState, frame cdproto.FrameID, why invalidation) {
	r.mu.Lock()
	fw := st.frames[frame]
	if fw != nil {
		delete(st.contexts, fw.ctxID)
		if why == invalidateDetached {
			delete(st.frames, frame)
		} else {
			fw.gen++
			fw.ctxID, fw.handle = 0, ""
		}
		r.notifyLocked()
	}
	eager := why == invalidateNavigated && fw != nil && fw.used && len(st.bindings) > 0 && !r.closed
	if eager {
		r.wg.Add(1)
	}
	r.mu.Unlock()
	if eager {
		go func() {
			defer r.wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				select {
				case <-r.done:
					cancel()
				case <-ctx.Done():
				}
			}()
			if _, err := r.Isolated(ctx, st.s, frame); err != nil {
				r.log.Debug("could not recreate an isolated world after navigation", "frame", frame, "err", err)
			}
		}()
	}
}

// World is one isolated world in one frame.
type World struct {
	Session   *cdp.Session
	FrameID   cdproto.FrameID
	ContextID runtime.ExecutionContextID
	// Handle is the world's global object. Calls through it cannot reach
	// another renderer's context after a cross-process navigation.
	Handle runtime.RemoteObjectID
}

// frameOf returns frame, or the session's main frame when frame is empty
// (for page and frame targets the main frame's id is the target id).
func frameOf(s *cdp.Session, frame cdproto.FrameID) cdproto.FrameID {
	if frame == "" {
		return cdproto.FrameID(s.TargetID())
	}
	return frame
}

// Isolated returns our isolated world in frame (the session's main frame if
// empty), creating it if needed. The context id is valid until the frame
// navigates; calls that pass it directly (for example
// DOM.resolveNode{executionContextId}) should be retried through Isolated
// when the browser reports the context gone. Prefer Call and Evaluate, which
// retry on their own.
func (r *Registry) Isolated(ctx context.Context, s *cdp.Session, frame cdproto.FrameID) (World, error) {
	if err := checkSession(s); err != nil {
		return World{}, err
	}
	frame = frameOf(s, frame)
	st := r.state(s)
	if st == nil {
		return World{}, errClosed()
	}
	for attempt := 0; ; attempt++ {
		r.mu.Lock()
		fw := st.frames[frame]
		if fw == nil {
			fw = &frameWorld{}
			st.frames[frame] = fw
		}
		if fw.ctxID != 0 {
			w := World{Session: s, FrameID: frame, ContextID: fw.ctxID, Handle: fw.handle}
			r.mu.Unlock()
			return w, nil
		}
		gen := fw.gen
		bindings := append([]string(nil), st.bindings...)
		r.mu.Unlock()

		w, err := r.create(ctx, st, frame, fw, gen, bindings)
		if err == nil {
			return w, nil
		}
		if !errors.Is(err, errRaced) || attempt+1 >= maxAttempts {
			if errors.Is(err, errRaced) {
				return World{}, action.Wrap(err, cdp.CodeProtocolError, "the frame kept navigating while its isolated world was created",
					"Wait for the page to settle, then retry.")
			}
			return World{}, err
		}
	}
}

var errRaced = errors.New("worlds: the frame navigated while its world was created")

func (r *Registry) create(ctx context.Context, st *sessionState, frame cdproto.FrameID, fw *frameWorld, gen uint64, bindings []string) (World, error) {
	s := st.s
	grant := false
	res, err := cdproto.Call(ctx, s, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{
		FrameID: frame, WorldName: r.name, GrantUniveralAccess: &grant,
	})
	if err != nil {
		return World{}, err
	}
	if res.ExecutionContextID == 0 {
		return World{}, action.New(cdp.CodeProtocolError, "the browser created no isolated world for frame "+string(frame),
			"The frame may be gone; list the frames and retry.")
	}
	// Register the context before using it, so the policy knows it is ours.
	r.mu.Lock()
	if st.frames[frame] != fw || fw.gen != gen {
		r.mu.Unlock()
		return World{}, errRaced
	}
	st.contexts[res.ExecutionContextID] = frame
	r.mu.Unlock()
	drop := func() {
		r.mu.Lock()
		if st.contexts[res.ExecutionContextID] == frame && fw.ctxID != res.ExecutionContextID {
			delete(st.contexts, res.ExecutionContextID)
		}
		r.mu.Unlock()
	}

	g, err := cdproto.Call(ctx, s, runtime.Evaluate, runtime.EvaluateParams{
		Expression: "globalThis", ContextID: res.ExecutionContextID, ObjectGroup: r.name,
	})
	if err != nil {
		drop()
		if isStale(err) {
			return World{}, errRaced
		}
		return World{}, err
	}
	if g.Result == nil || g.Result.ObjectID == "" {
		drop()
		return World{}, action.New(cdp.CodeProtocolError, "the isolated world returned no global object", "Retry.")
	}
	// Bindings are installed only into worlds that exist when they are
	// added, so every new world gets them again.
	for _, b := range bindings {
		if err := s.Call(ctx, "Runtime.addBinding", map[string]any{"name": b, "executionContextName": r.name}, nil); err != nil {
			drop()
			return World{}, err
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if st.frames[frame] != fw || fw.gen != gen {
		delete(st.contexts, res.ExecutionContextID)
		return World{}, errRaced
	}
	fw.ctxID, fw.handle, fw.used = res.ExecutionContextID, g.Result.ObjectID, true
	r.notifyLocked()
	return World{Session: s, FrameID: frame, ContextID: fw.ctxID, Handle: fw.handle}, nil
}

// forget drops w from the cache if it is still the cached world.
func (r *Registry) forget(w World) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.sessions[w.Session.ID()]
	if st == nil {
		return
	}
	if fw := st.frames[w.FrameID]; fw != nil && fw.ctxID == w.ContextID {
		delete(st.contexts, fw.ctxID)
		fw.gen++
		fw.ctxID, fw.handle = 0, ""
		r.notifyLocked()
	}
}

// staleMessages are the browser's answers for a context or object that no
// longer exists.
var staleMessages = []string{
	"Cannot find context with specified id",
	"Could not find object with given id",
	"Execution context was destroyed",
	"Inspected target navigated or closed",
	"Cannot find default execution context",
}

func isStale(err error) bool {
	var pe *cdp.ProtocolError
	if !errors.As(err, &pe) {
		return false
	}
	for _, m := range staleMessages {
		if strings.Contains(pe.Message, m) {
			return true
		}
	}
	return false
}

// CallOptions configures Call and Evaluate.
type CallOptions struct {
	// AwaitPromise waits for a returned promise to settle.
	AwaitPromise bool
	// ReturnByValue returns the result as JSON instead of an object handle.
	ReturnByValue bool
	// ObjectGroup names the group a returned handle belongs to (release it
	// with Runtime.releaseObjectGroup). Empty means the world's own group,
	// released when the document goes away.
	ObjectGroup string
	// UserGesture marks the call as a user action (popups, fullscreen).
	UserGesture bool
}

// Call runs functionDeclaration in our isolated world of frame, with this =
// the world's global object and args as JSON-encodable arguments. It
// recreates the world and retries when the frame navigated in between.
func (r *Registry) Call(ctx context.Context, s *cdp.Session, frame cdproto.FrameID, functionDeclaration string, args []any, o CallOptions) (*runtime.RemoteObject, error) {
	callArgs := make([]*runtime.CallArgument, len(args))
	for i, a := range args {
		raw, err := jsonv2.Marshal(a)
		if err != nil {
			return nil, fmt.Errorf("worlds: argument %d: %w", i, err)
		}
		callArgs[i] = &runtime.CallArgument{Value: raw}
	}
	return r.call(ctx, s, frame, functionDeclaration, callArgs, o)
}

func (r *Registry) call(ctx context.Context, s *cdp.Session, frame cdproto.FrameID, fn string, args []*runtime.CallArgument, o CallOptions) (*runtime.RemoteObject, error) {
	group := o.ObjectGroup
	if group == "" {
		group = r.name
	}
	var lastErr error
	for range maxAttempts {
		w, err := r.Isolated(ctx, s, frame)
		if err != nil {
			return nil, err
		}
		res, err := cdproto.Call(ctx, s, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
			FunctionDeclaration: fn, ObjectID: w.Handle, Arguments: args,
			ReturnByValue: boolPtr(o.ReturnByValue), AwaitPromise: boolPtr(o.AwaitPromise),
			UserGesture: boolPtr(o.UserGesture), ObjectGroup: group,
		})
		if err != nil {
			if isStale(err) {
				r.forget(w)
				lastErr = err
				continue
			}
			return nil, err
		}
		if res.ExceptionDetails != nil {
			return nil, exceptionErr(res.ExceptionDetails)
		}
		return res.Result, nil
	}
	return nil, action.Wrap(lastErr, cdp.CodeProtocolError, "the frame kept navigating while the script ran",
		"Wait for the page to settle, then retry.")
}

// evalFunction evaluates its argument as a global script in the world. The
// isolated world is not bound by the page's Content-Security-Policy, so
// eval works there even on pages that forbid it.
const evalFunction = "function(e){return (0,eval)(e)}"

// Evaluate evaluates expression as a script in our isolated world of frame
// and returns its completion value. Like Call, it goes through the world's
// handle and retries after a navigation. The expression passes the same
// script hygiene as Runtime.evaluate (no sourceURL comments).
func (r *Registry) Evaluate(ctx context.Context, s *cdp.Session, frame cdproto.FrameID, expression string, o CallOptions) (*runtime.RemoteObject, error) {
	// The expression travels as an argument, which the policy does not
	// inspect, so it is checked here as the expression it is.
	params, err := jsonv2.Marshal(map[string]any{"expression": expression, "contextId": 1})
	if err != nil {
		return nil, err
	}
	d := r.conn.Policy().Check(ctx, cdp.CallInfo{
		SessionID: string(s.ID()), TargetType: s.TargetType(), Method: "Runtime.evaluate", Params: params,
	})
	if d.Rule == "script-hygiene" && !d.Allowed() {
		return nil, d.Err()
	}
	return r.Call(ctx, s, frame, evalFunction, []any{expression}, o)
}

// CallValue is Call with ReturnByValue, decoding the result into out (which
// may be nil).
func (r *Registry) CallValue(ctx context.Context, s *cdp.Session, frame cdproto.FrameID, functionDeclaration string, args []any, out any) error {
	res, err := r.Call(ctx, s, frame, functionDeclaration, args, CallOptions{ReturnByValue: true, AwaitPromise: true})
	if err != nil {
		return err
	}
	return decodeValue(res, out)
}

func decodeValue(res *runtime.RemoteObject, out any) error {
	if out == nil || res == nil || len(res.Value) == 0 {
		return nil
	}
	if err := jsonv2.Unmarshal(res.Value, out); err != nil {
		return fmt.Errorf("worlds: decoding the script result: %w", err)
	}
	return nil
}

// AddBinding exposes a function name in our isolated world of every frame of
// s (current and future documents) but never in the page's own world.
// Calls arrive as Runtime.bindingCalled events on s, whose
// executionContextId names the world they came from. Use RandomName for the
// name. A binding added to a page session does not reach cross-site frames,
// which have sessions of their own.
func (r *Registry) AddBinding(ctx context.Context, s *cdp.Session, name string) error {
	if !bindingNameRE.MatchString(name) {
		return fmt.Errorf("worlds: binding name %q is not a JavaScript identifier", name)
	}
	st := r.state(s)
	if st == nil {
		return errClosed()
	}
	if err := s.Call(ctx, "Runtime.addBinding", map[string]any{"name": name, "executionContextName": r.name}, nil); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range st.bindings {
		if b == name {
			return nil
		}
	}
	st.bindings = append(st.bindings, name)
	return nil
}

// IsOurContext reports whether id is one of our live isolated worlds on s
// (for example to check the executionContextId of a Runtime.bindingCalled
// event).
func (r *Registry) IsOurContext(s *cdp.Session, id runtime.ExecutionContextID) bool {
	return r.validate(cdp.WorldCheck{SessionID: string(s.ID()), ContextID: int64(id)})
}

// CallMainWorld runs functionDeclaration in the page's own world of frame,
// with this = the page's document, and decodes the JSON result into out.
// Page scripts can observe what it does. ctx must carry a cdp.GrantMainWorld
// (with a reason); the strict stealth level refuses it even then. It never
// enables the Runtime domain: it takes the document from our isolated world,
// finds the same node by its backend id, and resolves it in the main world.
func (r *Registry) CallMainWorld(ctx context.Context, s *cdp.Session, frame cdproto.FrameID, functionDeclaration string, args []any, out any) error {
	// Refuse before sending anything when the grant is missing.
	if d := r.conn.Policy().Check(ctx, cdp.CallInfo{
		SessionID: string(s.ID()), TargetType: s.TargetType(), Method: "DOM.resolveNode", Params: []byte(`{"backendNodeId":1}`),
	}); !d.Allowed() {
		return d.Err()
	}
	group := RandomName()
	defer func() {
		rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		_ = s.Call(rctx, "Runtime.releaseObjectGroup", map[string]any{"objectGroup": group}, nil)
	}()
	var lastErr error
	for range maxAttempts {
		doc, err := r.Call(ctx, s, frame, "function(){return document}", nil, CallOptions{ObjectGroup: group})
		if err != nil {
			return err
		}
		node, err := cdproto.Call(ctx, s, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: doc.ObjectID})
		if err == nil && node.Node == nil {
			err = action.New(cdp.CodeProtocolError, "the document has no node", "Retry.")
		}
		var main dom.ResolveNodeResult
		if err == nil {
			main, err = cdproto.Call(ctx, s, dom.ResolveNode, dom.ResolveNodeParams{BackendNodeID: node.Node.BackendNodeID, ObjectGroup: group})
		}
		if err == nil && (main.Object == nil || main.Object.ObjectID == "") {
			err = action.New(cdp.CodeProtocolError, "the page's document could not be resolved", "Retry.")
		}
		if err != nil {
			if isStale(err) {
				lastErr = err
				continue
			}
			return err
		}
		callArgs := make([]*runtime.CallArgument, len(args))
		for i, a := range args {
			raw, err := jsonv2.Marshal(a)
			if err != nil {
				return fmt.Errorf("worlds: argument %d: %w", i, err)
			}
			callArgs[i] = &runtime.CallArgument{Value: raw}
		}
		res, err := cdproto.Call(ctx, s, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
			FunctionDeclaration: functionDeclaration, ObjectID: main.Object.ObjectID, Arguments: callArgs,
			ReturnByValue: boolPtr(true), AwaitPromise: boolPtr(true), ObjectGroup: group,
		})
		if err != nil {
			if isStale(err) {
				lastErr = err
				continue
			}
			return err
		}
		if res.ExceptionDetails != nil {
			return exceptionErr(res.ExceptionDetails)
		}
		return decodeValue(res.Result, out)
	}
	return action.Wrap(lastErr, cdp.CodeProtocolError, "the frame kept navigating while the script ran",
		"Wait for the page to settle, then retry.")
}

// Len returns the number of live isolated worlds on s.
func (r *Registry) Len(s *cdp.Session) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.sessions[s.ID()]
	if st == nil {
		return 0
	}
	return len(st.contexts)
}

// Frames returns the frames of s that have a live isolated world.
func (r *Registry) Frames(s *cdp.Session) []cdproto.FrameID {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.sessions[s.ID()]
	if st == nil {
		return nil
	}
	var out []cdproto.FrameID
	for f, fw := range st.frames {
		if fw.ctxID != 0 {
			out = append(out, f)
		}
	}
	return out
}

func boolPtr(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}

func checkSession(s *cdp.Session) error {
	if s == nil || s.ID() == "" {
		return errors.New("worlds: isolated worlds live in page, frame or worker sessions, not the browser session")
	}
	if strings.Contains(s.TargetType(), "worker") || strings.Contains(s.TargetType(), "worklet") {
		return action.New(cdp.CodePolicyDenied, "workers have no isolated worlds",
			"Scripts in a worker run in its only world, which needs an explicit main-world grant.")
	}
	return nil
}

func errClosed() error {
	return action.New(cdp.CodeDisconnected, "the session's isolated worlds are closed", "Start a new session.")
}

// ExceptionError carries the details of a script exception.
type ExceptionError struct {
	Text        string
	Description string
	Line, Col   int64
}

func (e *ExceptionError) Error() string {
	if e.Description != "" {
		return e.Description
	}
	return e.Text
}

func exceptionErr(d *runtime.ExceptionDetails) error {
	e := &ExceptionError{Text: d.Text, Line: d.LineNumber, Col: d.ColumnNumber}
	if d.Exception != nil {
		e.Description = d.Exception.Description
		if e.Description == "" && len(d.Exception.Value) > 0 {
			e.Description = string(d.Exception.Value)
		}
	}
	first := e.Error()
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	return action.Wrap(e, CodeEvalError, "the script threw: "+first,
		"Fix the script. It runs in an isolated world, where the page's own globals are not visible.")
}
