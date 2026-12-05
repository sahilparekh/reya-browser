package tools

// This file lists the built-in tools in canonical order and the parameter groups they share.
// Each tool's definition lives in a defs_*.go file next to its neighbours.

// builtins returns the built-in tools in the order agents see them.
func builtins() []*ToolSpec {
	return []*ToolSpec{
		// Page: navigate, observe, act.
		openTool(), snapshotTool(), clickTool(), fillTool(), actTool(),
		batchTool(), waitTool(), screenshotTool(), readTool(), evalTool(),
		// Browser UI: tabs, dialogs, files.
		tabsTool(), dialogTool(), downloadsTool(),
		// Observability.
		networkTool(), consoleTool(), eventsTool(),
		// Sessions, profiles, secrets, humans, recording.
		sessionTool(), profileTool(), secretTool(), humanTool(), recordTool(),
	}
}

func init() {
	for _, s := range builtins() {
		defaultRegistry.MustRegister(s)
	}
}

// SessionParam selects the session a tool works on.
type SessionParam struct {
	Session string `json:"session,omitempty" jsonschema:"Session name"`
}

// PageParams selects the session and tab a page tool works on.
type PageParams struct {
	SessionParam
	Tab string `json:"tab,omitempty" jsonschema:"Tab id"`
}

// ObserveParams chooses the observation returned after an action.
type ObserveParams struct {
	Observe string `json:"observe,omitempty" jsonschema:"What to return" enum:"diff,snapshot,none"`
}

// InputParams choose how one call's input reaches the page.
type InputParams struct {
	Humanize string `json:"humanize,omitempty" jsonschema:"Input style" enum:"off,fast,careful"`
}

// PaceParam lets one call wait longer between requests to a site than the session does.
type PaceParam struct {
	Pace string `json:"pace,omitempty" jsonschema:"Slower pacing for this call" enum:"standard,strict"`
}

// BudgetParams caps the size of returned text.
type BudgetParams struct {
	MaxTokens int `json:"max_tokens,omitempty" jsonschema:"Max output tokens (default 3000)" min:"1" max:"20000"`
}
