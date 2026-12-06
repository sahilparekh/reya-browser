package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// maxProblems caps how many problems one INVALID_PARAMS message lists.
const maxProblems = 20

// Validate checks raw JSON arguments against the tool's schema and its Check rules. It reports
// unknown keys (with a suggestion for likely typos), missing required keys, wrong types, values
// outside an enum or a range, and per-action requirements, as one INVALID_PARAMS error. An action
// reserved for humans yields HUMAN_ONLY.
func (s *ToolSpec) Validate(args json.RawMessage) error {
	if s.schema == nil {
		return action.New(CodeInternal, s.Name+" is not registered", "")
	}
	obj, err := parseArgs(args)
	if err != nil {
		var ae *action.Error
		if errors.As(err, &ae) {
			return ae
		}
		return action.Wrap(err, CodeInvalidParams, err.Error(), "send one JSON object, e.g. "+s.firstExampleArgs())
	}
	if a, ok := obj["action"].(string); ok && slices.Contains(s.HumanActions, a) {
		return action.New(CodeHumanOnly, fmt.Sprintf("%s %s is for a human operator only", s.Name, a),
			fmt.Sprintf("ask the user to run `reya-browser %s %s` in a terminal", s.Name, a))
	}
	err = s.validateObject(obj, "")
	if err != nil && s.full != nil && action.CodeOf(err) == CodeInvalidParams {
		// Valid for the whole tool, but asks for a part that is not built.
		if full, ferr := parseArgs(args); ferr == nil && s.full.validateObject(full, "") == nil {
			what := s.Name
			if a, ok := full["action"].(string); ok && a != "" {
				what += " " + a
			}
			return action.New(CodeNotImplemented, what+" is not implemented in this build",
				"available: "+strings.Join(s.actions, ", "))
		}
	}
	return err
}

// CheckMembers refuses arguments in which an object names a member twice, at any depth (a batch
// step's args, a fill's fields). JSON leaves the meaning of a repeated name open and readers
// differ: a generic decode keeps the last value, a typed decode keeps an earlier one when the
// last is null. A check that read the arguments one way and a tool that read them the other way
// would not be looking at the same call, so such arguments are refused where they come in,
// before anything else reads them. Names are compared as encoding/json decodes them, so "a" and
// "a" are the same name. Text that is not JSON is left to the caller's own decoding to
// report.
//
// It is one pass over the bytes that allocates only for names written with escapes and for
// objects with many members: arguments can be large (a batch of many steps), and every transport
// runs this before anything else.
func CheckMembers(args json.RawMessage) error {
	var c memberScan
	return c.scan(args)
}

// manyMembers is how many names an object holds before they are kept in a map rather than
// searched one by one.
const manyMembers = 16

// memberFrame is one open object or array.
type memberFrame struct {
	obj     bool
	wantKey bool     // object: the next string is a member name
	key     []byte   // object: the current member's name
	n       int      // array: elements started
	names   [][]byte // object: the names so far
	set     map[string]struct{}
}

type memberScan struct {
	stack []memberFrame
}

func (c *memberScan) scan(b []byte) error {
	for i := 0; i < len(b); {
		switch ch := b[i]; ch {
		case ' ', '\t', '\n', '\r', ':':
			i++
		case ',':
			if top := c.top(); top != nil && top.obj {
				top.wantKey = true
			}
			i++
		case '{', '[':
			c.value()
			c.push(ch == '{')
			i++
		case '}', ']':
			if len(c.stack) > 0 {
				c.stack = c.stack[:len(c.stack)-1]
			}
			i++
		case '"':
			end, escaped, ascii := stringEnd(b, i)
			if end < 0 {
				return nil // unterminated: not JSON
			}
			top := c.top()
			if top == nil || !top.obj || !top.wantKey {
				c.value()
				i = end + 1
				continue
			}
			name := b[i+1 : end]
			if escaped || (!ascii && !utf8.Valid(name)) {
				// Decode the name exactly as encoding/json does (escapes, surrogate pairs, and
				// U+FFFD for invalid UTF-8 or a lone surrogate).
				var s string
				if json.Unmarshal(b[i:end+1], &s) != nil {
					return nil
				}
				name = []byte(s)
			}
			if top.seen(name) {
				return c.twice(name)
			}
			top.key, top.wantKey = name, false
			i = end + 1
		default:
			// A number or a literal; anything else is not JSON, which the decoder reports.
			c.value()
			for i < len(b) && !isDelim(b[i]) {
				i++
			}
		}
	}
	return nil
}

