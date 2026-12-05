package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

func TestRun(t *testing.T) {
	cases := []struct {
		args     []string
		code     int
		contains string
	}{
		{nil, 0, "Usage:"},
		{[]string{"version"}, 0, "reya-browser dev"},
		{[]string{"help"}, 0, "Commands:"},
		{[]string{"nope"}, 2, "unknown command"},
		{[]string{"click", "--help"}, 0, "reya-browser click [target]"},
		{[]string{"click", "--bogus"}, 2, "has no flag --bogus"},
		{[]string{"open"}, 2, "INVALID_PARAMS"},
		{[]string{"mcp", "--help"}, 0, "Serve the browser tools"},
		{[]string{"mcp", "extra"}, 2, "unexpected argument"},
		{[]string{"mcp", "--headless", "--headed"}, 2, "contradict"},
		{[]string{"mcp", "--max-tokens", "0"}, 2, "positive"},
		{[]string{"mcp", "--tools", "nope"}, 1, "unknown tool"},
		{[]string{"mcp", "--tool-prefix", "a.b"}, 1, "tool_prefix"},
		{[]string{"record", "status"}, 1, "NOT_IMPLEMENTED"},
		{[]string{"snapshot", "--headless", "--headed"}, 2, "contradict"},
		{[]string{"help"}, 0, "start     start the background service"},
		{[]string{"daemon", "--help"}, 0, "Run the background service in the foreground"},
		{[]string{"daemon", "extra"}, 2, "unexpected argument"},
		{[]string{"start", "--help"}, 0, "Token values are never printed"},
		{[]string{"start", "--bogus"}, 2, "not defined"},
		{[]string{"stop", "--help"}, 0, "--force"},
		{[]string{"stop", "extra"}, 2, "unexpected argument"},
		{[]string{"status", "--help"}, 0, "3 not running"},
		{[]string{"status", "extra"}, 2, "unexpected argument"},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		code := run(c.args, &out, &errb)
		if code != c.code {
			t.Errorf("%v: exit %d, want %d", c.args, code, c.code)
		}
		if got := out.String() + errb.String(); !strings.Contains(got, c.contains) {
			t.Errorf("%v: output %q missing %q", c.args, got, c.contains)
		}
	}
}

// TestUsageHidesPlannedTools: the help lists every tool with a built part (a planned tool's
// built part, such as record's, counts) and hides tools that are not built at all.
func TestUsageHidesPlannedTools(t *testing.T) {
	var out bytes.Buffer
	usage(&out)
	for _, s := range tools.Default().All() {
		if got := strings.Contains(out.String(), "\n  "+s.Name+" "); got != s.Servable() {
			t.Errorf("%s listed=%v servable=%v", s.Name, got, s.Servable())
		}
	}
}

func TestPaths(t *testing.T) {
	t.Setenv("REYA_BROWSER_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if code := run([]string{"paths"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "config.toml") {
		t.Fatalf("unexpected output %q", out.String())
	}
}
