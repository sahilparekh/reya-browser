package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// SaveOptions say which part of an action log becomes a script, and how.
type SaveOptions struct {
	Name        string
	Description string
	// Session is the recording's session id, kept in the script's created block.
	Session string
	// From and To are action ids (inclusive); empty means the start and the end of the log.
	From, To string
	// Last keeps only the last N commands of the range (batch steps belong to their batch).
	Last int
	// Params turns recorded values into parameters: name → the value as it was typed. A value
	// that is one secret placeholder (<secret>NAME</secret>) makes a secret parameter, which
	// takes a secret reference at run time.
	Params map[string]string
	// Mask is the agent channel's masker. A parameter value it changes is a secret value and is
	// refused; nil skips that check (the caller must have done it).
	Mask func(string) string
	// MaxSteps bounds the script (0: MaxSteps).
	MaxSteps int
	// By names the program that made the script; Now is the creation time.
	By  string
	Now time.Time
}

// Saved is a script made from a log, with what was left out.
type Saved struct {
	Script *Script
	// Kept and Dropped count the commands of the range that became steps and those left out
	// (reads, failed commands, commands under a private pause, tools a script does not run).
	Kept, Dropped int
	Warnings      []string
}

// recordedArgCut is the length at which the action log cuts a string argument.
const recordedArgCut = 2000

// Convert makes a script from action log entries (as the store returns them: masked, oldest
// first). It refuses (REPLAY_SCRIPT_INVALID) when a kept command cannot be replayed as recorded:
// a value the masker hid, an argument the log cut short or left out, an element with nothing to
// find it again by.
func Convert(entries []record.Entry, o SaveOptions) (*Saved, error) {
	if !ValidName(o.Name) {
		return nil, nameErr(o.Name)
	}
	if err := textField("description", o.Description, maxText); err != nil {
		return nil, err
	}
	sel, err := selectRange(entries, o)
	if err != nil {
		return nil, err
	}
	out := &Saved{}
	s := &Script{Format: Format, Version: Version, Name: o.Name, Description: o.Description}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	s.Created = &Created{Session: o.Session, At: now.UTC().Truncate(time.Second), By: o.By}
	if len(sel) > 0 {
		s.Created.From, s.Created.To = sel[0].ID, sel[len(sel)-1].ID
	}
	private, failed, skipped := 0, 0, map[string]int{}
	var startURL string
	for i := range sel {
		e := &sel[i]
		if e.Tool == "batch" && e.Parent == "" {
			continue // its steps are entries of their own
		}
		switch {
		case e.Private:
			private++
			out.Dropped++
			continue
		case !e.OK:
			failed++
			out.Dropped++
			continue
		case !slices.Contains(StepTools, e.Tool):
			skipped[e.Tool]++
			out.Dropped++
			continue
		}
		if spec, ok := tools.Lookup(e.Tool); ok && e.Tool != "wait" && spec.ReadOnlyFor(e.Action) {
			out.Dropped++
			continue
		}
		steps, warn, err := entrySteps(e)
		if err != nil {
			return nil, err
		}
		if warn != "" {
			out.Warnings = append(out.Warnings, warn)
		}
		if len(steps) == 0 {
			out.Dropped++
			continue
		}
		if len(s.Steps) == 0 {
			startURL = e.URLBefore
		}
		out.Kept++
		s.Steps = append(s.Steps, steps...)
	}
	if private > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d command(s) made while a person had the session under a private pause were left out", private))
	}
	if failed > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d failed command(s) were left out", failed))
	}
	if n := skipped["eval"]; n > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d eval call(s) were left out: scripts in the page are not replayed", n))
	}
	if len(s.Steps) == 0 {
		return nil, action.New(CodeInvalid, "nothing in that part of the log can be replayed",
			"Replay scripts keep page actions (open, click, fill, act, wait, tabs, dialog) that succeeded.")
	}
	for i := range s.Steps {
		s.Steps[i].ID = fmt.Sprintf("s%d", i+1)
	}
	if first := s.Steps[0]; first.Tool != "open" || !hasURLArg(first) {
		s.Start = normalURL(startURL)
	}
	if err := applyParams(s, o); err != nil {
		return nil, err
	}
	s.Secrets = s.SecretNames()
	if err := s.Validate(o.MaxSteps); err != nil {
		return nil, err
	}
	out.Script = s
	return out, nil
}

func hasURLArg(st Step) bool {
	args, err := st.DecodeArgs()
	if err != nil {
		return false
	}
	u, _ := args["url"].(string)
	return u != ""
}

