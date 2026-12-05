package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Limits enforced on every registered tool. They keep the tool list small enough to fit in an
// agent's context and keep descriptions short enough to be read in full.
const (
	MaxTools          = 25
	MaxDescriptionLen = 200
)

var namePattern = regexp.MustCompile(`^[a-z]+$`)

// Registry holds tool specs in registration order. The zero value is not usable; use NewRegistry.
type Registry struct {
	mu     sync.RWMutex
	specs  []*ToolSpec
	byName map[string]*ToolSpec
	// served is set on registries returned by Bind: they list only the tools that are built.
	served bool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{byName: map[string]*ToolSpec{}} }

// defaultRegistry holds the built-in tools.
var defaultRegistry = NewRegistry()

// Default returns the registry holding the built-in tools.
func Default() *Registry { return defaultRegistry }

// Register adds a spec to the default registry. See [Registry.Register].
func Register(s *ToolSpec) error { return defaultRegistry.Register(s) }

// All returns the default registry's tools in canonical order.
func All() []*ToolSpec { return defaultRegistry.All() }

// Lookup finds a tool in the default registry.
func Lookup(name string) (*ToolSpec, bool) { return defaultRegistry.Lookup(name) }

// Invoke runs a call against the default registry. See [Registry.Invoke].
func Invoke(ctx context.Context, c *Call) *Result { return defaultRegistry.Invoke(ctx, c) }

// Register validates s, derives its JSON schema from s.Params and adds it. It fails if the name is
// invalid or taken, the description is empty or too long, a parameter lacks a description, there is
// no handler, or the registry is full.
func (r *Registry) Register(s *ToolSpec) error {
	if s == nil {
		return errors.New("tools: nil spec")
	}
	if !namePattern.MatchString(s.Name) {
		return fmt.Errorf("tools: name %q must match %s", s.Name, namePattern)
	}
	if s.Description == "" || len([]rune(s.Description)) > MaxDescriptionLen {
		return fmt.Errorf("tools: %s: description must be 1..%d chars, has %d", s.Name, MaxDescriptionLen, len([]rune(s.Description)))
	}
	if s.Handler == nil {
		return fmt.Errorf("tools: %s: no handler", s.Name)
	}
	schema, err := buildSchema(s.Params)
	if err != nil {
		return fmt.Errorf("tools: %s: %w", s.Name, err)
	}
	if missing := undescribed(schema, ""); len(missing) > 0 {
		return fmt.Errorf("tools: %s: params without a description: %s", s.Name, strings.Join(missing, ", "))
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return fmt.Errorf("tools: %s: resolve schema: %w", s.Name, err)
	}
	s.schema, s.resolved = schema, resolved
	s.actions = nil
	if p := schema.Properties["action"]; p != nil {
		for _, v := range p.Enum {
			s.actions = append(s.actions, fmt.Sprint(v))
		}
	}
	s.served = nil
	if s.Served != nil {
		ss, err := servedSchemaOf(s)
		if err != nil {
			return err
		}
		s.served = ss
	}
	for _, a := range s.ReadOnlyActions {
		if !slices.Contains(s.actions, a) {
			return fmt.Errorf("tools: %s: read-only action %q is not in the action enum", s.Name, a)
		}
	}
	for _, a := range s.DestructiveActions {
		if !slices.Contains(s.actions, a) {
			return fmt.Errorf("tools: %s: destructive action %q is not in the action enum", s.Name, a)
		}
	}
	for _, a := range s.CLI.Aliases {
		if !namePattern.MatchString(a) || a == s.Name {
			return fmt.Errorf("tools: %s: invalid alias %q", s.Name, a)
		}
	}
	for _, p := range s.CLI.Positionals {
		if _, ok := schema.Properties[p]; !ok {
			return fmt.Errorf("tools: %s: positional %q is not a parameter", s.Name, p)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.byName[s.Name]; dup {
		return fmt.Errorf("tools: %s registered twice", s.Name)
	}
	taken := map[string]string{}
	for _, o := range r.specs {
		taken[o.Name] = o.Name
		for _, a := range o.CLI.Aliases {
			taken[a] = o.Name
		}
	}
	if owner, ok := taken[s.Name]; ok {
		return fmt.Errorf("tools: %s: name is already an alias of %s", s.Name, owner)
	}
	for i, a := range s.CLI.Aliases {
		if owner, ok := taken[a]; ok {
			return fmt.Errorf("tools: %s: alias %q is already used by %s", s.Name, a, owner)
		}
		if slices.Contains(s.CLI.Aliases[:i], a) {
			return fmt.Errorf("tools: %s: alias %q listed twice", s.Name, a)
		}
	}
	if len(r.specs) >= MaxTools {
		return fmt.Errorf("tools: cannot register %s: the limit is %d tools", s.Name, MaxTools)
	}
	r.specs = append(r.specs, s)
	r.byName[s.Name] = s
	return nil
}

// servedSchemaOf builds the schema of a tool's Served params, which must describe every
// parameter and offer only actions of the full schema.
func servedSchemaOf(s *ToolSpec) (*servedSchema, error) {
	if !s.Planned {
		return nil, fmt.Errorf("tools: %s: Served is only for planned tools", s.Name)
	}
	if d := s.ServedDescription; len([]rune(d)) > MaxDescriptionLen {
		return nil, fmt.Errorf("tools: %s: served description must be at most %d chars", s.Name, MaxDescriptionLen)
	}
	schema, err := buildSchema(s.Served)
	if err != nil {
		return nil, fmt.Errorf("tools: %s served: %w", s.Name, err)
	}
	if missing := undescribed(schema, ""); len(missing) > 0 {
		return nil, fmt.Errorf("tools: %s served: params without a description: %s", s.Name, strings.Join(missing, ", "))
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("tools: %s served: resolve schema: %w", s.Name, err)
	}
	out := &servedSchema{schema: schema, resolved: resolved}
	if p := schema.Properties["action"]; p != nil {
		for _, v := range p.Enum {
			a := fmt.Sprint(v)
			if !slices.Contains(s.actions, a) {
				return nil, fmt.Errorf("tools: %s served: action %q is not in the full action enum", s.Name, a)
			}
			out.actions = append(out.actions, a)
		}
	}
	return out, nil
}

// MustRegister is Register that panics on error. Use it for built-in tools.
func (r *Registry) MustRegister(s *ToolSpec) {
	if err := r.Register(s); err != nil {
		panic(err)
	}
}

// All returns the registered tools in registration order.
func (r *Registry) All() []*ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.specs)
}

