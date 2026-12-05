package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// An agent that tries the operator's secret commands (answering a request, reading the
// secret-use log) is told they are for the person and which command the person runs; the hint
// never names a command that does not exist.
func TestReviewSecretHumanOnlyActionsMatchTheCLI(t *testing.T) {
	s, ok := Lookup("secret")
	if !ok {
		t.Fatal("no secret tool")
	}
	for _, a := range []string{"provide", "log"} {
		err := s.Validate(json.RawMessage(`{"action":"` + a + `","name":"X"}`))
		if action.CodeOf(err) != CodeHumanOnly || !strings.Contains(err.Error(), "reya-browser secret "+a) {
			t.Errorf("secret %s: %v", a, err)
		}
	}
	// The CLI has add, rm (remove), provide and log; no fulfil, scope, audit or key subcommand.
	for _, a := range []string{"fulfil", "scope", "audit", "key"} {
		if err := s.Validate(json.RawMessage(`{"action":"` + a + `","name":"X"}`)); action.CodeOf(err) == CodeHumanOnly {
			t.Errorf("secret %s sends the person to `reya-browser secret %s`, which does not exist: %v", a, a, err)
		}
	}
}

// The human tool's schema says what the handler does: six actions, the documented default
// wait, and the until conditions login parses.
func TestReviewHumanToolSchema(t *testing.T) {
	s, ok := Lookup("human")
	if !ok || s.Planned {
		t.Fatal("human is not served")
	}
	b, err := Default().ToolsListJSON()
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	text := ""
	for _, tl := range list.Tools {
		if strings.Contains(string(tl), `"name":"human"`) {
			text = string(tl)
		}
	}
	for _, want := range []string{`"pause"`, `"wait"`, `"resume"`, `"status"`, `"cancel"`, `"login"`, "300000", "url_contains", "url_matches", "title_contains", "cookie:NAME"} {
		if !strings.Contains(text, want) {
			t.Errorf("the human tool's schema lacks %s:\n%s", want, text)
		}
	}
	if s.ReadOnlyFor("wait") || s.ReadOnlyFor("pause") || !s.ReadOnlyFor("status") {
		t.Error("read-only actions of human are wrong")
	}
	if err := s.Validate(json.RawMessage(`{"action":"login"}`)); err == nil {
		t.Error("login without url passed validation")
	}
}
