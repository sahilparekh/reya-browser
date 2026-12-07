package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// helpCommands lists every command and subcommand that is not a tool command. Keep it in step
// with the help in main.go (docs/gen checks its own copy against main.go's switch).
var helpCommands = [][]string{
	{"mcp"}, {"setup"}, {"start"}, {"stop"}, {"status"}, {"daemon"},
	{"service"}, {"service", "install"}, {"service", "uninstall"}, {"service", "status"},
	{"dashboard"}, {"version"}, {"paths"}, {"doctor"}, {"update"}, {"licenses"},
	{"browser"}, {"browser", "install"}, {"browser", "list"}, {"browser", "prune"},
	{"secret", "add"}, {"secret", "remove"}, {"secret", "provide"}, {"secret", "log"},
	{"session", "pause"}, {"session", "resume"}, {"session", "takeover"}, {"session", "handback"},
	{"login"},
	{"profile", "check"}, {"profile", "unmark"}, {"profile", "cookies"},
	{"key"}, {"key", "create"}, {"key", "list"}, {"key", "revoke"}, {"key", "rotate"}, {"key", "test"},
	{"node"}, {"node", "add"}, {"node", "list"}, {"node", "test"}, {"node", "drain"}, {"node", "undrain"}, {"node", "remove"},
	{"webhook"}, {"webhook", "list"}, {"webhook", "secret"}, {"webhook", "rotate"}, {"webhook", "test"},
	{"trace"}, {"trace", "list"}, {"trace", "log"}, {"trace", "export"}, {"trace", "dom"},
	{"replay"}, {"replay", "list"}, {"replay", "show"}, {"replay", "save"}, {"replay", "import"}, {"replay", "delete"}, {"replay", "run"},
	{"help"},
}

// TestEveryCommandHelp: -h and --help on every command, subcommand and tool command print a
// usage text and exit 0, without asking a service (none runs, and REYA_BROWSER_URL points at a
// closed port, so a contact would fail with another exit code) and without writing outside the
// scratch data directory.
func TestEveryCommandHelp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REYA_BROWSER_HOME", home)
	t.Setenv("REYA_BROWSER_NO_UPDATE_CHECK", "1")
	t.Setenv("REYA_BROWSER_URL", "http://127.0.0.1:1")
	t.Setenv("REYA_BROWSER_KEY", "")
	t.Setenv("REYA_BROWSER_KEY_FILE", "")
	lines := append([][]string{}, helpCommands...)
	for _, s := range cliTools().Listed() {
		lines = append(lines, []string{s.Name})
	}
	for _, l := range lines {
		for _, h := range []string{"-h", "--help"} {
			args := append(append([]string{}, l...), h)
			var out, errb bytes.Buffer
			code := run(args, &out, &errb)
			text := out.String() + errb.String()
			if code != 0 {
				t.Errorf("reya-browser %s: exit %d, want 0\n%s", strings.Join(args, " "), code, text)
				continue
			}
			if !strings.Contains(strings.ToLower(text), "usage") {
				t.Errorf("reya-browser %s: no usage text:\n%s", strings.Join(args, " "), text)
			}
		}
	}
	// Nothing was stored: no vault, keys, nodes, profiles or webhook key.
	_ = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("help wrote %s", p)
		}
		return nil
	})
}

// TestRecordCommandServesBuiltPart: `reya-browser record` is the served part of the record tool,
// as over MCP and HTTP: its help lists the built actions and only their examples, and an action
// that is not built answers NOT_IMPLEMENTED before any browser starts.
func TestRecordCommandServesBuiltPart(t *testing.T) {
	t.Setenv("REYA_BROWSER_HOME", t.TempDir())
	t.Setenv("REYA_BROWSER_NO_UPDATE_CHECK", "1")
	var out, errb bytes.Buffer
	if code := run([]string{"record", "--help"}, &out, &errb); code != 0 {
		t.Fatalf("record --help: exit %d\n%s", code, errb.String())
	}
	help := out.String()
	if !strings.Contains(help, "(log|export|save|run)") || strings.Contains(help, "record start") {
		t.Errorf("record --help:\n%s", help)
	}
	out.Reset()
	errb.Reset()
	code := run([]string{"record", "start", "--json"}, &out, &errb)
	if code == 0 || !strings.Contains(out.String(), "NOT_IMPLEMENTED") {
		t.Errorf("record start: exit %d\n%s%s", code, out.String(), errb.String())
	}
	var usage bytes.Buffer
	run([]string{"help"}, &usage, &errb)
	if !strings.Contains(usage.String(), "\n  record ") {
		t.Errorf("the help does not list the record command")
	}
}