func isDelim(ch byte) bool {
	switch ch {
	case ' ', '\t', '\n', '\r', ',', ':', '{', '}', '[', ']', '"':
		return true
	}
	return false
}

// stringEnd returns the index of the quote that closes the string opening at b[i], or -1, and
// whether the string holds an escape or a byte outside ASCII.
func stringEnd(b []byte, i int) (end int, escaped, ascii bool) {
	ascii = true
	for j := i + 1; j < len(b); j++ {
		switch ch := b[j]; {
		case ch == '"':
			return j, escaped, ascii
		case ch == '\\':
			escaped = true
			j++
		case ch >= utf8.RuneSelf:
			ascii = false
		}
	}
	return -1, escaped, ascii
}

func (c *memberScan) top() *memberFrame {
	if len(c.stack) == 0 {
		return nil
	}
	return &c.stack[len(c.stack)-1]
}

// value notes that a value starts in the innermost open frame.
func (c *memberScan) value() {
	if top := c.top(); top != nil && !top.obj {
		top.n++
	}
}

// push opens an object or array, reusing the storage of a closed frame at the same depth.
func (c *memberScan) push(obj bool) {
	if len(c.stack) < cap(c.stack) {
		c.stack = c.stack[:len(c.stack)+1]
		f := &c.stack[len(c.stack)-1]
		*f = memberFrame{obj: obj, wantKey: obj, names: f.names[:0]}
		return
	}
	c.stack = append(c.stack, memberFrame{obj: obj, wantKey: obj})
}

// seen reports whether the object already has a member named name, and records it.
func (f *memberFrame) seen(name []byte) bool {
	if f.set != nil {
		if _, ok := f.set[string(name)]; ok {
			return true
		}
		f.set[string(name)] = struct{}{}
		return false
	}
	for _, n := range f.names {
		if bytes.Equal(n, name) {
			return true
		}
	}
	f.names = append(f.names, name)
	if len(f.names) > manyMembers {
		f.set = make(map[string]struct{}, 2*len(f.names))
		for _, n := range f.names {
			f.set[string(n)] = struct{}{}
		}
	}
	return false
}

// twice is the error for a name the innermost object already has, naming where it sits.
func (c *memberScan) twice(name []byte) error {
	var b strings.Builder
	for i := 1; i < len(c.stack); i++ {
		parent := &c.stack[i-1]
		if parent.obj {
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.Write(parent.key)
		} else {
			b.WriteString("[" + strconv.Itoa(parent.n-1) + "]")
		}
	}
	if b.Len() > 0 {
		b.WriteByte('.')
	}
	k := string(name)
	if r := []rune(k); len(r) > 60 {
		k = string(r[:60])
	}
	b.WriteString(k)
	return action.New(CodeInvalidParams, fmt.Sprintf("the param %q is given twice", b.String()),
		"give each param once: a repeated name has no single meaning, so the call is refused")
}

// parseArgs decodes the argument object. Empty input and null mean {}. A member named twice is
// refused (see CheckMembers).
func parseArgs(args json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]any{}, nil
	}
	if err := CheckMembers(trimmed); err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return nil, errors.New("arguments are not valid JSON: " + err.Error())
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("arguments must be a JSON object")
	}
	return obj, nil
}

// validateObject validates an already decoded argument object. prefix names where the object sits
// when it is nested in another call (e.g. "steps[2].args" inside batch).
func (s *ToolSpec) validateObject(obj map[string]any, prefix string) error {
	dropNulls(obj)
	var problems []string
	checkValue(s.schema, obj, prefix, &problems)
	if len(problems) == 0 {
		if err := s.resolved.Validate(obj); err != nil {
			problems = append(problems, at(prefix)+": "+err.Error())
		}
	}
	if len(problems) == 0 && s.Check != nil {
		if err := s.Check(obj); err != nil {
			var ae *action.Error
			if !errors.As(err, &ae) {
				ae = action.New(CodeInvalidParams, err.Error(), "")
			}
			msg := ae.Message
			if prefix != "" {
				msg = prefix + ": " + msg
			}
			hint := ae.Hint
			if hint == "" {
				hint = "valid params for " + s.Name + ": " + strings.Join(s.paramNames(), ", ")
			}
			return action.New(CodeInvalidParams, msg, hint)
		}
	}
	if len(problems) == 0 {
		return nil
	}
	if len(problems) > maxProblems {
		problems = append(problems[:maxProblems], fmt.Sprintf("and %d more problems", len(problems)-maxProblems))
	}
	return action.New(CodeInvalidParams, strings.Join(problems, "; "),
		"valid params for "+s.Name+": "+strings.Join(s.paramNames(), ", "))
}