// Listed returns the tools a client is shown: all of them in the catalog, and in a served
// registry (see [Registry.Bind]) only the tools that are built.
func (r *Registry) Listed() []*ToolSpec {
	all := r.All()
	if !r.served {
		return all
	}
	out := all[:0]
	for _, s := range all {
		if !s.Planned {
			out = append(out, s)
		}
	}
	return out
}

// Lookup finds a tool by name or CLI alias.
func (r *Registry) Lookup(name string) (*ToolSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if s, ok := r.byName[name]; ok {
		return s, true
	}
	for _, s := range r.specs {
		if slices.Contains(s.CLI.Aliases, name) {
			return s, true
		}
	}
	return nil, false
}

// Names returns the registered tool names in registration order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, len(r.specs))
	for i, s := range r.specs {
		names[i] = s.Name
	}
	return names
}

// Invoke validates the call's arguments against the tool's schema and runs its handler. It always
// returns a Result; failures carry Result.Error.
func (r *Registry) Invoke(ctx context.Context, c *Call) *Result {
	spec, ok := r.Lookup(c.Tool)
	if !ok {
		hint := "available tools: " + strings.Join(r.Names(), ", ")
		if near := closest(c.Tool, r.Names()); near != "" {
			hint = fmt.Sprintf("did you mean %s? ", near) + hint
		}
		return ErrorResult(action.New(CodeUnknownTool, fmt.Sprintf("no tool named %q", c.Tool), hint))
	}
	if spec.HumanOnly {
		return ErrorResult(action.New(CodeHumanOnly, spec.Name+" is for a human operator only",
			"ask the user to run `reya-browser "+spec.Name+"` in a terminal"))
	}
	if err := spec.Validate(c.Args); err != nil {
		return ErrorResult(err)
	}
	return runHandler(ctx, spec, c)
}

// runHandler calls the handler, turning errors and panics into failed results.
func runHandler(ctx context.Context, spec *ToolSpec, c *Call) (res *Result) {
	defer func() {
		if p := recover(); p != nil {
			res = ErrorResult(fmt.Errorf("panic in %s handler: %v\n%s", spec.Name, p, debug.Stack()))
		}
	}()
	res, err := spec.Handler(ctx, c)
	if err != nil {
		return ErrorResult(err)
	}
	if res == nil {
		res = &Result{OK: true}
	}
	if res.Error != nil {
		res.OK = false
	}
	return res
}

