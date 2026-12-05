package replay

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
)

const goodScript = `{
  "format": "reya-replay",
  "version": 1,
  "name": "app.test/sign-in",
  "params": [{"name": "email", "example": "ops@app.test"}, {"name": "pass", "secret": true}],
  "secrets": ["VPASS"],
  "steps": [
    {"id": "s1", "tool": "open", "args": {"url": "https://app.test/login"}, "expect": {"url": "https://app.test/login"}},
    {"id": "s2", "tool": "fill", "args": {"value": "{{email}}"},
     "target": {"desc": "textbox \"Email\"", "role": "textbox", "name": "Email",
       "locators": {"tag": "input", "testid": {"attr": "data-testid", "value": "email"}, "label": "Email",
         "css": "#email", "xpath": "//*[@id=\"email\"]", "unique": {"css": true}}}},
    {"id": "s3", "tool": "fill", "args": {"value": "{{pass}}"}, "target": {"selector": "#pw"}},
    {"id": "s4", "tool": "fill", "args": {"value": "<secret>VPASS</secret>"}, "target": {"role": "textbox", "name": "Code"}},
    {"id": "s5", "tool": "click", "target": {"role": "button", "name": "Sign in"}, "expect": {"url": "https://app.test/home"}},
    {"id": "s6", "tool": "wait", "args": {"for": "url", "value": "**/home"}}
  ]
}`

func codeOf(err error) action.Code {
	if err == nil {
		return ""
	}
	return action.AsError(err).Code
}

func TestParseValid(t *testing.T) {
	s, err := Parse([]byte(goodScript), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Steps) != 6 || s.Steps[1].Target.Locators.TestID.Value != "email" {
		t.Fatalf("parsed = %+v", s)
	}
	if got := s.SecretNames(); len(got) != 1 || got[0] != "VPASS" {
		t.Errorf("secret names = %v", got)
	}
	args, _ := s.Steps[1].DecodeArgs()
	bound := Bind(args, map[string]string{"email": "a@b.test"})
	if bound["value"] != "a@b.test" {
		t.Errorf("bound = %v", bound)
	}
	// One pass: a value that looks like a reference is not expanded again.
	bound = Bind(args, map[string]string{"email": "{{pass}}"})
	if bound["value"] != "{{pass}}" {
		t.Errorf("bound twice = %v", bound)
	}
	// Encode round-trips.
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(b, 0); err != nil {
		t.Fatalf("re-parse: %v\n%s", err, b)
	}
}

