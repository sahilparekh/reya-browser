package tools

// SessionParams are the parameters of `session`.
type SessionParams struct {
	Action       string            `json:"action" jsonschema:"What to do" enum:"create,list,get,close,configure,attach"`
	Name         string            `json:"name,omitempty" jsonschema:"Session name (default: current)"`
	Profile      string            `json:"profile,omitempty" jsonschema:"Saved profile (default: throwaway)"`
	Engine       string            `json:"engine,omitempty" jsonschema:"Browser engine (default chrome)" enum:"chrome,cloak"`
	Headless     *bool             `json:"headless,omitempty" jsonschema:"Run without a window"`
	Proxy        string            `json:"proxy,omitempty" jsonschema:"scheme://user:<secret>NAME</secret>@host:port"`
	Fingerprint  string            `json:"fingerprint,omitempty" jsonschema:"Fingerprint preset"`
	Viewport     string            `json:"viewport,omitempty" jsonschema:"Size such as 1280x800"`
	Permissions  map[string]string `json:"permissions,omitempty" jsonschema:"Per permission, e.g. geolocation" enum:"grant,deny"`
	DialogPolicy map[string]string `json:"dialog_policy,omitempty" jsonschema:"Per alert, confirm, prompt, beforeunload" enum:"accept,dismiss"`
	Block        []string          `json:"block,omitempty" jsonschema:"Resource kinds to block" enum:"images,fonts,media,ads"`
	CDPURL       string            `json:"cdp_url,omitempty" jsonschema:"attach: DevTools URL"`
}

func sessionTool() *ToolSpec {
	return &ToolSpec{
		Name:               "session",
		Title:              "Browser sessions",
		Description:        "Create, attach, list, inspect, configure or close browser sessions; each is its own Chrome with its own profile and proxy.",
		Params:             SessionParams{},
		Annotations:        Annotations{},
		ReadOnlyActions:    []string{"list", "get"},
		DestructiveActions: []string{"close"},
		Check:              actionNeeds(map[string][]string{"attach": {"cdp_url"}}),
		CLI:                CLI{Positionals: []string{"action", "name"}},
		Examples: []Example{
			{CLI: "session create a --profile acme", Args: `{"action":"create","name":"a","profile":"acme"}`},
			{CLI: "session list", Args: `{"action":"list"}`},
			{CLI: "session get", Args: `{"action":"get"}`},
			{CLI: "session close", Args: `{"action":"close"}`},
			{CLI: "session configure --block images,fonts", Args: `{"action":"configure","block":["images","fonts"]}`},
			{CLI: "session attach mine --cdp-url ws://127.0.0.1:9222/devtools/browser/x", Args: `{"action":"attach","name":"mine","cdp_url":"ws://127.0.0.1:9222/devtools/browser/x"}`},
		},
		Handler: NotImplemented,
	}
}

// ProfileParams are the parameters of `profile`.
type ProfileParams struct {
	Action string `json:"action" jsonschema:"check: is a site login live, expired or absent" enum:"list,create,clone,delete,check,export,import"`
	Name   string `json:"name,omitempty" jsonschema:"Profile name"`
	To     string `json:"to,omitempty" jsonschema:"clone: new profile name"`
	Domain string `json:"domain,omitempty" jsonschema:"check, export: site domain"`
	Format string `json:"format,omitempty" jsonschema:"export: cookie file format (default json)" enum:"json,netscape"`
	Path   string `json:"path,omitempty" jsonschema:"import: cookie file to read"`
}

func profileTool() *ToolSpec {
	return &ToolSpec{
		Name:               "profile",
		Title:              "Login profiles",
		Description:        "Manage saved login profiles: list, create, clone, delete, check if a site login is live/expired/absent, export or import cookies.",
		Params:             ProfileParams{},
		Annotations:        Annotations{Destructive: true},
		ReadOnlyActions:    []string{"list", "check", "export"},
		DestructiveActions: []string{"delete"},
		Check: actionNeeds(map[string][]string{
			"create": {"name"}, "delete": {"name"}, "clone": {"name", "to"},
			"check": {"name", "domain"}, "export": {"name", "domain"}, "import": {"name", "path"},
		}),
		HumanActions: []string{"kill"},
		CLI:          CLI{Positionals: []string{"action", "name", "domain"}},
		Examples: []Example{
			{CLI: "profile list", Args: `{"action":"list"}`},
			{CLI: "profile create acme", Args: `{"action":"create","name":"acme"}`},
			{CLI: "profile clone acme --to acme2", Args: `{"action":"clone","name":"acme","to":"acme2"}`},
			{CLI: "profile delete acme2", Args: `{"action":"delete","name":"acme2"}`},
			{CLI: "profile check acme app.test", Args: `{"action":"check","name":"acme","domain":"app.test"}`},
			{CLI: "profile export acme app.test --format netscape", Args: `{"action":"export","name":"acme","domain":"app.test","format":"netscape"}`},
			{CLI: "profile import acme --path cookies.json", Args: `{"action":"import","name":"acme","path":"cookies.json"}`},
		},
		Handler: NotImplemented,
	}
}

// SecretParams are the parameters of `secret`.
type SecretParams struct {
	Action  string   `json:"action" jsonschema:"What to do" enum:"list,describe,request"`
	Name    string   `json:"name,omitempty" jsonschema:"Secret name in UPPER_SNAKE"`
	Purpose string   `json:"purpose,omitempty" jsonschema:"request: why, shown to the human"`
	Domains []string `json:"domains,omitempty" jsonschema:"request: sites it may be used on"`
}

func secretTool() *ToolSpec {
	return &ToolSpec{
		Name:            "secret",
		Title:           "Vault secrets",
		Description:     "List vault secret names (never values), describe one, or ask the human to add one. Use as <secret>NAME</secret> in fill/act.",
		Params:          SecretParams{},
		Annotations:     Annotations{},
		ReadOnlyActions: []string{"list", "describe"},
		Check:           actionNeeds(map[string][]string{"describe": {"name"}, "request": {"name"}}),
		HumanActions:    []string{"add", "rm", "scope", "fulfil", "audit", "key"},
		Stream:          true,
		CLI:             CLI{Positionals: []string{"action", "name"}},
		Examples: []Example{
			{CLI: "secret list", Args: `{"action":"list"}`},
			{CLI: "secret describe ACME_PASS", Args: `{"action":"describe","name":"ACME_PASS"}`},
			{CLI: "secret request ACME_PASS --purpose 'Log in to app.test' --domains app.test", Args: `{"action":"request","name":"ACME_PASS","purpose":"Log in to app.test","domains":["app.test"]}`},
		},
		Handler: NotImplemented,
	}
}
