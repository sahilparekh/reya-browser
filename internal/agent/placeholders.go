package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Secret placeholders are expanded only in text that is typed into a field: fill values and
// fields, act type text, and a prompt() answer; and in the login part of a new session's proxy.
// A replay script's parameters may hold one too: the run hands it to the step it belongs in,
// whose own rules decide. Anywhere else (a URL, an expression, a selector, a
// file path, a mock body, a wait pattern) a placeholder would be sent as literal text, so it is
// refused instead.

// placeholderText reports whether the parameter at path of tool takes typed text.
func placeholderText(tool string, args map[string]any, path []string) bool {
	switch tool {
	case "fill":
		return (len(path) == 1 && path[0] == "value") || (len(path) == 2 && path[0] == "fields")
	case "act":
		action, _ := args["action"].(string)
		return action == "type" && len(path) == 1 && path[0] == "text"
	case "dialog":
		return len(path) == 1 && path[0] == "text"
	case "session":
		// A proxy's login: expanded by the engine for the proxy alone, never typed or echoed.
		action, _ := args["action"].(string)
		return action == "create" && len(path) == 1 && path[0] == "proxy"
	case "record":
		// A replay script's parameter: a reference the script passes on to the step that types
		// it, where the step's own rules apply (save turns it into a secret parameter).
		action, _ := args["action"].(string)
		return (action == "run" || action == "save") && len(path) == 2 && path[0] == "params"
	}
	return false
}

// checkPlaceholders refuses a placeholder outside typed text, naming the parameter (never the
// text around it).
func checkPlaceholders(tool string, args map[string]any) error {
	var walk func(v any, path []string) error
	walk = func(v any, path []string) error {
		switch t := v.(type) {
		case string:
			if vault.HasPlaceholder(t) && !placeholderText(tool, args, path) {
				return action.New(vault.CodePlaceholderNotAllowed,
					fmt.Sprintf("%s: a secret placeholder is not allowed in %s", tool, pathString(path)),
					"Placeholders only work in text typed into a field (fill value or fields, act type text, a prompt answer) and in the login part of a new session's proxy URL.")
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if vault.HasPlaceholder(k) {
					return action.New(vault.CodePlaceholderNotAllowed,
						fmt.Sprintf("%s: a secret placeholder is not allowed in a parameter name or selector of %s", tool, pathString(path)),
						"Target fields with @refs or selectors, and put the placeholder in the value.")
				}
				if err := walk(t[k], append(append([]string(nil), path...), k)); err != nil {
					return err
				}
			}
		case []any:
			// A list is never typed text (a fill list is a select or an upload).
			for i, x := range t {
				if err := walk(x, append(append([]string(nil), path...), fmt.Sprintf("[%d]", i), "#list")); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if tool == "batch" {
		steps, _ := args["steps"].([]any)
		for i, st := range steps {
			m, _ := st.(map[string]any)
			name, _ := m["tool"].(string)
			sa, _ := m["args"].(map[string]any)
			if err := checkPlaceholders(name, sa); err != nil {
				e := action.AsError(err)
				return action.New(e.Code, fmt.Sprintf("steps[%d]: %s", i, e.Message), e.Hint)
			}
		}
		rest := make(map[string]any, len(args))
		for k, v := range args {
			if k != "steps" {
				rest[k] = v
			}
		}
		return walk(rest, nil)
	}
	return walk(args, nil)
}

func pathString(path []string) string {
	if len(path) == 0 {
		return "the arguments"
	}
	s := ""
	for _, p := range path {
		switch {
		case p == "#list":
		case len(p) > 0 && p[0] == '[':
			s += p
		case s == "":
			s = p
		default:
			s += "." + p
		}
	}
	return s
}

// guardPlaceholders wraps a handler with checkPlaceholders.
func (a *Agent) guardPlaceholders(tool string, h tools.Handler) tools.Handler {
	return func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
		// Arguments reach a handler validated: one JSON object, each member named once. Should
		// they not decode here all the same, the call is refused rather than run unchecked.
		var args map[string]any
		if t := bytes.TrimSpace(c.Args); len(t) > 0 && string(t) != "null" {
			if err := json.Unmarshal(t, &args); err != nil {
				return a.fail(ctx, c, invalid("the arguments could not be read", "Send one JSON object."))
			}
		}
		if err := checkPlaceholders(tool, args); err != nil {
			return a.fail(ctx, c, err)
		}
		return h(ctx, c)
	}
}
