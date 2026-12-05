package page

import (
	"context"
	"errors"
	"strings"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/runtime"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// ReadRawOptions are the parameters of ReadRaw.
type ReadRawOptions struct {
	Common
	// Locator, if set, is the element Script is called with; otherwise it
	// is called with null (the page).
	Locator
	// Script is a JavaScript function of one element that returns a string.
	Script string
	// Max caps the text returned (UTF-16 units); Chunk is how much one call
	// fetches. Zero means 4 Mi and 64 Ki.
	Max, Chunk int
}

// ReadRaw runs Script in our isolated world and returns the string it
// returned, up to Max UTF-16 units, and its whole length.
//
// The text is not masked. It is for callers that mask all of it once it is
// whole (with Mask), so that neither a fetch boundary nor the page's markup
// can split a secret into pieces a per-piece mask would not recognise; what
// they pass on must go through Mask. The string is held only by a handle
// of this call, released before it returns, so no script, the agent's
// included, can read it from the page's globals.
func (p *Page) ReadRaw(ctx context.Context, o ReadRawOptions) (string, int, *action.Result) {
	limit, chunk := o.Max, o.Chunk
	if limit <= 0 {
		limit = 4 << 20
	}
	if chunk <= 0 {
		chunk = 64 << 10
	}
	var text string
	total := 0
	if o.TimeoutMS == 0 {
		o.TimeoutMS = 15000
	}
	r := p.job(ctx, "read", o.Common, func(ctx context.Context, r *action.Result) error {
		script := strings.TrimSpace(o.Script)
		if script == "" {
			return action.InvalidArgs("read", "script", "is empty", "a function of one element")
		}
		ctx, cancel := context.WithTimeout(ctx, o.timeout(defaultEvalTimeout))
		defer cancel()
		hold := "function(el){const v=(" + script + ")(el);return [typeof v==='string'?v:String(v??'')]}"
		var (
			sess *cdp.Session
			obj  *runtime.RemoteObject
		)
		if strings.TrimSpace(o.Target) != "" {
			sp, err := o.spec()
			if err != nil {
				return err
			}
			h, err := p.resolve(ctx, sp)
			if err != nil {
				return err
			}
			p.noteHandle(ctx, r, h)
			res, err := cdproto.Call(ctx, h.sess, runtime.CallFunctionOn, runtime.CallFunctionOnParams{FunctionDeclaration: hold,
				ObjectID: h.obj, Arguments: []*runtime.CallArgument{{ObjectID: h.obj}}, ObjectGroup: p.group})
			if err != nil {
				return evalGone(err, true)
			}
			if res.ExceptionDetails != nil {
				return evalErr(&worlds.ExceptionError{Text: res.ExceptionDetails.Text}, true)
			}
			sess, obj = h.sess, res.Result
		} else {
			res, err := p.o.Worlds.Call(ctx, p.s, "", "function(){return ("+hold+")(null)}", nil, worlds.CallOptions{ObjectGroup: p.group})
			if err != nil {
				return evalGone(err, true)
			}
			sess, obj = p.s, res
		}
		if obj == nil || obj.ObjectID == "" {
			return action.EvalError("the page content could not be read", true)
		}
		defer func() {
			_, _ = cdproto.Call(context.WithoutCancel(ctx), sess, runtime.ReleaseObject, runtime.ReleaseObjectParams{ObjectID: obj.ObjectID})
		}()
		call := func(fn string, args []any, out any) error {
			ca := make([]*runtime.CallArgument, len(args))
			for i, a := range args {
				raw, err := jsonv2.Marshal(a)
				if err != nil {
					return err
				}
				ca[i] = &runtime.CallArgument{Value: raw}
			}
			t := true
			res, err := cdproto.Call(ctx, sess, runtime.CallFunctionOn, runtime.CallFunctionOnParams{FunctionDeclaration: fn,
				ObjectID: obj.ObjectID, Arguments: ca, ReturnByValue: &t, ObjectGroup: p.group})
			if err != nil {
				return evalGone(err, true)
			}
			if res.ExceptionDetails != nil || res.Result == nil {
				return action.EvalError("the page content could not be read", true)
			}
			return unmarshal(res.Result.Value, out)
		}
		if err := call("function(){return this[0].length}", nil, &total); err != nil {
			return err
		}
		var b strings.Builder
		end := min(total, limit)
		for i := 0; i < end; {
			var pair []any
			if err := call(`function(i,e){const s=this[0];const c=s.charCodeAt(e-1);if(e<s.length&&c>=0xD800&&c<=0xDBFF)e--;return [e,s.slice(i,e)]}`,
				[]any{i, min(i+chunk, end)}, &pair); err != nil {
				return err
			}
			if len(pair) != 2 {
				return errors.New("page: the content could not be read")
			}
			next, _ := pair[0].(float64)
			s, _ := pair[1].(string)
			if int(next) <= i {
				return errors.New("page: the content could not be read")
			}
			b.WriteString(s)
			i = int(next)
		}
		text = b.String()
		return nil
	})
	if r.Error != nil {
		return "", 0, r
	}
	return text, total, r
}
