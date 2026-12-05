package cli

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// shellWords splits a command line the way a POSIX shell does for simple quoting.
func shellWords(t *testing.T, s string) []string {
	t.Helper()
	var out []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				t.Fatalf("unbalanced quote in %q", s)
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			inWord = true
		case c == '"':
			j := strings.IndexByte(s[i+1:], '"')
			if j < 0 {
				t.Fatalf("unbalanced quote in %q", s)
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			inWord = true
		case c == ' ':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}

func normalize(t *testing.T, raw string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("bad JSON %s: %v", raw, err)
	}
	return v
}

// Every example in the registry parses to exactly its argument object, so the CLI and MCP agree.
func TestExamplesParseToTheirArgs(t *testing.T) {
	r := tools.Default()
	n := 0
	for _, spec := range r.All() {
		for _, ex := range spec.Examples {
			words := shellWords(t, ex.CLI)
			got, ok := Lookup(r, words[0])
			if !ok || got.Name != spec.Name {
				t.Errorf("%q: tool %q not found", ex.CLI, words[0])
				continue
			}
			args, _, err := Parse(spec, words[1:], nil)
			if err != nil {
				t.Errorf("%q: %v", ex.CLI, err)
				continue
			}
			if !reflect.DeepEqual(normalize(t, string(args)), normalize(t, ex.Args)) {
				t.Errorf("%q\n got %s\nwant %s", ex.CLI, args, ex.Args)
			}
			if err := spec.Validate(args); err != nil {
				t.Errorf("%q: parsed args fail validation: %v", ex.CLI, err)
			}
			n++
		}
	}
	if n < 30 {
		t.Errorf("only %d examples checked", n)
	}
}

func TestParseForms(t *testing.T) {
	r := tools.Default()
	spec := func(name string) *tools.ToolSpec {
		s, ok := Lookup(r, name)
		if !ok {
			t.Fatalf("no tool %s", name)
		}
		return s
	}
	cases := []struct {
		tool  string
		words []string
		want  string
		stdin string
	}{
		{"navigate", []string{"https://a.test"}, `{"url":"https://a.test"}`, ""},
		{"open", []string{"--url=https://a.test", "--new-tab"}, `{"url":"https://a.test","new_tab":true}`, ""},
		{"open", []string{"--new_tab", "false", "https://a.test"}, `{"url":"https://a.test","new_tab":false}`, ""},
		{"fill", []string{"@e6", "true"}, `{"target":"@e6","value":true}`, ""},
		{"fill", []string{"@e6", "42"}, `{"target":"@e6","value":"42"}`, ""},
		{"fill", []string{"@e6", "007"}, `{"target":"@e6","value":"007"}`, ""},
		{"fill", []string{"@e6", "-"}, `{"target":"@e6","value":"line"}`, "line\r\n"},
		{"eval", []string{"-"}, `{"expression":"1\n"}`, "1\n\n"},
		{"session", []string{"configure", "--block", "images", "--block=fonts"}, `{"action":"configure","block":["images","fonts"]}`, ""},
		{"fill", []string{"@e6", "hello world"}, `{"target":"@e6","value":"hello world"}`, ""},
		{"fill", []string{"@e6", `["a","b"]`}, `{"target":"@e6","value":["a","b"]}`, ""},
		{"network", []string{"list", "--filter", "-"}, `{"action":"list","filter":{"method":"POST"}}`, `{"method":"POST"}`},
		{"events", []string{"--types", "tab.*,download.done"}, `{"types":["tab.*","download.done"]}`, ""},
		{"click", []string{"--args", `{"target":"@e1","count":2}`, "--json"}, `{"target":"@e1","count":2}`, ""},
		{"act", []string{"scroll", "--amount", "300"}, `{"action":"scroll","amount":300}`, ""},
		{"act", []string{"mouse", "--x", "-1.5", "--y", "2"}, `{"action":"mouse","x":-1.5,"y":2}`, ""},
	}
	for _, c := range cases {
		var stdin *strings.Reader
		if c.stdin != "" {
			stdin = strings.NewReader(c.stdin)
		}
		var args json.RawMessage
		var err error
		if stdin != nil {
			args, _, err = Parse(spec(c.tool), c.words, stdin)
		} else {
			args, _, err = Parse(spec(c.tool), c.words, nil)
		}
		if err != nil {
			t.Errorf("%s %v: %v", c.tool, c.words, err)
			continue
		}
		if !reflect.DeepEqual(normalize(t, string(args)), normalize(t, c.want)) {
			t.Errorf("%s %v: got %s, want %s", c.tool, c.words, args, c.want)
		}
	}
	for _, words := range [][]string{
		{"url", "/a", "--timeout-ms", "1", "--timeout-ms", "2"},
		{"url", "/a", "--timeout-ms", "1", "--args", `{"timeout_ms":3}`, "--timeout-ms", "2"},
	} {
		if _, _, err := Parse(spec("wait"), words, nil); err == nil || !strings.Contains(err.Error(), "given twice") {
			t.Errorf("wait %v: %v", words, err)
		}
	}
	// --headless/--headed: the tool's own parameter when it has one, else a command option.
	if b, o, err := Parse(spec("open"), []string{"https://a.test", "--headed"}, nil); err != nil || o.Headless != nil ||
		!strings.Contains(string(b), `"headless":false`) {
		t.Errorf("open --headed: %s %+v %v", b, o, err)
	}
	if _, o, err := Parse(spec("snapshot"), []string{"--headless"}, nil); err != nil || o.Headless == nil || !*o.Headless {
		t.Errorf("snapshot --headless: %+v %v", o, err)
	}
	if _, o, err := Parse(spec("snapshot"), []string{"--headed=true"}, nil); err != nil || o.Headless == nil || *o.Headless {
		t.Errorf("snapshot --headed: %+v %v", o, err)
	}
	if _, _, err := Parse(spec("snapshot"), []string{"--headless", "--headed"}, nil); err == nil || !strings.Contains(err.Error(), "contradict") {
		t.Errorf("both: %v", err)
	}
	_, o, err := Parse(spec("snapshot"), []string{"--json", "-h"}, nil)
	if err != nil || !o.JSON || !o.Help {
		t.Errorf("options = %+v, %v", o, err)
	}
}

