package tools

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Cross-field rules for the built-in tools. Each runs after schema validation, so types are known.

func has(args map[string]any, key string) bool {
	_, ok := args[key]
	return ok
}

// checkOpen: exactly one of url and go.
func checkOpen(args map[string]any) error {
	switch {
	case has(args, "url") && has(args, "go"):
		return action.New(CodeInvalidParams, "give either url or go, not both", `drop "go" to load the URL, or drop "url" to move in history`)
	case !has(args, "url") && !has(args, "go"):
		return MissingParam("url", "")
	}
	return nil
}

// checkFill: fields, or target plus value.
func checkFill(args map[string]any) error {
	if has(args, "fields") {
		return nil
	}
	if !has(args, "target") {
		return action.New(CodeInvalidParams, `missing param "fields" (or "target" with "value")`,
			`add "fields": {"@e3": "text"}, or "target" and "value"`)
	}
	if !has(args, "value") {
		return MissingParam("value", "target")
	}
	return nil
}

// waitNeedsValue lists the wait conditions that compare against a value.
var waitNeedsValue = map[string]bool{
	"url": true, "title": true, "text": true, "element": true, "gone": true, "request": true, "time": true,
}

func checkWait(args map[string]any) error {
	if f, _ := args["for"].(string); waitNeedsValue[f] && !has(args, "value") {
		return MissingParam("value", "for "+f)
	}
	return nil
}

func checkConsole(args map[string]any) error {
	if s, ok := args["since"].(string); ok && s != "nav" {
		return action.New(CodeInvalidParams, fmt.Sprintf(`since: %q is neither a cursor nor "nav"`, s),
			`pass an event cursor number, or "nav"`)
	}
	return nil
}

// checkBatch validates every step's args against the step tool's schema and rules before anything
// runs, so a bad step is reported by its path (steps[3].args.nonsense).
func checkBatch(args map[string]any) error {
	steps, _ := args["steps"].([]any)
	var problems []string
	for i, raw := range steps {
		step, _ := raw.(map[string]any)
		name, _ := step["tool"].(string)
		spec, ok := Lookup(name)
		if !ok {
			problems = append(problems, fmt.Sprintf("steps[%d].tool: unknown tool %q", i, name))
			continue
		}
		stepArgs, _ := step["args"].(map[string]any)
		if stepArgs == nil {
			stepArgs = map[string]any{}
		}
		if err := spec.validateObject(stepArgs, fmt.Sprintf("steps[%d].args", i)); err != nil {
			var ae *action.Error
			if errors.As(err, &ae) {
				problems = append(problems, ae.Message)
			} else {
				problems = append(problems, err.Error())
			}
		}
	}
	if len(problems) > 0 {
		return action.New(CodeInvalidParams, strings.Join(problems, "; "),
			"fix the listed steps; each step's args follow that tool's own params")
	}
	return nil
}
