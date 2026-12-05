package tools

// OpenParams are the parameters of `open`.
type OpenParams struct {
	URL       string `json:"url,omitempty" jsonschema:"URL to load"`
	Go        string `json:"go,omitempty" jsonschema:"History step instead of a URL" enum:"back,forward,reload"`
	Profile   string `json:"profile,omitempty" jsonschema:"Saved login profile to use"`
	NewTab    bool   `json:"new_tab,omitempty" jsonschema:"Open in a new tab"`
	WaitUntil string `json:"wait_until,omitempty" jsonschema:"Load state to wait for (default load)" enum:"load,domcontentloaded,networkidle,none"`
	Headless  *bool  `json:"headless,omitempty" jsonschema:"No window; only when this call starts the session"`
	PaceParam
	SessionParam
	ObserveParams
	BudgetParams
}

func openTool() *ToolSpec {
	return &ToolSpec{
		Name:        "open",
		Title:       "Open URL",
		Description: "Open a URL (or go back, forward, reload) and return the page snapshot. Starts the browser and session automatically.",
		Params:      OpenParams{},
		Annotations: Annotations{OpenWorld: true},
		Check:       checkOpen,
		Stream:      true,
		CLI:         CLI{Positionals: []string{"url"}, Aliases: []string{"navigate"}},
		Examples: []Example{
			{CLI: "open https://example.com", Args: `{"url":"https://example.com"}`},
			{CLI: "open https://app.test/login --profile acme", Args: `{"url":"https://app.test/login","profile":"acme"}`},
			{CLI: "open --go back", Args: `{"go":"back"}`},
		},
		Handler: NotImplemented,
	}
}

// SnapshotParams are the parameters of `snapshot`.
type SnapshotParams struct {
	Mode  string `json:"mode,omitempty" jsonschema:"interactive (default) or full (all text)" enum:"interactive,full"`
	Scope string `json:"scope,omitempty" jsonschema:"Only this element's subtree"`
	Query string `json:"query,omitempty" jsonschema:"Only nodes matching this text"`
	PageParams
	BudgetParams
}

func snapshotTool() *ToolSpec {
	return &ToolSpec{
		Name:        "snapshot",
		Title:       "Page snapshot",
		Description: "Read the page as an accessibility tree with @e refs for interactive elements. Cheap text, no pixels.",
		Params:      SnapshotParams{},
		Annotations: Annotations{ReadOnly: true, OpenWorld: true},
		Examples: []Example{
			{CLI: "snapshot", Args: `{}`},
			{CLI: "snapshot --query Invoice --mode full", Args: `{"query":"Invoice","mode":"full"}`},
		},
		Handler: NotImplemented,
	}
}

// ClickParams are the parameters of `click`.
type ClickParams struct {
	Target    string   `json:"target" jsonschema:"Element: @ref, CSS selector or text=Label"`
	Button    string   `json:"button,omitempty" jsonschema:"Mouse button (default left)" enum:"left,right,middle"`
	Count     int      `json:"count,omitempty" jsonschema:"2 for a double click" min:"1" max:"3"`
	Modifiers []string `json:"modifiers,omitempty" jsonschema:"Keys held down" enum:"Alt,Control,Meta,Shift"`
	NewTab    bool     `json:"new_tab,omitempty" jsonschema:"Open the link in a new tab"`
	PageParams
	ObserveParams
	InputParams
}

func clickTool() *ToolSpec {
	return &ToolSpec{
		Name:        "click",
		Title:       "Click",
		Description: "Click an element by @ref (or CSS/text selector) and return what changed.",
		Params:      ClickParams{},
		Annotations: Annotations{OpenWorld: true},
		CLI:         CLI{Positionals: []string{"target"}},
		Examples: []Example{
			{CLI: "click @e5", Args: `{"target":"@e5"}`},
			{CLI: "click 'text=Sign in' --button right", Args: `{"target":"text=Sign in","button":"right"}`},
		},
		Handler: NotImplemented,
	}
}

// FillParams are the parameters of `fill`.
type FillParams struct {
	Target string    `json:"target,omitempty" jsonschema:"One field to set (@ref or selector)"`
	Value  FillValue `json:"value,omitzero" jsonschema:"For target: text, true/false (checkbox), or list (options, file paths). A <secret> goes in whole; only a 4-8 character one-time code goes into single-character boxes, where the page may show it a character at a time (codes are short-lived)"`
	Fields FieldList `json:"fields,omitempty" jsonschema:"Many at once, filled in order: {@ref: value}"`
	Append bool      `json:"append,omitempty" jsonschema:"Add to existing text, don't replace"`
	Submit string    `json:"submit,omitempty" jsonschema:"Then click this @ref, or enter"`
	PageParams
	ObserveParams
	InputParams
}