func TestParseRefuses(t *testing.T) {
	edit := func(old, new string) string {
		if !strings.Contains(goodScript, old) {
			t.Fatalf("fixture has no %q", old)
		}
		return strings.Replace(goodScript, old, new, 1)
	}
	for _, tc := range []struct {
		name, doc, want string
	}{
		{"unknown field", edit(`"version": 1,`, `"version": 1, "run": "rm -rf /",`), "line 3, column 17: unknown field"},
		{"version", edit(`"version": 1`, `"version": 2`), "version"},
		{"format", edit(`"reya-replay"`, `"other"`), "format"},
		{"name traversal", edit(`"app.test/sign-in"`, `"../../etc/passwd"`), "name"},
		{"name depth", edit(`"app.test/sign-in"`, `"a/b/c"`), "name"},
		{"tool", edit(`"tool": "open"`, `"tool": "eval"`), "steps[0].tool"},
		{"tool session", edit(`"tool": "open"`, `"tool": "session"`), "steps[0].tool"},
		{"runner arg", edit(`{"url": "https://app.test/login"}`, `{"url": "https://app.test/login", "session": "other"}`), "steps[0].args.session"},
		{"bad args", edit(`{"url": "https://app.test/login"}`, `{"url": "https://app.test/login", "evil": 1}`), "steps[0].args"},
		{"ref target", edit(`"args": {"value": "{{pass}}"}, "target": {"selector": "#pw"}`, `"args": {"value": "{{pass}}", "target": "@e3"}`), "steps[2].args.target"},
		{"ref selector", edit(`{"selector": "#pw"}`, `{"selector": "@e3"}`), "steps[2].target.selector"},
		{"masked", edit(`"<secret>VPASS</secret>"`, `"[secret:VPASS]"`), "masker"},
		{"undeclared", edit(`"{{email}}"`, `"{{mail}}"`), "not a declared parameter"},
		{"unused", edit(`"{{email}}"`, `"ops@app.test"`), "declared but no step uses"},
		{"secret example", edit(`{"name": "pass", "secret": true}`, `{"name": "pass", "secret": true, "example": "x"}`), "example"},
		{"bad placeholder", edit(`"<secret>VPASS</secret>"`, `"<secret>VPASS"`), "placeholder"},
		{"fields", edit(`"args": {"value": "{{email}}"}`, `"args": {"fields": {"#a": "{{email}}"}}`), "fields"},
		{"css shape", edit(`"css": "#email"`, `"css": "input:has(+ *)"`), "locators.css"},
		{"xpath shape", edit(`"xpath": "//*[@id=\"email\"]"`, `"xpath": "//input[contains(@value,'a')]"`), "locators.xpath"},
		{"testid attr", edit(`"attr": "data-testid"`, `"attr": "onclick"`), "testid.attr"},
		{"nothing to find", edit(`{"role": "textbox", "name": "Code"}`, `{"role": "textbox"}`), "nothing to find"},
		{"duplicate id", edit(`"id": "s2"`, `"id": "s1"`), "used twice"},
		{"no steps", `{"format":"reya-replay","version":1,"name":"x","steps":[]}`, "no steps"},
		{"trailing", goodScript + `{}`, "more than one JSON value"},
	} {
		_, err := Parse([]byte(tc.doc), 0)
		if codeOf(err) != CodeInvalid || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %s about %q", tc.name, err, CodeInvalid, tc.want)
		}
	}
	if _, err := Parse([]byte(goodScript), 3); codeOf(err) != CodeInvalid || !strings.Contains(err.Error(), "limit is 3") {
		t.Errorf("step limit: %v", err)
	}
	if _, err := Parse(make([]byte, MaxBytes+1), 0); codeOf(err) != CodeInvalid {
		t.Errorf("size limit: %v", err)
	}
}

