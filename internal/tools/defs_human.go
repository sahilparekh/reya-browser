package tools

// HumanParams are the parameters of `human`.
type HumanParams struct {
	Action    string `json:"action" jsonschema:"wait: pause until the human hands back" enum:"wait,resume,status,cancel,login"`
	Reason    string `json:"reason,omitempty" jsonschema:"Tell the human what to do"`
	URL       string `json:"url,omitempty" jsonschema:"login: page to open"`
	Profile   string `json:"profile,omitempty" jsonschema:"login: profile to sign in"`
	Until     string `json:"until,omitempty" jsonschema:"Auto-resume when true: url:X, title:X, cookie:NAME or element:SEL"`
	TimeoutMS int    `json:"timeout_ms,omitempty" jsonschema:"Max wait in ms (default 900000)" min:"0" max:"3600000"`
	SessionParam
}

func humanTool() *ToolSpec {
	return &ToolSpec{
		Name:            "human",
		Planned:         true,
		Title:           "Hand off to a human",
		Description:     "Hand control to a human: pause for a CAPTCHA, 2FA or manual step and wait, open a login page for them, resume, cancel, or status.",
		Params:          HumanParams{},
		Annotations:     Annotations{OpenWorld: true},
		ReadOnlyActions: []string{"status"},
		Check:           actionNeeds(map[string][]string{"login": {"url"}}),
		Stream:          true,
		CLI:             CLI{Positionals: []string{"action"}},
		Examples: []Example{
			{CLI: "human wait --reason 'Solve the CAPTCHA'", Args: `{"action":"wait","reason":"Solve the CAPTCHA"}`},
			{CLI: "human resume", Args: `{"action":"resume"}`},
			{CLI: "human status", Args: `{"action":"status"}`},
			{CLI: "human cancel", Args: `{"action":"cancel"}`},
			{CLI: "human login --url https://app.test/login --profile acme", Args: `{"action":"login","url":"https://app.test/login","profile":"acme"}`},
		},
		Handler: NotImplemented,
	}
}
