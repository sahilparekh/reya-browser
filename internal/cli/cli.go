// Package cli turns command lines into tool calls: `reya-browser <tool> [positional …] [--flag
// value …]`. Everything is derived from the tool registry: each schema property is a flag
// (--snake_case or --kebab-case), the registry names each tool's positional parameters, objects
// and arrays take inline JSON, @file.json or - (stdin), and --args passes a whole argument
// object as JSON.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Options are the command line settings that are not tool arguments.
type Options struct {
	// JSON prints the result envelope instead of the text rendering.
	JSON bool
	// Help asks for the tool's usage.
	Help bool
	// Headless is set by --headless or --headed on a tool that has no headless parameter of its
	// own: it picks how a session this command starts is shown.
	Headless *bool
}

// UsageError is a malformed command line (exit code 2).
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

func usagef(format string, a ...any) error { return &UsageError{Msg: fmt.Sprintf(format, a...)} }

// Lookup finds a tool by name or alias.
func Lookup(r *tools.Registry, name string) (*tools.ToolSpec, bool) {
	if s, ok := r.Lookup(name); ok {
		return s, true
	}
	for _, s := range r.All() {
		for _, a := range s.CLI.Aliases {
			if a == name {
				return s, true
			}
		}
	}
	return nil, false
}

// Parse turns the words after the tool name into the tool's argument object. stdin is read for
// a value of "-".
func Parse(spec *tools.ToolSpec, words []string, stdin io.Reader) (json.RawMessage, Options, error) {
	var o Options
	props := map[string]*jsonschema.Schema{}
	if s := spec.Schema(); s != nil {
		props = s.Properties
	}
	args := map[string]any{}
	fromFlag := map[string]bool{} // keys set by a flag (not by --args)
	var positional []string
	stdinUsed := false
	// read resolves "-" (stdin) for any value and @file for JSON values (objects and lists).
	// Text read from stdin for a parameter that takes text loses one trailing newline, the one
	// echo and printf add: typing it would press Enter.
	read := func(v string, ps *jsonschema.Schema) (string, error) {
		switch {
		case v == "-":
			if stdinUsed || stdin == nil {
				return "", usagef("only one value can be read from stdin")
			}
			stdinUsed = true
			b, err := io.ReadAll(io.LimitReader(stdin, 16<<20))
			if err == nil && slices.Contains(types(ps), "string") {
				b = trimOneNewline(b)
			}
			return string(b), err
		case structured(ps) && strings.HasPrefix(v, "@") && len(v) > 1:
			b, err := os.ReadFile(v[1:])
			if err != nil {
				return "", usagef("cannot read %s: %v", v[1:], err)
			}
			return string(b), nil
		}
		return v, nil
	}
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			positional = append(positional, words[i+1:]...)
			break
		}
		if !strings.HasPrefix(w, "-") || w == "-" || isNumber(w) {
			positional = append(positional, w)
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(w, "-"), "=")
		key := strings.ReplaceAll(name, "-", "_")
		switch key {
		case "h", "help":
			o.Help = true
			continue
		case "json":
			o.JSON = true
			continue
		case "args":
			if !hasVal {
				if i+1 >= len(words) {
					return nil, o, usagef("--args needs a JSON object")
				}
				i++
				val = words[i]
			}
			raw, err := read(val, &jsonschema.Schema{Type: "object"})
			if err != nil {
				return nil, o, err
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				return nil, o, usagef("--args must be a JSON object: %v", err)
			}
			for k, v := range m {
				if !fromFlag[k] {
					args[k] = v
				}
			}
			continue
		}
		if _, own := props["headless"]; !own && (key == "headless" || key == "headed") {
			b := true
			if hasVal {
				var err error
				if b, err = strconv.ParseBool(val); err != nil {
					return nil, o, usagef("--%s: expected true or false", name)
				}
			} else if i+1 < len(words) && (words[i+1] == "true" || words[i+1] == "false") {
				i++
				b = words[i] == "true"
			}
			if key == "headed" {
				b = !b
			}
			if o.Headless != nil && *o.Headless != b {
				return nil, o, usagef("--headless and --headed contradict each other")
			}
			o.Headless = &b
			continue
		}
		negate := false
		if key == "headed" {
			if _, own := props["headless"]; own {
				key, negate = "headless", true
			}
		}
		ps, ok := props[key]
		if !ok {
			return nil, o, usagef("%s has no flag --%s%s", spec.Name, name, suggest(key, props))
		}
		if isBool(ps) && !hasVal {
			if i+1 < len(words) && (words[i+1] == "true" || words[i+1] == "false") {
				i++
				val = words[i]
			} else {
				val = "true"
			}
			hasVal = true
		}
		if !hasVal {
			if i+1 >= len(words) {
				return nil, o, usagef("--%s needs a value", name)
			}
			i++
			val = words[i]
		}
		raw, err := read(val, ps)
		if err != nil {
			return nil, o, err
		}
		v, err := convert(ps, raw)
		if err != nil {
			return nil, o, usagef("--%s: %v", name, err)
		}
		if negate {
			b, _ := v.(bool)
			v = !b
		}
		// A list flag given again adds to the list; any other flag may be given once.
		if fromFlag[key] {
			list, isList := args[key].([]any)
			more, moreList := v.([]any)
			if !isList || !moreList || !slices.Contains(types(ps), "array") {
				return nil, o, usagef("--%s is given twice", strings.ReplaceAll(key, "_", "-"))
			}
			v = append(list, more...)
		}
		args[key] = v
		fromFlag[key] = true
	}
	if len(positional) > len(spec.CLI.Positionals) {
		return nil, o, usagef("%s takes at most %d positional argument(s); got %q", spec.Name, len(spec.CLI.Positionals),
			strings.Join(positional, " "))
	}
	for i, p := range positional {
		key := spec.CLI.Positionals[i]
		if _, dup := args[key]; dup {
			return nil, o, usagef("%s is given twice (as a positional and as --%s)", key, key)
		}
		raw, err := read(p, props[key])
		if err != nil {
			return nil, o, err
		}
		v, err := convert(props[key], raw)
		if err != nil {
			return nil, o, usagef("%s: %v", key, err)
		}
		args[key] = v
	}
	b, err := json.Marshal(args)
	return b, o, err
}

