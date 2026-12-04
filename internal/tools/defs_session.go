package tools

// SessionParams are the parameters of `session`.
type SessionParams struct {
	Action      string            `json:"action" jsonschema:"What to do; release keeps it open for others" enum:"create,list,get,close,configure,release,renew"`
	Name        string            `json:"name,omitempty" jsonschema:"Session name (default: current)"`
	Profile     string            `json:"profile,omitempty" jsonschema:"Saved profile (default: throwaway)"`
	Engine      string            `json:"engine,omitempty" jsonschema:"Browser engine (default chrome)" enum:"chrome"`
	Headless    *bool             `json:"headless,omitempty" jsonschema:"Run without a window"`
	Viewport    string            `json:"viewport,omitempty" jsonschema:"Size such as 1280x800"`
	Permissions map[string]string `json:"permissions,omitempty" jsonschema:"Per permission, e.g. geolocation" enum:"grant,deny"`
	Block       []string          `json:"block,omitempty" jsonschema:"Resource kinds to block" enum:"images,fonts,media,ads"`
	LeaseTTLS   int               `json:"lease_ttl_s,omitempty" jsonschema:"create, renew: lease seconds" min:"1" max:"7200"`
	Proxy       string            `json:"proxy,omitempty" jsonschema:"create: proxy URL, login only as <secret>NAME</secret>; off: none"`
	ProxySecret string            `json:"proxy_secret,omitempty" jsonschema:"create: secret with the proxy login"`
	Humanize    string            `json:"humanize,omitempty" jsonschema:"create: input style" enum:"off,fast,careful"`
	Locale      string            `json:"locale,omitempty" jsonschema:"create: e.g. de-DE"`
	Timezone    string            `json:"timezone,omitempty" jsonschema:"create: e.g. Europe/Berlin"`
}

func sessionTool() *ToolSpec {
	return &ToolSpec{
		Name:               "session",
		Title:              "Browser sessions",
		Description:        "Create, list, inspect, configure or close browser sessions; each is its own Chrome with its own profile.",
		Params:             SessionParams{},
		Annotations:        Annotations{},
		ReadOnlyActions:    []string{"list", "get"},
		DestructiveActions: []string{"close"},
		CLI:                CLI{Positionals: []string{"action", "name"}},
		Examples: []Example{
			{CLI: "session create a --profile acme", Args: `{"action":"create","name":"a","profile":"acme"}`},
			{CLI: "session list", Args: `{"action":"list"}`},
			{CLI: "session get", Args: `{"action":"get"}`},
			{CLI: "session close", Args: `{"action":"close"}`},
			{CLI: "session configure --block images,fonts", Args: `{"action":"configure","block":["images","fonts"]}`},
			{CLI: "session release a", Args: `{"action":"release","name":"a"}`},
			{CLI: "session renew --lease-ttl-s 1800", Args: `{"action":"renew","lease_ttl_s":1800}`},
		},
		Handler: NotImplemented,
	}
}

// ProfileParams are the parameters of `profile`.
type ProfileParams struct {
	Action  string `json:"action" jsonschema:"What to do" enum:"list,get,create,clone,rename,delete"`
	Name    string `json:"name,omitempty" jsonschema:"Profile name"`
	To      string `json:"to,omitempty" jsonschema:"clone, rename: new name"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"delete: must be true; cannot be undone"`
}

func profileTool() *ToolSpec {
	return &ToolSpec{
		Name:               "profile",
		Title:              "Login profiles",
		Description:        "Manage saved login profiles: list, inspect, create, clone, rename or delete.",
		Params:             ProfileParams{},
		Annotations:        Annotations{Destructive: true},
		ReadOnlyActions:    []string{"list", "get"},
		DestructiveActions: []string{"delete"},
		Check: actionNeeds(map[string][]string{
			"get": {"name"}, "create": {"name"}, "delete": {"name", "confirm"}, "clone": {"name", "to"}, "rename": {"name", "to"},
		}),
		HumanActions: []string{"kill"},
		CLI:          CLI{Positionals: []string{"action", "name"}},
		Examples: []Example{
			{CLI: "profile list", Args: `{"action":"list"}`},
			{CLI: "profile get acme", Args: `{"action":"get","name":"acme"}`},
			{CLI: "profile create acme", Args: `{"action":"create","name":"acme"}`},
			{CLI: "profile clone acme --to acme2", Args: `{"action":"clone","name":"acme","to":"acme2"}`},
			{CLI: "profile rename acme2 --to acme3", Args: `{"action":"rename","name":"acme2","to":"acme3"}`},
			{CLI: "profile delete acme3 --confirm", Args: `{"action":"delete","name":"acme3","confirm":true}`},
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
