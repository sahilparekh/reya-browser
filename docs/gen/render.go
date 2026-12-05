package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Generated blocks in the hand-written pages sit between these markers; everything outside
// them is prose the generator leaves alone.
const (
	beginMarker = "<!-- BEGIN GENERATED: %s (docs/gen; do not edit by hand) -->"
	endMarker   = "<!-- END GENERATED: %s -->"
)

// splice replaces the generated block called name in page with body.
func splice(page []byte, name, body string) ([]byte, error) {
	begin, end := fmt.Sprintf(beginMarker, name), fmt.Sprintf(endMarker, name)
	s := string(page)
	i := strings.Index(s, begin)
	j := strings.Index(s, end)
	if i < 0 || j < 0 || j < i {
		return nil, fmt.Errorf("no generated block %q: the page needs the lines\n%s\n%s", name, begin, end)
	}
	if strings.Count(s, begin) != 1 || strings.Count(s, end) != 1 {
		return nil, fmt.Errorf("the generated block %q appears more than once", name)
	}
	return []byte(s[:i] + begin + "\n\n" + strings.TrimSpace(body) + "\n\n" + s[j:]), nil
}

// cell makes text safe inside a Markdown table cell: no line breaks, pipes escaped, and angle
// brackets shown as text (GitHub would otherwise read <secret> as HTML).
func cell(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	var b strings.Builder
	inCode := false
	for _, r := range s {
		switch {
		case r == '`':
			inCode = !inCode
			b.WriteRune(r)
		case r == '|':
			b.WriteString(`\|`)
		case r == '<' && !inCode:
			b.WriteString("&lt;")
		case r == '>' && !inCode:
			b.WriteString("&gt;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func code(s string) string { return "`" + s + "`" }

func codes(list []string) string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = code(s)
	}
	return strings.Join(out, ", ")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// ---- tools ----

// schemaNode is the part of a JSON schema the tool reference shows.
type schemaNode struct {
	Type                 any                    `json:"type"`
	Description          string                 `json:"description"`
	Enum                 []any                  `json:"enum"`
	Items                *schemaNode            `json:"items"`
	Properties           map[string]*schemaNode `json:"properties"`
	Required             []string               `json:"required"`
	AdditionalProperties json.RawMessage        `json:"additionalProperties"`
	Minimum              *float64               `json:"minimum"`
	Maximum              *float64               `json:"maximum"`
	MinItems             *int                   `json:"minItems"`
	MaxItems             *int                   `json:"maxItems"`
	PropertyOrder        []string               `json:"propertyOrder"`
}

func (n *schemaNode) types() []string {
	switch t := n.Type.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, v := range t {
			out = append(out, fmt.Sprint(v))
		}
		return out
	}
	return nil
}

func (n *schemaNode) mapValues() *schemaNode {
	if len(n.AdditionalProperties) == 0 || string(n.AdditionalProperties) == "false" || string(n.AdditionalProperties) == "true" {
		return nil
	}
	var v schemaNode
	if json.Unmarshal(n.AdditionalProperties, &v) != nil {
		return nil
	}
	return &v
}

// typeText describes a schema node's type in words.
func (n *schemaNode) typeText() string {
	var parts []string
	for _, t := range n.types() {
		switch t {
		case "array":
			if n.Items != nil && len(n.Items.types()) > 0 {
				parts = append(parts, "array of "+strings.Join(n.Items.types(), " or "))
			} else {
				parts = append(parts, "array")
			}
		case "object":
			if v := n.mapValues(); v != nil && len(v.types()) > 0 {
				parts = append(parts, "object of "+strings.Join(v.types(), " or "))
			} else {
				parts = append(parts, "object")
			}
		default:
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return "any"
	}
	return strings.Join(parts, " or ")
}

func (n *schemaNode) constraints() string {
	var c []string
	if len(n.Enum) > 0 {
		var vs []string
		for _, v := range n.Enum {
			vs = append(vs, fmt.Sprint(v))
		}
		c = append(c, "One of "+codes(vs)+".")
	}
	num := func(f float64) string { return fmt.Sprint(f) }
	switch {
	case n.Minimum != nil && n.Maximum != nil:
		c = append(c, fmt.Sprintf("From %s to %s.", num(*n.Minimum), num(*n.Maximum)))
	case n.Minimum != nil:
		c = append(c, fmt.Sprintf("At least %s.", num(*n.Minimum)))
	case n.Maximum != nil:
		c = append(c, fmt.Sprintf("At most %s.", num(*n.Maximum)))
	}
	switch {
	case n.MinItems != nil && n.MaxItems != nil:
		c = append(c, fmt.Sprintf("%d to %d items.", *n.MinItems, *n.MaxItems))
	case n.MinItems != nil:
		c = append(c, fmt.Sprintf("At least %d items.", *n.MinItems))
	case n.MaxItems != nil:
		c = append(c, fmt.Sprintf("At most %d items.", *n.MaxItems))
	}
	return strings.Join(c, " ")
}

func (n *schemaNode) order() []string {
	var out []string
	seen := map[string]bool{}
	for _, k := range n.PropertyOrder {
		if _, ok := n.Properties[k]; ok && !seen[k] {
			out = append(out, k)
			seen[k] = true
		}
	}
	var rest []string
	for k := range n.Properties {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// rows flattens a schema's properties into table rows: nested objects as name.member, array
// items as name[].member.
func (n *schemaNode) rows(prefix string, b *strings.Builder) {
	for _, k := range n.order() {
		p := n.Properties[k]
		req := false
		for _, r := range n.Required {
			if r == k {
				req = true
			}
		}
		desc := strings.TrimSpace(p.Description)
		if c := p.constraints(); c != "" {
			if desc != "" && !strings.HasSuffix(desc, ".") {
				desc += "."
			}
			desc = strings.TrimSpace(desc + " " + c)
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s |\n", code(prefix+k), cell(p.typeText()), yesNo(req), cell(desc))
		if len(p.Properties) > 0 {
			p.rows(prefix+k+".", b)
		}
		if p.Items != nil && len(p.Items.Properties) > 0 {
			p.Items.rows(prefix+k+"[].", b)
		}
	}
}

func renderTools(s *Surface) (string, error) {
	var b strings.Builder
	b.WriteString("| Tool | Title | Read-only | Destructive | Idempotent |\n|---|---|---|---|---|\n")
	for _, t := range s.Tools {
		fmt.Fprintf(&b, "| [%s](#%s) | %s | %s | %s | %s |\n", code(t.Name), t.Name, cell(t.Title),
			yesNo(t.Annotations.ReadOnly), yesNo(t.Annotations.Destructive), yesNo(t.Annotations.Idempotent))
	}
	for _, t := range s.Tools {
		var n schemaNode
		if err := json.Unmarshal(t.InputSchema, &n); err != nil {
			return "", fmt.Errorf("%s: %w", t.Name, err)
		}
		fmt.Fprintf(&b, "\n## %s\n\n", t.Name)
		fmt.Fprintf(&b, "**%s.** %s\n\n", t.Title, cell(t.Description))
		var hints []string
		if t.Annotations.ReadOnly {
			hints = append(hints, "read-only")
		}
		if t.Annotations.Destructive {
			hints = append(hints, "destructive")
		}
		if t.Annotations.Idempotent {
			hints = append(hints, "idempotent")
		}
		if t.Annotations.OpenWorld {
			hints = append(hints, "reaches the open web")
		}
		if len(hints) > 0 {
			fmt.Fprintf(&b, "Hints: %s.", strings.Join(hints, ", "))
		} else {
			b.WriteString("Hints: none (it may change the page, the session or stored state).")
		}
		if ro := servedActions(t.ReadOnlyActions, &n); len(ro) > 0 {
			fmt.Fprintf(&b, " Read-only actions: %s.", codes(ro))
		}
		if de := servedActions(t.DestructiveActions, &n); len(de) > 0 {
			fmt.Fprintf(&b, " Destructive actions: %s.", codes(de))
		}
		b.WriteString("\n\n")
		if len(n.Properties) == 0 {
			b.WriteString("It takes no arguments.\n")
		} else {
			b.WriteString("| Argument | Type | Required | Description |\n|---|---|---|---|\n")
			n.rows("", &b)
		}
		if len(t.HumanActions) > 0 {
			fmt.Fprintf(&b, "\nActions for a person only (not in the schema; an agent gets `HUMAN_ONLY`): %s.\n", codes(t.HumanActions))
		}
		if t.CLICommand {
			usage := "reya-browser " + t.Name
			for _, p := range t.Positionals {
				usage += " [" + p + "]"
			}
			fmt.Fprintf(&b, "\nCommand line: `%s [--flag value …] [--json]`", usage)
			if len(t.Aliases) > 0 {
				fmt.Fprintf(&b, " (also %s)", codes(t.Aliases))
			}
			b.WriteString(".\n")
		} else {
			b.WriteString("\nCommand line: none. This tool is served over MCP and HTTP only; it has no one-shot command yet.\n")
		}
		var examples []Example
		for _, e := range t.Examples {
			if servedExample(e, &n) {
				examples = append(examples, e)
			}
		}
		if len(examples) > 0 {
			if t.CLICommand {
				b.WriteString("\nExamples:\n\n| Command line | Arguments (JSON) |\n|---|---|\n")
			}
			if !t.CLICommand {
				b.WriteString("\nExamples (arguments as JSON):\n\n")
				for _, e := range examples {
					fmt.Fprintf(&b, "- %s\n", code(e.Args))
				}
				examples = nil
			}
			for _, e := range examples {
				fmt.Fprintf(&b, "| %s | %s |\n", code(strings.ReplaceAll("reya-browser "+e.CLI, "|", `\|`)),
					code(strings.ReplaceAll(e.Args, "|", `\|`)))
			}
		}
	}
	b.WriteString("\n## Result envelope\n\nEvery tool answers with this envelope (the JSON form over HTTP and with `--json`; MCP and the command line show a text rendering of it). The `data` member is tool-specific.\n")
	for _, o := range s.Envelope {
		fmt.Fprintf(&b, "\n### %s\n\n| Field | Type | Always present | Description |\n|---|---|---|---|\n", o.Name)
		for _, f := range o.Fields {
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", code(f.Name), cell(f.Type), yesNo(f.Required), cell(f.Doc))
		}
	}
	return b.String(), nil
}

// servedActions keeps the actions the served schema offers.
func servedActions(list []string, n *schemaNode) []string {
	p := n.Properties["action"]
	if p == nil {
		return nil
	}
	var out []string
	for _, a := range list {
		for _, v := range p.Enum {
			if fmt.Sprint(v) == a {
				out = append(out, a)
			}
		}
	}
	return out
}

// servedExample reports whether an example uses an action the served schema has (the catalog
// keeps examples of actions that are not built yet).
func servedExample(e Example, n *schemaNode) bool {
	var args map[string]any
	if json.Unmarshal([]byte(e.Args), &args) != nil {
		return true
	}
	a, ok := args["action"].(string)
	if !ok {
		return true
	}
	p := n.Properties["action"]
	if p == nil {
		return false
	}
	for _, v := range p.Enum {
		if fmt.Sprint(v) == a {
			return true
		}
	}
	return false
}

// ---- errors ----

// retryText is the retry advice the HTTP status implies. It is advice derived from the status,
// not a per-code promise.
func retryText(status int) string {
	switch status {
	case 200:
		return "after acting on the hint"
	case 408:
		return "yes, with more time or a smaller step"
	case 409:
		return "once the conflict is resolved"
	case 429:
		return "yes, after `Retry-After` or a pause"
	case 502, 503:
		return "yes, later"
	}
	return "no"
}

func renderErrors(s *Surface) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d codes.\n\n| Code | HTTP | Retry | Meaning | Declared in |\n|---|---|---|---|---|\n", len(s.ErrorCodes))
	for _, c := range s.ErrorCodes {
		fmt.Fprintf(&b, "| %s | %d | %s | %s | %s |\n", code(c.Code), c.Status, retryText(c.Status), cell(c.Meaning), cell(strings.Join(c.Packages, ", ")))
	}
	if len(s.ToolExitCodes) > 0 {
		b.WriteString("\nExit codes of tool commands (`reya-browser <tool> …`): 0 when the call succeeds, 1 for any error not listed here.\n\n| Code | Exit code |\n|---|---|\n")
		keys := make([]string, 0, len(s.ToolExitCodes))
		for k := range s.ToolExitCodes {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if s.ToolExitCodes[keys[i]] != s.ToolExitCodes[keys[j]] {
				return s.ToolExitCodes[keys[i]] < s.ToolExitCodes[keys[j]]
			}
			return keys[i] < keys[j]
		})
		for _, k := range keys {
			fmt.Fprintf(&b, "| %s | %d |\n", code(k), s.ToolExitCodes[k])
		}
	}
	return b.String()
}

// ---- configuration ----

func renderConfig(s *Surface) string {
	var b strings.Builder
	section := ""
	for _, k := range s.Config {
		sec, _, _ := strings.Cut(k.Key, ".")
		if sec != section {
			section = sec
			fmt.Fprintf(&b, "\n## %s\n\n| Key | Type | Default | Environment | Description |\n|---|---|---|---|---|\n", sec)
		}
		def := k.Default
		if def == "" {
			def = "(none)"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", code(k.Key), cell(k.Type), cell(code(def)), codes(k.Env), cell(k.Doc))
	}
	b.WriteString("\n## Other environment variables\n\nThese are read from the environment only; they are not configuration keys.\n\n| Variable | Purpose |\n|---|---|\n")
	for _, e := range s.Env {
		fmt.Fprintf(&b, "| %s | %s |\n", code(e.Name), cell(e.Purpose))
	}
	return b.String()
}