func TestSelectorShapes(t *testing.T) {
	for _, ok := range []string{
		"#email", `#\31 23`, "input", `button[data-testid="submit"]`, `input[name="q"]`,
		"main > form:nth-of-type(2) > input:nth-of-type(1)", `div[aria-label="Close \"x\""]`, "*",
	} {
		if err := CheckCSS(ok); err != nil {
			t.Errorf("CheckCSS(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "input:has(*)", "a, b", "a b", `input[value="x"]`, `a[href^="x"]`, "a ~ b", "a + b",
		strings.Repeat("a > ", 8) + "a", `input[name="unterminated]`, "#a:hover", "/* */a",
	} {
		if err := CheckCSS(bad); err == nil {
			t.Errorf("CheckCSS(%q) passed", bad)
		}
	}
	for _, ok := range []string{
		`//*[@id="email"]`, `//*[@data-testid="go"]`, `//button[normalize-space()="Sign in"]`,
		`//input[@name="q"]`, `//*[@id="main"]/form[1]/input[2]`, `/html[1]/body[1]/div[3]`,
		`//button[normalize-space()=concat("a",'"',"b")]`,
	} {
		if err := CheckXPath(ok); err != nil {
			t.Errorf("CheckXPath(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", `//*[@onclick="x"]`, `//input[contains(@value,"a")]`, `//a | //b`, `//*[@id="a" or 1=1]`,
		`//button[normalize-space()=string(//secret)]`, `//*[@id="a"]/..`, `//*[@id="a"]//*`,
	} {
		if err := CheckXPath(bad); err == nil {
			t.Errorf("CheckXPath(%q) passed", bad)
		}
	}
}

func TestLibrary(t *testing.T) {
	root := filepath.Join(t.TempDir(), "replays")
	lib := Library{Root: root}
	for _, bad := range []string{"../x", "a/../../x", "/etc/passwd", "a\\b", "A", "a/b/c", "", ".hidden", "a..b"} {
		if _, err := lib.Path(bad); err == nil {
			t.Errorf("Path(%q) passed", bad)
		}
		if _, err := lib.Write(bad, []byte("{}"), true); err == nil {
			t.Errorf("Write(%q) passed", bad)
		}
	}
	p, err := lib.Write("app.test/sign-in", []byte(goodScript), false)
	if err != nil {
		t.Fatal(err)
	}
	if p != filepath.Join(root, "app.test", "sign-in.json") {
		t.Errorf("path = %s", p)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(p)
		di, _ := os.Stat(filepath.Dir(p))
		if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
			t.Errorf("modes = %v %v", fi.Mode(), di.Mode())
		}
	}
	if _, err := lib.Write("app.test/sign-in", []byte("{}"), false); codeOf(err) != CodeExists {
		t.Errorf("overwrite without replace: %v", err)
	}
	if b, _, _ := lib.Read("app.test/sign-in"); string(b) != goodScript {
		t.Error("an overwrite without replace changed the file")
	}
	if _, err := lib.Write("app.test/sign-in", []byte(goodScript+" "), true); err != nil {
		t.Errorf("replace: %v", err)
	}
	if _, err := lib.Write("broken", []byte("{"), false); err != nil {
		t.Fatal(err)
	}
	infos, err := lib.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 2 || infos[0].Name != "app.test/sign-in" || infos[0].Steps != 6 || infos[1].Name != "broken" || infos[1].Problem == "" {
		t.Errorf("list = %+v", infos)
	}
	if _, _, err := lib.Read("nope"); codeOf(err) != CodeNotFound {
		t.Errorf("read missing: %v", err)
	}
	if err := lib.Delete("broken"); err != nil || lib.Has("broken") {
		t.Errorf("delete: %v", err)
	}
	if err := lib.Delete("broken"); codeOf(err) != CodeNotFound {
		t.Errorf("delete missing: %v", err)
	}

	// No symbolic link on the way, at the folder or at the file.
	if runtime.GOOS == "windows" {
		return
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.json"), []byte(goodScript), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lib.Read("linked/x"); codeOf(err) != CodeNotFound {
		t.Errorf("read through a linked folder: %v", err)
	}
	if _, err := lib.Write("linked/y", []byte(goodScript), false); err == nil {
		t.Error("write through a linked folder passed")
	}
	if _, err := os.Stat(filepath.Join(outside, "y.json")); err == nil {
		t.Error("a file was written outside the library")
	}
	if err := os.Symlink(filepath.Join(outside, "x.json"), filepath.Join(root, "file.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lib.Read("file"); codeOf(err) != CodeNotFound {
		t.Errorf("read a linked file: %v", err)
	}
	if _, err := lib.Write("file", []byte(goodScript), true); err == nil {
		t.Error("replacing a linked script passed")
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "x.json")); string(b) != goodScript {
		t.Error("replacing a linked script wrote through the link")
	}
}

// entry builds an action log entry as the store returns it.
func entry(id, tool, args, after string, targets ...record.Target) record.Entry {
	e := record.Entry{ID: id, Tool: tool, Args: json.RawMessage(args), URLBefore: "https://app.test/login", URLAfter: after, OK: true, Targets: targets}
	var a map[string]any
	_ = json.Unmarshal([]byte(args), &a)
	e.Action, _ = a["action"].(string)
	return e
}

func loc(js string) json.RawMessage { return json.RawMessage(js) }

func testLog() []record.Entry {
	email := record.Target{Ref: "@e3", Role: "textbox", Name: "Email", Desc: `textbox "Email"`,
		Locators: loc(`{"tag":"input","testid":{"attr":"data-testid","value":"email"},"label":"Email","css":"#email","xpath":"//*[@id=\"email\"]","unique":{"css":true,"xpath":true}}`)}
	pw := record.Target{Ref: "@e4", Role: "textbox", Name: "Password",
		Locators: loc(`{"tag":"input","label":"Password","css":"#pw","xpath":"//*[@id=\"pw\"]","type":"password","unique":{"css":true}}`)}
	btn := record.Target{Ref: "@e5", Role: "button", Name: "Sign in",
		Locators: loc(`{"tag":"button","text":"Sign in","css":"form > button:nth-of-type(1)","unique":{"text":true},"bad":"ignored"}`)}
	failed := entry("a_000004", "click", `{"target":"text=Nope"}`, "https://app.test/login")
	failed.OK = false
	private := entry("a_000005", "fill", `{"target":"#secret-note","value":"for my eyes"}`, "https://app.test/login")
	private.Private = true
	return []record.Entry{
		entry("a_000001", "open", `{"url":"https://app.test/login?next=%2F","observe":"compact","session":"s_1"}`, "https://app.test/login?next=%2F"),
		entry("a_000002", "snapshot", `{}`, "https://app.test/login"),
		entry("a_000003", "fill", `{"fields":{"@e4":"<secret>VPASS</secret>","@e3":"ops@app.test"},"submit":"@e5"}`, "https://app.test/home#top", pw, email, btn),
		failed,
		private,
		entry("a_000006", "eval", `{"expression":"1"}`, "https://app.test/home"),
		entry("a_000007", "click", `{"target":"text=Invoices"}`, "https://app.test/invoices",
			record.Target{Ref: "@e9", Role: "link", Name: "Invoices", Locators: loc(`{"tag":"a","text":"Invoices","unique":{"text":true}}`)}),
	}
}

func TestConvert(t *testing.T) {
	mask := func(s string) string { return strings.ReplaceAll(s, "hunter2pass", "[secret:VPASS]") }
	saved, err := Convert(testLog(), SaveOptions{Name: "app.test/sign-in", Session: "s_1", Params: map[string]string{"email": "ops@app.test"},
		Mask: mask, By: "test", Now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	s := saved.Script
	if saved.Kept != 3 || saved.Dropped != 4 || len(saved.Warnings) < 3 {
		t.Errorf("kept %d dropped %d warnings %q", saved.Kept, saved.Dropped, saved.Warnings)
	}
	var tools []string
	for _, st := range s.Steps {
		tools = append(tools, st.ID+":"+st.Tool)
	}
	if got := strings.Join(tools, " "); got != "s1:open s2:fill s3:fill s4:click s5:click" {
		t.Fatalf("steps = %s", got)
	}
	b, _ := s.Encode()
	doc := string(b)
	for _, want := range []string{`"{{email}}"`, `"<secret>VPASS</secret>"`, `"url": "https://app.test/login?next=%2F"`,
		`"expect": {`, `"url": "https://app.test/home"`, `"secrets": [`, `"from": "a_000003"`} {
		if !strings.Contains(doc, want) {
			t.Errorf("script lacks %s:\n%s", want, doc)
		}
	}
	for _, st := range s.Steps {
		if a, _ := st.DecodeArgs(); a["session"] != nil || a["observe"] != nil {
			t.Errorf("step %s keeps runner arguments: %v", st.ID, a)
		}
	}
	for _, not := range []string{"for my eyes", "Nope", "submit", "fields", `"bad"`, "@e"} {
		if strings.Contains(doc, not) {
			t.Errorf("script holds %q:\n%s", not, doc)
		}
	}
	// Fields keep the order the elements were found in: the password field came first.
	if s.Steps[1].Target.Name != "Password" || s.Steps[2].Target.Name != "Email" || s.Steps[3].Target.Name != "Sign in" {
		t.Errorf("field order: %+v %+v %+v", s.Steps[1].Target, s.Steps[2].Target, s.Steps[3].Target)
	}
	if s.Steps[4].Target.Selector != "text=Invoices" {
		t.Errorf("a selector the agent used is kept: %+v", s.Steps[4].Target)
	}
	if _, err := Parse(b, 0); err != nil {
		t.Errorf("saved script does not parse: %v", err)
	}

	// Last and a range.
	saved, err = Convert(testLog(), SaveOptions{Name: "x", Last: 1})
	if err != nil || len(saved.Script.Steps) != 1 || saved.Script.Start != "https://app.test/login" {
		t.Errorf("last 1: %+v %v", saved, err)
	}
	if _, err := Convert(testLog(), SaveOptions{Name: "x", From: "a_000002", To: "a_000002"}); codeOf(err) != CodeInvalid {
		t.Errorf("a range of reads: %v", err)
	}
	if _, err := Convert(testLog(), SaveOptions{Name: "x", From: "a_000099"}); codeOf(err) != CodeParamInvalid {
		t.Errorf("a missing id: %v", err)
	}

	// A secret placeholder as a parameter value makes a secret parameter.
	saved, err = Convert(testLog(), SaveOptions{Name: "x", Params: map[string]string{"pass": "<secret>VPASS</secret>"}})
	if err != nil {
		t.Fatal(err)
	}
	if p := saved.Script.Params; len(p) != 1 || !p[0].Secret || p[0].Example != "" || len(saved.Script.Secrets) != 0 {
		t.Errorf("secret param: %+v secrets %v", p, saved.Script.Secrets)
	}

	for _, tc := range []struct {
		name   string
		params map[string]string
		want   action.Code
	}{
		{"secret value", map[string]string{"pass": "hunter2pass"}, CodeParamInvalid},
		{"unused", map[string]string{"email": "nobody@else"}, CodeParamInvalid},
		{"short", map[string]string{"email": "o"}, CodeParamInvalid},
		{"bad name", map[string]string{"Email": "ops@app.test"}, CodeParamInvalid},
	} {
		if _, err := Convert(testLog(), SaveOptions{Name: "x", Params: tc.params, Mask: mask}); codeOf(err) != tc.want {
			t.Errorf("%s: err = %v, want %s", tc.name, err, tc.want)
		}
	}

	// A value the masker hid, or one the log cut, cannot be replayed.
	for _, args := range []string{
		`{"target":"#q","value":"[secret:VPASS]"}`,
		`{"target":"#q","value":"` + strings.Repeat("a", 2000) + `…"}`,
		`{"target":"#q","value":"{{x}}"}`,
		`{"_omitted":true}`,
	} {
		log := []record.Entry{entry("a_000001", "fill", args, "https://app.test/")}
		if _, err := Convert(log, SaveOptions{Name: "x"}); codeOf(err) != CodeInvalid {
			t.Errorf("%.40s: err = %v", args, err)
		}
	}
}

func TestCheckSelectorAndStrings(t *testing.T) {
	for _, ok := range []string{"text=Sign in", `role=button[name="Save"]`, "role=textbox", "#email", "css=#email",
		`xpath=//*[@id="a"]`, `//button[normalize-space()="Go"]`} {
		if err := CheckSelector(ok); err != nil {
			t.Errorf("CheckSelector(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "text=", ".a .b", "css=a:has(b)", "role=button[name=x] extra", "xpath=//a | //b", "a\nb", "div:hover"} {
		if err := CheckSelector(bad); err == nil {
			t.Errorf("CheckSelector(%q) passed", bad)
		}
	}
	// A selector of another shape in a script is refused on load.
	doc := strings.Replace(goodScript, `{"selector": "#pw"}`, `{"selector": "body *:not(.x)"}`, 1)
	if _, err := Parse([]byte(doc), 0); codeOf(err) != CodeInvalid || !strings.Contains(err.Error(), "steps[2].target.selector") {
		t.Errorf("odd selector: %v", err)
	}
	mask := func(s string) string { return strings.ReplaceAll(s, "hunter2pass", "[secret]") }
	if err := CheckStrings([]byte(goodScript), mask); err != nil {
		t.Errorf("clean script: %v", err)
	}
	for _, doc := range []string{
		strings.Replace(goodScript, `"<secret>VPASS</secret>"`, `"\u0068unter2pass"`, 1),
		strings.Replace(goodScript, `"url": "https://app.test/login"`, `"url": "https://app.test/login", "hunter2pass": 1`, 1),
	} {
		if err := CheckStrings([]byte(doc), mask); codeOf(err) != CodeInvalid {
			t.Errorf("escaped secret: %v", err)
		}
	}
}
