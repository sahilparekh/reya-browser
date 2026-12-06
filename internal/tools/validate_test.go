package tools

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func validate(t *testing.T, tool, args string) *action.Error {
	t.Helper()
	s, ok := Lookup(tool)
	if !ok {
		t.Fatalf("no tool %s", tool)
	}
	err := s.Validate(json.RawMessage(args))
	if err == nil {
		return nil
	}
	ae, ok := err.(*action.Error)
	if !ok {
		t.Fatalf("Validate returned %T, want *action.Error", err)
	}
	return ae
}

// TestUnknownKeyIsNamed checks strict argument validation.
//
// An unknown key {"urll":…} yields INVALID_PARAMS naming urll, with
// "did you mean url" and the list of valid params in the hint.
func TestUnknownKeyIsNamed(t *testing.T) {
	e := validate(t, "open", `{"urll":"https://example.com"}`)
	if e == nil || e.Code != CodeInvalidParams {
		t.Fatalf("got %+v, want INVALID_PARAMS", e)
	}
	if !strings.Contains(e.Message, `"urll"`) || !strings.Contains(e.Message, "did you mean url") {
		t.Errorf("message %q should name urll and suggest url", e.Message)
	}
	if !strings.Contains(e.Hint, "url") || !strings.Contains(e.Hint, "session") {
		t.Errorf("hint %q should list valid params", e.Hint)
	}

	// Through Invoke, rendered as agents see it.
	res := Invoke(t.Context(), &Call{Tool: "open", Args: json.RawMessage(`{"urll":"x"}`)})
	text := Render(res, ModeText)
	if !res.IsError() || !strings.HasPrefix(text, `error INVALID_PARAMS: unknown param "urll" (did you mean url?)`) {
		t.Errorf("rendered: %q", text)
	}
}

// TestValidationProblems covers the other schema checks.
//
// Wrong types, bad enum values, nested unknown keys, missing required keys.
func TestValidationProblems(t *testing.T) {
	cases := []struct {
		tool, args string
		want       []string // substrings of the message; nil means valid
	}{
		{"open", `{"url":"https://example.com"}`, nil},
		{"snapshot", `null`, nil},
		{"open", `{"url":"https://example.com","go":null,"session":null}`, nil},
		{"tabs", `{"action":null}`, []string{`missing required param "action"`}},
		{"snapshot", ``, nil},
		{"open", `{"url":5}`, []string{"url must be a string"}},
		{"open", `[1]`, []string{"arguments must be a JSON object"}},
		{"open", `{`, []string{"not valid JSON"}},
		{"open", `{"go":"bak"}`, []string{`go: "bak" is not one of back|forward|reload`, "did you mean back"}},
		{"tabs", `{}`, []string{`missing required param "action"`}},
		{"tabs", `{"action":"swich","tab":"t2"}`, []string{"did you mean switch"}},
		{"network", `{"action":"list","filter":{"urll":"x"}}`, []string{`unknown param "filter.urll"`, "did you mean filter.url"}},
		{"network", `{"action":"route","route":{"match":"x"}}`, []string{`missing required param "route.action"`}},
		{"network", `{"action":"route","route":{"match":"x","action":"drop"}}`, []string{`route.action: "drop" is not one of block|mock|modify`}},
		{"batch", `{"steps":[{"tool":"click","args":{"target":"@e1"}}]}`, nil},
		{"batch", `{"steps":[{"tool":"eval"}]}`, []string{`steps[0].tool: "eval" is not one of`}},
		{"session", `{"action":"configure","block":["images","css"]}`, []string{`block[1]: "css" is not one of images|fonts|media|ads`}},
		{"session", `{"action":"configure","permissions":{"geolocation":"allow"}}`, []string{`permissions.geolocation: "allow" is not one of grant|deny`}},
		{"fill", `{"fields":{"@e1":"text","@e2":true,"@e3":["a.pdf"]}}`, nil},
		{"fill", `{"fields":{"@e1":3}}`, nil},
		{"fill", `{"fields":{"@e1":{"a":1}}}`, []string{"fields.@e1 must be a string or a number or true or false or a list of strings"}},
		{"fill", `{"target":"@e1","value":["a",1]}`, []string{"value[1] must be a string"}},
		{"events", `{"since":1.5}`, []string{"since must be an integer"}},
		{"events", `{"since":1830}`, nil},
		{"click", `{"target":"@e1","bogus":1,"other":2}`, []string{`unknown param "bogus"`, `unknown param "other"`}},
	}
	for _, c := range cases {
		e := validate(t, c.tool, c.args)
		if c.want == nil {
			if e != nil {
				t.Errorf("%s %s: unexpected %v", c.tool, c.args, e)
			}
			continue
		}
		if e == nil || e.Code != CodeInvalidParams {
			t.Errorf("%s %s: got %+v, want INVALID_PARAMS", c.tool, c.args, e)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(e.Message, w) {
				t.Errorf("%s %s: message %q lacks %q", c.tool, c.args, e.Message, w)
			}
		}
	}
}

