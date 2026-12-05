package tools

// HumanParams are the parameters of `human`.
type HumanParams struct {
	Action    string `json:"action" jsonschema:"wait: pause, then block until handed back" enum:"pause,wait,resume,status,cancel,login"`
	Reason    string `json:"reason,omitempty" jsonschema:"Tell the human what to do"`
	URL       string `json:"url,omitempty" jsonschema:"login: page to open"`
	Until     string `json:"until,omitempty" jsonschema:"login: url_contains:X, url_matches:RE, title_contains:X or cookie:NAME (default: page left)"`
	TimeoutMS int    `json:"timeout_ms,omitempty" jsonschema:"Max wait in ms (default 300000)" min:"0" max:"3600000"`
	SessionParam
}

func humanTool() *ToolSpec {
	return &ToolSpec{
		Name:            "human",
		Title:           "Hand off to a human",
		Description:     "Hand the browser to a person for a CAPTCHA, 2FA or manual step: pause, wait until handed back, resume or cancel your pause, status, or open a login page until signed in.",
		Params:          HumanParams{},
		Annotations:     Annotations{OpenWorld: true},
		ReadOnlyActions: []string{"status"},
		Check:           actionNeeds(map[string][]string{"login": {"url"}}),
		Stream:          true,
		CLI:             CLI{Positionals: []string{"action"}},
		Examples: []Example{
			{CLI: "human pause --reason 'Solve the CAPTCHA'", Args: `{"action":"pause","reason":"Solve the CAPTCHA"}`},
			{CLI: "human wait --timeout-ms 120000", Args: `{"action":"wait","timeout_ms":120000}`},
			{CLI: "human resume", Args: `{"action":"resume"}`},
			{CLI: "human status", Args: `{"action":"status"}`},
			{CLI: "human cancel", Args: `{"action":"cancel"}`},
			{CLI: "human login --url https://app.test/login --until cookie:sid", Args: `{"action":"login","url":"https://app.test/login","until":"cookie:sid"}`},
		},
		Handler: NotImplemented,
	}
}
