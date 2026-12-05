package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

func spec(t *testing.T, name string) *tools.ToolSpec {
	t.Helper()
	s, ok := Lookup(tools.Default(), name)
	if !ok {
		t.Fatalf("no tool %s", name)
	}
	return s
}

func parse(t *testing.T, tool, stdin string, words ...string) map[string]any {
	t.Helper()
	b, _, err := Parse(spec(t, tool), words, strings.NewReader(stdin))
	if err != nil {
		t.Fatalf("%s %q: %v", tool, words, err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Text typed into a field must arrive as typed: "1.50", "1e5" and a long digit string are
// text, not numbers.
func TestReviewFillValueDigitsBecomeNumbers(t *testing.T) {
	for _, v := range []string{"1.50", "1e5", "12345678901234567890", "1.10"} {
		m := parse(t, "fill", "", "@e1", v)
		if got, ok := m["value"].(string); !ok || got != v {
			t.Errorf("fill @e1 %s -> value %#v (want the string %q)", v, m["value"], v)
		}
	}
}

// Repeating a list flag keeps every value (or is refused), not just the last one.
func TestReviewRepeatedListFlagKeepsLastOnly(t *testing.T) {
	m := parse(t, "session", "", "configure", "--block", "images", "--block", "fonts")
	if got, _ := m["block"].([]any); len(got) != 2 {
		t.Errorf("--block images --block fonts -> %v", m["block"])
	}
}

// A value piped through "-" carries the trailing newline of echo/printf; typing it presses Enter.
func TestReviewStdinValueKeepsTrailingNewline(t *testing.T) {
	m := parse(t, "fill", "hunter2\n", "@e1", "-")
	if m["value"] != "hunter2" {
		t.Errorf("value = %q", m["value"])
	}
}

func TestReviewFlagForms(t *testing.T) {
	a := parse(t, "act", "", "scroll", "--direction", "down", "--amount", "300")
	b := parse(t, "act", "", "scroll", "--direction=down", "--amount=300")
	if !reflect.DeepEqual(a, b) {
		t.Errorf("space and = forms differ: %v %v", a, b)
	}
	// snake_case and kebab-case name the same flag.
	k := parse(t, "wait", "", "url", "/x", "--timeout-ms", "50")
	s := parse(t, "wait", "", "url", "/x", "--timeout_ms", "50")
	if !reflect.DeepEqual(k, s) {
		t.Errorf("kebab and snake differ: %v %v", k, s)
	}
	// Flags beat --args; unknown flags are refused with a suggestion.
	m := parse(t, "eval", "", "--args", `{"expression":"1","timeout_ms":9}`, "--expression", "2")
	if m["expression"] != "2" || m["timeout_ms"] != float64(9) {
		t.Errorf("merge = %v", m)
	}
	if _, _, err := Parse(spec(t, "eval"), []string{"--expresion", "1"}, nil); err == nil || !strings.Contains(err.Error(), "did you mean --expression") {
		t.Errorf("typo error = %v", err)
	}
	// "--" ends flags; "-" reads stdin once.
	m = parse(t, "eval", "document.title", "-")
	if m["expression"] != "document.title" {
		t.Errorf("stdin = %v", m)
	}
	if _, _, err := Parse(spec(t, "fill"), []string{"-", "-"}, strings.NewReader("x")); err == nil {
		t.Error("two stdin values accepted")
	}
}

func TestReviewAtFile(t *testing.T) {
	p := t.TempDir() + "/steps.json"
	if err := os.WriteFile(p, []byte(`[{"tool":"open","args":{"url":"https://a.test"}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := parse(t, "batch", "", "--steps", "@"+p, "--continue-on-error")
	if steps, _ := m["steps"].([]any); len(steps) != 1 || m["continue_on_error"] != true {
		t.Errorf("batch = %v", m)
	}
	// A string parameter is never read from a file: "@name" is text.
	m = parse(t, "fill", "", "@e1", "@nobody")
	if m["value"] != "@nobody" {
		t.Errorf("value = %v", m["value"])
	}
	// The error for an unreadable or non-JSON file never shows the file's content.
	secret := t.TempDir() + "/s"
	_ = os.WriteFile(secret, []byte("hunter2-hunter2"), 0o600)
	_, _, err := Parse(spec(t, "batch"), []string{"--args", "@" + secret}, nil)
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error = %v", err)
	}
}

// Every example's JSON arguments validate against its own tool, and no tool lets an agent
// pass a value for the secret vault through its schema.
func TestReviewExamplesValidateAndSecretToolTakesNoValue(t *testing.T) {
	for _, s := range tools.Default().All() {
		for _, e := range s.Examples {
			if err := s.Validate([]byte(e.Args)); err != nil {
				t.Errorf("%s: example %q does not validate: %v", s.Name, e.CLI, err)
			}
		}
	}
	props := spec(t, "secret").Schema().Properties
	for k := range props {
		switch k {
		case "value", "password", "secret", "token", "content", "data", "path", "file":
			t.Errorf("the secret tool has a %q parameter", k)
		}
	}
}

// The usage text names every flag and avoids private references.
func TestReviewUsageText(t *testing.T) {
	for _, s := range tools.Default().All() {
		u := Usage(s)
		for k := range s.Schema().Properties {
			if !strings.Contains(u, "--"+strings.ReplaceAll(k, "_", "-")) {
				t.Errorf("%s usage lacks --%s", s.Name, k)
			}
		}
		for _, bad := range []string{"spec" + "s/", "ROAD" + "MAP", "ref" + "s/", "spec 1"} {
			if strings.Contains(u, bad) {
				t.Errorf("%s usage mentions %q", s.Name, bad)
			}
		}
	}
}
