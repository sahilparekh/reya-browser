package tools

// NetworkFilter narrows `network list`.
type NetworkFilter struct {
	URL    string   `json:"url,omitempty" jsonschema:"URL glob or /regex/"`
	Type   []string `json:"type,omitempty" jsonschema:"Resource types, e.g. document, fetch, xhr, script, image"`
	Method string   `json:"method,omitempty" jsonschema:"HTTP method"`
	Status string   `json:"status,omitempty" jsonschema:"404, 4xx, 2xx-3xx, failed, aborted, download or pending"`
	Scope  string   `json:"scope,omitempty" jsonschema:"nav: active tab since its last page load (default); session: all" enum:"nav,session"`
	// Internal shows the browser's own traffic (internal pages, the new-tab page, extensions).
	Internal bool `json:"internal,omitempty" jsonschema:"Include the browser's own traffic"`
}

// NetworkRoute is a rule that blocks, mocks or modifies matching requests.
type NetworkRoute struct {
	Match   string            `json:"match" jsonschema:"URL glob or /regex/"`
	Action  string            `json:"action" jsonschema:"What to do with matches. mock and modify taint the sites they touch: no secret is typed there for the rest of the session" enum:"block,mock,modify"`
	Status  int               `json:"status,omitempty" jsonschema:"mock: HTTP status" min:"100" max:"599"`
	Headers map[string]string `json:"headers,omitempty" jsonschema:"mock/modify: headers to set"`
	Body    string            `json:"body,omitempty" jsonschema:"mock: response body"`
}

// NetworkParams are the parameters of `network`.
type NetworkParams struct {
	Action  string         `json:"action" jsonschema:"What to do" enum:"list,get,har,stats,clear,route,unroute,routes"`
	Filter  *NetworkFilter `json:"filter,omitempty" jsonschema:"list: which requests"`
	ID      string         `json:"id,omitempty" jsonschema:"get: request id such as r14"`
	Body    bool           `json:"body,omitempty" jsonschema:"get: include the body"`
	Route   *NetworkRoute  `json:"route,omitempty" jsonschema:"route: rule to add"`
	RouteID string         `json:"route_id,omitempty" jsonschema:"unroute: rule id"`
	SessionParam
	BudgetParams
}

func networkTool() *ToolSpec {
	return &ToolSpec{
		Name:               "network",
		Title:              "Network traffic",
		Description:        "Inspect traffic: list/filter requests, get one with headers and body, stats, export HAR, or block/mock/modify requests (route).",
		Params:             NetworkParams{},
		Annotations:        Annotations{},
		ReadOnlyActions:    []string{"list", "get", "har", "stats", "routes"},
		DestructiveActions: []string{"clear"},
		Check:              actionNeeds(map[string][]string{"get": {"id"}, "route": {"route"}, "unroute": {"route_id"}}),
		CLI:                CLI{Positionals: []string{"action", "id"}},
		Examples: []Example{
			{CLI: "network list --filter '{\"type\":[\"fetch\",\"xhr\"]}'", Args: `{"action":"list","filter":{"type":["fetch","xhr"]}}`},
			{CLI: "network get r14 --body", Args: `{"action":"get","id":"r14","body":true}`},
			{CLI: "network har", Args: `{"action":"har"}`},
			{CLI: "network stats", Args: `{"action":"stats"}`},
			{CLI: "network clear", Args: `{"action":"clear"}`},
			{CLI: `network route --route '{"match":"**/analytics/**","action":"block"}'`, Args: `{"action":"route","route":{"match":"**/analytics/**","action":"block"}}`},
			{CLI: "network unroute --route-id q1", Args: `{"action":"unroute","route_id":"q1"}`},
			{CLI: "network routes", Args: `{"action":"routes"}`},
		},
		Handler: NotImplemented,
	}
}

// ConsoleParams are the parameters of `console`.
type ConsoleParams struct {
	Level string `json:"level,omitempty" jsonschema:"Minimum level (default warning)" enum:"error,warning,info,debug"`
	Since Since  `json:"since,omitzero" jsonschema:"Cursor, or nav: since the last navigation" min:"0"`
	SessionParam
}

func consoleTool() *ToolSpec {
	return &ToolSpec{
		Name:        "console",
		Title:       "Console messages",
		Description: "Read console messages and uncaught JavaScript errors from the page.",
		Params:      ConsoleParams{},
		Annotations: Annotations{ReadOnly: true},
		Check:       checkConsole,
		Examples: []Example{
			{CLI: "console --level error", Args: `{"level":"error"}`},
		},
		Handler: NotImplemented,
	}
}

// EventsParams are the parameters of `events`.
type EventsParams struct {
	Since  int64    `json:"since,omitempty" jsonschema:"Cursor from an earlier result" min:"0"`
	Types  []string `json:"types,omitempty" jsonschema:"Type globs such as tab.* or download.done"`
	WaitMS int      `json:"wait_ms,omitempty" jsonschema:"Wait up to this many ms for new events" min:"0" max:"60000"`
	SessionParam
}

func eventsTool() *ToolSpec {
	return &ToolSpec{
		Name:        "events",
		Title:       "Event log",
		Description: "Read the session's event log after a cursor (navigations, tabs, dialogs, downloads, pauses …) to catch up on missed notices.",
		Params:      EventsParams{},
		Annotations: Annotations{ReadOnly: true},
		Examples: []Example{
			{CLI: "events --since 1830", Args: `{"since":1830}`},
			{CLI: "events --types 'download.*' --wait-ms 5000", Args: `{"types":["download.*"],"wait_ms":5000}`},
		},
		Handler: NotImplemented,
	}
}