func TestParseErrors(t *testing.T) {
	click, _ := tools.Lookup("click")
	for _, words := range [][]string{
		{"--targt", "@e1"},
		{"@e1", "extra"},
		{"--count"},
		{"--count", "two"},
		{"@e1", "--target", "@e2"},
		{"--args", "[1]"},
	} {
		_, _, err := Parse(click, words, nil)
		var ue *UsageError
		if !errors.As(err, &ue) {
			t.Errorf("%v: err = %v, want a usage error", words, err)
		}
	}
	_, _, err := Parse(click, []string{"--targt", "@e1"}, nil)
	if err == nil || !strings.Contains(err.Error(), "--target") {
		t.Errorf("no suggestion: %v", err)
	}
}

func TestUsageAndExitCodes(t *testing.T) {
	fill, _ := tools.Lookup("fill")
	u := Usage(fill)
	for _, want := range []string{"reya-browser fill [target] [value]", "--fields", "--submit", "Examples:"} {
		if !strings.Contains(u, want) {
			t.Errorf("usage lacks %q:\n%s", want, u)
		}
	}
	codes := map[action.Code]int{
		tools.CodeInvalidParams: 2, tools.CodeServiceUnavailable: 3, "WAIT_TIMEOUT": 4, tools.CodeTimeout: 4,
		"SESSION_PAUSED": 5, "HUMAN_IN_CONTROL": 1, tools.CodeCancelled: 130, "ELEMENT_NOT_FOUND": 1,
	}
	for code, want := range codes {
		if got := ExitCode(&tools.Result{Error: action.New(code, "x", "")}); got != want {
			t.Errorf("%s: exit %d, want %d", code, got, want)
		}
	}
	if ExitCode(&tools.Result{OK: true}) != 0 {
		t.Error("ok result is not exit 0")
	}
}