func fillTool() *ToolSpec {
	return &ToolSpec{
		Name:        "fill",
		Title:       "Fill form fields",
		Description: "Set one or many form fields in one call (text, select, checkbox, radio, date, file) and optionally submit. Type secrets as <secret>NAME</secret>.",
		Params:      FillParams{},
		Annotations: Annotations{OpenWorld: true},
		Check:       checkFill,
		CLI:         CLI{Positionals: []string{"target", "value"}},
		Examples: []Example{
			{CLI: "fill @e3 'Acme Ltd'", Args: `{"target":"@e3","value":"Acme Ltd"}`},
			{
				CLI:  `fill --fields '{"@e3":"ops@acme.test","@e4":"<secret>ACME_PASS</secret>","@e6":true}' --submit @e5`,
				Args: `{"fields":{"@e3":"ops@acme.test","@e4":"<secret>ACME_PASS</secret>","@e6":true},"submit":"@e5"}`,
			},
		},
		Handler: NotImplemented,
	}
}

// ActParams are the parameters of `act`.
type ActParams struct {
	Action    string  `json:"action" jsonschema:"Input to perform" enum:"press,type,hover,scroll,drag,focus,mouse"`
	Target    string  `json:"target,omitempty" jsonschema:"Element (default: focused)"`
	Keys      string  `json:"keys,omitempty" jsonschema:"press: e.g. Enter, Control+A"`
	Text      string  `json:"text,omitempty" jsonschema:"type: text; <secret>NAME</secret> allowed"`
	To        string  `json:"to,omitempty" jsonschema:"drag: drop target"`
	Direction string  `json:"direction,omitempty" jsonschema:"scroll direction (default down)" enum:"up,down,left,right"`
	Amount    int     `json:"amount,omitempty" jsonschema:"scroll: pixels (default one screen)" min:"1"`
	X         float64 `json:"x,omitempty" jsonschema:"mouse: viewport x" min:"0"`
	Y         float64 `json:"y,omitempty" jsonschema:"mouse: viewport y" min:"0"`
	Mouse     string  `json:"mouse,omitempty" jsonschema:"mouse: event (default move)" enum:"move,down,up,click"`
	PageParams
	ObserveParams
	InputParams
}

func actTool() *ToolSpec {
	return &ToolSpec{
		Name:        "act",
		Title:       "Other input",
		Description: "Other input: press keys, type raw keystrokes, hover, scroll, drag-and-drop, focus, or move/click the mouse at x,y.",
		Params:      ActParams{},
		Annotations: Annotations{OpenWorld: true},
		Check: actionNeeds(map[string][]string{
			"press": {"keys"}, "type": {"text"}, "hover": {"target"}, "focus": {"target"},
			"drag": {"target", "to"}, "mouse": {"x", "y"},
		}),
		CLI: CLI{Positionals: []string{"action", "target"}},
		Examples: []Example{
			{CLI: "act press --keys Enter", Args: `{"action":"press","keys":"Enter"}`},
			{CLI: "act type @e4 --text hello", Args: `{"action":"type","target":"@e4","text":"hello"}`},
			{CLI: "act hover @e9", Args: `{"action":"hover","target":"@e9"}`},
			{CLI: "act scroll --direction down", Args: `{"action":"scroll","direction":"down"}`},
			{CLI: "act drag @e3 --to @e8", Args: `{"action":"drag","target":"@e3","to":"@e8"}`},
			{CLI: "act focus @e4", Args: `{"action":"focus","target":"@e4"}`},
			{CLI: "act mouse --x 200 --y 140 --mouse click", Args: `{"action":"mouse","x":200,"y":140,"mouse":"click"}`},
		},
		Handler: NotImplemented,
	}
}

// BatchStep is one step of `batch`.
type BatchStep struct {
	Tool string         `json:"tool" jsonschema:"Tool to run" enum:"open,snapshot,click,fill,act,wait,tabs,dialog"`
	Args map[string]any `json:"args,omitempty" jsonschema:"That tool's arguments"`
}

// BatchParams are the parameters of `batch`.
type BatchParams struct {
	Steps           []BatchStep `json:"steps" jsonschema:"Steps to run" min:"1" max:"50"`
	ContinueOnError bool        `json:"continue_on_error,omitempty" jsonschema:"Keep going after a failed step (a refused secret still stops)"`
	SessionParam
	InputParams
}

func batchTool() *ToolSpec {
	return &ToolSpec{
		Name:        "batch",
		Title:       "Run steps",
		Description: "Run open/snapshot/click/fill/act/wait/tabs/dialog steps in order in one call, observing once at the end; stops at the first error.",
		Params:      BatchParams{},
		Annotations: Annotations{OpenWorld: true},
		Check:       checkBatch,
		Stream:      true,
		Examples: []Example{{
			CLI:  `batch --steps '[{"tool":"click","args":{"target":"@e5"}},{"tool":"fill","args":{"fields":{"@e7":"Acme"}}}]'`,
			Args: `{"steps":[{"tool":"click","args":{"target":"@e5"}},{"tool":"fill","args":{"fields":{"@e7":"Acme"}}}]}`,
		}},
		Handler: NotImplemented,
	}
}