// selectRange returns the entries from From to To, and of those the last Last commands.
func selectRange(entries []record.Entry, o SaveOptions) ([]record.Entry, error) {
	lo, hi := 0, len(entries)
	if o.From != "" {
		i := slices.IndexFunc(entries, func(e record.Entry) bool { return e.ID == o.From })
		if i < 0 {
			return nil, action.New(CodeParamInvalid, fmt.Sprintf("there is no action %q in this session's log", clip(o.From, 40)),
				"Use an id from record log, such as a_000012.")
		}
		lo = i
	}
	if o.To != "" {
		i := slices.IndexFunc(entries, func(e record.Entry) bool { return e.ID == o.To })
		if i < 0 {
			return nil, action.New(CodeParamInvalid, fmt.Sprintf("there is no action %q in this session's log", clip(o.To, 40)),
				"Use an id from record log, such as a_000019.")
		}
		hi = i + 1
		// A batch's steps follow it in the log.
		for hi < len(entries) && entries[hi].Parent != "" && entries[hi].Parent == entries[i].ID {
			hi++
		}
	}
	if lo >= hi {
		return nil, action.New(CodeParamInvalid, "the range is empty", "Give the earlier action first.")
	}
	sel := entries[lo:hi]
	if o.Last > 0 {
		n := 0
		for i := len(sel) - 1; i >= 0; i-- {
			if sel[i].Parent == "" {
				n++
				if n == o.Last {
					sel = sel[i:]
					break
				}
			}
		}
	}
	return sel, nil
}

// dropArgs are arguments of a recorded call the runner sets itself, or that only shaped what
// the agent was shown.
var dropArgs = []string{"session", "observe", "max_tokens", "headless"}