func isNumber(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func types(s *jsonschema.Schema) []string {
	if s == nil {
		return nil
	}
	if s.Type != "" {
		return []string{s.Type}
	}
	if len(s.Types) > 0 {
		return s.Types
	}
	var out []string
	for _, x := range append(append([]*jsonschema.Schema(nil), s.AnyOf...), s.OneOf...) {
		out = append(out, types(x)...)
	}
	return out
}

// trimOneNewline drops one trailing "\n" or "\r\n".
func trimOneNewline(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
		if n := len(b); n > 0 && b[n-1] == '\r' {
			b = b[:n-1]
		}
	}
	return b
}

// structured reports whether a property only takes JSON objects or lists.
func structured(s *jsonschema.Schema) bool {
	t := types(s)
	return len(t) == 1 && (t[0] == "object" || t[0] == "array")
}

func isBool(s *jsonschema.Schema) bool {
	t := types(s)
	return len(t) == 1 && t[0] == "boolean"
}

// convert turns a flag value into a JSON value of the property's type.
func convert(s *jsonschema.Schema, v string) (any, error) {
	t := types(s)
	if len(t) == 1 {
		switch t[0] {
		case "string":
			return v, nil
		case "integer":
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return nil, errors.New("expected a whole number")
			}
			return n, nil
		case "number":
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				return nil, errors.New("expected a number")
			}
			return f, nil
		case "boolean":
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				return nil, errors.New("expected true or false")
			}
			return b, nil
		case "array":
			if strings.HasPrefix(strings.TrimSpace(v), "[") {
				var a []any
				if err := json.Unmarshal([]byte(v), &a); err != nil {
					return nil, fmt.Errorf("invalid JSON list: %v", err)
				}
				return a, nil
			}
			var out []any
			for _, p := range strings.Split(v, ",") {
				if p = strings.TrimSpace(p); p != "" {
					if it := types(s.Items); len(it) == 1 && it[0] == "integer" {
						n, err := strconv.ParseInt(p, 10, 64)
						if err != nil {
							return nil, errors.New("expected whole numbers")
						}
						out = append(out, n)
						continue
					}
					out = append(out, p)
				}
			}
			return out, nil
		case "object":
			var m map[string]any
			if err := json.Unmarshal([]byte(v), &m); err != nil {
				return nil, fmt.Errorf("expected a JSON object: %v", err)
			}
			return m, nil
		}
	}
	// Several types. When text is one of them (a fill value: text, true/false or a list), the
	// value stays the exact text unless it is true, false, or a JSON list or object the union
	// takes: "1.50" or "007" typed into a field must arrive as typed.
	trimmed := strings.TrimSpace(v)
	if slices.Contains(t, "string") {
		switch {
		case (v == "true" || v == "false") && slices.Contains(t, "boolean"):
			return v == "true", nil
		case strings.HasPrefix(trimmed, "[") && slices.Contains(t, "array"),
			strings.HasPrefix(trimmed, "{") && slices.Contains(t, "object"):
			var x any
			if err := json.Unmarshal([]byte(trimmed), &x); err == nil {
				return x, nil
			}
		}
		return v, nil
	}
	// Otherwise (a cursor or "nav"): JSON when it parses as a non-string, else the text itself.
	if trimmed != "" && strings.ContainsAny(trimmed[:1], "[{0123456789-tfn") {
		var x any
		if err := json.Unmarshal([]byte(trimmed), &x); err == nil {
			if _, isStr := x.(string); !isStr && x != nil {
				return x, nil
			}
		}
	}
	return v, nil
}

