package main

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// served returns the tools the HTTP API serves with the default tool filter, in catalog order,
// each with the schema it is served on: the agent binds a handler to every tool that is built (or
// has a built part), so binding a stand-in to the same set gives the same list and schemas.
func served() ([]*tools.ToolSpec, error) {
	h := map[string]tools.Handler{}
	for _, s := range tools.All() {
		if s.Servable() {
			h[s.Name] = tools.NotImplemented
		}
	}
	reg, err := tools.Default().Bind(h)
	if err != nil {
		return nil, err
	}
	return reg.Listed(), nil
}

// kind is the shape of a value in a tool's parameters.
type kind int

const (
	kString kind = iota
	kInt
	kNumber
	kBool
	kAny
	kArray  // Elem
	kMap    // Elem: the values; keys are strings
	kObject // Object
	kUnion  // Union
)

// typ is a parameter type, derived from the JSON schema the service validates against.
type typ struct {
	Kind   kind
	Enum   []string // for kString: the allowed values
	Base64 bool     // for kString: bytes in base64
	Elem   *typ
	Union  []*typ
	Object *object
}

// object is a nested parameter object with a name of its own.
type object struct {
	Name   string
	Fields []field
}

// field is one property of a tool's parameters or of a nested object.
type field struct {
	Name     string // the JSON name
	Doc      string
	Required bool
	Type     *typ
	Min, Max *float64
}

// tool is one served tool, ready for the language generators.
type tool struct {
	Name, Title, Description string
	Params                   []field
	// Objects are the named nested objects its parameters use, in first-use order.
	Objects []*object
	// HasSession is true when the tool takes a session parameter: a session-bound handle can
	// fill it in.
	HasSession bool
	// Retryable is true when the service marks the tool read-only or idempotent: a client may
	// repeat a call of it that was refused for its rate.
	Retryable bool
}

// buildTool converts a served tool's schema. Its parameter struct is used only to name nested
// objects after the Go types that declare them.
func buildTool(s *tools.ToolSpec) (*tool, error) {
	sc := s.Schema()
	if sc == nil || sc.Type != "object" {
		return nil, fmt.Errorf("%s: the schema is not an object", s.Name)
	}
	t := &tool{Name: s.Name, Title: s.Title, Description: s.Description,
		Retryable: s.Annotations.ReadOnly || s.Annotations.Idempotent}
	goType := reflect.TypeOf(s.Params)
	if servedSchemaIsServedStruct(s) {
		goType = reflect.TypeOf(s.Served)
	}
	fields, err := buildFields(sc, goType, pascal(s.Name), &t.Objects)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.Name, err)
	}
	t.Params = fields
	for _, f := range fields {
		if f.Name == "session" {
			t.HasSession = true
		}
	}
	return t, nil
}

// servedSchemaIsServedStruct reports whether a tool's served schema came from its Served struct
// (a planned tool whose built part is served) rather than from Params.
func servedSchemaIsServedStruct(s *tools.ToolSpec) bool {
	return !s.Planned && s.Served != nil
}

func buildFields(sc *jsonschema.Schema, goType reflect.Type, prefix string, objs *[]*object) ([]field, error) {
	names := propertyOrder(sc)
	out := make([]field, 0, len(names))
	for _, name := range names {
		ps := sc.Properties[name]
		f := field{Name: name, Doc: strings.TrimSpace(ps.Description), Required: slices.Contains(sc.Required, name),
			Min: ps.Minimum, Max: ps.Maximum}
		if ps.MinItems != nil {
			v := float64(*ps.MinItems)
			f.Min = &v
		}
		if ps.MaxItems != nil {
			v := float64(*ps.MaxItems)
			f.Max = &v
		}
		ty, err := buildType(ps, fieldType(goType, name), prefix+pascal(name), objs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		f.Type = ty
		out = append(out, f)
	}
	return out, nil
}

// propertyOrder lists an object's properties in declaration order, then any others sorted.
func propertyOrder(sc *jsonschema.Schema) []string {
	var out []string
	for _, n := range sc.PropertyOrder {
		if _, ok := sc.Properties[n]; ok && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	var rest []string
	for n := range sc.Properties {
		if !slices.Contains(out, n) {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func buildType(ps *jsonschema.Schema, goType reflect.Type, fallbackName string, objs *[]*object) (*typ, error) {
	types := ps.Types
	if ps.Type != "" {
		types = []string{ps.Type}
	}
	if len(types) > 1 {
		u := &typ{Kind: kUnion}
		for _, one := range types {
			c := *ps
			c.Type, c.Types = one, nil
			m, err := buildType(&c, goType, fallbackName, objs)
			if err != nil {
				return nil, err
			}
			u.Union = append(u.Union, m)
		}
		return u, nil
	}
	if len(types) == 0 {
		return &typ{Kind: kAny}, nil
	}
	switch types[0] {
	case "string":
		t := &typ{Kind: kString}
		for _, v := range ps.Enum {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("a non-string enum value %v", v)
			}
			t.Enum = append(t.Enum, s)
		}
		return t, nil
	case "integer":
		return &typ{Kind: kInt}, nil
	case "number":
		return &typ{Kind: kNumber}, nil
	case "boolean":
		return &typ{Kind: kBool}, nil
	case "array":
		if ps.Items == nil {
			return &typ{Kind: kArray, Elem: &typ{Kind: kAny}}, nil
		}
		e, err := buildType(ps.Items, elemType(goType), fallbackName+"Item", objs)
		if err != nil {
			return nil, err
		}
		return &typ{Kind: kArray, Elem: e}, nil
	case "object":
		if len(ps.Properties) > 0 {
			name := fallbackName
			if g := structType(goType); g != nil && g.Name() != "" {
				name = g.Name()
			}
			for _, o := range *objs {
				if o.Name == name {
					return &typ{Kind: kObject, Object: o}, nil
				}
			}
			o := &object{Name: name}
			*objs = append(*objs, o)
			fs, err := buildFields(ps, structType(goType), name, objs)
			if err != nil {
				return nil, err
			}
			o.Fields = fs
			return &typ{Kind: kObject, Object: o}, nil
		}
		if ap := ps.AdditionalProperties; ap != nil && !isFalseSchema(ap) {
			e, err := buildType(ap, elemType(goType), fallbackName+"Value", objs)
			if err != nil {
				return nil, err
			}
			return &typ{Kind: kMap, Elem: e}, nil
		}
		return &typ{Kind: kMap, Elem: &typ{Kind: kAny}}, nil
	}
	return nil, fmt.Errorf("unsupported schema type %q", types[0])
}

func isFalseSchema(s *jsonschema.Schema) bool {
	return s.Not != nil && reflect.ValueOf(*s.Not).IsZero()
}

// fieldType finds the Go type of the struct field (promoted ones included) with this JSON name.
func fieldType(t reflect.Type, jsonName string) reflect.Type {
	t = structType(t)
	if t == nil {
		return nil
	}
	for _, f := range reflect.VisibleFields(t) {
		if f.Anonymous || !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" {
			name = f.Name
		}
		if name == jsonName {
			return f.Type
		}
	}
	return nil
}

func structType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	return t
}

func elemType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return nil
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return t.Elem()
	}
	return nil
}

