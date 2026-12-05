package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// canonicalTools is the agent-facing tool list, in order.
var canonicalTools = []string{
	"open", "snapshot", "click", "fill", "act", "batch", "wait", "screenshot", "read", "eval",
	"tabs", "dialog", "downloads",
	"network", "console", "events",
	"session", "profile", "secret", "human", "record",
}

// canonicalActions are the `action` enums agents see. Changing one is a breaking change to the
// agent surface and must be deliberate.
var canonicalActions = map[string][]string{
	"act":       {"press", "type", "hover", "scroll", "drag", "focus", "mouse"},
	"tabs":      {"list", "switch", "new", "close", "follow"},
	"dialog":    {"list", "accept", "dismiss", "choose"},
	"downloads": {"list", "get", "wait"},
	"network":   {"list", "get", "har", "stats", "clear", "route", "unroute", "routes"},
	"session":   {"create", "list", "get", "close", "configure", "release", "renew"},
	"profile":   {"list", "get", "create", "clone", "rename", "delete"},
	"secret":    {"list", "describe", "request"},
	"human":     {"pause", "wait", "resume", "status", "cancel", "login"},
	"record":    {"start", "stop", "status", "log", "export", "save", "run", "patch", "show", "list", "delete"},
}

// TestRegistryInvariants checks the invariants every registered tool must hold.
//
// Names are unique and match ^[a-z]+$, descriptions are 1..200 chars, every
// parameter (nested ones included) has a description, every object schema derived from a struct
// has additionalProperties:false, and every `enum` tag value is listed in the schema.
func TestRegistryInvariants(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range All() {
		if seen[s.Name] {
			t.Errorf("duplicate tool %s", s.Name)
		}
		seen[s.Name] = true
		if !namePattern.MatchString(s.Name) {
			t.Errorf("%s: bad name", s.Name)
		}
		if n := len([]rune(s.Description)); n == 0 || n > MaxDescriptionLen {
			t.Errorf("%s: description has %d chars", s.Name, n)
		}
		if s.Title == "" {
			t.Errorf("%s: no title", s.Name)
		}
		if missing := undescribed(s.Schema(), ""); len(missing) > 0 {
			t.Errorf("%s: params without description: %v", s.Name, missing)
		}
		checkStrictObjects(t, s.Name, reflect.TypeOf(s.Params), s.Schema())
		checkEnums(t, s.Name, reflect.TypeOf(s.Params), s.Schema())
		if s.Schema().Type != "object" {
			t.Errorf("%s: input schema type %q, want object", s.Name, s.Schema().Type)
		}
	}
}

// checkStrictObjects walks a Go type and its schema together and requires
// additionalProperties:false on every struct-derived object.
func checkStrictObjects(t *testing.T, tool string, typ reflect.Type, s *jsonschema.Schema) {
	t.Helper()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if s == nil || typeSchemas()[typ] != nil {
		return
	}
	switch typ.Kind() {
	case reflect.Slice:
		checkStrictObjects(t, tool, typ.Elem(), s.Items)
	case reflect.Map:
		checkStrictObjects(t, tool, typ.Elem(), s.AdditionalProperties)
	case reflect.Struct:
		if s.AdditionalProperties == nil || s.AdditionalProperties.Not == nil {
			t.Errorf("%s: object for %s allows additional properties", tool, typ)
		}
		for _, f := range reflect.VisibleFields(typ) {
			if f.Anonymous {
				continue
			}
			if p := s.Properties[jsonName(f)]; p != nil {
				checkStrictObjects(t, tool, f.Type, p)
			}
		}
	}
}

