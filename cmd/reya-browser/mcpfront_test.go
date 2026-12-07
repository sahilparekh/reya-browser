package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mcp --service with no service running: the protocol is served (initialize, tools/list), each
// tool call fails with SERVICE_UNAVAILABLE naming `reya-browser start`, and nothing starts here.
// mcp.backend = "service" in the environment does the same as the flag.
func TestRunMCPServiceWithoutTheService(t *testing.T) {
	daemonHome(t)
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rb_open","arguments":{"url":"about:blank"}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rb_click","arguments":{"target":"@e1"}}}
`
	for _, how := range []string{"flag", "env"} {
		t.Run(how, func(t *testing.T) {
			args := []string{"--tools", "open,snapshot", "--tool-prefix", "rb_", "--structured"}
			if how == "flag" {
				args = append(args, "--service")
			} else {
				t.Setenv("REYA_BROWSER_MCP_BACKEND", "service")
			}
			var out, errb bytes.Buffer
			if code := runMCP(args, strings.NewReader(in), &out, &errb); code != 0 {
				t.Fatalf("exit %d: %s", code, errb.String())
			}
			got := replies(t, out.Bytes())
			list, _ := json.Marshal(got["2"])
			if !strings.Contains(string(list), `"rb_open"`) || strings.Contains(string(list), `"rb_click"`) {
				t.Errorf("tools/list = %.300s", list)
			}
			call, _ := json.Marshal(got["3"])
			if !strings.Contains(string(call), "error SERVICE_UNAVAILABLE: the background service is not running") ||
				!strings.Contains(string(call), "reya-browser start") || !strings.Contains(string(call), `"isError":true`) {
				t.Errorf("open without the service = %s", call)
			}
			if click, _ := json.Marshal(got["4"]); !strings.Contains(string(click), "TOOL_DISABLED") {
				t.Errorf("a filtered tool = %s", click)
			}
			if !strings.Contains(errb.String(), "front for the background service") {
				t.Errorf("log: %s", errb.String())
			}
		})
	}
}

// The flags that set up an engine of this process are refused with --service (exit 2), saying
// where their settings are made; a bad mcp.backend is a configuration error.
func TestRunMCPServiceRefusesEngineFlags(t *testing.T) {
	daemonHome(t)
	secrets := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(secrets, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--service", "--headless"},
		{"--service", "--headed"},
		{"--service", "--max-tokens", "500"},
		{"--service", "--secrets-file", secrets},
		{"--service", "--secrets-fd", "3"},
	} {
		var out, errb bytes.Buffer
		code := runMCP(args, strings.NewReader(""), &out, &errb)
		if code != 2 || out.Len() != 0 || !strings.Contains(errb.String(), args[1]+" only applies to a browser engine of its own") ||
			!strings.Contains(errb.String(), "browser.headless") {
			t.Errorf("%v: exit %d\n%s", args, code, errb.String())
		}
	}
	t.Setenv("REYA_BROWSER_MCP_BACKEND", "service")
	var out, errb bytes.Buffer
	if code := runMCP([]string{"--headless"}, strings.NewReader(""), &out, &errb); code != 2 {
		t.Errorf("--headless with mcp.backend = service: exit %d %s", code, errb.String())
	}
	t.Setenv("REYA_BROWSER_MCP_BACKEND", "elsewhere")
	errb.Reset()
	if code := runMCP(nil, strings.NewReader(""), &out, &errb); code != 1 || !strings.Contains(errb.String(), "mcp.backend") {
		t.Errorf("a bad mcp.backend: exit %d %s", code, errb.String())
	}
}

// setup --service registers `mcp --service`, as setup -- --service does, and says the service
// must run.
func TestSetupService(t *testing.T) {
	env, _, _ := setupTestEnv(t)
	code, out := runSetupT(t, env, "--yes", "--client", "codex", "--service")
	if code != 0 || !strings.Contains(out, "mcp --service") || !strings.Contains(out, "reya-browser start") {
		t.Fatalf("--service: exit %d\n%s", code, out)
	}
	if b, err := os.ReadFile(clientFile(env, "codex")); err != nil || !strings.Contains(string(b), `"--service"`) {
		t.Fatalf("codex: %v\n%s", err, b)
	}
	// The same entry by either spelling: nothing to change.
	if code, out = runSetupT(t, env, "--yes", "--client", "codex", "--", "--service"); code != 0 || !strings.Contains(out, "already set up") {
		t.Fatalf("-- --service: exit %d\n%s", code, out)
	}
	if code, out = runSetupT(t, env, "--yes", "--client", "codex", "--service", "--", "--service"); code != 0 || !strings.Contains(out, "already set up") {
		t.Fatalf("both: exit %d\n%s", code, out)
	}
	if code, out = runSetupT(t, env, "--remove", "--service"); code != 2 {
		t.Fatalf("--remove --service: exit %d\n%s", code, out)
	}
}
