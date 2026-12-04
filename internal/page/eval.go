package page

import (
	"context"
	"errors"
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
	// the target element (as this and as its first argument).
	Expression string
	// Locator, if set, is the element the function is called on.
	Locator
	// World is isolated (default: the DOM is shared, page globals are not
	// visible, and the page cannot see the script) or main (the page's own
	// world, observable by the page).
	World string
}

const (
	defaultEvalTimeout = 10 * time.Second
	// maxEvalValue bounds the JSON result returned inline.
	maxEvalValue = 64 << 10
)

// Eval runs script in the page, in our isolated world unless World is main.
func (p *Page) Eval(ctx context.Context, o EvalOptions) *action.Result {
	return p.job(ctx, "eval", o.Common, func(ctx context.Context, r *action.Result) error {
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
		var val jsonv2.Value
		var err error
		if world == "main" {
			ectx = cdp.WithGrant(ectx, cdp.GrantMainWorld, "eval tool, world=main")
			r.AddNotice("main_world_used", "the script ran in the page's own world, where the page can observe it", nil)
		}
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
			val, err = p.evalOn(ectx, h.sess, obj, expr)
		} else if world == "main" {
			var out jsonv2.Value
			err = p.o.Worlds.CallMainWorld(ectx, p.s, "", evalMain, []any{expr}, &out)
			val = out
		} else {
			var res *runtime.RemoteObject
			res, err = p.o.Worlds.Evaluate(ectx, p.s, "", expr, worlds.CallOptions{AwaitPromise: true, ReturnByValue: true})
			if err == nil && res != nil {
				val = res.Value
			}
		}
		if err != nil {
			if ectx.Err() != nil {
				// Timed out or cancelled: the script may still be running and
				// would freeze the tab for every later call. Stop it on a
				// context that is still alive.
				tctx, tcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				_, _ = cdproto.Call(tctx, sess, runtime.TerminateExecution, cdproto.Empty{})
				tcancel()
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return action.EvalTimeout(timeout.Milliseconds())
			}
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

// evalMain evaluates its argument in the page's own world.
const evalMain = `function(src){return (0,eval)(src)}`

// evalOn calls expr on an element: a function is called with the element,
// any other expression is evaluated with this = the element.
func (p *Page) evalOn(ctx context.Context, s *cdp.Session, obj runtime.RemoteObjectID, expr string) (jsonv2.Value, error) {
	decl := "function(){var f=(" + expr + "\n);return typeof f==='function'?f.call(this,this):f}"
	if looksLikeStatements(expr) {
		decl = "function(){" + expr + "\n}"
	}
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
	return strings.HasPrefix(expr, "return ") || strings.Contains(expr, ";return ") || strings.Contains(expr, "\nreturn ")
}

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