// checkEnums requires every value of every `enum` tag to appear in the schema.
func checkEnums(t *testing.T, tool string, typ reflect.Type, s *jsonschema.Schema) {
	t.Helper()
	if typeSchemas()[typ] != nil {
		return
	}
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || typeSchemas()[typ] != nil {
		return
	}
	for _, f := range reflect.VisibleFields(typ) {
		if f.Anonymous {
			continue
		}
		p := s.Properties[jsonName(f)]
		if p == nil {
			t.Errorf("%s: field %s missing from schema", tool, f.Name)
			continue
		}
		if tag, ok := f.Tag.Lookup("enum"); ok {
			target := p
			if p.Items != nil {
				target = p.Items
			} else if p.AdditionalProperties != nil && p.AdditionalProperties.Not == nil {
				target = p.AdditionalProperties
			}
			var got []string
			for _, v := range target.Enum {
				got = append(got, v.(string))
			}
			if want := strings.Split(tag, ","); !slices.Equal(got, want) {
				t.Errorf("%s.%s: enum %v, want %v", tool, jsonName(f), got, want)
			}
		}
		next := p
		switch {
		case p.Items != nil:
			next = p.Items
		case p.AdditionalProperties != nil && p.AdditionalProperties.Not == nil:
			next = p.AdditionalProperties
		}
		checkEnums(t, tool, f.Type, next)
	}
}

// TestToolCount checks the size and order of the tool list.
//
// At most 25 tools are registered; at v0.1 exactly the 21 canonical tools, in order.
func TestToolCount(t *testing.T) {
	names := Default().Names()
	if len(names) > MaxTools {
		t.Fatalf("%d tools registered, limit %d", len(names), MaxTools)
	}
	if !slices.Equal(names, canonicalTools) {
		t.Fatalf("tools = %v\nwant %v", names, canonicalTools)
	}
}

// TestCanonicalActions pins every `action` enum to the canonical surface.
//
// Action enums are part of the stable surface.
func TestCanonicalActions(t *testing.T) {
	for _, s := range All() {
		want := canonicalActions[s.Name]
		if got := s.Actions(); !slices.Equal(got, want) {
			t.Errorf("%s actions = %v, want %v", s.Name, got, want)
		}
	}
}

