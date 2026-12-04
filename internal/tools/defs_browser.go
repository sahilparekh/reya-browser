package tools

// TabsParams are the parameters of `tabs`.
type TabsParams struct {
	Action    string `json:"action" jsonschema:"What to do" enum:"list,switch,new,close,follow"`
	TargetTab string `json:"target_tab,omitempty" jsonschema:"Tab id such as t2 (switch, close)"`
	URL       string `json:"url,omitempty" jsonschema:"new: URL to open"`
	Follow    string `json:"follow,omitempty" jsonschema:"follow: auto switches to new popups" enum:"auto,off"`
	SessionParam
}

func tabsTool() *ToolSpec {
	return &ToolSpec{
		Name:               "tabs",
		Title:              "Tabs and popups",
		Description:        "List, switch, open or close tabs and popups, or set popup follow mode.",
		Params:             TabsParams{},
		Annotations:        Annotations{OpenWorld: true},
		ReadOnlyActions:    []string{"list"},
		DestructiveActions: []string{"close"},
		Check:              actionNeeds(map[string][]string{"switch": {"target_tab"}, "close": {"target_tab"}, "follow": {"follow"}}),
		CLI:                CLI{Positionals: []string{"action", "target_tab"}},
		Examples: []Example{
			{CLI: "tabs list", Args: `{"action":"list"}`},
			{CLI: "tabs switch t2", Args: `{"action":"switch","target_tab":"t2"}`},
			{CLI: "tabs new --url https://example.com", Args: `{"action":"new","url":"https://example.com"}`},
			{CLI: "tabs close t2", Args: `{"action":"close","target_tab":"t2"}`},
			{CLI: "tabs follow --follow off", Args: `{"action":"follow","follow":"off"}`},
		},
		Handler: NotImplemented,
	}
}

// DialogParams are the parameters of `dialog`.
type DialogParams struct {
	Action  string `json:"action" jsonschema:"choose: pick a FedCM account" enum:"list,accept,dismiss,choose"`
	Kind    string `json:"kind,omitempty" jsonschema:"Which dialog (default: the pending one)" enum:"js,fedcm,permission,basic_auth"`
	Text    string `json:"text,omitempty" jsonschema:"prompt() reply"`
	Account string `json:"account,omitempty" jsonschema:"choose: account email or index"`
	Secret  string `json:"secret,omitempty" jsonschema:"basic_auth: vault secret with user and password"`
	SessionParam
}

func dialogTool() *ToolSpec {
	return &ToolSpec{
		Name:            "dialog",
		Title:           "Answer browser dialog",
		Description:     `Answer a browser prompt: JS alert/confirm/prompt, "Sign in with Google" (FedCM) account chooser, permission request, or HTTP login.`,
		Params:          DialogParams{},
		Annotations:     Annotations{OpenWorld: true},
		ReadOnlyActions: []string{"list"},
		Check:           actionNeeds(map[string][]string{"choose": {"account"}}),
		CLI:             CLI{Positionals: []string{"action"}},
		Examples: []Example{
			{CLI: "dialog list", Args: `{"action":"list"}`},
			{CLI: "dialog accept", Args: `{"action":"accept"}`},
			{CLI: "dialog dismiss --kind permission", Args: `{"action":"dismiss","kind":"permission"}`},
			{CLI: "dialog choose --kind fedcm --account ops@acme.test", Args: `{"action":"choose","kind":"fedcm","account":"ops@acme.test"}`},
		},
		Handler: NotImplemented,
	}
}

// DownloadsParams are the parameters of `downloads`.
type DownloadsParams struct {
	Action string `json:"action,omitempty" jsonschema:"Default list" enum:"list,get"`
	ID     string `json:"id,omitempty" jsonschema:"Download id such as dl1"`
	SessionParam
}

func downloadsTool() *ToolSpec {
	return &ToolSpec{
		Name:        "downloads",
		Title:       "Downloads",
		Description: "List finished and in-progress downloads, or get one file's path and content link.",
		Params:      DownloadsParams{},
		Annotations: Annotations{ReadOnly: true},
		Check:       actionNeeds(map[string][]string{"get": {"id"}}),
		CLI:         CLI{Positionals: []string{"action", "id"}},
		Examples: []Example{
			{CLI: "downloads list", Args: `{"action":"list"}`},
			{CLI: "downloads get dl1", Args: `{"action":"get","id":"dl1"}`},
		},
		Handler: NotImplemented,
	}
}