// Bind returns a new registry holding the same tools in the same order, where every tool named in
// handlers runs that handler. Tools left out keep their current handler. Schemas, rules and
// examples are shared with r; neither registry may be changed afterwards through the specs. The
// result is a served registry: its lists leave out Planned tools.
func (r *Registry) Bind(handlers map[string]Handler) (*Registry, error) {
	out := NewRegistry()
	out.served = true
	used := 0
	for _, s := range r.All() {
		c := *s
		if h, ok := handlers[s.Name]; ok {
			if h == nil {
				return nil, fmt.Errorf("tools: nil handler for %s", s.Name)
			}
			c.Handler = h
			used++
			if ss := s.served; ss != nil {
				// The built part of a planned tool is served on its own schema.
				c.full = s
				if s.full != nil {
					c.full = s.full // binding a served registry again
				}
				c.schema, c.resolved, c.actions, c.Planned = ss.schema, ss.resolved, ss.actions, false
				if s.ServedDescription != "" {
					c.Description = s.ServedDescription
				}
			}
		}
		out.specs = append(out.specs, &c)
		out.byName[c.Name] = &c
	}
	if used != len(handlers) {
		var unknown []string
		for name := range handlers {
			if _, ok := out.byName[name]; !ok {
				unknown = append(unknown, name)
			}
		}
		sort.Strings(unknown)
		return nil, fmt.Errorf("tools: handlers for unknown tools: %s", strings.Join(unknown, ", "))
	}
	return out, nil
}

// NotImplementedWith returns a handler that reports the tool as not built yet, with a hint that
// says what to do instead.
func NotImplementedWith(hint string) Handler {
	return func(_ context.Context, c *Call) (*Result, error) {
		return nil, action.New(CodeNotImplemented, c.Tool+" is not implemented in this build", hint)
	}
}

// NotImplemented is the handler for tools whose behavior is not built yet.
func NotImplemented(_ context.Context, c *Call) (*Result, error) {
	return nil, action.New(CodeNotImplemented, c.Tool+" is not implemented in this build",
		"use another tool, or update reya-browser")
}

// ---- schema generation ----

// buildSchema derives a strict JSON schema from a parameter struct. Every struct becomes an object
// with additionalProperties:false; `jsonschema` tags become descriptions; `enum:"a,b"` tags become
// enums (applied to the element type for slices and maps); nullability from pointers and slices is
// dropped, because absent and null mean the same thing for tool arguments and it saves tokens.
func buildSchema(params any) (*jsonschema.Schema, error) {
	t := reflect.TypeOf(params)
	if t == nil {
		return nil, errors.New("params must be a struct, got nil")
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("params must be a struct, got %s", t)
	}
	overrides := typeSchemas()
	s, err := jsonschema.ForType(t, &jsonschema.ForOptions{TypeSchemas: overrides})
	if err != nil {
		return nil, err
	}
	if err := applyTags(t, s, overrides); err != nil {
		return nil, err
	}
	normalize(s)
	return s, nil
}

func applyTags(t reflect.Type, s *jsonschema.Schema, overrides map[reflect.Type]*jsonschema.Schema) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if s == nil || overrides[t] != nil {
		return nil
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		return applyTags(t.Elem(), s.Items, overrides)
	case reflect.Map:
		return applyTags(t.Elem(), s.AdditionalProperties, overrides)
	case reflect.Struct:
	default:
		return nil
	}
	for _, f := range reflect.VisibleFields(t) {
		if f.Anonymous || !f.IsExported() {
			continue
		}
		name := jsonName(f)
		if name == "" {
			continue
		}
		ps := s.Properties[name]
		if ps == nil {
			continue
		}
		if tag, ok := f.Tag.Lookup("enum"); ok {
			target := ps
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			switch ft.Kind() {
			case reflect.Slice, reflect.Array:
				target = ps.Items
			case reflect.Map:
				target = ps.AdditionalProperties
			}
			if target == nil {
				return fmt.Errorf("enum tag on %s: no element schema", name)
			}
			for v := range strings.SplitSeq(tag, ",") {
				target.Enum = append(target.Enum, v)
			}
		}
		if err := applyBounds(f, ps); err != nil {
			return err
		}
		if err := applyTags(f.Type, ps, overrides); err != nil {
			return err
		}
	}
	return nil
}

// applyBounds turns `min:"1" max:"50"` tags into minimum/maximum for numbers and minItems/maxItems
// for lists.
func applyBounds(f reflect.StructField, ps *jsonschema.Schema) error {
	ft := f.Type
	for ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	for _, tag := range []string{"min", "max"} {
		raw, ok := f.Tag.Lookup(tag)
		if !ok {
			continue
		}
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return fmt.Errorf("field %s: bad %s tag %q", f.Name, tag, raw)
		}
		switch {
		case ft.Kind() == reflect.Slice && tag == "min":
			ps.MinItems = jsonschema.Ptr(int(n))
		case ft.Kind() == reflect.Slice:
			ps.MaxItems = jsonschema.Ptr(int(n))
		case tag == "min":
			ps.Minimum = jsonschema.Ptr(n)
		default:
			ps.Maximum = jsonschema.Ptr(n)
		}
	}
	return nil
}

