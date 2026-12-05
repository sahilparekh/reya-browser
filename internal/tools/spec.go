// Package tools is the single registry of the agent-facing tools. Every adapter (MCP server, CLI,
// REST API, generated docs) reads tool names, descriptions, parameter schemas, annotations and
// result rendering from here, so the surfaces cannot drift apart.
//
// A tool is described by a [ToolSpec]. Its parameters are a plain Go struct; the registry derives a
// strict JSON schema from it (every property described, additionalProperties:false, enums from
// `enum:"a,b"` struct tags). Handlers receive a transport-agnostic [Call] and return a [Result],
// which [Render] turns into the compact text agents read or into the JSON envelope.
package tools

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
)

// Handler executes one tool call. It returns a Result for both success and agent-facing failure
// (Result.Error set); a non-nil error is treated as a failure too and converted by [Registry.Invoke].
type Handler func(ctx context.Context, c *Call) (*Result, error)

// Annotations are behavioral hints about a tool. They map onto MCP tool annotations.
type Annotations struct {
	// ReadOnly means no action of the tool changes the page, the session or stored state.
	ReadOnly bool
	// Destructive means the tool can delete or overwrite data the user cares about.
	Destructive bool
	// Idempotent means repeating a call with the same arguments has no additional effect.
	Idempotent bool
	// OpenWorld means the tool interacts with the open web (pages, sites, remote servers).
	OpenWorld bool
}

// CLI describes how the tool is exposed as a command line verb.
type CLI struct {
	// Positionals are parameter names accepted as positional arguments, in order.
	Positionals []string
	// Aliases are extra command names that resolve to this tool.
	Aliases []string
}

// Example is one invocation of a tool, used for generated docs, CLI help and parity tests.
type Example struct {
	// CLI is the command line form, without the binary name, e.g. `tabs switch t2`.
	CLI string
	// Args is the equivalent JSON argument object, e.g. `{"action":"switch","target_tab":"t2"}`.
	Args string
}

// ToolSpec defines one agent-facing tool.
type ToolSpec struct {
	// Name is the tool name as agents see it: lowercase letters only.
	Name string
	// Title is a short human-readable name.
	Title string
	// Description is what the model reads to decide whether to call the tool (≤ 200 chars).
	Description string
	// Params is a zero value of the tool's parameter struct; the JSON schema is derived from it.
	Params any
	// Annotations are behavioral hints for the tool as a whole.
	Annotations Annotations
	// ReadOnlyActions lists `action` values that only read state even though the tool as a whole
	// can mutate. They stay allowed while a human is in control of the session.
	ReadOnlyActions []string
	// DestructiveActions lists `action` values that can discard state (close a session, delete a
	// profile …). A tool with any of them is reported as destructive.
	DestructiveActions []string
	// Check enforces rules the schema cannot express, such as params required by one action. It
	// runs after schema validation, on the decoded argument object, and its error is reported as
	// INVALID_PARAMS (see [MissingParam]).
	Check func(args map[string]any) error
	// HumanActions lists `action` values that exist only for a human operator at the terminal
	// (for example adding a secret with its value). They are absent from the schema; a call that
	// uses one gets HUMAN_ONLY with a hint naming the CLI command.
	HumanActions []string
	// HumanOnly marks a tool that agents may never call.
	HumanOnly bool
	// Stream marks a tool that may block for long and report progress while it runs.
	Stream bool
	// Planned marks a tool whose engine is not built yet. Its definition stays in the catalog, but
	// a served registry (see [Registry.Bind]) leaves it out of tool lists and help; calling it by
	// name returns NOT_IMPLEMENTED with a hint.
	Planned bool
	// Served, set on a Planned tool, is the parameter struct of the part that is built: a served
	// registry that binds a handler to the tool lists and validates it with this smaller schema
	// (and no longer treats it as planned), while the catalog keeps Params.
	Served any
	// ServedDescription replaces Description while only the Served part is served.
	ServedDescription string
	// CLI holds the command line mapping.
	CLI CLI
	// Examples has at least one example per `action` value (or one example if the tool has none).
	Examples []Example
	// Handler runs the tool.
	Handler Handler

	schema   *jsonschema.Schema
	resolved *jsonschema.Resolved
	actions  []string

	served *servedSchema
	// full, on a served copy of a planned tool, is the catalog spec: a call valid for it but not
	// for the built part is answered NOT_IMPLEMENTED, not INVALID_PARAMS.
	full *ToolSpec
}

// servedSchema is the schema of a tool's Served params.
type servedSchema struct {
	schema   *jsonschema.Schema
	resolved *jsonschema.Resolved
	actions  []string
}

// Servable reports whether a served registry that binds the tool serves it: it is built, or it
// has a built part (Served).
func (s *ToolSpec) Servable() bool { return !s.Planned || s.served != nil }

// Schema returns the tool's input JSON schema. It is nil until the spec is registered.
// Callers must not modify it.
func (s *ToolSpec) Schema() *jsonschema.Schema { return s.schema }

// DestructiveFor reports whether a call with the given `action` value can discard state.
func (s *ToolSpec) DestructiveFor(action string) bool {
	return !s.ReadOnlyFor(action) && (s.Annotations.Destructive || slices.Contains(s.DestructiveActions, action))
}

// Actions returns the tool's `action` enum values, or nil if the tool has no action parameter.
func (s *ToolSpec) Actions() []string { return slices.Clone(s.actions) }

// ReadOnlyFor reports whether a call with the given `action` value only reads state.
// Pass "" for tools without an action parameter.
func (s *ToolSpec) ReadOnlyFor(action string) bool {
	return s.Annotations.ReadOnly || (action != "" && slices.Contains(s.ReadOnlyActions, action))
}

// Call is one transport-agnostic tool invocation.
type Call struct {
	// Tool is the tool name.
	Tool string
	// Args is the JSON argument object exactly as the client sent it.
	Args json.RawMessage
	// Session is the session the transport resolved for this caller (its last used or default),
	// used when Args names none.
	Session string
	// Owner identifies the caller for leases, e.g. "mcp:<client>:<pid>:<conn>" or "cli:<pid>".
	Owner string
	// Progress reports progress on a long call. It may be nil.
	Progress func(progress, total float64, message string)
	// Elicit asks the human a question through the client, when the transport supports it.
	// It may be nil; handlers must then fall back to the dashboard or CLI.
	Elicit func(ctx context.Context, req ElicitRequest) (ElicitResult, error)
}

// Report calls c.Progress if it is set.
func (c *Call) Report(progress, total float64, message string) {
	if c != nil && c.Progress != nil {
		c.Progress(progress, total, message)
	}
}

// ElicitRequest asks the human for confirmation or input through the agent's client.
type ElicitRequest struct {
	// Message is shown to the human.
	Message string
	// URL, when set, asks the client to open this page (URL-mode elicitation). Values entered on
	// that page go to the service directly and never pass through the client.
	URL string
}

// ElicitResult is the human's answer to an [ElicitRequest].
type ElicitResult struct {
	// Action is "accept", "decline" or "cancel".
	Action string
	// Content holds form values for form-mode requests.
	Content map[string]any
}