// MissingParam is the error a Check function returns when a parameter that the call needs is
// absent, e.g. MissingParam("keys", "press") → `missing param "keys" (needed for press)`.
func MissingParam(param, neededFor string) error {
	msg := fmt.Sprintf("missing param %q", param)
	if neededFor != "" {
		msg += " (needed for " + neededFor + ")"
	}
	return action.New(CodeInvalidParams, msg, fmt.Sprintf("add %q to the arguments", param))
}

// actionNeeds returns a Check that requires params per `action` value.
func actionNeeds(rules map[string][]string) func(map[string]any) error {
	return func(args map[string]any) error {
		a, _ := args["action"].(string)
		for _, p := range rules[a] {
			if _, ok := args[p]; !ok {
				return MissingParam(p, a)
			}
		}
		return nil
	}
}

func (s *ToolSpec) paramNames() []string {
	if len(s.schema.PropertyOrder) > 0 {
		return s.schema.PropertyOrder
	}
	return sortedKeys(s.schema.Properties)
}

func (s *ToolSpec) firstExampleArgs() string {
	if len(s.Examples) > 0 && s.Examples[0].Args != "" {
		return s.Examples[0].Args
	}
	return "{}"
}

func at(path string) string {
	if path == "" {
		return "arguments"
	}
	return path
}

func checkValue(s *jsonschema.Schema, v any, path string, problems *[]string) {
	if s == nil || len(*problems) > maxProblems {
		return
	}
	if !typeMatches(s, v) {
		*problems = append(*problems, fmt.Sprintf("%s must be %s", at(path), typeWord(s)))
		return
	}
	if len(s.Enum) > 0 && !slices.ContainsFunc(s.Enum, func(e any) bool { return e == v }) {
		allowed := make([]string, len(s.Enum))
		for i, e := range s.Enum {
			allowed[i] = fmt.Sprint(e)
		}
		msg := fmt.Sprintf("%s: %q is not one of %s", at(path), fmt.Sprint(v), strings.Join(allowed, "|"))
		if str, ok := v.(string); ok {
			if near := closest(str, allowed); near != "" {
				msg += fmt.Sprintf(" (did you mean %s?)", near)
			}
		}
		*problems = append(*problems, msg)
		return
	}
	switch x := v.(type) {
	case float64:
		if s.Minimum != nil && x < *s.Minimum {
			*problems = append(*problems, fmt.Sprintf("%s: %v is below the minimum %v", at(path), x, *s.Minimum))
		}
		if s.Maximum != nil && x > *s.Maximum {
			*problems = append(*problems, fmt.Sprintf("%s: %v is above the maximum %v", at(path), x, *s.Maximum))
		}
	case map[string]any:
		strict := s.AdditionalProperties != nil && s.AdditionalProperties.Not != nil
		for _, k := range sortedKeys(x) {
			ps, known := s.Properties[k]
			child := joinPath(path, k)
			switch {
			case known:
				checkValue(ps, x[k], child, problems)
			case strict:
				msg := fmt.Sprintf("unknown param %q", child)
				if near := closest(k, sortedKeys(s.Properties)); near != "" {
					msg += fmt.Sprintf(" (did you mean %s?)", joinPath(path, near))
				}
				*problems = append(*problems, msg)
			default:
				checkValue(s.AdditionalProperties, x[k], child, problems)
			}
		}
		for _, req := range s.Required {
			if _, ok := x[req]; !ok {
				*problems = append(*problems, fmt.Sprintf("missing required param %q", joinPath(path, req)))
			}
		}
	case []any:
		if s.MinItems != nil && len(x) < *s.MinItems {
			*problems = append(*problems, fmt.Sprintf("%s needs at least %d items, has %d", at(path), *s.MinItems, len(x)))
			return
		}
		if s.MaxItems != nil && len(x) > *s.MaxItems {
			*problems = append(*problems, fmt.Sprintf("%s allows at most %d items, has %d", at(path), *s.MaxItems, len(x)))
			return
		}
		for i, it := range x {
			checkValue(s.Items, it, fmt.Sprintf("%s[%d]", at(path), i), problems)
		}
	}
}