func jsonName(f reflect.StructField) string {
	tag := f.Tag.Get("json")
	if tag == "-" {
		return ""
	}
	if name, _, _ := strings.Cut(tag, ","); name != "" {
		return name
	}
	return f.Name
}

// normalize removes "null" from type unions, walking the whole schema.
func normalize(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if len(s.Types) > 0 {
		s.Types = slices.DeleteFunc(s.Types, func(t string) bool { return t == "null" })
		if len(s.Types) == 1 {
			s.Type, s.Types = s.Types[0], nil
		}
	}
	if ap := s.AdditionalProperties; ap != nil && isTrueSchema(ap) {
		s.AdditionalProperties = nil // any value is allowed by default
	}
	normalize(s.Items)
	normalize(s.AdditionalProperties)
	for _, p := range s.Properties {
		normalize(p)
	}
}

// isTrueSchema reports whether s accepts every value (an empty schema).
func isTrueSchema(s *jsonschema.Schema) bool {
	b, err := json.Marshal(s)
	return err == nil && (string(b) == "true" || string(b) == "{}")
}

// undescribed lists properties (as dotted paths) that have no description.
func undescribed(s *jsonschema.Schema, prefix string) []string {
	var out []string
	for _, name := range sortedKeys(s.Properties) {
		p := s.Properties[name]
		path := prefix + name
		if strings.TrimSpace(p.Description) == "" {
			out = append(out, path)
		}
		out = append(out, undescribed(p, path+".")...)
		if p.Items != nil {
			out = append(out, undescribed(p.Items, path+"[].")...)
		}
		if p.AdditionalProperties != nil {
			out = append(out, undescribed(p.AdditionalProperties, path+"{}.")...)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- tool list ----

// MCPTool is the JSON form of one tool in an MCP tools/list response.
type MCPTool struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	InputSchema *jsonschema.Schema `json:"inputSchema"`
	Annotations map[string]bool    `json:"annotations,omitempty"`
}

// MCPAnnotations returns the tool's MCP annotation hints, omitting values equal to the protocol's
// defaults (readOnly=false, destructive=true, idempotent=false). A tool with any destructive action
// keeps the default destructiveHint (true). openWorldHint is left at its
// default (true) for every tool: claiming more reach than a tool has is harmless, and leaving it
// out keeps the tool list small.
func (s *ToolSpec) MCPAnnotations() map[string]bool {
	m := map[string]bool{}
	a := s.Annotations
	if a.ReadOnly {
		m["readOnlyHint"] = true
	} else {
		if !a.Destructive && len(s.DestructiveActions) == 0 {
			m["destructiveHint"] = false
		}
		if a.Idempotent {
			m["idempotentHint"] = true
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// MCPTools returns the tools as an MCP tools/list would describe them.
func (r *Registry) MCPTools() []MCPTool {
	specs := r.Listed()
	out := make([]MCPTool, len(specs))
	for i, s := range specs {
		out[i] = MCPTool{
			Name:        s.Name,
			Description: s.Description,
			InputSchema: s.schema,
			Annotations: s.MCPAnnotations(),
		}
	}
	return out
}

// ToolsListJSON returns the compact JSON of an MCP tools/list result: {"tools":[…]}.
func (r *Registry) ToolsListJSON() ([]byte, error) {
	b, err := json.Marshal(struct {
		Tools []MCPTool `json:"tools"`
	}{r.MCPTools()})
	if err != nil {
		return nil, err
	}
	return unescapeHTML(b), nil
}

// unescapeHTML undoes encoding/json's HTML escaping of <, > and & inside strings. The schema
// library marshals with escaping on; the escapes cost tokens and make <secret>NAME</secret>
// hard to read for a model.
func unescapeHTML(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' && i+1 < len(b) {
			if b[i+1] == 'u' && i+5 < len(b) {
				switch string(b[i+2 : i+6]) {
				case "003c":
					out = append(out, '<')
					i += 5
					continue
				case "003e":
					out = append(out, '>')
					i += 5
					continue
				case "0026":
					out = append(out, '&')
					i += 5
					continue
				}
			}
			out = append(out, b[i], b[i+1]) // keep any other escape, including \\, intact
			i++
			continue
		}
		out = append(out, b[i])
	}
	return out
}
