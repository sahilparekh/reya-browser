package mcp

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Dispatcher runs tool calls by name with a tool filter. The MCP server and the HTTP API share it
// so a call is refused, normalised and run the same way whichever transport carries it.
type Dispatcher struct {
	reg        *tools.Registry
	enabled    map[string]bool
	withCaller func(ctx context.Context, c session.Caller) context.Context
	guard      Guard
	// wider is the dispatcher this one was narrowed from, nil when it was not narrowed: it tells
	// a tool the server turned off from one the caller's API key leaves out.
	wider *Dispatcher
}

// disabled is the TOOL_DISABLED answer for a known tool this dispatcher does not serve. batch
// says the tool was named as a step of a batch.
func (d *Dispatcher) disabled(tool string, batch bool) *tools.Result {
	byKey := false
	for w := d.wider; w != nil && !byKey; w = w.wider {
		byKey = w.Enabled(tool)
	}
	if byKey {
		msg, hint := tool+" is not in this API key's tool list", "use a key that allows it, or ask the user to add it to the key"
		if batch {
			msg, hint = tool+" is not in this API key's tool list, in a batch too", "leave that step out, or use a key that allows the tool"
		}
		return tools.ErrorResult(action.New(tools.CodeToolDisabled, msg, hint))
	}
	if batch {
		return tools.ErrorResult(action.New(tools.CodeToolDisabled, tool+" is turned off in this server, in a batch too",
			"leave that step out, or ask the user to enable the tool"))
	}
	return tools.ErrorResult(action.New(tools.CodeToolDisabled, tool+" is turned off in this server",
		"ask the user to enable it in the mcp.tools setting"))
}

// Disabled is the TOOL_DISABLED answer for a tool this dispatcher does not serve (see Enabled),
// for the routes that serve a tool's data without calling it.
func (d *Dispatcher) Disabled(tool string) *tools.Result { return d.disabled(tool, false) }

// Guard checks a call before it runs; a non-nil result refuses it. It sees every call the
// dispatcher runs, the calls a tool makes through it (a replay script's steps) and each step
// of a batch as a call of its own tool.
type Guard func(tool string, args json.RawMessage) *tools.Result

// Narrow returns a copy of d that serves only the tools of allow that d serves (an API key's
// tool list within the service's filter). An empty allow leaves the filter as it is.
func (d *Dispatcher) Narrow(allow []string) *Dispatcher {
	if len(allow) == 0 {
		return d
	}
	n := *d
	n.wider = d
	n.enabled = map[string]bool{}
	for _, t := range allow {
		if _, ok := d.reg.Lookup(t); ok && d.Enabled(t) {
			n.enabled[t] = true
		}
	}
	return &n
}

// WithGuard returns a copy of d that runs g before every call.
func (d *Dispatcher) WithGuard(g Guard) *Dispatcher {
	n := *d
	n.guard = g
	return &n
}

// NewDispatcher checks the tool filter (see CheckTools; prefix is the MCP tool-name prefix, empty
// for other transports) and returns a dispatcher over reg. withCaller attaches the caller to each
// call's context; nil leaves the context as it is.
func NewDispatcher(reg *tools.Registry, list, prefix string, withCaller func(context.Context, session.Caller) context.Context) (*Dispatcher, error) {
	enabled, err := CheckTools(reg, list, prefix)
	if err != nil {
		return nil, err
	}
	return &Dispatcher{reg: reg, enabled: enabled, withCaller: withCaller}, nil
}

// Enabled reports whether the filter lets tool through.
func (d *Dispatcher) Enabled(tool string) bool { return d.enabled == nil || d.enabled[tool] }