// WaitParams are the parameters of `wait`.
type WaitParams struct {
	For       string `json:"for" jsonschema:"Condition to wait for" enum:"url,title,text,element,gone,request,network_idle,download,popup,time"`
	Value     string `json:"value,omitempty" jsonschema:"Pattern, @ref, download id, or ms"`
	Match     string `json:"match,omitempty" jsonschema:"Comparison (default contains)" enum:"contains,equals,not_contains,not_equals,glob,regex"`
	TimeoutMS int    `json:"timeout_ms,omitempty" jsonschema:"Max wait in ms (default 30000)" min:"0" max:"3600000"`
	PageParams
}

func waitTool() *ToolSpec {
	return &ToolSpec{
		Name:        "wait",
		Title:       "Wait for condition",
		Description: "Wait for a URL/title/text/element condition, a request, network idle, a download, a popup, or a fixed time.",
		Params:      WaitParams{},
		Annotations: Annotations{ReadOnly: true, OpenWorld: true},
		Check:       checkWait,
		Stream:      true,
		CLI:         CLI{Positionals: []string{"for", "value"}},
		Examples: []Example{
			{CLI: "wait url /dashboard", Args: `{"for":"url","value":"/dashboard"}`},
			{CLI: "wait download dl1", Args: `{"for":"download","value":"dl1"}`},
		},
		Handler: NotImplemented,
	}
}

// ScreenshotParams are the parameters of `screenshot`.
type ScreenshotParams struct {
	Target   string `json:"target,omitempty" jsonschema:"Capture only this element"`
	FullPage bool   `json:"full_page,omitempty" jsonschema:"Whole page, not just the viewport"`
	Marks    bool   `json:"marks,omitempty" jsonschema:"Draw @ref labels on elements"`
	Format   string `json:"format,omitempty" jsonschema:"Default jpeg (png for an element)" enum:"png,jpeg,webp"`
	Quality  int    `json:"quality,omitempty" jsonschema:"jpeg/webp quality" min:"1" max:"100"`
	Save     bool   `json:"save,omitempty" jsonschema:"Also save to a file"`
	PageParams
}

func screenshotTool() *ToolSpec {
	return &ToolSpec{
		Name:        "screenshot",
		Title:       "Screenshot",
		Description: "Image of the viewport, full page or an element. Secret text is masked, but not text in canvas, images or video. Prefer snapshot.",
		Params:      ScreenshotParams{},
		Annotations: Annotations{ReadOnly: true, OpenWorld: true},
		CLI:         CLI{Positionals: []string{"target"}},
		Examples: []Example{
			{CLI: "screenshot", Args: `{}`},
			{CLI: "screenshot --full-page --marks", Args: `{"full_page":true,"marks":true}`},
			{CLI: "screenshot @e4 --format png --save", Args: `{"target":"@e4","format":"png","save":true}`},
		},
		Handler: NotImplemented,
	}
}

// ReadParams are the parameters of `read`.
type ReadParams struct {
	Format string `json:"format,omitempty" jsonschema:"Output format (default markdown)" enum:"markdown,text,links,html"`
	Target string `json:"target,omitempty" jsonschema:"Read only this element"`
	Save   bool   `json:"save,omitempty" jsonschema:"Save all to a file, return the path"`
	PageParams
	BudgetParams
}

func readTool() *ToolSpec {
	return &ToolSpec{
		Name:        "read",
		Title:       "Read page content",
		Description: "Get the page or an element as markdown, text, links or HTML to read content. Not for finding things to click.",
		Params:      ReadParams{},
		Annotations: Annotations{ReadOnly: true, OpenWorld: true},
		CLI:         CLI{Positionals: []string{"format"}, Aliases: []string{"extract"}},
		Examples: []Example{
			{CLI: "read", Args: `{}`},
			{CLI: "read links --target @e12", Args: `{"format":"links","target":"@e12"}`},
		},
		Handler: NotImplemented,
	}
}

// EvalParams are the parameters of `eval`.
type EvalParams struct {
	Expression string `json:"expression" jsonschema:"JavaScript expression; may await; el is the target element"`
	Target     string `json:"target,omitempty" jsonschema:"Element bound to el"`
	World      string `json:"world,omitempty" jsonschema:"Default isolated; main sees page globals, detectable" enum:"isolated,main"`
	TimeoutMS  int    `json:"timeout_ms,omitempty" jsonschema:"Abort after this many ms (default 5000)" min:"1" max:"60000"`
	PageParams
}

func evalTool() *ToolSpec {
	return &ToolSpec{
		Name:        "eval",
		Title:       "Run JavaScript",
		Description: "Run JavaScript in the page and return its JSON result. Escape hatch; prefer snapshot, read and click. It taints the page's sites: no secret is typed there for the rest of the session.",
		Params:      EvalParams{},
		Annotations: Annotations{OpenWorld: true},
		CLI:         CLI{Positionals: []string{"expression"}, Aliases: []string{"evaluate"}},
		Examples: []Example{
			{CLI: "eval 'document.title'", Args: `{"expression":"document.title"}`},
			{CLI: "eval el.value --target @e4", Args: `{"expression":"el.value","target":"@e4"}`},
		},
		Handler: NotImplemented,
	}
}
