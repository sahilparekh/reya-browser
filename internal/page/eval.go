package page

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/runtime"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// EvalOptions are the parameters of Eval.
type EvalOptions struct {
	Common
	// Expression is a script expression, or a function that is called with
	// the target element (as this and as its first argument). With a
	// target, an expression or statement list also sees the element as
	// this and as el (for example "el.value" or "return el.checked").
	Expression string
	// Locator, if set, is the element the function is called on.
	Locator
	// World is isolated (default: the DOM is shared, page globals are not
	// visible, and the page cannot see the script) or main (the page's own
	// world, observable by the page).
	World string
	// Before, if set, is called once the page is held for the script, just
	// before it runs (the tab's state then is the one the script meets); an
	// error refuses the script.
	Before func(ctx context.Context) error
	// RanIn, if set, is called after the script with the origin of the
	// document it actually ran in ("" when that could not be told; a call
	// may have gone on into a document that replaced the one first found).
	RanIn func(origin string)
}

const (
	defaultEvalTimeout = 10 * time.Second
	// maxEvalValue bounds the JSON result returned inline.
	maxEvalValue = 64 << 10
)

// Eval runs script in the page, in our isolated world unless World is main.
func (p *Page) Eval(ctx context.Context, o EvalOptions) *action.Result {
	return p.job(ctx, "eval", o.Common, func(ctx context.Context, r *action.Result) error {
		if o.Before != nil {
			if err := o.Before(ctx); err != nil {
				return err
			}
		}
		// ran is the origin of the document the script ran in, once it
		// has run there and that document is still the frame's own ("":
		// not known, and every open site is marked).
		ran := ""
		defer func() {
			if o.RanIn != nil {
				o.RanIn(ran)
			}
		}()
		expr := strings.TrimSpace(o.Expression)
		if expr == "" {
			return action.InvalidArgs("eval", "expression", "is empty", "an expression such as document.title")
		}
		world := strings.ToLower(o.World)
		switch world {
		case "", "isolated":
			world = "isolated"
		case "main":
			if p.o.DisableMainWorld {
				return action.MainWorldDisabled()
			}
		default:
			return action.InvalidArgs("eval", "world", "must be isolated or main", "isolated")
		}
		timeout := o.timeout(defaultEvalTimeout)
		ectx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if world == "main" {
			ectx = cdp.WithGrant(ectx, cdp.GrantMainWorld, "eval tool, world=main")
			r.AddNotice("main_world_used", "the script ran in the page's own world, where the page can observe it", nil)
		}
		// The script runs unwrapped in one execution context, chosen first
		// and pinned: the target element's (by its handle in that world) or
		// the frame's world's (by its id). Nothing of ours shares its scope,
		// it is never retried in a document that replaced that one, and the
		// origin is read from that same context by a call of its own.
		var pin evalPin
		if strings.TrimSpace(o.Target) != "" {
			sp, serr := o.spec()
			if serr != nil {
				return serr
			}
			h, herr := p.resolve(ctx, sp)
			if herr != nil {
				return herr
			}
			p.noteHandle(ctx, r, h)
			pin = evalPin{sess: h.sess, frame: cdproto.FrameID(h.key.FrameID), obj: h.obj}
			if world == "main" {
				res, rerr := cdproto.Call(ectx, h.sess, dom.ResolveNode, dom.ResolveNodeParams{
					BackendNodeID: cdproto.BackendNodeID(h.key.Backend), ObjectGroup: p.group})
				if rerr != nil {
					return rerr
				}
				pin.obj = res.Object.ObjectID
			}
		} else {
			pin = evalPin{sess: p.s}
		}
		doc, derr := p.docKey(ectx, pin.sess, pin.frame)
		if derr != nil {
			return evalErr(derr, world == "isolated")
		}
		if pin.obj == "" {
			if world == "main" {
				id, ok, cerr := p.mainContext(ectx, pin.sess, doc)
				if cerr != nil {
					return evalErr(cerr, false)
				}
				if !ok {
					return action.EvalError("the page's own world could not be told apart from another document's, so the script was not run", false)
				}
				pin.ctxID = id
			} else {
				w, werr := p.o.Worlds.Isolated(ectx, pin.sess, pin.frame)
				if werr != nil {
					return evalErr(werr, true)
				}
				pin.ctxID = w.ContextID
			}
		}
		origin, oerr := pin.origin(ectx, p)
		if oerr != nil {
			return evalGone(oerr, world == "isolated")
		}
		sess := pin.sess
		run := func(c context.Context) (jsonv2.Value, error) { return pin.run(c, p, expr) }
		val, err, stopped := p.runScript(ectx, sess, run)
		if stopped {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return action.EvalTimeout(timeout.Milliseconds())
		}
		if err != nil {
			return evalGone(err, world == "isolated")
		}
		// The context must still be the frame's current document's: a script
		// that ran in a document that has since gone (or been replaced) is
		// not told by one origin.
		if now, nerr := p.docKey(context.WithoutCancel(ectx), pin.sess, pin.frame); nerr == nil && now == doc {
			ran = origin
		}
		if len(val) > maxEvalValue {
			r.Set("value_json", string(val[:maxEvalValue]))
			r.AddNotice("value_truncated", "the result was cut to 64 KiB; return less data (for example a slice or a count)", nil)
			return nil
		}
		var v any
		if len(val) > 0 {
			if uerr := unmarshal(val, &v); uerr != nil {
				r.Set("value_json", string(val))
				return nil
			}
		}
		r.Set("value", v)
		return nil
	})
}

