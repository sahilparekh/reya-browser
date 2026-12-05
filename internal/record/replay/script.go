// Package replay turns part of a session's action log into a replay script, and checks scripts
// read back from disk.
//
// A script is a small JSON file: a list of steps, each one tool call with its arguments as the
// agent sent them (masked, with secrets as <secret>NAME</secret> placeholders), the locator
// bundle of the element it acted on, and the address the page was on afterwards. Values the
// caller supplies at run time are written {{name}} and declared under params. A script never
// holds a secret value: a step whose recorded arguments hold anything the masker hid is refused
// at save time, and a parameter that stands for a secret is declared secret and must be given as
// a <secret>NAME</secret> reference when the script runs.
//
// Scripts are data that anyone who can write the file may have changed, and their locators came
// from pages: [Parse] checks a script strictly (format and version, known fields only, known
// tools, argument shapes, sizes and step limits, selector grammar) before anything uses it. The
// package never runs anything; the agent layer runs the steps through the same tool dispatch
// agents use.
package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// Format and Version identify a replay script file.
const (
	Format  = "reya-replay"
	Version = 1
)

// Limits of a script.
const (
	// MaxBytes is the largest script file.
	MaxBytes = 1 << 20
	// MaxSteps is the most steps any script may have; config can lower it.
	MaxSteps = 1000
	// MaxParams is the most parameters a script may declare.
	MaxParams = 32
	// maxText bounds descriptions, names and other free text in a script.
	maxText = 500
	// maxValue bounds a locator value or a selector.
	maxValue = 1000
	// maxURL bounds an expected address.
	maxURL = 2000
	// maxArgsBytes bounds one step's arguments.
	maxArgsBytes = 64 << 10
)

// Script is a replay script.
type Script struct {
	Format      string   `json:"format"`
	Version     int      `json:"version"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Created     *Created `json:"created,omitempty"`
	// Start is the address (scheme, host and path) the run must start on, when the first step
	// does not open one.
	Start   string   `json:"start,omitempty"`
	Params  []Param  `json:"params,omitempty"`
	Secrets []string `json:"secrets,omitempty"`
	Steps   []Step   `json:"steps"`
}

// Created says where a script came from.
type Created struct {
	Session string    `json:"session,omitempty"`
	From    string    `json:"from,omitempty"`
	To      string    `json:"to,omitempty"`
	At      time.Time `json:"at"`
	By      string    `json:"by,omitempty"`
}

// Param is a value the caller supplies at run time, written {{name}} in step arguments.
type Param struct {
	Name string `json:"name"`
	// Example is the value recorded (never for a secret parameter).
	Example string `json:"example,omitempty"`
	// Secret parameters take a <secret>NAME</secret> reference, never a literal value.
	Secret bool `json:"secret,omitempty"`
}

// Step is one tool call.
type Step struct {
	ID   string `json:"id"`
	Tool string `json:"tool"`
	// Args are the call's arguments, without the element it acts on (see Target) and without
	// session, observation and budget parameters, which the runner sets.
	Args json.RawMessage `json:"args,omitempty"`
	// Target is the element the step acts on; To is the drop target of a drag.
	Target *Target `json:"target,omitempty"`
	To     *Target `json:"to,omitempty"`
	Expect *Expect `json:"expect,omitempty"`
	// From is the action log entry the step was made from.
	From string `json:"from,omitempty"`
}

// Target is an element to find again: its accessibility role and name, the selector the agent
// gave (when it did not use an @ref), and the locator bundle recorded when it acted.
type Target struct {
	Desc     string    `json:"desc,omitempty"`
	Role     string    `json:"role,omitempty"`
	Name     string    `json:"name,omitempty"`
	Selector string    `json:"selector,omitempty"`
	Locators *Locators `json:"locators,omitempty"`
}

// Expect is what the page should look like after a step.
type Expect struct {
	// URL is the address the active tab should be on afterwards: scheme, host and path (query
	// and fragment are not compared).
	URL string `json:"url,omitempty"`
}

// Locators is a recorded locator bundle (the page engine writes them; see the action log).
type Locators struct {
	Tag         string          `json:"tag"`
	TestID      *AttrValue      `json:"testid,omitempty"`
	Label       string          `json:"label,omitempty"`
	AriaLabel   string          `json:"aria_label,omitempty"`
	Placeholder string          `json:"placeholder,omitempty"`
	NameAttr    string          `json:"name_attr,omitempty"`
	Type        string          `json:"type,omitempty"`
	Text        string          `json:"text,omitempty"`
	CSS         string          `json:"css,omitempty"`
	XPath       string          `json:"xpath,omitempty"`
	Unique      map[string]bool `json:"unique,omitempty"`
	Shadow      []string        `json:"shadow,omitempty"`
	Frame       []FrameRef      `json:"frame,omitempty"`
	BBox        []float64       `json:"bbox_pct,omitempty"`
}

// AttrValue is a test id attribute and its value.
type AttrValue struct {
	Attr  string `json:"attr"`
	Value string `json:"value"`
}

// FrameRef is the frame an element was in.
type FrameRef struct {
	URL string `json:"url,omitempty"`
	CSS string `json:"css,omitempty"`
}

// StepTools are the tools a script may call. Everything else (reads, sessions, profiles,
// secrets, scripts in the page, network rules, other scripts) is left out.
var StepTools = []string{"open", "click", "fill", "act", "wait", "tabs", "dialog"}

// runnerArgs are set by the runner on every step; a script may not hold them.
var runnerArgs = []string{"session", "observe", "max_tokens"}

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}(/[a-z0-9][a-z0-9._-]{0,63})?$`)
	stepIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	paramPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	// ParamRef matches a parameter reference in a step argument.
	ParamRef  = regexp.MustCompile(`\{\{([a-z][a-z0-9_]{0,31})\}\}`)
	tagRE     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	refRE     = regexp.MustCompile(`^@?e[0-9]+$`)
	testAttrs = []string{"data-testid", "data-test", "data-qa", "data-cy"}
	// maskMark matches the labels the maskers write in place of a hidden value.
	maskMark = regexp.MustCompile(`\[secret(:[^\]]{0,80})?\]|\[redacted\]`)
)

