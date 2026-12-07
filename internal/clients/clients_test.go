package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// winJoin joins like filepath.Join on Windows, so Windows paths can be checked on any OS.
func winJoin(elem ...string) string {
	var parts []string
	for _, e := range elem {
		if e != "" {
			parts = append(parts, strings.Trim(e, `\`))
		}
	}
	return strings.Join(parts, `\`)
}

func mapEnv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// TestFileLocations: every client's settings file on every OS, as each client documents it.
func TestFileLocations(t *testing.T) {
	type want map[string]string // client id → file ("" = not on this OS)
	cases := []struct {
		name string
		env  Env
		want want
	}{
		{
			name: "macOS",
			env:  Env{GOOS: "darwin", Home: "/Users/u", Getenv: mapEnv(nil)},
			want: want{
				"claude-code":             "/Users/u/.claude.json",
				"claude-desktop":          "/Users/u/Library/Application Support/Claude/claude_desktop_config.json",
				"codex":                   "/Users/u/.codex/config.toml",
				"gemini":                  "/Users/u/.gemini/settings.json",
				"cursor":                  "/Users/u/.cursor/mcp.json",
				"vscode":                  "/Users/u/.copilot/mcp-config.json",
				"vscode-profile":          "/Users/u/Library/Application Support/Code/User/mcp.json",
				"vscode-insiders-profile": "/Users/u/Library/Application Support/Code - Insiders/User/mcp.json",
				"windsurf":                "/Users/u/.config/devin/mcp_config.json",
				"zed":                     "/Users/u/.config/zed/settings.json",
				"kiro":                    "/Users/u/.kiro/settings/mcp.json",
			},
		},
		{
			name: "Linux",
			env:  Env{GOOS: "linux", Home: "/home/u", Getenv: mapEnv(nil)},
			want: want{
				"claude-code":             "/home/u/.claude.json",
				"claude-desktop":          "/home/u/.config/Claude/claude_desktop_config.json",
				"codex":                   "/home/u/.codex/config.toml",
				"gemini":                  "/home/u/.gemini/settings.json",
				"cursor":                  "/home/u/.cursor/mcp.json",
				"vscode":                  "/home/u/.copilot/mcp-config.json",
				"vscode-profile":          "/home/u/.config/Code/User/mcp.json",
				"vscode-insiders-profile": "/home/u/.config/Code - Insiders/User/mcp.json",
				"windsurf":                "/home/u/.config/devin/mcp_config.json",
				"zed":                     "/home/u/.config/zed/settings.json",
				"kiro":                    "/home/u/.kiro/settings/mcp.json",
			},
		},
		{
			name: "Linux with overrides",
			env: Env{GOOS: "linux", Home: "/home/u", Getenv: mapEnv(map[string]string{
				"XDG_CONFIG_HOME": "/xc", "CODEX_HOME": "/srv/codex", "COPILOT_HOME": "/srv/copilot"})},
			want: want{
				"codex":    "/srv/codex/config.toml",
				"vscode":   "/srv/copilot/mcp-config.json",
				"windsurf": "/xc/devin/mcp_config.json",
				// Zed and VS Code document ~/.config, not XDG_CONFIG_HOME.
				"zed":            "/home/u/.config/zed/settings.json",
				"vscode-profile": "/home/u/.config/Code/User/mcp.json",
			},
		},
		{
			name: "Windows",
			env: Env{GOOS: "windows", Home: `C:\Users\u`, Join: winJoin,
				Getenv: mapEnv(map[string]string{"APPDATA": `C:\Users\u\AppData\Roaming`})},
			want: want{
				"claude-code":             `C:\Users\u\.claude.json`,
				"claude-desktop":          `C:\Users\u\AppData\Roaming\Claude\claude_desktop_config.json`,
				"codex":                   `C:\Users\u\.codex\config.toml`,
				"gemini":                  `C:\Users\u\.gemini\settings.json`,
				"cursor":                  `C:\Users\u\.cursor\mcp.json`,
				"vscode":                  `C:\Users\u\.copilot\mcp-config.json`,
				"vscode-profile":          `C:\Users\u\AppData\Roaming\Code\User\mcp.json`,
				"vscode-insiders-profile": `C:\Users\u\AppData\Roaming\Code - Insiders\User\mcp.json`,
				"windsurf":                `C:\Users\u\AppData\Roaming\devin\mcp_config.json`,
				"zed":                     "",
				"kiro":                    `C:\Users\u\.kiro\settings\mcp.json`,
			},
		},
		{
			name: "Windows without APPDATA",
			env:  Env{GOOS: "windows", Home: `C:\Users\u`, Join: winJoin, Getenv: mapEnv(nil)},
			want: want{"claude-desktop": `C:\Users\u\AppData\Roaming\Claude\claude_desktop_config.json`},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.env.Join == nil {
				c.env.Join = path.Join
			}
			for id, w := range c.want {
				cl, ok := byID(id)
				if !ok {
					t.Fatalf("no client %s", id)
				}
				if got := cl.File(c.env); got != w {
					t.Errorf("%s: %q, want %q", id, got, w)
				}
			}
		})
	}
}

func byID(id string) (Client, bool) {
	for _, c := range All() {
		if c.ID == id {
			return c, true
		}
	}
	return Client{}, false
}

// testEnv is an Env for goos whose home is a temporary directory and whose PATH has nothing.
func testEnv(t *testing.T, goos string) Env {
	home := t.TempDir()
	return Env{
		GOOS: goos, Home: home,
		Getenv:   mapEnv(map[string]string{"APPDATA": filepath.Join(home, "AppData", "Roaming")}),
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Now:      func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
	}
}

var testServer = Server{Name: "reya-browser", Command: "/opt/reya/bin/reya-browser", Args: []string{"mcp", "--headless"}}

// sample is a settings file of client c holding another server and keys this program does not
// know, in the client's own format.
func sample(c Client, withOurs string) string {
	if c.kind == kindTOML {
		s := "# top comment\nmodel = \"o3\" # inline\n\n[mcp_servers.other]\ncommand = \"npx\"\nargs = [\n  \"-y\", # why\n  \"other\",\n]\n"
		if withOurs != "" {
			s += "\n" + withOurs
		}
		return s + "\n# about profiles\n[profiles.fast]\nmodel = \"fast\"\n"
	}
	other := `"other": {"command": "npx", "args": ["-y", "other"], "env": {"K": "v"}}`
	if withOurs != "" {
		other += ",\n    " + withOurs
	}
	inner := "{\n    " + other + "\n  }"
	for i := len(c.shape.Container) - 1; i > 0; i-- {
		inner = "{\"" + c.shape.Container[i] + "\": " + inner + "}"
	}
	return "{\n  \"theme\": \"dark\",\n  \"" + c.shape.Container[0] + "\": " + inner + ",\n  \"unknown\": {\"nested\": [1, 2.5, null, true]}\n}\n"
}

// ourEntry is the entry as testServer, in c's format, with an extra key kept by updates.
func ourEntry(c Client, command string) string {
	if c.kind == kindTOML {
		return "[mcp_servers.reya-browser]\ncommand = " + tomlQuote(command) + "\nargs = [\"mcp\", \"--headless\"]\nstartup_timeout_sec = 20\n\n[mcp_servers.reya-browser.env]\nX = \"1\"\n"
	}
	b, _ := json.Marshal(command)
	typ := ""
	for _, f := range c.fields(testServer) {
		if f.Key == "type" {
			typ = `"type": "stdio", `
		}
	}
	return `"reya-browser": {` + typ + `"command": ` + string(b) + `, "args": ["mcp", "--headless"], "env": {"X": "1"}}`
}

func fileClients() []Client {
	var out []Client
	for _, c := range All() {
		if c.kind != kindClaudeCLI {
			out = append(out, c)
		}
	}
	return out
}

func inspectOne(e Env, id string, s Server, selected bool) Status {
	var sel []string
	if selected {
		sel = []string{id}
	}
	for _, st := range Inspect(e, s, sel) {
		if st.Client.ID == id {
			return st
		}
	}
	panic("no client " + id)
}

func writeAt(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// entryOf decodes the entry of the server from the client's file.
func entryOf(t *testing.T, c Client, src string) map[string]any {
	t.Helper()
	if c.kind == kindTOML {
		e, _, err := tomlEntry([]byte(src), "reya-browser")
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	v, _, err := jsonEntry([]byte(src), c.shape, "reya-browser")
	if err != nil {
		t.Fatal(err)
	}
	m, _ := v.(map[string]any)
	return m
}

func backups(t *testing.T, file string) []string {
	m, _ := filepath.Glob(file + ".bak-*")
	return m
}

func checkEntry(t *testing.T, c Client, src string, s Server) {
	t.Helper()
	e := entryOf(t, c, src)
	if e == nil {
		t.Fatalf("%s: no entry in\n%s", c.ID, src)
	}
	args := make([]any, len(s.Args))
	for i, a := range s.Args {
		args[i] = a
	}
	if e["command"] != s.Command || !reflect.DeepEqual(e["args"], args) {
		t.Errorf("%s: entry %v, want %s %v", c.ID, e, s.Command, s.Args)
	}
	for _, f := range c.fields(s) {
		if f.Key == "type" && e["type"] != "stdio" {
			t.Errorf("%s: type %v, want stdio", c.ID, e["type"])
		}
	}
}

// TestEveryClientEveryOS runs the file cases for every client in the layout of every OS (the
// files live in a temporary home; only the layout follows GOOS).
func TestEveryClientEveryOS(t *testing.T) {
	ctx := context.Background()
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, c := range fileClients() {
			if c.File(Env{GOOS: goos, Home: "/h", Getenv: mapEnv(nil)}) == "" {
				continue
			}
			t.Run(goos+"/"+c.ID, func(t *testing.T) {
				t.Run("fresh", func(t *testing.T) {
					e := testEnv(t, goos)
					st := inspectOne(e, c.ID, testServer, true)
					if st.FileExists || st.Plan(false) != ActionAdd {
						t.Fatalf("status %+v", st)
					}
					r := Apply(ctx, e, testServer, st, false)
					if r.Err != nil || r.Backup != "" {
						t.Fatalf("apply: %+v", r)
					}
					got := readFile(t, st.File)
					checkEntry(t, c, got, testServer)
					if !strings.HasSuffix(got, "\n") {
						t.Errorf("no final newline:\n%s", got)
					}
					if fi, _ := os.Stat(st.File); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
						t.Errorf("new file mode %v", fi.Mode().Perm())
					}
					// Idempotent.
					st = inspectOne(e, c.ID, testServer, true)
					if st.State != StateSame || st.Plan(false) != ActionNone {
						t.Errorf("second run: %+v", st)
					}
				})
				t.Run("existing file keeps the rest", func(t *testing.T) {
					e := testEnv(t, goos)
					orig := sample(c, "")
					file := c.File(e)
					writeAt(t, file, orig)
					st := inspectOne(e, c.ID, testServer, false)
					if !st.Detected || st.Plan(false) != ActionAdd {
						t.Fatalf("status %+v", st)
					}
					r := Apply(ctx, e, testServer, st, false)
					if r.Err != nil {
						t.Fatal(r.Err)
					}
					got := readFile(t, file)
					checkEntry(t, c, got, testServer)
					if bs := backups(t, file); len(bs) != 1 || readFile(t, bs[0]) != orig {
						t.Errorf("backups %v", bs)
					}
					if fi, _ := os.Stat(file); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o640 {
						t.Errorf("mode %v, want 0640 kept", fi.Mode().Perm())
					}
					for _, keep := range []string{"other", "npx", "unknown", "theme", "nested", "model", "profiles.fast", "# top comment", "# why", "# about profiles"} {
						if strings.Contains(orig, keep) && !strings.Contains(got, keep) {
							t.Errorf("lost %q:\n%s", keep, got)
						}
					}
					// Removing it again gives back the file byte for byte.
					st = inspectOne(e, c.ID, testServer, false)
					if st.State != StateSame || st.Plan(true) != ActionRemove {
						t.Fatalf("status %+v", st)
					}
					if r := Apply(ctx, e, testServer, st, true); r.Err != nil {
						t.Fatal(r.Err)
					}
					if back := readFile(t, file); back != orig {
						t.Errorf("after remove:\n%s\nwant\n%s", back, orig)
					}
				})
				t.Run("identical entry", func(t *testing.T) {
					e := testEnv(t, goos)
					file := c.File(e)
					writeAt(t, file, sample(c, ourEntry(c, testServer.Command)))
					st := inspectOne(e, c.ID, testServer, false)
					if st.State != StateSame || st.Plan(false) != ActionNone {
						t.Fatalf("status %+v (%v)", st.State, st.Diff)
					}
					if r := Apply(ctx, e, testServer, st, false); r.Action != ActionNone || r.Err != nil {
						t.Errorf("apply %+v", r)
					}
					if bs := backups(t, file); len(bs) != 0 {
						t.Errorf("backups %v", bs)
					}
				})
				t.Run("different entry", func(t *testing.T) {
					e := testEnv(t, goos)
					file := c.File(e)
					orig := sample(c, ourEntry(c, "/old/reya-browser"))
					writeAt(t, file, orig)
					st := inspectOne(e, c.ID, testServer, false)
					if st.State != StateDifferent || st.Plan(false) != ActionReplace || len(st.Diff) != 1 ||
						!strings.Contains(st.Diff[0], "/old/reya-browser") {
						t.Fatalf("status %v %v", st.State, st.Diff)
					}
					r := Apply(ctx, e, testServer, st, false)
					if r.Err != nil || r.Backup == "" || readFile(t, r.Backup) != orig {
						t.Fatalf("apply %+v", r)
					}
					got := readFile(t, file)
					checkEntry(t, c, got, testServer)
					if !strings.Contains(got, `"X"`) && !strings.Contains(got, "X = ") {
						t.Errorf("the entry's env was dropped:\n%s", got)
					}
					if strings.Replace(got, testServer.Command, "/old/reya-browser", 1) != orig {
						t.Errorf("more than the command changed:\n%s", got)
					}
				})
				t.Run("remove", func(t *testing.T) {
					e := testEnv(t, goos)
					file := c.File(e)
					writeAt(t, file, sample(c, ourEntry(c, "/old/reya-browser")))
					st := inspectOne(e, c.ID, testServer, false)
					if st.Plan(true) != ActionRemove {
						t.Fatalf("plan %v", st.Plan(true))
					}
					if r := Apply(ctx, e, testServer, st, true); r.Err != nil || r.Backup == "" {
						t.Fatalf("apply %+v", r)
					}
					got := readFile(t, file)
					if entryOf(t, c, got) != nil || strings.Contains(got, "reya-browser") {
						t.Errorf("still there:\n%s", got)
					}
					if got != sample(c, "") {
						t.Errorf("after remove:\n%s\nwant\n%s", got, sample(c, ""))
					}
				})
				t.Run("unparsable", func(t *testing.T) {
					e := testEnv(t, goos)
					file := c.File(e)
					bad := "{\"mcpServers\": {\"x\": \n"
					if c.kind == kindTOML {
						bad = "[mcp_servers.x\ncommand = 1\n"
					}
					writeAt(t, file, bad)
					st := inspectOne(e, c.ID, testServer, false)
					if st.State != StateError || st.Err == nil || st.Plan(false) != ActionNone {
						t.Fatalf("status %+v", st)
					}
					if r := Apply(ctx, e, testServer, st, false); r.Action != ActionNone {
						t.Errorf("apply %+v", r)
					}
					if readFile(t, file) != bad || len(backups(t, file)) != 0 {
						t.Error("the file was touched")
					}
				})
			})
		}
	}
}

// TestJSONComments: files that may hold comments (VS Code, Cursor, Zed) are edited around them;
// files read as plain JSON are refused, untouched.
func TestJSONComments(t *testing.T) {
	const src = "// settings\n{\n  /* servers */\n  \"mcpServers\": {\n    \"x\": {\"command\": \"x\"}, // keep\n  },\n  \"servers\": {},\n  \"context_servers\": {},\n}\n"
	for _, c := range fileClients() {
		if c.kind != kindJSON {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			e := testEnv(t, "linux")
			file := c.File(e)
			writeAt(t, file, src)
			st := inspectOne(e, c.ID, testServer, false)
			if !c.shape.JSONC {
				if st.Err == nil || !strings.Contains(st.Err.Error(), "comment") {
					t.Fatalf("err %v", st.Err)
				}
				return
			}
			r := Apply(context.Background(), e, testServer, st, false)
			if r.Err != nil {
				t.Fatal(r.Err)
			}
			got := readFile(t, file)
			checkEntry(t, c, got, testServer)
			for _, keep := range []string{"// settings", "/* servers */", "// keep"} {
				if !strings.Contains(got, keep) {
					t.Errorf("lost %q:\n%s", keep, got)
				}
			}
			st = inspectOne(e, c.ID, testServer, false)
			Apply(context.Background(), e, testServer, st, true)
			if got := readFile(t, file); !strings.Contains(got, "// keep") || strings.Contains(got, "reya-browser") {
				t.Errorf("after remove:\n%s", got)
			}
		})
	}
}

// TestWindowsPaths: a path with backslashes and spaces is escaped for JSON and TOML and reads
// back as the same path.
func TestWindowsPaths(t *testing.T) {
	s := Server{Name: "reya-browser", Command: `C:\Users\A B\AppData\Local\Programs\reya-browser\reya-browser.exe`,
		Args: []string{"mcp", "--log-file", `C:\Temp\it's "here".log`}}
	for _, c := range fileClients() {
		t.Run(c.ID, func(t *testing.T) {
			e := testEnv(t, "windows")
			if c.File(e) == "" {
				t.Skip("not on Windows")
			}
			st := inspectOne(e, c.ID, s, true)
			if r := Apply(context.Background(), e, s, st, false); r.Err != nil {
				t.Fatal(r.Err)
			}
			got := readFile(t, st.File)
			checkEntry(t, c, got, s)
			switch c.kind {
			case kindTOML:
				if !strings.Contains(got, `command = 'C:\Users\A B\AppData\Local\Programs\reya-browser\reya-browser.exe'`) {
					t.Errorf("TOML:\n%s", got)
				}
			default:
				if !strings.Contains(got, `"C:\\Users\\A B\\AppData\\Local\\Programs\\reya-browser\\reya-browser.exe"`) {
					t.Errorf("JSON:\n%s", got)
				}
			}
			if st := inspectOne(e, c.ID, s, true); st.State != StateSame {
				t.Errorf("not the same on reading back: %v", st.Diff)
			}
		})
	}
}

func TestTOMLQuote(t *testing.T) {
	for _, s := range []string{`plain`, `C:\x y\z.exe`, `it's`, `a"b`, `it's \ "both"`, "tab\there", "nl\nx", "ünï", ""} {
		src := "v = " + tomlQuote(s) + "\n"
		m, err := decodeTOML([]byte(src))
		if err != nil || m["v"] != s {
			t.Errorf("%q: %s -> %v %v", s, src, m["v"], err)
		}
	}
}

// TestTOMLEdits covers table layouts: comments and other tables around ours stay byte for byte;
// sub-tables and other keys of ours stay on update and go on removal; forms that are not a table
// header are refused.
func TestTOMLEdits(t *testing.T) {
	const before = "# head\n[a]\nx = 1 # c\n\n"
	const after = "\n# about b\n[b]\ny = \"\"\"\n[not.a.header]\n\"\"\"\n"
	cases := []struct {
		name, ours string
		wantErr    bool
	}{
		{name: "table", ours: "[mcp_servers.reya-browser]\ncommand = \"/old\" # old one\nargs = [\n  \"mcp\",\n]\nenabled = true\n"},
		{name: "quoted key", ours: "[ mcp_servers . \"reya-browser\" ]\ncommand = '/old'\n"},
		{name: "sub-table elsewhere", ours: "[mcp_servers.reya-browser]\ncommand = \"/old\"\n\n[c]\nz = 1\n\n[mcp_servers.reya-browser.env]\nK = \"v\"\n"},
		{name: "inline table", ours: "[mcp_servers]\nreya-browser = { command = \"/old\" }\n", wantErr: true},
		{name: "dotted keys", ours: "mcp_servers.reya-browser.command = \"/old\"\n", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := before + c.ours + after
			if c.name == "dotted keys" {
				src = c.ours + before + after
			}
			out, err := tomlSet([]byte(src), "reya-browser", "/new path/reya", []string{"mcp"})
			if c.wantErr {
				if err == nil {
					t.Fatalf("no error:\n%s", out)
				}
				if _, err := tomlRemove([]byte(src), "reya-browser"); err == nil {
					t.Error("remove: no error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := string(out)
			if !strings.HasPrefix(got, before) || !strings.HasSuffix(got, after) {
				t.Errorf("outside changed:\n%s", got)
			}
			e, _, _ := tomlEntry(out, "reya-browser")
			if e["command"] != "/new path/reya" {
				t.Errorf("entry %v", e)
			}
			if strings.Contains(c.ours, "enabled") && e["enabled"] != true {
				t.Errorf("enabled lost: %v", e)
			}
			if strings.Contains(c.ours, "# old one") && !strings.Contains(got, "# old one") {
				t.Errorf("the comment of the command line was lost:\n%s", got)
			}
			again, err := tomlSet(out, "reya-browser", "/new path/reya", []string{"mcp"})
			if err != nil || !bytes.Equal(again, out) {
				t.Errorf("second set changed the file: %v\n%s", err, again)
			}
			rm, err := tomlRemove(out, "reya-browser")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(rm), "reya-browser") || !strings.HasPrefix(string(rm), "# head\n[a]\nx = 1 # c\n") ||
				!strings.HasSuffix(string(rm), after) {
				t.Errorf("after remove:\n%s", rm)
			}
		})
	}
}

func TestJSONOneLineFileStaysOneLine(t *testing.T) {
	sh := jsonShape{Container: []string{"mcpServers"}}
	out, err := jsonSet([]byte(`{"a":1}`), sh, "reya-browser", plainFields(testServer))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"a":1,"mcpServers":{"reya-browser":{"command":"/opt/reya/bin/reya-browser","args":["mcp","--headless"]}}}`; string(out) != want {
		t.Errorf("%s", out)
	}
	rm, err := jsonRemove(out, sh, "reya-browser")
	if err != nil || string(rm) != `{"a":1,"mcpServers":{}}` {
		t.Errorf("%s %v", rm, err)
	}
}

func TestJSONRefusals(t *testing.T) {
	sh := jsonShape{Container: []string{"mcpServers"}}
	for _, src := range []string{`[]`, `{"mcpServers": []}`, `{"a":1,}`, `{"a" 1}`, `{"a":1}x`, `{"a":"\x01"}`} {
		if _, err := jsonSet([]byte(src), sh, "reya-browser", plainFields(testServer)); err == nil {
			t.Errorf("%s: no error", src)
		}
	}
	// An entry that is not an object is replaced whole.
	out, err := jsonSet([]byte(`{"mcpServers": {"reya-browser": "x"}}`), sh, "reya-browser", plainFields(testServer))
	if err != nil || !strings.Contains(string(out), `"command"`) {
		t.Errorf("%s %v", out, err)
	}
}

func TestSymlinkedFileIsFollowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	e := testEnv(t, "linux")
	c, _ := byID("gemini")
	real := filepath.Join(e.Home, "dotfiles", "gemini.json")
	writeAt(t, real, sample(c, ""))
	link := c.File(e)
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../dotfiles/gemini.json", link); err != nil {
		t.Fatal(err)
	}
	st := inspectOne(e, c.ID, testServer, false)
	r := Apply(context.Background(), e, testServer, st, false)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v", err)
	}
	checkEntry(t, c, readFile(t, real), testServer)
	if filepath.Dir(r.Backup) != filepath.Dir(real) {
		t.Errorf("backup %s not beside the target", r.Backup)
	}
}

func TestReadOnlyFileIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits")
	}
	e := testEnv(t, "linux")
	c, _ := byID("cursor")
	file := c.File(e)
	writeAt(t, file, sample(c, ""))
	if err := os.Chmod(file, 0o444); err != nil {
		t.Fatal(err)
	}
	st := inspectOne(e, c.ID, testServer, false)
	r := Apply(context.Background(), e, testServer, st, false)
	if r.Err == nil || !strings.Contains(r.Err.Error(), "read-only") {
		t.Fatalf("apply %+v", r)
	}
	if readFile(t, file) != sample(c, "") || len(backups(t, file)) != 0 {
		t.Error("the file was touched")
	}
}

func TestDetection(t *testing.T) {
	e := testEnv(t, "linux")
	e.LookPath = func(n string) (string, error) {
		if n == "codex" {
			return "/usr/bin/codex", nil
		}
		return "", errors.New("no")
	}
	if err := os.MkdirAll(filepath.Join(e.Home, ".gemini"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(e.Home, ".config", "Code", "User", "settings.json"), "{}")
	got := map[string]string{}
	for _, st := range Inspect(e, testServer, nil) {
		if st.Detected {
			got[st.Client.ID] = st.DetectedBy
		}
	}
	want := map[string]string{
		"codex":          "codex on PATH",
		"gemini":         filepath.Join(e.Home, ".gemini") + " exists",
		"vscode":         filepath.Join(e.Home, ".config", "Code", "User") + " exists",
		"vscode-profile": filepath.Join(e.Home, ".config", "Code", "User") + " exists",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("detected %v, want %v", got, want)
	}
}

func TestClaudeCode(t *testing.T) {
	e := testEnv(t, "linux")
	var calls [][]string
	e.LookPath = func(n string) (string, error) {
		if n == "claude" {
			return "/bin/claude", nil
		}
		return "", errors.New("no")
	}
	e.Run = func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		return "", nil
	}
	st := inspectOne(e, "claude-code", testServer, false)
	if !st.Detected || st.Plan(false) != ActionAdd {
		t.Fatalf("status %+v", st)
	}
	if r := Apply(context.Background(), e, testServer, st, false); r.Err != nil || r.Skipped {
		t.Fatalf("apply %+v", r)
	}
	want := [][]string{{"/bin/claude", "mcp", "add", "--scope", "user", "reya-browser", "--", "/opt/reya/bin/reya-browser", "mcp", "--headless"}}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls %v", calls)
	}

	// The state is read from ~/.claude.json; a different entry is removed and added again.
	writeAt(t, filepath.Join(e.Home, ".claude.json"), `{"numStartups": 3, "mcpServers": {"reya-browser": {"type": "stdio", "command": "/old", "args": ["mcp", "--headless"], "env": {}}}}`)
	calls = nil
	st = inspectOne(e, "claude-code", testServer, false)
	if st.State != StateDifferent {
		t.Fatalf("state %v %v", st.State, st.Diff)
	}
	Apply(context.Background(), e, testServer, st, false)
	if len(calls) != 2 || calls[0][2] != "remove" || calls[1][2] != "add" {
		t.Errorf("calls %v", calls)
	}
	before := readFile(t, filepath.Join(e.Home, ".claude.json"))
	if !strings.Contains(before, "numStartups") {
		t.Error("the file was written")
	}

	// Without the command it is skipped with the command to run.
	e.LookPath = func(string) (string, error) { return "", errors.New("no") }
	st = inspectOne(e, "claude-code", testServer, false)
	r := Apply(context.Background(), e, testServer, st, false)
	if !r.Skipped || r.Err != nil || !strings.Contains(r.Hint, "claude mcp add --scope user reya-browser -- /opt/reya/bin/reya-browser mcp --headless") {
		t.Errorf("apply %+v", r)
	}

	// A failing command is an error.
	e.LookPath = func(string) (string, error) { return "/bin/claude", nil }
	e.Run = func(context.Context, string, ...string) (string, error) { return "boom", errors.New("exit 1") }
	st = inspectOne(e, "claude-code", testServer, false)
	if r := Apply(context.Background(), e, testServer, st, true); r.Err == nil || !strings.Contains(r.Err.Error(), "boom") {
		t.Errorf("apply %+v", r)
	}
}

func TestSnippet(t *testing.T) {
	e := Env{GOOS: "windows"}
	s := Server{Name: "reya-browser", Command: `C:\A B\reya-browser.exe`, Args: []string{"mcp"}}
	vs, _ := byID("vscode-profile")
	if got := Snippet(e, vs, s); !strings.Contains(got, `"servers": {`) || !strings.Contains(got, `"type": "stdio"`) ||
		!strings.Contains(got, `"C:\\A B\\reya-browser.exe"`) {
		t.Errorf("%s", got)
	}
	cc, _ := byID("claude-code")
	if got := Snippet(e, cc, s); got != `claude mcp add --scope user reya-browser -- "C:\A B\reya-browser.exe" mcp` {
		t.Errorf("%s", got)
	}
	cx, _ := byID("codex")
	if got := Snippet(e, cx, s); got != "[mcp_servers.reya-browser]\ncommand = 'C:\\A B\\reya-browser.exe'\nargs = [\"mcp\"]" {
		t.Errorf("%s", got)
	}
}

// TestVSCodeBothFiles: with VS Code's user folder present, both Copilot's mcp-config.json
// (mcpServers) and the profile mcp.json (servers, type stdio) are set up, each on its own; the
// Insiders folder brings in the Insiders profile file.
func TestVSCodeBothFiles(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			e := testEnv(t, goos)
			user := vscodeUser(e, "Code")
			insiders := vscodeUser(e, "Code - Insiders")
			for _, d := range []string{user, insiders} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{}
			for _, st := range Inspect(e, testServer, nil) {
				switch st.Client.ID {
				case "vscode", "vscode-profile", "vscode-insiders-profile":
					if !st.Detected || st.Plan(false) != ActionAdd {
						t.Fatalf("%s: %+v", st.Client.ID, st)
					}
					if r := Apply(context.Background(), e, testServer, st, false); r.Err != nil {
						t.Fatal(r.Err)
					}
					files[st.Client.ID] = st.File
				}
			}
			want := map[string]string{
				"vscode":                  filepath.Join(e.Home, ".copilot", "mcp-config.json"),
				"vscode-profile":          filepath.Join(user, "mcp.json"),
				"vscode-insiders-profile": filepath.Join(insiders, "mcp.json"),
			}
			if !reflect.DeepEqual(files, want) {
				t.Fatalf("files %v, want %v", files, want)
			}
			for id, key := range map[string]string{"vscode": "mcpServers", "vscode-profile": "servers", "vscode-insiders-profile": "servers"} {
				var doc map[string]map[string]map[string]any
				if err := json.Unmarshal([]byte(readFile(t, files[id])), &doc); err != nil {
					t.Fatalf("%s: %v", id, err)
				}
				e := doc[key]["reya-browser"]
				if e["type"] != "stdio" || e["command"] != testServer.Command {
					t.Errorf("%s: %v", id, doc)
				}
			}
			// Each can be removed on its own.
			st := inspectOne(e, "vscode-profile", testServer, true)
			if r := Apply(context.Background(), e, testServer, st, true); r.Err != nil {
				t.Fatal(r.Err)
			}
			if st := inspectOne(e, "vscode", testServer, true); st.State != StateSame {
				t.Errorf("removing the profile entry touched the Copilot file: %v", st.State)
			}
			if st := inspectOne(e, "vscode-profile", testServer, true); st.State != StateMissing {
				t.Errorf("profile entry still there: %v", st.State)
			}
		})
	}
}
