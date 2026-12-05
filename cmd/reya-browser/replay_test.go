package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/record"
)

// Without the service the replay commands work on the library on disk; save and import start
// the engine in this process (no browser) so the masker checks what is written.
func TestReplayOffline(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.HomeEnv, home)
	t.Setenv("REYA_BROWSER_SECRETS_SOURCE", "off")
	st, err := record.Open(record.Options{Root: filepath.Join(home, "recordings"), Masker: passMasker{}})
	if err != nil {
		t.Fatal(err)
	}
	ref := record.SessionRef{ID: "s_abc234", Name: "work"}
	for _, e := range []*record.Entry{
		{Tool: "open", OK: true, Args: json.RawMessage(`{"url":"https://app.test/login"}`), URLAfter: "https://app.test/login"},
		{Tool: "fill", OK: true, Args: json.RawMessage(`{"target":"#email","value":"ops@app.test"}`), URLAfter: "https://app.test/login",
			Targets: []record.Target{{Role: "textbox", Name: "Email", Locators: json.RawMessage(`{"tag":"input","css":"#email","unique":{"css":true}}`)}}},
		{Tool: "click", OK: true, Args: json.RawMessage(`{"target":"text=Sign in"}`), URLAfter: "https://app.test/home"},
	} {
		if _, _, err := st.Append(ref, e); err != nil {
			t.Fatal(err)
		}
	}
	st.End(ref.ID)
	st.Close()

	var out, errb bytes.Buffer
	do := func(args ...string) int {
		out.Reset()
		errb.Reset()
		return run(append([]string{"replay"}, args...), &out, &errb)
	}
	if code := do("list"); code != 0 || !strings.Contains(out.String(), "no replay scripts") {
		t.Fatalf("empty list: %d %q %q", code, out.String(), errb.String())
	}
	if code := do("save", "work", "app.test/sign-in", "--param", "email=ops@app.test", "--description", "Sign in"); code != 0 ||
		!strings.Contains(out.String(), "app.test/sign-in: 3 steps") || !strings.Contains(out.String(), "params email") {
		t.Fatalf("save: %d %q %q", code, out.String(), errb.String())
	}
	file := filepath.Join(home, "replays", "app.test", "sign-in.json")
	b, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(b), `"value": "{{email}}"`) {
		t.Fatalf("file: %v %s", err, b)
	}
	if code := do("save", "work", "app.test/sign-in"); code == 0 || !strings.Contains(errb.String(), "REPLAY_EXISTS") {
		t.Errorf("save again: %d %q", code, errb.String())
	}
	if code := do("save", "work", "app.test/sign-in", "--last", "1", "--force"); code != 0 || !strings.Contains(out.String(), "1 steps") {
		t.Errorf("save with force: %d %q %q", code, out.String(), errb.String())
	}
	if code := do("show", "app.test/sign-in"); code != 0 || !strings.Contains(out.String(), `"format": "reya-replay"`) {
		t.Errorf("show: %d %q %q", code, out.String(), errb.String())
	}
	if code := do("list"); code != 0 || !strings.Contains(out.String(), "app.test/sign-in") {
		t.Errorf("list: %d %q", code, out.String())
	}

	// Import: checked strictly, under its own name or a new one, never over another script.
	src := filepath.Join(t.TempDir(), "copy.json")
	if err := os.WriteFile(src, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := do("import", src); code == 0 || !strings.Contains(errb.String(), "REPLAY_EXISTS") {
		t.Errorf("import over a script: %d %q", code, errb.String())
	}
	if code := do("import", src, "--name", "copy"); code != 0 {
		t.Errorf("import as copy: %d %q %q", code, out.String(), errb.String())
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(bad, bytes.Replace(b, []byte(`"tool": "click"`), []byte(`"tool": "eval"`), 1), 0o600)
	if code := do("import", bad, "--name", "bad"); code == 0 || !strings.Contains(errb.String(), "REPLAY_SCRIPT_INVALID") {
		t.Errorf("import a bad script: %d %q", code, errb.String())
	}
	if code := do("import", src, "--name", "../../x"); code == 0 {
		t.Errorf("import with a path name passed: %q", out.String())
	}
	if code := do("delete", "copy"); code != 0 || !strings.Contains(out.String(), "deleted copy") {
		t.Errorf("delete: %d %q %q", code, out.String(), errb.String())
	}
	if code := do("delete", "copy"); code == 0 {
		t.Error("delete twice passed")
	}
	for _, args := range [][]string{{"nope"}, {"show"}, {"save", "work"}, {"run"}, {"run", "x", "--headless", "--headed"}, {"save", "work", "x", "--param", "novalue"}} {
		if code := do(args...); code != 2 {
			t.Errorf("%v: code %d", args, code)
		}
	}
}