// Script termination: how often and for how long a script that outlived
// its caller is told to stop.
const (
	terminateEvery = 100 * time.Millisecond
	terminateFor   = 10 * time.Second
)

// runScript runs a script call. The call itself is not tied to ctx: when
// ctx ends first (timeout or cancel) the script is told to terminate, again
// and again until the call returns, because a terminate request that
// arrives before the script has started stops nothing, and a script left
// running freezes the tab for every later call. stopped reports that ctx
// ended first.
func (p *Page) runScript(ctx context.Context, s *cdp.Session, run func(context.Context) (jsonv2.Value, error)) (jsonv2.Value, error, bool) {
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	type result struct {
		val jsonv2.Value
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := run(cctx)
		done <- result{v, err}
	}()
	select {
	case res := <-done:
		return res.val, res.err, false
	case <-ctx.Done():
	}
	limit := time.NewTimer(terminateFor)
	defer limit.Stop()
	tick := time.NewTicker(terminateEvery)
	defer tick.Stop()
	stop := func() (jsonv2.Value, error, bool) {
		cancel()
		<-done
		return nil, ctx.Err(), true
	}
	for {
		tctx, tcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_, _ = cdproto.Call(tctx, s, runtime.TerminateExecution, cdproto.Empty{})
		tcancel()
		select {
		case <-done:
			return nil, ctx.Err(), true
		default:
		}
		// A probe that gets an answer means the page's thread is free: the
		// script ended or only awaits a promise, and nothing is frozen.
		pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), terminateEvery*3)
		_, perr := p.o.Worlds.Evaluate(pctx, s, "", "0", worlds.CallOptions{ReturnByValue: true})
		answered := perr == nil || pctx.Err() == nil
		pcancel()
		if answered {
			return stop()
		}
		select {
		case <-done:
			return nil, ctx.Err(), true
		case <-limit.C:
			return stop()
		case <-tick.C:
		}
	}
}

// evalPin is the one execution context an eval runs in: named by its id
// (no target) or by the target element's handle in it.
type evalPin struct {
	sess  *cdp.Session
	frame cdproto.FrameID // "" for the session's main frame
	ctxID runtime.ExecutionContextID
	obj   runtime.RemoteObjectID
}

// origin reads location.origin in the pinned context, by a call of its own
// (location cannot be redefined by a page).
func (pin evalPin) origin(ctx context.Context, p *Page) (string, error) {
	t := true
	var res *runtime.RemoteObject
	var ex *runtime.ExceptionDetails
	if pin.obj != "" {
		r, err := cdproto.Call(ctx, pin.sess, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
			FunctionDeclaration: "function(){return location.origin}", ObjectID: pin.obj, ReturnByValue: &t, ObjectGroup: p.group})
		if err != nil {
			return "", err
		}
		res, ex = r.Result, r.ExceptionDetails
	} else {
		r, err := cdproto.Call(ctx, pin.sess, runtime.Evaluate, runtime.EvaluateParams{
			Expression: "location.origin", ContextID: pin.ctxID, ReturnByValue: &t, ObjectGroup: p.group})
		if err != nil {
			return "", err
		}
		res, ex = r.Result, r.ExceptionDetails
	}
	var o string
	if ex != nil || res == nil || unmarshal(res.Value, &o) != nil {
		return "", errors.New("the document's origin could not be read")
	}
	return o, nil
}

// run runs the agent's script, as it is, in the pinned context, with the
// protocol's own wait for a promise. With a target, a function is called
// with the element as this and as its argument; an expression or a
// statement list sees the element as this and as el, and nothing else.
func (pin evalPin) run(ctx context.Context, p *Page, expr string) (jsonv2.Value, error) {
	t := true
	var res *runtime.RemoteObject
	var ex *runtime.ExceptionDetails
	if pin.obj != "" {
		decl := expr
		switch {
		case reFunction.MatchString(expr):
		case looksLikeStatements(expr):
			// In a block, so the statements may declare el themselves.
			decl = "function(el){{" + expr + "\n}}"
		default:
			decl = "function(el){return (" + expr + "\n)}"
		}
		r, err := cdproto.Call(ctx, pin.sess, runtime.CallFunctionOn, runtime.CallFunctionOnParams{FunctionDeclaration: decl, ObjectID: pin.obj,
			Arguments: []*runtime.CallArgument{{ObjectID: pin.obj}}, AwaitPromise: &t, ReturnByValue: &t, ObjectGroup: p.group})
		if err != nil {
			return nil, err
		}
		res, ex = r.Result, r.ExceptionDetails
	} else {
		r, err := cdproto.Call(ctx, pin.sess, runtime.Evaluate, runtime.EvaluateParams{Expression: expr, ContextID: pin.ctxID,
			AwaitPromise: &t, ReturnByValue: &t, ObjectGroup: p.group})
		if err != nil {
			return nil, err
		}
		res, ex = r.Result, r.ExceptionDetails
	}
	if ex != nil {
		msg := ex.Text
		if e := ex.Exception; e != nil && e.Description != "" {
			msg = e.Description
		}
		return nil, &worlds.ExceptionError{Text: msg}
	}
	if res == nil {
		return nil, nil
	}
	return res.Value, nil
}

