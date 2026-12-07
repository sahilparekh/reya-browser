package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/clients"
)

// setupTestEnv is a setup environment whose home is a temporary directory with Claude Desktop,
// Codex and Cursor installed (their directories exist), nothing on PATH, and no terminal.
func setupTestEnv(t *testing.T) (setupEnv, string, string) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(t.TempDir(), "bin", "reya-browser")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := setupEnv{
		clients: clients.Env{
			GOOS: runtime.GOOS, Home: home,
			Getenv: func(k string) string {
				return map[string]string{"APPDATA": filepath.Join(home, "AppData", "Roaming")}[k]
			},
			LookPath: func(string) (string, error) { return "", errors.New("not found") },
			Run: func(context.Context, string, ...string) (string, error) {
				t.Error("a client command was run")
				return "", nil
			},
			Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
		},
		executable: func() (string, error) { return bin, nil },
	}
	for _, id := range []string{"claude-desktop", "codex", "cursor"} {
		for _, c := range clients.All() {
			if c.ID == id {
				if err := os.MkdirAll(filepath.Dir(c.File(env.clients)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return env, home, bin
}

// snapshot is every file under dir with its content.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			m[p] = string(b)
		}
		return nil
	})
	return m
}

func runSetupT(t *testing.T, env setupEnv, args ...string) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := runSetup(args, env, &out, &errb)
	return code, out.String() + errb.String()
}

func clientFile(env setupEnv, id string) string {
	for _, c := range clients.All() {
		if c.ID == id {
			return c.File(env.clients)
		}
	}
	return ""
}