// entrySteps turns one logged command into steps (a fill of several fields becomes one step
// per field, and its submit a step of its own).
func entrySteps(e *record.Entry) ([]Step, string, error) {
	where := fmt.Sprintf("action %s (%s)", e.ID, e.Tool)
	args := map[string]any{}
	if len(bytes.TrimSpace(e.Args)) > 0 {
		d := json.NewDecoder(bytes.NewReader(e.Args))
		d.UseNumber()
		if err := d.Decode(&args); err != nil || args == nil {
			return nil, "", action.New(CodeInvalid, where+": its arguments were not kept", "Save a range without it.")
		}
	}
	if _, ok := args["_omitted"]; ok {
		return nil, "", action.New(CodeInvalid, where+": its arguments were too large to keep in the log", "Save a range without it.")
	}
	for _, k := range dropArgs {
		delete(args, k)
	}
	var bad error
	walkStrings(args, func(p, s string) {
		switch {
		case bad != nil:
		case maskMark.MatchString(s):
			bad = action.New(CodeInvalid, where+": the value at "+strings.TrimPrefix(p, ".")+" was hidden by the masker (a secret typed as text)",
				"Type secrets as <secret>NAME</secret> so a script can name them, then record the task again.")
		case utf8.RuneCountInString(s) > recordedArgCut && strings.HasSuffix(s, "…"):
			bad = action.New(CodeInvalid, where+": the value at "+strings.TrimPrefix(p, ".")+" was cut short in the log",
				"Save a range without it.")
		case strings.Contains(s, "{{") || strings.Contains(s, "}}"):
			bad = action.New(CodeInvalid, where+": the value at "+strings.TrimPrefix(p, ".")+" holds {{ or }}, which scripts use for parameters",
				"Save a range without it.")
		}
	})
	if bad != nil {
		return nil, "", bad
	}
	if err := checkPlaceholderSyntax(where, args); err != nil {
		return nil, "", err
	}
	targets := e.Targets
	used := make([]bool, len(targets))
	pick := func(v string) *record.Target {
		if isRef(v) {
			want := "@" + strings.TrimPrefix(strings.TrimSpace(v), "@")
			for i := range targets {
				if !used[i] && targets[i].Ref == want {
					used[i] = true
					return &targets[i]
				}
			}
		}
		for i := range targets {
			if !used[i] {
				used[i] = true
				return &targets[i]
			}
		}
		return nil
	}
	target := func(v any) (*Target, error) {
		s, _ := v.(string)
		if strings.TrimSpace(s) == "" {
			return nil, nil
		}
		return scriptTarget(where, s, pick(s))
	}
	var steps []Step
	expect := (*Expect)(nil)
	if u := normalURL(e.URLAfter); u != "" && e.Tool != "wait" {
		expect = &Expect{URL: u}
	}
	mk := func(tool string, a map[string]any) (Step, error) {
		raw, err := encodeArgs(a)
		if err != nil {
			return Step{}, action.New(CodeInvalid, where+": its arguments cannot be encoded", "")
		}
		return Step{Tool: tool, Args: raw, From: e.ID}, nil
	}
	common := func() map[string]any {
		m := map[string]any{}
		for _, k := range []string{"tab", "humanize"} {
			if v, ok := args[k]; ok {
				m[k] = v
			}
		}
		return m
	}
	switch e.Tool {
	case "fill":
		type field struct {
			key string
			val any
		}
		var fields []field
		if fm, ok := args["fields"].(map[string]any); ok {
			// The log keeps the fields as an object, so their order comes from the order the
			// elements were resolved in.
			left := map[string]any{}
			for k, v := range fm {
				left[k] = v
			}
			for _, t := range targets {
				for k, v := range left {
					if isRef(k) && "@"+strings.TrimPrefix(strings.TrimSpace(k), "@") == t.Ref {
						fields = append(fields, field{k, v})
						delete(left, k)
						break
					}
				}
			}
			rest := make([]string, 0, len(left))
			for k := range left {
				rest = append(rest, k)
			}
			sort.Strings(rest)
			for _, k := range rest {
				fields = append(fields, field{k, left[k]})
			}
		} else if t, ok := args["target"]; ok {
			s, _ := t.(string)
			fields = append(fields, field{s, args["value"]})
		}
		for _, f := range fields {
			a := common()
			if v, ok := args["append"]; ok {
				a["append"] = v
			}
			a["value"] = f.val
			tg, err := target(f.key)
			if err != nil {
				return nil, "", err
			}
			if tg == nil {
				return nil, "", action.New(CodeInvalid, where+": a field has no target", "")
			}
			st, err := mk("fill", a)
			if err != nil {
				return nil, "", err
			}
			st.Target = tg
			steps = append(steps, st)
		}
		if sub, ok := args["submit"].(string); ok && strings.TrimSpace(sub) != "" {
			if strings.EqualFold(strings.TrimSpace(sub), "enter") {
				a := common()
				a["action"], a["keys"] = "press", "Enter"
				st, err := mk("act", a)
				if err != nil {
					return nil, "", err
				}
				steps = append(steps, st)
			} else {
				tg, err := target(sub)
				if err != nil {
					return nil, "", err
				}
				st, err := mk("click", common())
				if err != nil {
					return nil, "", err
				}
				st.Target = tg
				steps = append(steps, st)
			}
		}
	case "click", "act":
		slots := ElementSlots(e.Tool, args)
		var tg, to *Target
		for _, k := range slots {
			t, err := target(args[k])
			if err != nil {
				return nil, "", err
			}
			delete(args, k)
			if k == "to" {
				to = t
			} else {
				tg = t
			}
		}
		if e.Tool == "click" && tg == nil {
			return nil, "", action.New(CodeInvalid, where+": the click has no target", "")
		}
		st, err := mk(e.Tool, args)
		if err != nil {
			return nil, "", err
		}
		st.Target, st.To = tg, to
		steps = append(steps, st)
	case "wait":
		if f, _ := args["for"].(string); f == "element" || f == "gone" {
			if v, _ := args["value"].(string); isRef(v) {
				return nil, fmt.Sprintf("%s: a wait for an @ref was left out (refs belong to one page load)", where), nil
			}
		}
		st, err := mk("wait", args)
		if err != nil {
			return nil, "", err
		}
		steps = append(steps, st)
	default:
		st, err := mk(e.Tool, args)
		if err != nil {
			return nil, "", err
		}
		steps = append(steps, st)
	}
	if len(steps) > 0 {
		steps[len(steps)-1].Expect = expect
	}
	return steps, "", nil
}

func isRef(s string) bool { return refRE.MatchString(strings.TrimSpace(s)) }