// TestDecode checks typed decoding of arguments, including the value-typed fill values.
//
// Decoding rejects unknown keys too.
func TestDecode(t *testing.T) {
	p, err := Decode[FillParams](json.RawMessage(`{"fields":{"@e1":"Acme","@e2":true,"@e3":["a.pdf","b.pdf"]},"submit":"@e9","session":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	f1, _ := p.Fields.Get("@e1")
	f2, _ := p.Fields.Get("@e2")
	f3, _ := p.Fields.Get("@e3")
	if s, ok := f1.String(); !ok || s != "Acme" {
		t.Errorf("@e1 = %v", f1)
	}
	if b, ok := f2.Bool(); !ok || !b {
		t.Errorf("@e2 = %v", f2)
	}
	if l, ok := f3.List(); !ok || !slices.Equal(l, []string{"a.pdf", "b.pdf"}) {
		t.Errorf("@e3 = %v", f3)
	}
	if p.Submit != "@e9" || p.Session != "a" || !p.Value.IsZero() {
		t.Errorf("decoded %+v", p)
	}
	b, err := json.Marshal(f3)
	if err != nil || string(b) != `["a.pdf","b.pdf"]` {
		t.Errorf("marshal list: %s %v", b, err)
	}
	if _, err := Decode[FillParams](json.RawMessage(`{"nope":1}`)); action.CodeOf(err) != CodeInvalidParams {
		t.Errorf("unknown key decoded: %v", err)
	}
	if p, err := Decode[FillParams](json.RawMessage(`{"target":"@e1","value":3.50}`)); err != nil {
		t.Errorf("numeric fill value: %v", err)
	} else if s, ok := p.Value.String(); !ok || s != "3.50" {
		t.Errorf("numeric fill value = %q, want the literal 3.50", s)
	}
	if _, err := Decode[FillParams](json.RawMessage(`{"value":{"a":1}}`)); err == nil {
		t.Error("object fill value decoded")
	}
	if p, err := Decode[OpenParams](nil); err != nil || p.URL != "" {
		t.Errorf("empty args: %+v %v", p, err)
	}
}

// A member named twice is refused wherever it sits, before any reader has to choose between
// the two values; everything else passes.
func TestCheckMembers(t *testing.T) {
	for args, want := range map[string]string{
		`{"text":"a","text":null}`:                                     `"text"`,
		`{"action":7,"action":"run"}`:                                  `"action"`,
		`{"steps":[{"tool":"fill","args":{"value":"a","value":"b"}}]}`: `"steps[0].args.value"`,
		`{"fields":{"#a":"x","#b":{"k":1,"k":2}}}`:                     `"fields.#b.k"`,
		`[{"a":1},{"a":1,"a":2}]`:                                      `"[1].a"`,
		`{"a":[[{"b":1,"c":2,"b":3}]]}`:                                `"a[0][0].b"`,
	} {
		err := CheckMembers(json.RawMessage(args))
		if action.CodeOf(err) != CodeInvalidParams || !strings.Contains(err.Error(), want+" is given twice") {
			t.Errorf("%s: %v; want %s given twice", args, err, want)
		}
	}
	for _, args := range []string{``, `null`, `{}`, `{"a":1,"A":2}`, `{"a":{"x":1},"b":{"x":1}}`, `{"a":["x","x"],"b":"a"}`,
		`[{"a":1},{"a":1}]`, `{"a":"a","b":"a"}`, `{"a":`, `not json`, `{"a":{"b":[1,{"c":null}]},"c":null}`} {
		if err := CheckMembers(json.RawMessage(args)); err != nil {
			t.Errorf("%s: %v", args, err)
		}
	}
	// Every tool refuses such arguments, and with the same error.
	spec, _ := Default().Lookup("dialog")
	err := spec.Validate(json.RawMessage(`{"action":"accept","text":"a","text":null}`))
	if action.CodeOf(err) != CodeInvalidParams || !strings.Contains(err.Error(), "given twice") {
		t.Errorf("Validate: %v", err)
	}
}