// dropNulls removes null members from objects, recursively: some clients send null for optional
// params they don't use, which means the same as leaving them out.
func dropNulls(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if e == nil {
				delete(x, k)
				continue
			}
			dropNulls(e)
		}
	case []any:
		for _, e := range x {
			dropNulls(e)
		}
	}
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func schemaTypes(s *jsonschema.Schema) []string {
	if s.Type != "" {
		return []string{s.Type}
	}
	return s.Types
}

func typeMatches(s *jsonschema.Schema, v any) bool {
	types := schemaTypes(s)
	if len(types) == 0 {
		return true
	}
	for _, t := range types {
		switch x := v.(type) {
		case string:
			if t == "string" {
				return true
			}
		case bool:
			if t == "boolean" {
				return true
			}
		case float64:
			if t == "number" || (t == "integer" && isIntegral(x)) {
				return true
			}
		case []any:
			if t == "array" {
				return true
			}
		case map[string]any:
			if t == "object" {
				return true
			}
		}
	}
	return false
}

// isIntegral reports whether f is a whole number that an int64 holds exactly.
func isIntegral(f float64) bool {
	return f == math.Trunc(f) && math.Abs(f) <= 1<<53
}

func typeWord(s *jsonschema.Schema) string {
	words := make([]string, 0, 3)
	for _, t := range schemaTypes(s) {
		switch t {
		case "string":
			words = append(words, "a string")
		case "boolean":
			words = append(words, "true or false")
		case "integer":
			words = append(words, "an integer")
		case "number":
			words = append(words, "a number")
		case "array":
			if s.Items != nil && s.Items.Type == "string" {
				words = append(words, "a list of strings")
			} else {
				words = append(words, "a list")
			}
		case "object":
			words = append(words, "an object")
		}
	}
	return strings.Join(words, " or ")
}

// ---- typed decoding ----

var decodeSchemas sync.Map // reflect.Type → *jsonschema.Schema

// Decode unmarshals tool arguments into the parameter struct T, rejecting unknown keys. It accepts
// what [ToolSpec.Validate] accepts: integral numbers written as 3000.0 or 3e3 decode into integer
// fields. Call it in a handler after validation (which [Registry.Invoke] does).
func Decode[T any](args json.RawMessage) (T, error) {
	var v T
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return v, nil
	}
	data, err := normalizeIntegers(reflect.TypeFor[T](), trimmed)
	if err != nil {
		return v, action.Wrap(err, CodeInvalidParams, "invalid arguments: "+err.Error(), "")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, action.Wrap(err, CodeInvalidParams, "invalid arguments: "+err.Error(), "")
	}
	return v, nil
}

// normalizeIntegers rewrites numbers at integer positions of T's schema (3000.0, 3e3) as plain
// integers, leaving every other value untouched. Types without a derivable schema pass through.
func normalizeIntegers(t reflect.Type, data []byte) ([]byte, error) {
	var schema *jsonschema.Schema
	if cached, ok := decodeSchemas.Load(t); ok {
		schema = cached.(*jsonschema.Schema)
	} else {
		s, err := buildSchema(reflect.Zero(t).Interface())
		if err != nil {
			return data, nil
		}
		decodeSchemas.Store(t, s)
		schema = s
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if !intNormalize(schema, &v) {
		return data, nil
	}
	return json.Marshal(v)
}

// intNormalize rewrites integral json.Numbers where s expects an integer. It reports whether it
// changed anything.
func intNormalize(s *jsonschema.Schema, v *any) bool {
	if s == nil {
		return false
	}
	changed := false
	switch x := (*v).(type) {
	case json.Number:
		if slices.Contains(schemaTypes(s), "integer") && strings.ContainsAny(string(x), ".eE") {
			if f, err := x.Float64(); err == nil && isIntegral(f) {
				*v = json.Number(strconv.FormatInt(int64(f), 10))
				return true
			}
		}
	case map[string]any:
		for k, e := range x {
			child := s.Properties[k]
			if child == nil {
				child = s.AdditionalProperties
			}
			if intNormalize(child, &e) {
				x[k] = e
				changed = true
			}
		}
	case []any:
		for i := range x {
			if intNormalize(s.Items, &x[i]) {
				changed = true
			}
		}
	}
	return changed
}