// scriptTarget builds a step's target from the argument the agent gave (an @ref or a selector)
// and the element the action log recorded for it.
func scriptTarget(where, arg string, t *record.Target) (*Target, error) {
	out := &Target{}
	if !isRef(arg) {
		if vault.HasPlaceholder(arg) || maskMark.MatchString(arg) {
			return nil, action.New(CodeInvalid, where+": its target is not a plain selector", "")
		}
		out.Selector = clip(strings.TrimSpace(arg), maxValue)
		if CheckSelector(out.Selector) != nil {
			// A selector of another shape is not kept; the recorded locators find the element.
			out.Selector = ""
		}
	}
	if t != nil {
		// A ref in the description belonged to the recorded page load only.
		desc := strings.TrimSpace(t.Desc)
		if f := strings.Fields(desc); len(f) > 1 && isRef(f[0]) {
			desc = strings.TrimSpace(strings.TrimPrefix(desc, f[0]))
		}
		out.Desc, out.Role, out.Name = cleanText(desc), cleanText(t.Role), cleanText(t.Name)
		if !roleRE.MatchString(out.Role) {
			out.Role = ""
		}
		out.Locators = cleanLocators(t.Locators)
	}
	if out.Selector == "" && out.Locators == nil && (out.Role == "" || out.Name == "") {
		return nil, action.New(CodeInvalid, where+": nothing was recorded to find its element again by",
			"Turn record.locators on (the default) and record the task again, or target the element with a selector.")
	}
	return out, nil
}

// cleanText drops text that holds a masked value, and cuts it to the script's limit.
func cleanText(s string) string {
	if maskMark.MatchString(s) {
		return ""
	}
	return clip(s, maxValue)
}

// cleanLocators decodes a recorded bundle and keeps only what passes the script's checks: a
// CSS path or XPath of another shape, a value the masker hid, a shadow host or frame that does
// not parse, are left out (the other strategies remain).
func cleanLocators(raw json.RawMessage) *Locators {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var l Locators
	if json.Unmarshal(raw, &l) != nil || !tagRE.MatchString(l.Tag) {
		return nil
	}
	str := func(s *string) {
		if maskMark.MatchString(*s) || vault.HasPlaceholder(*s) || utf8.RuneCountInString(*s) > maxValue {
			*s = ""
		}
	}
	for _, p := range []*string{&l.Label, &l.AriaLabel, &l.Placeholder, &l.NameAttr, &l.Type, &l.Text} {
		str(p)
	}
	if t := l.TestID; t != nil {
		str(&t.Value)
		if t.Value == "" || !slices.Contains(testAttrs, t.Attr) {
			l.TestID = nil
		}
	}
	if l.CSS != "" && CheckCSS(l.CSS) != nil {
		l.CSS = ""
		delete(l.Unique, "css")
	}
	if l.XPath != "" && CheckXPath(l.XPath) != nil {
		l.XPath = ""
		delete(l.Unique, "xpath")
	}
	for k := range l.Unique {
		if k != "css" && k != "xpath" && k != "text" {
			delete(l.Unique, k)
		}
	}
	if len(l.Unique) == 0 {
		l.Unique = nil
	}
	if len(l.Shadow) > 10 {
		l.Shadow = nil
	}
	for _, h := range l.Shadow {
		if _, _, err := ParseHost(h); err != nil {
			l.Shadow = nil
			break
		}
	}
	if len(l.Frame) > 4 {
		l.Frame = l.Frame[:4]
	}
	for i := range l.Frame {
		f := &l.Frame[i]
		if maskMark.MatchString(f.URL) || utf8.RuneCountInString(f.URL) > maxURL {
			f.URL = ""
		}
		if utf8.RuneCountInString(f.CSS) > maxValue {
			f.CSS = ""
		}
	}
	if len(l.BBox) != 4 {
		l.BBox = nil
	}
	return &l
}

// normalURL keeps the scheme, host and path of an http(s) address ("" for anything else).
func normalURL(raw string) string {
	if raw == "" || maskMark.MatchString(raw) || vault.HasPlaceholder(raw) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	out := u.Scheme + "://" + u.Host + p
	if utf8.RuneCountInString(out) > maxURL {
		return ""
	}
	return out
}

// NormalURL is the form an expected address is compared in: scheme, host and path.
func NormalURL(raw string) string { return normalURL(raw) }

// placeholderTag matches one secret placeholder.
var placeholderTag = regexp.MustCompile(`<secret>[^<>]*</secret>|<totp>[^<>]*</totp>`)

