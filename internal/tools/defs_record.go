package tools

// RecordParams are the parameters of `record`.
type RecordParams struct {
	Action  string            `json:"action" jsonschema:"start..export: recording; save..delete: replay scripts" enum:"start,stop,status,log,export,save,run,patch,show,list,delete"`
	Kinds   []string          `json:"kinds,omitempty" jsonschema:"start: what to record (default dom)" enum:"actions,thumbs,dom,video,perf"`
	Name    string            `json:"name,omitempty" jsonschema:"Script name such as site/task"`
	Params  map[string]string `json:"params,omitempty" jsonschema:"save: values to parametrize; run: values"`
	Range   string            `json:"range,omitempty" jsonschema:"save: action ids a_3..a_9; run: steps s2..s5"`
	Step    string            `json:"step,omitempty" jsonschema:"patch: step id"`
	Op      string            `json:"op,omitempty" jsonschema:"patch: change to make" enum:"retarget,insert_after,replace,delete,set_param"`
	StepDef map[string]any    `json:"step_def,omitempty" jsonschema:"patch: new step, or {target} for retarget"`
	SessionParam
}

// RecordServedParams are the parameters of the part of `record` that is built: the session's
// action log, its trace export, and replay scripts saved from the log (save) and run without a
// model (run).
type RecordServedParams struct {
	Action string            `json:"action,omitempty" jsonschema:"Default log" enum:"log,export,save,run"`
	Last   int               `json:"last,omitempty" jsonschema:"Last N"`
	Name   string            `json:"name,omitempty" jsonschema:"Script name"`
	Params map[string]string `json:"params,omitempty" jsonschema:"Values"`
	SessionParam
}

func recordTool() *ToolSpec {
	return &ToolSpec{
		Name:               "record",
		Planned:            true,
		Served:             RecordServedParams{},
		ServedDescription:  "Action log, trace zip, replay scripts.",
		Title:              "Record and replay",
		Description:        "Record the session (DOM, video, actions), export a trace, or save the run as a replay script and run it without a model.",
		Params:             RecordParams{},
		Annotations:        Annotations{Destructive: true, OpenWorld: true},
		ReadOnlyActions:    []string{"status", "log", "show", "list"},
		DestructiveActions: []string{"delete"},
		Check: actionNeeds(map[string][]string{
			"save": {"name"}, "run": {"name"}, "show": {"name"}, "delete": {"name"}, "patch": {"name", "step", "op"},
		}),
		Stream: true,
		CLI:    CLI{Positionals: []string{"action", "name"}},
		Examples: []Example{
			{CLI: "record log", Args: `{"action":"log"}`},
			{CLI: "record export", Args: `{"action":"export"}`},
			{CLI: "record status", Args: `{"action":"status"}`},
			{CLI: "record start --kinds dom,video", Args: `{"action":"start","kinds":["dom","video"]}`},
			{CLI: "record stop", Args: `{"action":"stop"}`},
			{CLI: "record save acme/invoices --params '{\"month\":\"2026-11\"}'", Args: `{"action":"save","name":"acme/invoices","params":{"month":"2026-11"}}`},
			{CLI: "record run acme/invoices --params '{\"month\":\"2026-12\"}'", Args: `{"action":"run","name":"acme/invoices","params":{"month":"2026-12"}}`},
			{CLI: `record patch acme/invoices --step s4 --op retarget --step-def '{"target":"@e12"}'`, Args: `{"action":"patch","name":"acme/invoices","step":"s4","op":"retarget","step_def":{"target":"@e12"}}`},
			{CLI: "record show acme/invoices", Args: `{"action":"show","name":"acme/invoices"}`},
			{CLI: "record list", Args: `{"action":"list"}`},
			{CLI: "record delete acme/invoices", Args: `{"action":"delete","name":"acme/invoices"}`},
		},
		Handler: NotImplemented,
	}
}