// pascal turns snake_case into PascalCase.
func pascal(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if r == '_' || r == '-' || r == '.' {
			up = true
			continue
		}
		if up {
			b.WriteRune(unicode.ToUpper(r))
			up = false
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// camel turns snake_case into camelCase.
func camel(s string) string {
	p := pascal(s)
	if p == "" {
		return p
	}
	r := []rune(p)
	r[0] = unicode.ToLower(r[0])
	return string(r)
}

// rangeDoc describes a field's bounds, or "".
func rangeDoc(f field) string {
	num := func(p *float64) string { return strings.TrimSuffix(fmt.Sprintf("%g", *p), ".0") }
	unit := ""
	if f.Type.Kind == kArray {
		unit = " items"
	}
	switch {
	case f.Min != nil && f.Max != nil:
		return fmt.Sprintf("%s..%s%s", num(f.Min), num(f.Max), unit)
	case f.Min != nil:
		return fmt.Sprintf("at least %s%s", num(f.Min), unit)
	case f.Max != nil:
		return fmt.Sprintf("at most %s%s", num(f.Max), unit)
	}
	return ""
}

// fieldDoc is a field's description with its bounds.
func fieldDoc(f field) string {
	d := f.Doc
	if r := rangeDoc(f); r != "" {
		d += " (" + r + ")"
	}
	return d
}

// identRE is what every name the generators write into code unquoted must match: tool,
// parameter, object, field and error-code names. Anything else stops generation.
var identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// clientMethods are the hand-written methods of the clients and session handles (snake_case for
// Python, camelCase for TypeScript): a tool with such a name would shadow one.
var clientMethods = []string{"connect", "ping", "close", "call", "use_session", "list_tools", "version",
	"stream_events", "create_session", "info", "release", "renew", "id", "whoami"}

// checkNames refuses a spec with a name that cannot be written into code as it is.
func checkNames(sp *spec) error {
	bad := func(what, name string) error {
		return fmt.Errorf("%s %q is not an identifier ([A-Za-z_][A-Za-z0-9_]*); the generators write names into code unquoted", what, name)
	}
	seen := map[*object]bool{}
	var checkObject func(o *object) error
	var checkType func(t *typ) error
	checkType = func(t *typ) error {
		if t == nil {
			return nil
		}
		if t.Object != nil {
			if err := checkObject(t.Object); err != nil {
				return err
			}
		}
		if err := checkType(t.Elem); err != nil {
			return err
		}
		for _, u := range t.Union {
			if err := checkType(u); err != nil {
				return err
			}
		}
		return nil
	}
	checkFields := func(owner string, fs []field) error {
		for _, f := range fs {
			if !identRE.MatchString(f.Name) {
				return bad(owner+" field", f.Name)
			}
			if err := checkType(f.Type); err != nil {
				return err
			}
		}
		return nil
	}
	checkObject = func(o *object) error {
		if seen[o] {
			return nil
		}
		seen[o] = true
		if !identRE.MatchString(o.Name) {
			return bad("object", o.Name)
		}
		if slices.Contains(pyKeywords, o.Name) {
			return fmt.Errorf("object %q is a Python keyword", o.Name)
		}
		return checkFields(o.Name, o.Fields)
	}
	for _, t := range sp.Tools {
		if !identRE.MatchString(t.Name) {
			return bad("tool", t.Name)
		}
		if slices.Contains(clientMethods, t.Name) || slices.Contains(clientMethods, camel(t.Name)) {
			return fmt.Errorf("tool %q would shadow a method of the client", t.Name)
		}
		for _, o := range t.Objects {
			if err := checkObject(o); err != nil {
				return err
			}
		}
		if err := checkFields(t.Name, t.Params); err != nil {
			return err
		}
	}
	for _, o := range sp.Envelope {
		if err := checkObject(o); err != nil {
			return err
		}
	}
	for _, c := range sp.Codes {
		if !identRE.MatchString(c.Code) {
			return bad("error code", c.Code)
		}
	}
	return nil
}