// applyParams turns recorded values into {{name}}.
func applyParams(s *Script, o SaveOptions) error {
	if len(o.Params) > MaxParams {
		return action.New(CodeParamInvalid, fmt.Sprintf("%d parameters; at most %d", len(o.Params), MaxParams), "")
	}
	names := make([]string, 0, len(o.Params))
	for n := range o.Params {
		names = append(names, n)
	}
	// Longer values first, so a value inside another is not replaced in it.
	sort.Slice(names, func(i, j int) bool {
		a, b := o.Params[names[i]], o.Params[names[j]]
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		v := o.Params[n]
		if !paramPattern.MatchString(n) {
			return action.New(CodeParamInvalid, fmt.Sprintf("params: %q is not a parameter name", clip(n, 40)),
				"Use lowercase letters, digits and _, starting with a letter.")
		}
		p := Param{Name: n}
		var replace func(string) (string, int)
		switch {
		case isPlaceholder(v):
			p.Secret = true
			replace = func(s string) (string, int) {
				c := strings.Count(s, v)
				return strings.ReplaceAll(s, v, "{{"+n+"}}"), c
			}
		case vault.HasPlaceholder(v):
			return action.New(CodeParamInvalid, fmt.Sprintf("params.%s: a secret parameter is one placeholder and nothing else", n),
				"Give <secret>NAME</secret> as it was typed.")
		case utf8.RuneCountInString(v) < 2:
			return action.New(CodeParamInvalid, fmt.Sprintf("params.%s: the value is too short to find in the recorded actions", n),
				"Give the whole value as it was typed.")
		case strings.Contains(v, "{{") || strings.Contains(v, "}}"):
			return action.New(CodeParamInvalid, fmt.Sprintf("params.%s: the value holds {{ or }}", n), "")
		case utf8.RuneCountInString(v) > maxValue:
			return action.New(CodeParamInvalid, fmt.Sprintf("params.%s: the value is longer than %d characters", n, maxValue), "")
		case o.Mask != nil && o.Mask(v) != v:
			return action.New(CodeParamInvalid, fmt.Sprintf("params.%s: that value is a secret; it cannot be written into a script", n),
				"Type secrets as <secret>NAME</secret> and give that placeholder as the parameter's value.")
		default:
			p.Example = v
			replace = func(s string) (string, int) { return replaceLiteral(s, v, "{{"+n+"}}") }
		}
		count := 0
		for i := range s.Steps {
			st := &s.Steps[i]
			args, err := st.DecodeArgs()
			if err != nil {
				return action.New(CodeInvalid, "a step's arguments cannot be read", "")
			}
			changed := false
			var walk func(x any) any
			walk = func(x any) any {
				switch t := x.(type) {
				case string:
					r, c := replace(t)
					if c > 0 {
						count += c
						changed = true
					}
					return r
				case map[string]any:
					for k, y := range t {
						t[k] = walk(y)
					}
					return t
				case []any:
					for k, y := range t {
						t[k] = walk(y)
					}
					return t
				}
				return x
			}
			walk(args)
			if changed {
				raw, err := encodeArgs(args)
				if err != nil {
					return action.New(CodeInvalid, "a step's arguments cannot be encoded", "")
				}
				st.Args = raw
			}
			if !p.Secret && st.Expect != nil && st.Expect.URL != "" {
				r, c := replaceLiteral(st.Expect.URL, v, "{{"+n+"}}")
				if c > 0 {
					st.Expect.URL = r
					count += c
				}
			}
		}
		if !p.Secret && s.Start != "" {
			if r, c := replaceLiteral(s.Start, v, "{{"+n+"}}"); c > 0 {
				s.Start = r
				count += c
			}
		}
		if count == 0 {
			return action.New(CodeParamInvalid, fmt.Sprintf("params.%s: the saved steps never use that value", n),
				"Give the value exactly as it was typed or opened in this part of the log.")
		}
		s.Params = append(s.Params, p)
	}
	sort.Slice(s.Params, func(i, j int) bool { return s.Params[i].Name < s.Params[j].Name })
	return nil
}

func isPlaceholder(v string) bool {
	loc := placeholderTag.FindStringIndex(v)
	return loc != nil && loc[0] == 0 && loc[1] == len(v)
}

// replaceLiteral replaces old by new in s outside secret placeholders (a value may never change
// the name inside one), and counts the replacements.
func replaceLiteral(s, old, repl string) (string, int) {
	if !strings.Contains(s, old) {
		return s, 0
	}
	var b strings.Builder
	n, last := 0, 0
	for _, m := range placeholderTag.FindAllStringIndex(s, -1) {
		lit := s[last:m[0]]
		n += strings.Count(lit, old)
		b.WriteString(strings.ReplaceAll(lit, old, repl))
		b.WriteString(s[m[0]:m[1]])
		last = m[1]
	}
	lit := s[last:]
	n += strings.Count(lit, old)
	b.WriteString(strings.ReplaceAll(lit, old, repl))
	return b.String(), n
}

// encodeArgs encodes step arguments without HTML escaping; nil for none.
func encodeArgs(a map[string]any) (json.RawMessage, error) {
	if len(a) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(a); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

// IsPlaceholder reports whether v is one secret placeholder and nothing else.
func IsPlaceholder(v string) bool { return isPlaceholder(v) }