// ValidName reports whether s is a script name: one or two parts of lowercase letters, digits,
// dots, dashes and underscores (such as site/task), each starting with a letter or digit, with
// no "..", and no part Windows would refuse or rewrite (a device name such as nul or com1, or a
// trailing dot), on every OS so scripts can move between machines.
func ValidName(s string) bool {
	if !namePattern.MatchString(s) || strings.Contains(s, "..") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if winpath.NameProblem(part) != "" {
			return false
		}
	}
	return true
}

func nameErr(s string) error {
	return action.New(CodeInvalid, fmt.Sprintf("%q is not a script name", clip(s, 80)),
		"Use lowercase letters, digits, '.', '-' and '_', and at most one '/', such as app.test/invoice.")
}

// CheckName returns an error for a name that is not a script name.
func CheckName(s string) error {
	if !ValidName(s) {
		return nameErr(s)
	}
	return nil
}

// Parse reads a script strictly: the format and version, known fields only, at most maxSteps
// steps (0 means MaxSteps), every step's tool and arguments checked against the tool's own
// schema, every locator against what the recorder writes. Errors are REPLAY_SCRIPT_INVALID and
// say where (line and column for JSON errors, the field path otherwise).
func Parse(b []byte, maxSteps int) (*Script, error) {
	if len(b) > MaxBytes {
		return nil, invalid("", fmt.Sprintf("the script is %d bytes; the limit is %d", len(b), MaxBytes))
	}
	if !utf8.Valid(b) {
		return nil, invalid("", "the script is not UTF-8 text")
	}
	if err := checkDuplicateKeys(b); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var s Script
	if err := dec.Decode(&s); err != nil {
		return nil, jsonErr(b, dec, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("", "the script has more than one JSON value")
	}
	if err := s.Validate(maxSteps); err != nil {
		return nil, err
	}
	return &s, nil
}

// jsonErr turns a decoding error into REPLAY_SCRIPT_INVALID with a line and column.
func jsonErr(b []byte, dec *json.Decoder, err error) error {
	off := dec.InputOffset()
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	switch {
	case errors.As(err, &se):
		off = se.Offset
	case errors.As(err, &te):
		off = te.Offset
	}
	line, col := position(b, off)
	msg := err.Error()
	if f, ok := strings.CutPrefix(msg, "json: unknown field "); ok {
		msg = "unknown field " + f
		// The decoder reports the end of the object; point at the field itself where it can
		// be found (its first use as a key).
		if name, err := strconv.Unquote(f); err == nil {
			if m := regexp.MustCompile(regexp.QuoteMeta(strconv.Quote(name)) + `\s*:`).FindIndex(b); m != nil {
				off = int64(m[0])
			}
		}
		line, col = position(b, off)
	}
	msg = strings.TrimPrefix(msg, "json: ")
	return action.New(CodeInvalid, fmt.Sprintf("line %d, column %d: %s", line, col, clip(msg, 200)),
		"Fix the script file; every field must be one the format knows.")
}

// position returns the 1-based line and column of byte offset off.
func position(b []byte, off int64) (int, int) {
	if off > int64(len(b)) {
		off = int64(len(b))
	}
	if off < 0 {
		off = 0
	}
	pre := b[:off]
	line := bytes.Count(pre, []byte("\n")) + 1
	col := utf8.RuneCount(pre[bytes.LastIndexByte(pre, '\n')+1:]) + 1
	return line, col
}

func invalid(path, msg string) error {
	if path != "" {
		msg = path + ": " + msg
	}
	return action.New(CodeInvalid, msg, "Fix the script, or save it again from a session.")
}

// Validate checks a script (see Parse).
func (s *Script) Validate(maxSteps int) error {
	if maxSteps <= 0 || maxSteps > MaxSteps {
		maxSteps = MaxSteps
	}
	if s.Format != Format {
		return invalid("format", fmt.Sprintf("must be %q", Format))
	}
	if s.Version != Version {
		return invalid("version", fmt.Sprintf("%d is not supported; this build reads version %d", s.Version, Version))
	}
	if !ValidName(s.Name) {
		return invalid("name", fmt.Sprintf("%q is not a script name", clip(s.Name, 80)))
	}
	if err := textField("description", s.Description, maxText); err != nil {
		return err
	}
	if c := s.Created; c != nil {
		for k, v := range map[string]string{"created.session": c.Session, "created.from": c.From, "created.to": c.To, "created.by": c.By} {
			if err := textField(k, v, 200); err != nil {
				return err
			}
		}
	}
	if s.Start != "" {
		if err := checkURL("start", s.Start); err != nil {
			return err
		}
	}
	if len(s.Params) > MaxParams {
		return invalid("params", fmt.Sprintf("%d parameters; at most %d", len(s.Params), MaxParams))
	}
	declared := map[string]bool{}
	for i, p := range s.Params {
		path := fmt.Sprintf("params[%d]", i)
		if !paramPattern.MatchString(p.Name) {
			return invalid(path+".name", "must be lowercase letters, digits and _ (starting with a letter), at most 32")
		}
		if declared[p.Name] {
			return invalid(path+".name", fmt.Sprintf("%q is declared twice", p.Name))
		}
		declared[p.Name] = true
		if p.Secret && p.Example != "" {
			return invalid(path+".example", "a secret parameter has no example")
		}
		if err := textField(path+".example", p.Example, maxValue); err != nil {
			return err
		}
		if vault.HasPlaceholder(p.Example) || ParamRef.MatchString(p.Example) {
			return invalid(path+".example", "must be plain text")
		}
	}
	for i, n := range s.Secrets {
		if !secretName.MatchString(n) {
			return invalid(fmt.Sprintf("secrets[%d]", i), "is not a secret name")
		}
	}
	if len(s.Steps) == 0 {
		return invalid("steps", "the script has no steps")
	}
	if len(s.Steps) > maxSteps {
		return invalid("steps", fmt.Sprintf("%d steps; the limit is %d (record.replay_max_steps)", len(s.Steps), maxSteps))
	}
	ids := map[string]bool{}
	used := map[string]bool{}
	for i := range s.Steps {
		st := &s.Steps[i]
		path := fmt.Sprintf("steps[%d]", i)
		if !stepIDPattern.MatchString(st.ID) {
			return invalid(path+".id", "must be lowercase letters, digits, - and _, at most 32")
		}
		if ids[st.ID] {
			return invalid(path+".id", fmt.Sprintf("%q is used twice", st.ID))
		}
		ids[st.ID] = true
		if err := st.validate(path, declared, used); err != nil {
			return err
		}
	}
	if s.Start != "" {
		for _, m := range ParamRef.FindAllStringSubmatch(s.Start, -1) {
			if !declared[m[1]] {
				return invalid("start", fmt.Sprintf("{{%s}} is not a declared parameter", m[1]))
			}
			used[m[1]] = true
		}
	}
	for _, p := range s.Params {
		if !used[p.Name] {
			return invalid("params", fmt.Sprintf("%q is declared but no step uses {{%s}}", p.Name, p.Name))
		}
	}
	return nil
}

// secretName is what a secret name in a placeholder looks like.
var secretName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_./-]{0,127}$`)

func (st *Step) validate(path string, declared, used map[string]bool) error {
	if !slices.Contains(StepTools, st.Tool) {
		return invalid(path+".tool", fmt.Sprintf("%q cannot be replayed; steps use %s", clip(st.Tool, 40), strings.Join(StepTools, ", ")))
	}
	if len(st.Args) > maxArgsBytes {
		return invalid(path+".args", "too large")
	}
	args := map[string]any{}
	if len(bytes.TrimSpace(st.Args)) > 0 {
		d := json.NewDecoder(bytes.NewReader(st.Args))
		d.UseNumber()
		if err := d.Decode(&args); err != nil || args == nil {
			return invalid(path+".args", "must be a JSON object")
		}
	}
	for _, k := range runnerArgs {
		if _, ok := args[k]; ok {
			return invalid(path+".args."+k, "is set by the runner; remove it")
		}
	}
	if err := textField(path+".from", st.From, 64); err != nil {
		return err
	}
	// Strings: no masked values, parameters declared.
	var bad error
	walkStrings(args, func(p, s string) {
		if bad != nil {
			return
		}
		if maskMark.MatchString(s) {
			bad = invalid(path+".args"+p, "holds a value the masker hid; record the step with a <secret>NAME</secret> placeholder")
			return
		}
		for _, m := range ParamRef.FindAllStringSubmatch(s, -1) {
			if !declared[m[1]] {
				bad = invalid(path+".args"+p, fmt.Sprintf("{{%s}} is not a declared parameter", m[1]))
				return
			}
			used[m[1]] = true
		}
	})
	if bad != nil {
		return bad
	}
	if err := checkPlaceholderSyntax(path+".args", args); err != nil {
		return err
	}
	slots := ElementSlots(st.Tool, args)
	if st.Target != nil {
		if !slices.Contains(slots, "target") {
			return invalid(path+".target", "this step does not act on an element")
		}
		if _, ok := args["target"]; ok {
			return invalid(path+".args.target", "is set from the step's target; remove it")
		}
		if err := st.Target.validate(path + ".target"); err != nil {
			return err
		}
	}
	if st.To != nil {
		if !slices.Contains(slots, "to") {
			return invalid(path+".to", "only a drag has a drop target")
		}
		if _, ok := args["to"]; ok {
			return invalid(path+".args.to", "is set from the step's drop target; remove it")
		}
		if err := st.To.validate(path + ".to"); err != nil {
			return err
		}
	}
	for _, k := range slots {
		v, _ := args[k].(string)
		if refRE.MatchString(strings.TrimSpace(v)) {
			return invalid(path+".args."+k, "an @ref belongs to one page load; give the element as a target with locators")
		}
	}
	if _, ok := args["fields"]; ok && st.Tool == "fill" {
		return invalid(path+".args.fields", "fill one field per step")
	}
	if s, ok := args["submit"]; ok && st.Tool == "fill" && s != nil {
		return invalid(path+".args.submit", "submit as a step of its own (a click, or act press Enter)")
	}
	if st.Tool == "wait" {
		if f, _ := args["for"].(string); f == "element" || f == "gone" {
			if v, _ := args["value"].(string); refRE.MatchString(strings.TrimSpace(v)) {
				return invalid(path+".args.value", "an @ref belongs to one page load; wait for a selector")
			}
		}
	}
	if e := st.Expect; e != nil && e.URL != "" {
		if err := checkURL(path+".expect.url", e.URL); err != nil {
			return err
		}
		for _, m := range ParamRef.FindAllStringSubmatch(e.URL, -1) {
			if !declared[m[1]] {
				return invalid(path+".expect.url", fmt.Sprintf("{{%s}} is not a declared parameter", m[1]))
			}
			used[m[1]] = true
		}
	}
	// The tool's own schema and rules, with a stand-in for the element the runner finds and for
	// each parameter.
	probe := map[string]any{}
	for k, v := range args {
		probe[k] = v
	}
	if st.Target != nil {
		probe["target"] = "@e1"
	}
	if st.To != nil {
		probe["to"] = "@e2"
	}
	spec, ok := tools.Lookup(st.Tool)
	if !ok {
		return invalid(path+".tool", "unknown tool")
	}
	raw, err := json.Marshal(substitute(probe, func(string) string { return "x" }))
	if err != nil {
		return invalid(path+".args", "cannot be encoded")
	}
	if err := spec.Validate(raw); err != nil {
		e := action.AsError(err)
		return invalid(path+".args", clip(e.Message, 300))
	}
	return nil
}

// checkPlaceholderSyntax refuses malformed secret placeholders anywhere in args.
func checkPlaceholderSyntax(path string, args map[string]any) error {
	var bad error
	walkStrings(args, func(p, s string) {
		if bad == nil && vault.HasPlaceholder(s) {
			if _, err := vault.ParsePlaceholders(s); err != nil {
				bad = invalid(path+p, "has a malformed secret placeholder")
			}
		}
	})
	return bad
}

func (t *Target) validate(path string) error {
	for k, v := range map[string]string{"desc": t.Desc, "role": t.Role, "name": t.Name, "selector": t.Selector} {
		if err := textField(path+"."+k, v, maxValue); err != nil {
			return err
		}
	}
	if refRE.MatchString(strings.TrimSpace(t.Selector)) {
		return invalid(path+".selector", "an @ref belongs to one page load")
	}
	if vault.HasPlaceholder(t.Selector) || maskMark.MatchString(t.Selector) {
		return invalid(path+".selector", "must be a plain selector")
	}
	if t.Selector != "" {
		if err := CheckSelector(t.Selector); err != nil {
			return invalid(path+".selector", err.Error())
		}
	}
	if t.Role != "" && !roleRE.MatchString(t.Role) {
		return invalid(path+".role", "is not an accessibility role")
	}
	if t.Locators == nil && t.Selector == "" && (t.Role == "" || t.Name == "") {
		return invalid(path, "has nothing to find the element by (locators, a selector, or a role and name)")
	}
	if l := t.Locators; l != nil {
		return l.validate(path + ".locators")
	}
	return nil
}

var roleRE = regexp.MustCompile(`^[A-Za-z][A-Za-z-]{0,63}$`)

func (l *Locators) validate(path string) error {
	if !tagRE.MatchString(l.Tag) {
		return invalid(path+".tag", "is not an element name")
	}
	if t := l.TestID; t != nil {
		if !slices.Contains(testAttrs, t.Attr) {
			return invalid(path+".testid.attr", "must be one of "+strings.Join(testAttrs, ", "))
		}
		if err := textField(path+".testid.value", t.Value, maxValue); err != nil {
			return err
		}
	}
	for k, v := range map[string]string{"label": l.Label, "aria_label": l.AriaLabel, "placeholder": l.Placeholder,
		"name_attr": l.NameAttr, "type": l.Type, "text": l.Text} {
		if err := textField(path+"."+k, v, maxValue); err != nil {
			return err
		}
		if maskMark.MatchString(v) {
			return invalid(path+"."+k, "holds a masked value")
		}
	}
	if l.CSS != "" {
		if err := CheckCSS(l.CSS); err != nil {
			return invalid(path+".css", err.Error())
		}
	}
	if l.XPath != "" {
		if err := CheckXPath(l.XPath); err != nil {
			return invalid(path+".xpath", err.Error())
		}
	}
	for k := range l.Unique {
		if k != "css" && k != "xpath" && k != "text" {
			return invalid(path+".unique", fmt.Sprintf("unknown key %q", clip(k, 20)))
		}
	}
	if len(l.Shadow) > 10 {
		return invalid(path+".shadow", "too many shadow hosts")
	}
	for i, h := range l.Shadow {
		if _, _, err := ParseHost(h); err != nil {
			return invalid(fmt.Sprintf("%s.shadow[%d]", path, i), err.Error())
		}
	}
	if len(l.Frame) > 4 {
		return invalid(path+".frame", "too many frames")
	}
	for i, f := range l.Frame {
		if err := textField(fmt.Sprintf("%s.frame[%d].url", path, i), f.URL, maxURL); err != nil {
			return err
		}
		if err := textField(fmt.Sprintf("%s.frame[%d].css", path, i), f.CSS, maxValue); err != nil {
			return err
		}
	}
	if len(l.BBox) != 0 && len(l.BBox) != 4 {
		return invalid(path+".bbox_pct", "must have four numbers")
	}
	return nil
}

// ParseHost splits a recorded shadow host ("tag" or "tag#escaped-id") into its element name and
// the CSS-escaped id.
func ParseHost(h string) (tag, escapedID string, err error) {
	tag, escapedID, _ = strings.Cut(h, "#")
	if !tagRE.MatchString(tag) {
		return "", "", errors.New("is not an element name")
	}
	if len(escapedID) > maxValue || strings.ContainsAny(escapedID, "\n\x00") {
		return "", "", errors.New("is not an escaped id")
	}
	return tag, escapedID, nil
}

func checkURL(path, u string) error {
	if err := textField(path, u, maxURL); err != nil {
		return err
	}
	low := strings.ToLower(u)
	if !strings.HasPrefix(low, "https://") && !strings.HasPrefix(low, "http://") {
		return invalid(path, "must be an http or https address")
	}
	if maskMark.MatchString(u) || vault.HasPlaceholder(u) {
		return invalid(path, "holds a masked value or a placeholder")
	}
	return nil
}

func textField(path, v string, n int) error {
	if utf8.RuneCountInString(v) > n {
		return invalid(path, fmt.Sprintf("is longer than %d characters", n))
	}
	if strings.ContainsRune(v, 0) {
		return invalid(path, "holds a NUL character")
	}
	return nil
}

// ElementSlots returns the arguments of a call to tool that name an element: the ones a step's
// target (and a drag's drop target) fill in.
func ElementSlots(tool string, args map[string]any) []string {
	switch tool {
	case "click":
		return []string{"target"}
	case "fill":
		return []string{"target"}
	case "act":
		switch a, _ := args["action"].(string); a {
		case "drag":
			return []string{"target", "to"}
		case "mouse":
			return nil
		}
		return []string{"target"}
	}
	return nil
}

// walkStrings calls f with the path and value of every string in v (keys excluded).
func walkStrings(v any, f func(path, s string)) {
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch t := v.(type) {
		case string:
			f(path, t)
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				walk(t[k], path+"."+k)
			}
		case []any:
			for i, x := range t {
				walk(x, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	walk(v, "")
}

// substitute returns a copy of v with every {{name}} in a string replaced by value(name).
// Replacement is one pass: a value that itself looks like {{other}} is not expanded again.
func substitute(v any, value func(name string) string) any {
	switch t := v.(type) {
	case string:
		if !strings.Contains(t, "{{") {
			return t
		}
		return ParamRef.ReplaceAllStringFunc(t, func(m string) string {
			return value(ParamRef.FindStringSubmatch(m)[1])
		})
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = substitute(x, value)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = substitute(x, value)
		}
		return out
	}
	return v
}

// Encode returns the script as indented JSON, without HTML escaping (placeholders stay
// readable).
func (s *Script) Encode() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SecretNames returns the secret names the steps' placeholders use, sorted.
func (s *Script) SecretNames() []string {
	seen := map[string]bool{}
	for _, st := range s.Steps {
		var args any
		if json.Unmarshal(st.Args, &args) != nil {
			continue
		}
		walkStrings(args, func(_, v string) {
			if !vault.HasPlaceholder(v) {
				return
			}
			parts, err := vault.ParsePlaceholders(v)
			if err != nil {
				return
			}
			for _, p := range parts {
				if p.Kind != vault.PartLiteral {
					seen[p.Name] = true
				}
			}
		})
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Step returns the step with id, and its index.
func (s *Script) Step(id string) (*Step, int) {
	for i := range s.Steps {
		if s.Steps[i].ID == id {
			return &s.Steps[i], i
		}
	}
	return nil, -1
}

// Describe is a short description of a step: its tool, action and element.
func (st *Step) Describe() string {
	var b strings.Builder
	b.WriteString(st.Tool)
	var args map[string]any
	_ = json.Unmarshal(st.Args, &args)
	if a, ok := args["action"].(string); ok && a != "" {
		b.WriteString(" " + a)
	}
	if st.Tool == "open" {
		if u, ok := args["url"].(string); ok {
			b.WriteString(" " + clip(u, 120))
		} else if g, ok := args["go"].(string); ok {
			b.WriteString(" " + g)
		}
	}
	if t := st.Target; t != nil {
		switch {
		case t.Desc != "":
			b.WriteString(" " + clip(t.Desc, 120))
		case t.Role != "" || t.Name != "":
			b.WriteString(" " + clip(strings.TrimSpace(t.Role+" "+strconvQuote(t.Name)), 120))
		case t.Selector != "":
			b.WriteString(" " + clip(t.Selector, 120))
		}
	} else if v, ok := args["target"].(string); ok && v != "" {
		b.WriteString(" " + clip(v, 120))
	}
	return b.String()
}

func strconvQuote(s string) string {
	if s == "" {
		return ""
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// clip cuts s to n runes, marking the cut.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// DecodeArgs decodes a step's arguments (numbers kept as written).
func (st *Step) DecodeArgs() (map[string]any, error) {
	args := map[string]any{}
	if len(bytes.TrimSpace(st.Args)) == 0 {
		return args, nil
	}
	d := json.NewDecoder(bytes.NewReader(st.Args))
	d.UseNumber()
	if err := d.Decode(&args); err != nil {
		return nil, err
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

// Bind returns a step's arguments with every {{name}} replaced by its value.
func Bind(args map[string]any, values map[string]string) map[string]any {
	out, _ := substitute(args, func(n string) string { return values[n] }).(map[string]any)
	return out
}

// BindString replaces every {{name}} in s by its value.
func BindString(s string, values map[string]string) string {
	out, _ := substitute(s, func(n string) string { return values[n] }).(string)
	return out
}

// checkDuplicateKeys refuses an object that names a key twice, at any depth (the decoder would
// keep the last one, so a reader of the file and a run would see different scripts).
func checkDuplicateKeys(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	type frame struct {
		obj    bool
		keys   map[string]bool
		expect bool // the next token in an object is a key
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return jsonErr(b, dec, err)
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.obj && top.expect {
			if k, ok := tok.(string); ok {
				if top.keys[k] {
					line, col := position(b, dec.InputOffset())
					return action.New(CodeInvalid, fmt.Sprintf("line %d, column %d: the key %s is given twice", line, col, strconv.Quote(clip(k, 60))),
						"Keep one of them; a script names each field once.")
				}
				top.keys[k] = true
				top.expect = false
				continue
			}
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, &frame{obj: true, keys: map[string]bool{}, expect: true})
				continue
			case '[':
				stack = append(stack, &frame{})
				continue
			default:
				stack = stack[:len(stack)-1]
			}
		}
		// A value ended: the enclosing object expects a key next.
		if len(stack) > 0 && stack[len(stack)-1].obj {
			stack[len(stack)-1].expect = true
		}
	}
}

// CheckStrings decodes a script file and refuses it when mask changes any of its strings, keys
// included: a value the masker would hide must not reach a page through a script, however the
// file spells it (a \u escape included).
func CheckStrings(b []byte, mask func(string) string) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return invalid("", "the script is not JSON")
	}
	bad := ""
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if bad != "" {
			return
		}
		switch t := v.(type) {
		case string:
			if mask(t) != t {
				bad = path
			}
		case map[string]any:
			for k, x := range t {
				if mask(k) != k {
					bad = path + ".<key>"
					return
				}
				walk(path+"."+k, x)
			}
		case []any:
			for i, x := range t {
				walk(fmt.Sprintf("%s[%d]", path, i), x)
			}
		}
	}
	walk("", v)
	if bad != "" {
		return action.New(CodeInvalid, "the script holds a value the masker hides (at "+strings.TrimPrefix(clip(bad, 120), ".")+"), so it is not used",
			"Type secrets as <secret>NAME</secret>; a script never holds a secret's value.")
	}
	return nil
}