// docKey identifies the frame's current document (its node's backend id),
// read from our isolated world.
func (p *Page) docKey(ctx context.Context, s *cdp.Session, frame cdproto.FrameID) (cdproto.BackendNodeID, error) {
	d, err := p.o.Worlds.Call(ctx, s, frame, "function(){return document}", nil, worlds.CallOptions{ObjectGroup: p.group})
	if err != nil {
		return 0, err
	}
	if d == nil || d.ObjectID == "" {
		return 0, errors.New("the document could not be read")
	}
	n, err := cdproto.Call(ctx, s, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: d.ObjectID})
	if err != nil {
		return 0, err
	}
	if n.Node == nil {
		return 0, errors.New("the document could not be read")
	}
	return n.Node.BackendNodeID, nil
}

// mainContext returns the id of the page's own world in the document doc:
// the context its document object lives in. ok is false when the id cannot
// be read from the handle.
func (p *Page) mainContext(ctx context.Context, s *cdp.Session, doc cdproto.BackendNodeID) (runtime.ExecutionContextID, bool, error) {
	res, err := cdproto.Call(ctx, s, dom.ResolveNode, dom.ResolveNodeParams{BackendNodeID: doc, ObjectGroup: p.group})
	if err != nil {
		return 0, false, err
	}
	if res.Object == nil {
		return 0, false, nil
	}
	id, ok := contextOfObject(res.Object.ObjectID)
	return id, ok, nil
}

// contextOfObject reads the execution context id a remote object id names:
// "ISOLATE.CONTEXT.ID" (current V8) or {"injectedScriptId":CONTEXT,...}.
func contextOfObject(id runtime.RemoteObjectID) (runtime.ExecutionContextID, bool) {
	s := string(id)
	if strings.HasPrefix(s, "{") {
		var o struct {
			InjectedScriptID int64 `json:"injectedScriptId"`
		}
		if unmarshal([]byte(s), &o) != nil || o.InjectedScriptID <= 0 {
			return 0, false
		}
		return runtime.ExecutionContextID(o.InjectedScriptID), true
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return 0, false
	}
	n, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return runtime.ExecutionContextID(n), true
}

// evalGone is evalErr, with a context that went away (the document navigated
// before or while the script ran) said as such.
func evalGone(err error, isolated bool) error {
	var pe *cdp.ProtocolError
	if errors.As(err, &pe) && strings.Contains(strings.ToLower(pe.Message), "context") {
		return action.EvalError("the page navigated before the script finished; it was not run again in the new page", isolated)
	}
	return evalErr(err, isolated)
}

// looksLikeStatements reports whether expr is a statement list with a
// return, rather than an expression.
func looksLikeStatements(expr string) bool {
	if reFunction.MatchString(expr) {
		return false
	}
	return reStatements.MatchString(expr)
}

var (
	// reFunction matches a function expression or an arrow function.
	reFunction = regexp.MustCompile(`^(async\s+)?(function\b|\(?[\w$\s,]*\)?\s*=>)`)
	// reStatements finds a return statement at the start or after a
	// statement boundary.
	reStatements = regexp.MustCompile(`(^|[;\n])\s*return\b`)
)

// evalErr turns a script exception into EVAL_ERROR with its first line.
func evalErr(err error, isolated bool) error {
	var ee *worlds.ExceptionError
	if errors.As(err, &ee) {
		first := ee.Error()
		if i := strings.IndexByte(first, '\n'); i >= 0 {
			first = first[:i]
		}
		return action.EvalError(first, isolated)
	}
	if action.CodeOf(err) == worlds.CodeEvalError {
		return action.EvalError(action.AsError(err).Message, isolated)
	}
	var pe *cdp.ProtocolError
	if errors.As(err, &pe) {
		m := strings.ToLower(pe.Message)
		if strings.Contains(m, "by value") || strings.Contains(m, "reference chain") || strings.Contains(m, "serializ") ||
			strings.Contains(m, "circular") {
			return action.EvalResultUnserializable("")
		}
		// Never pass raw protocol text on as the script's error.
		return action.EvalError("the script could not be run in the page", isolated)
	}
	return err
}