// TestRegisterRejectsBadSpecs checks that a registry refuses specs that would break the invariants.
//
// Enforcement at registration time.
func TestRegisterRejectsBadSpecs(t *testing.T) {
	type described struct {
		A string `json:"a,omitempty" jsonschema:"An a"`
	}
	type undescribedParam struct {
		A string `json:"a,omitempty"`
	}
	type nestedUndescribed struct {
		N struct {
			B int `json:"b"`
		} `json:"n" jsonschema:"Nested"`
	}
	ok := func(name string) *ToolSpec {
		return &ToolSpec{Name: name, Description: "Do a thing.", Params: described{}, Handler: NotImplemented}
	}
	cases := map[string]*ToolSpec{
		"uppercase name":      {Name: "Open", Description: "x", Params: described{}, Handler: NotImplemented},
		"prefixed name":       {Name: "browser_open", Description: "x", Params: described{}, Handler: NotImplemented},
		"empty description":   {Name: "x", Params: described{}, Handler: NotImplemented},
		"long description":    {Name: "x", Description: strings.Repeat("a", 201), Params: described{}, Handler: NotImplemented},
		"undescribed param":   {Name: "x", Description: "x", Params: undescribedParam{}, Handler: NotImplemented},
		"undescribed nested":  {Name: "x", Description: "x", Params: nestedUndescribed{}, Handler: NotImplemented},
		"no handler":          {Name: "x", Description: "x", Params: described{}},
		"params not a struct": {Name: "x", Description: "x", Params: "nope", Handler: NotImplemented},
		"bad positional":      {Name: "x", Description: "x", Params: described{}, Handler: NotImplemented, CLI: CLI{Positionals: []string{"b"}}},
		"bad read-only action": {Name: "x", Description: "x", Params: described{}, Handler: NotImplemented,
			ReadOnlyActions: []string{"list"}},
	}
	for name, spec := range cases {
		if err := NewRegistry().Register(spec); err == nil {
			t.Errorf("%s: registered", name)
		}
	}

	r := NewRegistry()
	if err := r.Register(ok("a")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(ok("a")); err == nil {
		t.Error("duplicate registered")
	}
	letters := "bcdefghijklmnopqrstuvwxyz"
	for i := range MaxTools - 1 {
		if err := r.Register(ok(letters[i : i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Register(ok("zz")); err == nil {
		t.Errorf("registered tool number %d", MaxTools+1)
	}
}

// featureMap maps features to the tool, action or parameter that delivers them. Features whose
// engine is not built yet (attaching to a running browser, cookie export and import, sign-in
// checks without a browser, HTTP sign-in from the vault, proxies and fingerprint presets) are
// left out until their parameters return to the schema.
// Entries are "tool", "tool action" or "tool .param.path".
var featureMap = map[string][]string{
	"sessions create/list/get/close":            {"session create", "session list", "session get", "session close"},
	"headful or headless":                       {"session .headless"},
	"named persistent profiles":                 {"profile create", "profile list", "profile delete", "profile clone"},
	"ephemeral profile by default":              {"session .profile", "open .profile"},
	"snapshot with @refs":                       {"snapshot", "snapshot .scope", "snapshot .query"},
	"navigate, back/forward/reload":             {"open .url", "open .go"},
	"click":                                     {"click .target", "click .button"},
	"type, fill, select":                        {"fill .fields", "fill .value", "act type"},
	"hover, press key, scroll, drag":            {"act hover", "act press", "act scroll", "act drag"},
	"screenshots with set-of-marks":             {"screenshot .full_page", "screenshot .marks", "screenshot .target"},
	"extract markdown/text":                     {"read .format"},
	"run JS (escape hatch)":                     {"eval .expression", "eval .world"},
	"wait helpers":                              {"wait .for", "wait .match"},
	"popup follow mode":                         {"tabs follow", "tabs .follow"},
	"tabs list/switch/close/new":                {"tabs list", "tabs switch", "tabs close", "tabs new"},
	"file upload":                               {"fill .value", "fill .fields"},
	"downloads with completion events":          {"downloads list", "downloads get", "wait .for"},
	"JS dialogs":                                {"dialog accept", "dialog dismiss"},
	"permission prompts":                        {"session .permissions", "dialog .kind"},
	"network capture and query":                 {"network list", "network get", "network .filter.url", "network .filter.status"},
	"HAR export":                                {"network har"},
	"console logs and JS exceptions":            {"console .level"},
	"secret placeholders":                       {"fill .fields", "act .text"},
	"secret names only":                         {"secret list", "secret describe"},
	"login for a human":                         {"human login", "human .until"},
	"FedCM account chooser":                     {"dialog choose", "dialog .account"},
	"pause / resume / hands-off":                {"human pause", "human wait", "human resume", "human cancel", "human status"},
	"CAPTCHA hand-off":                          {"wait .for", "human wait"},
	"secret request":                            {"secret request", "secret .purpose", "secret .domains"},
	"action log":                                {"record log"},
	"rrweb DOM and video recording":             {"record start", "record .kinds"},
	"trace export":                              {"record export"},
	"request interception, asset blocking":      {"network route", "network unroute", "network routes", "session .block"},
	"deterministic replay":                      {"record save", "record run", "record patch"},
	"event stream":                              {"events .since", "events .wait_ms"},
	"engine selection":                          {"session .engine"},
	"batching":                                  {"batch .steps"},
	"token budgets":                             {"open .max_tokens", "snapshot .max_tokens", "read .max_tokens"},
	"observation after an action":               {"click .observe", "fill .observe", "act .observe"},
	"parallel sessions (session on every call)": {"open .session", "click .session", "events .session"},
}

// TestFeatureMap resolves every planned feature to an existing tool, action or parameter.
//
// Every feature maps to an existing tool + action/param.
func TestFeatureMap(t *testing.T) {
	for feature, refs := range featureMap {
		for _, ref := range refs {
			tool, rest, _ := strings.Cut(ref, " ")
			s, ok := Lookup(tool)
			if !ok {
				t.Errorf("%s: no tool %q", feature, tool)
				continue
			}
			switch {
			case rest == "":
			case strings.HasPrefix(rest, "."):
				sch := s.Schema()
				for part := range strings.SplitSeq(rest[1:], ".") {
					if sch = sch.Properties[part]; sch == nil {
						break
					}
				}
				if sch == nil {
					t.Errorf("%s: %s has no param %s", feature, tool, rest)
				}
			default:
				if !slices.Contains(s.Actions(), rest) {
					t.Errorf("%s: %s has no action %q", feature, tool, rest)
				}
			}
		}
	}
}

// TestActionsHaveHandlersAndExamples runs every documented example through the registry.
//
// Each `action` enum value has a handler (here the NOT_IMPLEMENTED stub, reached
// after validation) and a CLI example; every example's JSON args are valid.
func TestActionsHaveHandlersAndExamples(t *testing.T) {
	ctx := context.Background()
	for _, s := range All() {
		if len(s.Examples) == 0 {
			t.Errorf("%s: no examples", s.Name)
		}
		covered := map[string]bool{}
		for _, ex := range s.Examples {
			words := strings.Fields(ex.CLI)
			if len(words) == 0 || (words[0] != s.Name && !slices.Contains(s.CLI.Aliases, words[0])) {
				t.Errorf("%s: example CLI %q does not start with the tool name", s.Name, ex.CLI)
			}
			var args map[string]any
			if err := json.Unmarshal([]byte(ex.Args), &args); err != nil {
				t.Errorf("%s: example args %s: %v", s.Name, ex.Args, err)
				continue
			}
			if a, ok := args["action"].(string); ok {
				covered[a] = true
				if len(s.CLI.Positionals) > 0 && s.CLI.Positionals[0] == "action" && (len(words) < 2 || words[1] != a) {
					t.Errorf("%s: example CLI %q should name action %q first", s.Name, ex.CLI, a)
				}
			}
			res := Invoke(ctx, &Call{Tool: s.Name, Args: json.RawMessage(ex.Args)})
			if got := res.Error; got == nil || got.Code != CodeNotImplemented {
				t.Errorf("%s %s: got %+v, want NOT_IMPLEMENTED", s.Name, ex.Args, got)
			}
		}
		for _, a := range s.Actions() {
			if !covered[a] {
				t.Errorf("%s: action %q has no example", s.Name, a)
			}
		}
		for _, a := range s.ReadOnlyActions {
			if !s.ReadOnlyFor(a) {
				t.Errorf("%s: ReadOnlyFor(%q) = false", s.Name, a)
			}
		}
	}
}

// TestToolListBudget measures the serialized tool list with the chars/4 token estimate.
//
// Registry-side guard: the tools/list JSON must stay within 5,000 tokens.
func TestToolListBudget(t *testing.T) {
	const budget = 5000
	b, err := Default().ToolsListJSON()
	if err != nil {
		t.Fatal(err)
	}
	tokens := len(b) / 4
	t.Logf("tools/list: %d chars ≈ %d tokens (budget %d)", len(b), tokens, budget)
	if tokens > budget {
		t.Fatalf("tools/list is %d tokens, budget %d", tokens, budget)
	}
	if strings.Contains(string(b), "\\u003c") {
		t.Error("tool list escapes < as \\u003c; it costs tokens and hides <secret>")
	}
	var parsed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(b, &parsed); err != nil || len(parsed.Tools) != len(canonicalTools) {
		t.Fatalf("tool list does not parse: %v (%d tools)", err, len(parsed.Tools))
	}
	// What a transport serves leaves out tools that are not built, and stays well inside the
	// budget: real tokenizers count more than chars/4. The target was 4,500 while human and record
	// were both unbuilt; serving human adds its ~230 tokens, so it is 4,700 now, which keeps 300
	// tokens under the cap. Serving the built part of record (its action log, trace export and
	// replay scripts' save and run, on its own small schema) adds ~100 tokens, so it is 4,800 now,
	// 200 under the cap. The cap itself (the whole catalog, above) is unchanged. The list is
	// measured with record bound, as the agent serves it.
	const served = 4800
	r, err := Default().Bind(map[string]Handler{"record": NotImplemented})
	if err != nil {
		t.Fatal(err)
	}
	sb, err := r.ToolsListJSON()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("served tools/list: %d chars ≈ %d tokens (target %d)", len(sb), len(sb)/4, served)
	if len(sb)/4 > served {
		t.Errorf("the served tool list is %d tokens, target %d", len(sb)/4, served)
	}
	for _, tl := range r.MCPTools() {
		if s, _ := r.Lookup(tl.Name); s.Planned {
			t.Errorf("the served list includes %s, which is not built", tl.Name)
		}
	}
}

// TestAnnotations checks read-only classification used while a human is in control.
//
// Annotations.
func TestAnnotations(t *testing.T) {
	readOnly := []string{"snapshot", "wait", "screenshot", "read", "downloads", "console", "events"}
	for _, s := range All() {
		if got, want := s.Annotations.ReadOnly, slices.Contains(readOnly, s.Name); got != want {
			t.Errorf("%s: ReadOnly = %v, want %v", s.Name, got, want)
		}
		a := s.MCPAnnotations()
		if s.Annotations.ReadOnly && !a["readOnlyHint"] {
			t.Errorf("%s: missing readOnlyHint", s.Name)
		}
	}
	tabs, _ := Lookup("tabs")
	if !tabs.ReadOnlyFor("list") || tabs.ReadOnlyFor("close") || tabs.ReadOnlyFor("") {
		t.Error("tabs read-only classification is wrong")
	}
	profile, _ := Lookup("profile")
	if _, ok := profile.MCPAnnotations()["destructiveHint"]; ok {
		t.Error("profile must keep the default destructiveHint (true)")
	}
	click, _ := Lookup("click")
	if v, ok := click.MCPAnnotations()["destructiveHint"]; !ok || v {
		t.Error("click must declare destructiveHint:false")
	}
}

// TestInvokeUnknownAndHumanOnly covers the registry's own error paths.
//
// UNKNOWN_TOOL, HUMAN_ONLY are agent-actionable errors.
func TestInvokeUnknownAndHumanOnly(t *testing.T) {
	ctx := context.Background()
	res := Invoke(ctx, &Call{Tool: "clik"})
	if res.Error == nil || res.Error.Code != CodeUnknownTool || !strings.Contains(res.Error.Hint, "did you mean click") {
		t.Errorf("unknown tool: %+v", res.Error)
	}
	res = Invoke(ctx, &Call{Tool: "secret", Args: json.RawMessage(`{"action":"add","name":"X"}`)})
	if res.Error == nil || res.Error.Code != CodeHumanOnly || !strings.Contains(res.Error.Hint, "reya-browser secret add") {
		t.Errorf("human-only action: %+v", res.Error)
	}
	if s, ok := Lookup("navigate"); !ok || s.Name != "open" {
		t.Error("alias navigate does not resolve to open")
	}

	r := NewRegistry()
	r.MustRegister(&ToolSpec{Name: "op", Description: "Operator thing.", Params: struct{}{}, HumanOnly: true, Handler: NotImplemented})
	if res := r.Invoke(ctx, &Call{Tool: "op"}); res.Error == nil || res.Error.Code != CodeHumanOnly {
		t.Errorf("human-only tool: %+v", res.Error)
	}
}

// TestInvokeHandlerErrors checks how handler failures become results.
//
// Handler errors become error envelopes.
func TestInvokeHandlerErrors(t *testing.T) {
	type p struct{}
	r := NewRegistry()
	errs := map[string]error{
		"coded":     action.New("ELEMENT_COVERED", "covered", "click @e31 first"),
		"cancelled": context.Canceled,
		"timeout":   context.DeadlineExceeded,
		"plain":     json.Unmarshal([]byte("{"), new(any)),
	}
	want := map[string]action.Code{"coded": "ELEMENT_COVERED", "cancelled": CodeCancelled, "timeout": CodeTimeout, "plain": CodeInternal}
	for name, err := range errs {
		r.MustRegister(&ToolSpec{Name: name, Description: "x", Params: p{}, Handler: func(context.Context, *Call) (*Result, error) {
			return nil, err
		}})
		res := r.Invoke(context.Background(), &Call{Tool: name})
		if !res.IsError() || res.Error.Code != want[name] {
			t.Errorf("%s: %+v", name, res.Error)
		}
	}
	r.MustRegister(&ToolSpec{Name: "nilresult", Description: "x", Params: p{}, Handler: func(context.Context, *Call) (*Result, error) {
		return nil, nil
	}})
	if res := r.Invoke(context.Background(), &Call{Tool: "nilresult"}); res.IsError() {
		t.Errorf("nil result should be ok: %+v", res)
	}
	r.MustRegister(&ToolSpec{Name: "inband", Description: "x", Params: p{}, Handler: func(context.Context, *Call) (*Result, error) {
		return &Result{OK: true, Error: action.New("X", "y", "")}, nil
	}})
	if res := r.Invoke(context.Background(), &Call{Tool: "inband"}); res.OK {
		t.Error("a result carrying an error must not be ok")
	}
}

// TestDestructiveActions checks action-level destructive marking.
//
// Annotations: tools that can discard state are reported as destructive.
func TestDestructiveActions(t *testing.T) {
	want := map[string]string{"session": "close", "network": "clear", "tabs": "close", "profile": "delete", "record": "delete"}
	for tool, act := range want {
		s, _ := Lookup(tool)
		if !s.DestructiveFor(act) {
			t.Errorf("%s %s should be destructive", tool, act)
		}
		if _, ok := s.MCPAnnotations()["destructiveHint"]; ok {
			t.Errorf("%s must keep the default destructiveHint (true)", tool)
		}
	}
	tabs, _ := Lookup("tabs")
	if tabs.DestructiveFor("list") || tabs.DestructiveFor("switch") {
		t.Error("tabs list/switch are not destructive")
	}
	r := NewRegistry()
	err := r.Register(&ToolSpec{Name: "x", Description: "x", Params: struct {
		A string `json:"action" jsonschema:"a" enum:"list"`
	}{}, Handler: NotImplemented, DestructiveActions: []string{"wipe"}})
	if err == nil {
		t.Error("destructive action outside the enum registered")
	}
}

// TestAliasCollisions checks that aliases never shadow tool names or each other.
//
// Names unique, including CLI aliases.
func TestAliasCollisions(t *testing.T) {
	type p struct{}
	mk := func(name string, aliases ...string) *ToolSpec {
		return &ToolSpec{Name: name, Description: "x", Params: p{}, Handler: NotImplemented, CLI: CLI{Aliases: aliases}}
	}
	r := NewRegistry()
	r.MustRegister(mk("open", "navigate"))
	for name, spec := range map[string]*ToolSpec{
		"alias equals a tool":       mk("read", "open"),
		"alias equals an alias":     mk("read", "navigate"),
		"name equals an alias":      mk("navigate"),
		"alias equals its own name": mk("read", "read"),
		"alias listed twice":        mk("read", "extract", "extract"),
		"bad alias":                 mk("read", "Extract"),
	} {
		if err := r.Register(spec); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
	if err := r.Register(mk("read", "extract")); err != nil {
		t.Errorf("valid alias rejected: %v", err)
	}
}

// TestPanicAndInternalErrors checks that handler panics and raw errors become INTERNAL results
// with a reference id, and that the cause reaches the hook only.
//
// Errors are agent-safe envelopes.
func TestPanicAndInternalErrors(t *testing.T) {
	var gotRef string
	var gotCause error
	SetInternalErrorHook(func(ref string, cause error) { gotRef, gotCause = ref, cause })
	defer SetInternalErrorHook(nil)

	r := NewRegistry()
	r.MustRegister(&ToolSpec{Name: "boom", Description: "x", Params: struct{}{}, Handler: func(context.Context, *Call) (*Result, error) {
		panic("secret-ish detail")
	}})
	res := r.Invoke(context.Background(), &Call{Tool: "boom"})
	if res.Error == nil || res.Error.Code != CodeInternal {
		t.Fatalf("panic result: %+v", res.Error)
	}
	if strings.Contains(Render(res, ModeText), "secret-ish") {
		t.Error("panic text reaches the agent")
	}
	if gotRef == "" || !strings.Contains(res.Error.Message, "ref "+gotRef) || !strings.Contains(fmt.Sprint(gotCause), "secret-ish detail") {
		t.Errorf("hook: ref=%q cause=%v message=%q", gotRef, gotCause, res.Error.Message)
	}
	if res.Error.Err == nil {
		t.Error("cause not kept in action.Error.Err")
	}
}