func suggest(key string, props map[string]*jsonschema.Schema) string {
	best, bestD := "", 3
	for k := range props {
		if d := distance(key, k); d < bestD {
			best, bestD = k, d
		}
	}
	if best == "" {
		return ""
	}
	return " (did you mean --" + best + "?)"
}

func distance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			c := 1
			if ra[i-1] == rb[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// Usage describes a tool's command line.
func Usage(spec *tools.ToolSpec) string {
	var b strings.Builder
	line := "reya-browser " + spec.Name
	for _, p := range spec.CLI.Positionals {
		line += " [" + p + "]"
	}
	fmt.Fprintf(&b, "Usage: %s [flags]\n\n%s\n", line, spec.Description)
	props := map[string]*jsonschema.Schema{}
	if s := spec.Schema(); s != nil {
		props = s.Properties
	}
	names := make([]string, 0, len(props))
	for k := range props {
		names = append(names, k)
	}
	sort.Strings(names)
	b.WriteString("\nFlags:\n")
	for _, k := range names {
		p := props[k]
		kind := strings.Join(types(p), "|")
		if len(p.Enum) > 0 {
			var vs []string
			for _, e := range p.Enum {
				vs = append(vs, fmt.Sprint(e))
			}
			kind = strings.Join(vs, "|")
		}
		fmt.Fprintf(&b, "  --%-20s %s", strings.ReplaceAll(k, "_", "-"), p.Description)
		if kind != "" {
			fmt.Fprintf(&b, " (%s)", kind)
		}
		b.WriteString("\n")
	}
	if _, own := props["headless"]; !own {
		b.WriteString("  --headless, --headed   start the session without or with a window\n")
	}
	b.WriteString("  --json                 print the JSON result\n  --args JSON            the whole argument object\n")
	var examples []string
	for _, e := range spec.Examples {
		// A planned tool's built part shares the full tool's examples: keep the ones it accepts.
		if e.Args == "" || spec.Validate(json.RawMessage(e.Args)) == nil {
			examples = append(examples, e.CLI)
		}
	}
	if len(examples) > 0 {
		b.WriteString("\nExamples:\n")
		for _, e := range examples {
			b.WriteString("  reya-browser " + e + "\n")
		}
	}
	return b.String()
}

// ExitCode maps a result to the command's exit status.
func ExitCode(r *tools.Result) int {
	if r == nil || !r.IsError() {
		return 0
	}
	if r.Error == nil {
		return 1
	}
	switch r.Error.Code {
	case tools.CodeInvalidParams, tools.CodeUnknownTool:
		return 2
	case tools.CodeServiceUnavailable:
		return 3
	case tools.CodeTimeout, "WAIT_TIMEOUT", "NAVIGATION_TIMEOUT":
		return 4
	case "SESSION_PAUSED": // a person has control of the session
		return 5
	case tools.CodeCancelled:
		return 130
	}
	return 1
}