func TestSetupCommand(t *testing.T) {
	env, home, bin := setupTestEnv(t)
	cursor := clientFile(env, "cursor")
	if err := os.WriteFile(cursor, []byte("{\n  // mine\n  \"mcpServers\": {}\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runSetupT(t, env, "--list")
	if code != 0 {
		t.Fatalf("--list: exit %d\n%s", code, out)
	}
	for _, want := range []string{"Claude Desktop", "Codex", "Cursor", "Gemini CLI", "not found", "found: ", "not set up"} {
		if !strings.Contains(out, want) {
			t.Errorf("--list lacks %q:\n%s", want, out)
		}
	}
	before := snapshot(t, home)

	code, out = runSetupT(t, env, "--dry-run")
	if code != 0 || !strings.Contains(out, "Dry run: nothing changed.") || !strings.Contains(out, "will add") {
		t.Fatalf("--dry-run: exit %d\n%s", code, out)
	}
	if !equalMaps(before, snapshot(t, home)) {
		t.Error("--dry-run changed files")
	}

	// No terminal and no --yes: nothing changes, and it says to pass --yes.
	code, out = runSetupT(t, env)
	if code != 0 || !strings.Contains(out, "pass --yes") {
		t.Fatalf("no --yes: exit %d\n%s", code, out)
	}
	if !equalMaps(before, snapshot(t, home)) {
		t.Error("setup without --yes changed files")
	}

	// A no at the prompt changes nothing either.
	asked := ""
	env.confirm = func(q string) bool { asked = q; return false }
	if code, out = runSetupT(t, env); code != 0 || asked == "" || !strings.Contains(out, "Nothing changed.") {
		t.Fatalf("answered no: exit %d\n%s", code, out)
	}
	env.confirm = nil

	code, out = runSetupT(t, env, "--yes", "--", "--headless")
	if code != 0 {
		t.Fatalf("--yes: exit %d\n%s", code, out)
	}
	for _, want := range []string{"Claude Desktop", "Codex", "Cursor", "added", "Restart ", "Open https://example.com and list its links"} {
		if !strings.Contains(out, want) {
			t.Errorf("--yes output lacks %q:\n%s", want, out)
		}
	}
	for _, id := range []string{"claude-desktop", "codex", "cursor"} {
		b, err := os.ReadFile(clientFile(env, id))
		if err != nil || !strings.Contains(string(b), "--headless") || !strings.Contains(string(b), "reya-browser") {
			t.Errorf("%s: %v\n%s", id, err, b)
		}
	}
	if b, _ := os.ReadFile(cursor); !strings.Contains(string(b), "// mine") {
		t.Errorf("cursor comment lost:\n%s", b)
	}
	if _, err := os.Stat(clientFile(env, "gemini")); err == nil {
		t.Error("a client that is not installed got a file")
	}

	// Again: already set up, nothing written.
	before = snapshot(t, home)
	code, out = runSetupT(t, env, "--yes", "--", "--headless")
	if code != 0 || !strings.Contains(out, "already set up") || strings.Contains(out, "added") {
		t.Fatalf("second run: exit %d\n%s", code, out)
	}
	if !equalMaps(before, snapshot(t, home)) {
		t.Error("the second run changed files")
	}

	// Other arguments: the entry is updated, with the difference shown.
	code, out = runSetupT(t, env, "--yes")
	if code != 0 || !strings.Contains(out, "will update") || !strings.Contains(out, `args: ["mcp","--headless"] -> ["mcp"]`) {
		t.Fatalf("update: exit %d\n%s", code, out)
	}

	// A client named with --client is set up even when not found, creating its file.
	code, out = runSetupT(t, env, "--yes", "--client", "gemini")
	if code != 0 || !strings.Contains(out, "Gemini CLI") || strings.Contains(out, "Codex") {
		t.Fatalf("--client: exit %d\n%s", code, out)
	}
	// The entry holds the resolved path (on Windows the temporary folder's short name becomes
	// its long one), and in the JSON file each backslash is written twice.
	if real, err := filepath.EvalSymlinks(bin); err == nil {
		bin = real
	}
	if b, err := os.ReadFile(clientFile(env, "gemini")); err != nil || !strings.Contains(string(b), strings.ReplaceAll(bin, `\`, `\\`)) {
		t.Errorf("gemini: %v %s", err, b)
	}

	// --remove takes the entry out again.
	code, out = runSetupT(t, env, "--yes", "--remove")
	if code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("--remove: exit %d\n%s", code, out)
	}
	for _, id := range []string{"claude-desktop", "codex", "cursor"} {
		if b, _ := os.ReadFile(clientFile(env, id)); strings.Contains(string(b), "reya-browser") {
			t.Errorf("%s still holds the entry:\n%s", id, b)
		}
	}
	if code, out = runSetupT(t, env, "--yes", "--remove"); code != 0 || !strings.Contains(out, "Nothing to remove.") {
		t.Errorf("second --remove: exit %d\n%s", code, out)
	}
}

func TestSetupFailuresAndUsage(t *testing.T) {
	env, _, _ := setupTestEnv(t)
	for _, args := range [][]string{{"--client", "nope"}, {"stray"}, {"--remove", "--", "--headless"}, {"--bogus"}} {
		if code, out := runSetupT(t, env, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2\n%s", args, code, out)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	// A read-only file fails that client; the others are still done; the exit status is 1.
	desktop := clientFile(env, "claude-desktop")
	if err := os.WriteFile(desktop, []byte("{}\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	// An unparsable file is refused untouched, with the snippet to paste.
	codex := clientFile(env, "codex")
	if err := os.WriteFile(codex, []byte("[broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := runSetupT(t, env, "--yes")
	if code != 1 {
		t.Errorf("exit %d, want 1\n%s", code, out)
	}
	for _, want := range []string{"read-only", "Cursor                   added", "cannot change", "add it by hand", "[mcp_servers.reya-browser]"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if b, _ := os.ReadFile(codex); string(b) != "[broken\n" {
		t.Errorf("codex file changed: %s", b)
	}
	if b, _ := os.ReadFile(desktop); string(b) != "{}\n" {
		t.Errorf("read-only file changed: %s", b)
	}
}

func TestSetupExecutable(t *testing.T) {
	env, _, bin := setupTestEnv(t)
	link := filepath.Join(t.TempDir(), "reya-browser")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(bin, link); err != nil {
			t.Fatal(err)
		}
		// Started through a link that is not on PATH: the target is registered.
		env.executable = func() (string, error) { return link, nil }
		realBin, _ := filepath.EvalSymlinks(bin)
		if got, _, err := setupExecutable(env); err != nil || got != realBin {
			t.Errorf("got %q %v, want %q", got, err, realBin)
		}
		// The same file on PATH under a steadier name (a package manager's link) is kept.
		env.clients.LookPath = func(string) (string, error) { return link, nil }
		if got, _, _ := setupExecutable(env); got != link {
			t.Errorf("got %q, want the PATH name %q", got, link)
		}
	}
	// A binary in a temporary directory gets a warning.
	env.tempDirs = []string{filepath.Dir(filepath.Dir(bin))}
	if _, warn, _ := setupExecutable(env); !strings.Contains(warn, "temporary") {
		t.Errorf("no warning: %q", warn)
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// TestSetupVSCodeWritesBothFiles: VS Code's user folder brings in both the Copilot file and the
// profile mcp.json, and --list names both.
func TestSetupVSCodeWritesBothFiles(t *testing.T) {
	env, _, _ := setupTestEnv(t)
	profile := clientFile(env, "vscode-profile")
	if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
		t.Fatal(err)
	}
	code, out := runSetupT(t, env, "--list")
	if code != 0 || !strings.Contains(out, "VS Code profile          not set up             found: ") {
		t.Fatalf("--list: exit %d\n%s", code, out)
	}
	code, out = runSetupT(t, env, "--yes")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, id := range []string{"vscode", "vscode-profile"} {
		b, err := os.ReadFile(clientFile(env, id))
		if err != nil || !strings.Contains(string(b), `"type": "stdio"`) {
			t.Errorf("%s: %v\n%s", id, err, b)
		}
	}
	if b, _ := os.ReadFile(profile); !strings.Contains(string(b), `"servers"`) {
		t.Errorf("profile file:\n%s", b)
	}
}
