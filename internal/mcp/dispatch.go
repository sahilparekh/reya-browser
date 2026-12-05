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
// arguments become {}, and the caller rides on the context. progress may be nil.
func (d *Dispatcher) Dispatch(ctx context.Context, caller session.Caller, tool string, args json.RawMessage,
	progress func(progress, total float64, message string)) *tools.Result {
	if !d.Enabled(tool) {
		if _, ok := d.reg.Lookup(tool); ok {
			return tools.ErrorResult(action.New(tools.CodeToolDisabled, tool+" is turned off in this server",
				"ask the user to enable it in the mcp.tools setting"))
		}
	}
	if t := bytes.TrimSpace(args); len(t) == 0 || string(t) == "null" {
		args = json.RawMessage("{}")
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
