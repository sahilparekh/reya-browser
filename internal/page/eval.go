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
	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/cdp"
	"github.com/reya-ai/reya-browser/internal/worlds"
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
		// key names, in the value a wrapped call returns, the origin of
		// the document it ran in; ran is that origin ("" until known).
		key := "o" + worlds.RandomName()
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
		sess := p.s
		if world == "main" {
			ectx = cdp.WithGrant(ectx, cdp.GrantMainWorld, "eval tool, world=main")
			r.AddNotice("main_world_used", "the script ran in the page's own world, where the page can observe it", nil)
		}
		var run func(context.Context) (jsonv2.Value, error)
		if strings.TrimSpace(o.Target) != "" {
			sp, serr := o.spec()
			if serr != nil {
				return serr
			}
			h, herr := p.resolve(ctx, sp)
			if herr != nil {
				return herr
			}
			p.noteHandle(r, h)
			sess = h.sess
			obj := h.obj
			if world == "main" {
				res, rerr := cdproto.Call(ectx, h.sess, dom.ResolveNode, dom.ResolveNodeParams{
					BackendNodeID: cdproto.BackendNodeID(h.key.Backend), ObjectGroup: p.group})
				if rerr != nil {
					return rerr
				}
				obj = res.Object.ObjectID
			}
			run = func(c context.Context) (jsonv2.Value, error) {
				v, err := p.evalOn(c, h.sess, obj, expr, key)
				v, ran = unwrapOrigin(v, key)
				return v, err
			}
		} else if world == "main" {
			run = func(c context.Context) (jsonv2.Value, error) {
				var out jsonv2.Value
				err := p.o.Worlds.CallMainWorld(c, p.s, "", evalMain, []any{expr, key}, &out)
				out, ran = unwrapOrigin(out, key)
				return out, err
			}
		} else {
			run = func(c context.Context) (jsonv2.Value, error) {
				res, err := p.o.Worlds.Evaluate(c, p.s, "", expr, worlds.CallOptions{AwaitPromise: true, ReturnByValue: true})
				// The expression is evaluated as it is: the document it
				// ran in is read right after, from our own world.
				var o string
				if rerr := p.o.Worlds.CallValue(c, p.s, "", `function(){return location.origin}`, nil, &o); rerr == nil {
					ran = o
				}
				if err != nil || res == nil {
					return nil, err
				}
				return res.Value, nil
			}
		}
		val, err, stopped := p.runScript(ectx, sess, run)
		if stopped {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return action.EvalTimeout(timeout.Milliseconds())
		}
		if err != nil {
			return evalErr(err, world == "isolated")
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

// evalMain evaluates its argument in the page's own world. The value comes
// back under the key k+"v", beside the origin of the document under k (read
// before the script runs; a promise is awaited with the page's Promise as
// it was then, so the script cannot change how its value is wrapped).
const evalMain = `function(src,k){var o=location.origin,P=Promise,th=P.prototype.then,w=function(x){var r={};r[k]=o;r[k+'v']=x;return r};
var v=(0,eval)(src);if(v instanceof P)return new P(function(res,rej){th.call(v,function(x){res(w(x))},rej)});return w(v)}`

// unwrapOrigin splits a wrapped value (see evalMain) into the script's
// value and the origin it ran in. A value that is not wrapped (the script
// got around the wrapping) is returned as it is, with no origin.
func unwrapOrigin(v jsonv2.Value, key string) (jsonv2.Value, string) {
	if len(v) == 0 || v[0] != '{' {
		return v, ""
	}
	var m map[string]jsonv2.Value
	if err := unmarshal(v, &m); err != nil {
		return v, ""
	}
	raw, ok := m[key]
	if !ok {
		return v, ""
	}
	var origin string
	if err := unmarshal(raw, &origin); err != nil {
		return v, ""
	}
	return m[key+"v"], origin
}

// evalOn calls expr on an element: a function is called with the element,
// any other expression or statement list is evaluated with the element as
// this and as el.
func (p *Page) evalOn(ctx context.Context, s *cdp.Session, obj runtime.RemoteObjectID, expr, key string) (jsonv2.Value, error) {
	body := "var el=this;var f=(" + expr + "\n);return typeof f==='function'?f.call(el,el):f"
	if looksLikeStatements(expr) {
		// In a function of its own, so the statements may declare el too.
		body = "var el=this;return (function(){" + expr + "\n}).call(el)"
	}
	// As evalMain: the value is wrapped with the origin of the document.
	decl := "function(){var o=location.origin,P=Promise,th=P.prototype.then,k=" + strconv.Quote(key) +
		",w=function(x){var r={};r[k]=o;r[k+'v']=x;return r};var v=(function(){" + body + "\n}).call(this);" +
		"if(v instanceof P)return new P(function(res,rej){th.call(v,function(x){res(w(x))},rej)});return w(v)}"
	t := true
	res, err := cdproto.Call(ctx, s, runtime.CallFunctionOn, runtime.CallFunctionOnParams{FunctionDeclaration: decl, ObjectID: obj,
		AwaitPromise: &t, ReturnByValue: &t, ObjectGroup: p.group})
	if err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if e := res.ExceptionDetails.Exception; e != nil && e.Description != "" {
			msg = e.Description
		}
		return nil, &worlds.ExceptionError{Text: msg}
	}
	if res.Result == nil {
		return nil, nil
	}
	return res.Result.Value, nil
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
