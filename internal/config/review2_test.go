package config

import (
	"strings"
	"testing"
)

// mcp.tool_prefix ends up in every tool name; MCP clients accept only [a-zA-Z0-9_-]{1,64}, so a
// prefix with a space, a dot or a long run must be refused when the config loads.
func TestReview2ToolPrefixNotValidated(t *testing.T) {
	for _, p := range []string{"my tool!", "a.b_", strings.Repeat("a", 70) + "_"} {
		if _, err := rload(t, "", nil, Flag{Key: "mcp.tool_prefix", Value: p}); err == nil {
			t.Errorf("mcp.tool_prefix=%q accepted", p)
		}
	}
}

func TestReview2IntegrationDefaultsAndPrecedence(t *testing.T) {
	l, err := rload(t, "[browser]\nheadless = \"false\"\n", map[string]string{"REYA_BROWSER_HEADLESS": "true"},
		Flag{Key: "browser.headless", Value: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Browser.Headless != "auto" {
		t.Errorf("flag > env > file: %q", l.Config.Browser.Headless)
	}
	l, err = rload(t, "[browser]\nheadless = \"false\"\n", map[string]string{"REYA_BROWSER_HEADLESS": "true"})
	if err != nil || l.Config.Browser.Headless != "true" {
		t.Errorf("env > file: %v %v", l.Config.Browser.Headless, err)
	}
	// Bad values name the key and where they came from; the removed key is refused with a hint.
	if _, err := rload(t, "", map[string]string{"REYA_BROWSER_HEADLESS": "yes"}); err == nil || !strings.Contains(err.Error(), "REYA_BROWSER_HEADLESS") {
		t.Errorf("env error = %v", err)
	}
	if _, err := rload(t, "[sessions]\ndefault_headless = true\n", nil); err == nil || !strings.Contains(err.Error(), "default_headless") {
		t.Errorf("removed key = %v", err)
	}
}