// Tools lists the definitions of the tools the filter lets through, unprefixed.
func (d *Dispatcher) Tools() []tools.MCPTool {
	all := d.reg.MCPTools()
	out := make([]tools.MCPTool, 0, len(all))
	for _, t := range all {
		if d.Enabled(t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// Dispatch runs one call: a known tool the filter turns off is refused with TOOL_DISABLED (an
// unknown name falls through to the registry, which answers UNKNOWN_TOOL), missing or null
// arguments become {}, arguments that name a member twice are refused before any check reads
// them (see tools.CheckMembers), and the caller rides on the context. progress may be nil.
func (d *Dispatcher) Dispatch(ctx context.Context, caller session.Caller, tool string, args json.RawMessage,
	progress func(progress, total float64, message string)) *tools.Result {
	args, res := d.check(tool, args)
	if res != nil {
		return res
	}
	call := &tools.Call{Tool: tool, Args: args, Owner: caller.Owner, Progress: progress}
	if d.withCaller != nil {
		ctx = d.withCaller(ctx, caller)
	}
	// A tool that runs other tools (a replay script) runs each through this dispatcher, as the
	// same caller: the filter and every rule apply as if the caller had sent the calls itself.
	ctx = tools.WithDispatch(ctx, func(ctx context.Context, tool string, args json.RawMessage) *tools.Result {
		return d.Dispatch(ctx, caller, tool, args, nil)
	})
	return d.reg.Invoke(ctx, call)
}

// check is what Dispatch does before a call runs: a known tool the filter turns off is refused,
// missing or null arguments become {}, duplicate members are refused, and the batch steps and the
// guard are checked. It returns the arguments to run with, or the refusal.
func (d *Dispatcher) check(tool string, args json.RawMessage) (json.RawMessage, *tools.Result) {
	if !d.Enabled(tool) {
		if _, ok := d.reg.Lookup(tool); ok {
			return nil, d.disabled(tool, false)
		}
	}
	if t := bytes.TrimSpace(args); len(t) == 0 || string(t) == "null" {
		args = json.RawMessage("{}")
	}
	if err := tools.CheckMembers(args); err != nil {
		return nil, tools.ErrorResult(err)
	}
	if res := d.checkBatch(tool, args); res != nil {
		return nil, res
	}
	if d.guard != nil {
		if res := d.guard(tool, args); res != nil {
			return nil, res
		}
	}
	return args, nil
}

// Forwarder runs a call somewhere else (the background service) and returns its result with the
// text rendering the far side made of it; an empty text means the result is rendered here.
type Forwarder func(ctx context.Context, caller session.Caller, call *tools.Call) (*tools.Result, string)

// Forward is Dispatch for a call another process runs: the same refusals come from here, a name
// that is not a tool, or a tool only a person may run, is answered here as the registry answers
// it, and every other call goes to fwd with the checked arguments. The caller is not attached to
// the context: the far side knows the caller by its own means.
func (d *Dispatcher) Forward(ctx context.Context, caller session.Caller, tool string, args json.RawMessage,
	progress func(progress, total float64, message string), fwd Forwarder) (*tools.Result, string) {
	args, res := d.check(tool, args)
	if res != nil {
		return res, ""
	}
	call := &tools.Call{Tool: tool, Args: args, Owner: caller.Owner, Progress: progress}
	if spec, ok := d.reg.Lookup(tool); !ok || spec.HumanOnly {
		return d.reg.Invoke(ctx, call), ""
	}
	return fwd(ctx, caller, call)
}

// checkBatch applies the tool filter and the guard to each step of a batch: a batch runs its
// steps' tools itself, so a filter that turns a tool off must refuse it inside a batch too.
// Arguments that do not decode cannot be checked, so they are refused here: with the batch tool's
// own words when it refuses them too, and in any case.
func (d *Dispatcher) checkBatch(tool string, args json.RawMessage) *tools.Result {
	if tool != "batch" || (d.enabled == nil && d.guard == nil) {
		return nil
	}
	var p struct {
		Steps []struct {
			Tool string          `json:"tool"`
			Args json.RawMessage `json:"args"`
		} `json:"steps"`
	}
	if json.Unmarshal(args, &p) != nil {
		if spec, ok := d.reg.Lookup(tool); ok {
			if err := spec.Validate(args); err != nil {
				return tools.ErrorResult(err)
			}
		}
		return tools.ErrorResult(action.New(tools.CodeInvalidParams, "the batch's steps could not be read",
			`send {"steps":[{"tool":"…","args":{…}}]}`))
	}
	for _, st := range p.Steps {
		if !d.Enabled(st.Tool) {
			return d.disabled(st.Tool, true)
		}
		if d.guard != nil {
			a := st.Args
			if t := bytes.TrimSpace(a); len(t) == 0 || string(t) == "null" {
				a = json.RawMessage("{}")
			}
			if res := d.guard(st.Tool, a); res != nil {
				return res
			}
		}
	}
	return nil
}
