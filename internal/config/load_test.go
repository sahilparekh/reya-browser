package config

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testDirs returns directories rooted in a temp dir, as REYA_BROWSER_HOME would give.
func testDirs(t *testing.T) Dirs {
	t.Helper()
	d, err := resolve(envOf("linux", "/unused", map[string]string{HomeEnv: t.TempDir()}))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func writeConfig(t *testing.T, d Dirs, body string) string {
	t.Helper()
	if err := os.MkdirAll(d.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	p := d.ConfigFile()
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func envMap(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// TestPrecedence checks flags > env > file > defaults, and the origin of each value.
//
// The same key set by a flag, the environment, the file and the defaults
// resolves by precedence, and the origin tracker (for `config show --origin`) names the source.
func TestPrecedence(t *testing.T) {
	d := testDirs(t)
	path := writeConfig(t, d, "[sessions]\nmax = 3\n")
	env := map[string]string{"REYA_BROWSER_SESSIONS_MAX": "6"}
	flags := []Flag{{Key: "sessions.max", Value: "5", Name: "--max-sessions"}}

	steps := []struct {
		name   string
		flags  []Flag
		env    map[string]string
		file   bool
		want   int
		origin Origin
	}{
		{"flag", flags, env, true, 5, Origin{SourceFlag, "--max-sessions"}},
		{"env", nil, env, true, 6, Origin{SourceEnv, "REYA_BROWSER_SESSIONS_MAX"}},
		{"file", nil, nil, true, 3, Origin{SourceFile, path}},
		{"default", nil, nil, false, 4, Origin{SourceDefault, ""}},
	}
	for _, s := range steps {
		if !s.file {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		l, err := Load(Options{Dirs: d, Getenv: envMap(s.env), Flags: s.flags})
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if l.Config.Sessions.Max != s.want {
			t.Errorf("%s: sessions.max = %d, want %d", s.name, l.Config.Sessions.Max, s.want)
		}
		if o, _ := l.Origin("sessions.max"); o != s.origin {
			t.Errorf("%s: origin = %v, want %v", s.name, o, s.origin)
		}
		var entry Entry
		for _, e := range l.Entries() {
			if e.Key == "sessions.max" {
				entry = e
			}
		}
		if entry.Value != strconv.Itoa(s.want) || entry.Origin != s.origin {
			t.Errorf("%s: entry = %+v", s.name, entry)
		}
		// Unrelated keys keep their default origin.
		if o, _ := l.Origin("server.port"); o.Source != SourceDefault {
			t.Errorf("%s: server.port origin = %v", s.name, o)
		}
	}
}

// TestLoadAllSources loads every kind of value from each source.
//
// Types, lists, durations, nested tables, defaults kept for unset keys.
func TestLoadAllSources(t *testing.T) {
	d := testDirs(t)
	path := writeConfig(t, d, `
[server]
port = 9444
allowed_hosts = ["rb.local"]

[sessions]
idle_timeout = "1h30m"

[browser]
raise_window = true

[policy]
dialog = { confirm = "accept" }

[uploads]
allowed_roots = ["/srv/files"]
`)
	l, err := Load(Options{
		Dirs: d,
		Getenv: envMap(map[string]string{
			"REYA_BROWSER_MCP_TOOLS":         "open,snapshot,click",
			"REYA_BROWSER_WEBHOOKS_URLS":     `["https://hooks.test/a","https://hooks.test/b"]`,
			"REYA_BROWSER_API_TOKEN":         "s3cret",
			"REYA_BROWSER_UPDATE_CHECK":      "false",
			"REYA_BROWSER_SERVER_IDLE_EXIT":  "45m",
			"REYA_BROWSER_HOME":              "ignored-here",
			"REYA_BROWSER_SOMETHING_UNKNOWN": "x",
		}),
		Flags: []Flag{{Key: "server.bind", Value: "127.0.0.2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := l.Config
	if l.File != path {
		t.Errorf("File = %q", l.File)
	}
	if c.Server.Port != 9444 || !slices.Equal(c.Server.AllowedHosts, []string{"rb.local"}) || c.Server.Bind != "127.0.0.2" {
		t.Errorf("server = %+v", c.Server)
	}
	if c.Sessions.IdleTimeout.Std() != 90*time.Minute || !c.Browser.RaiseWindow || c.Sessions.Max != 4 {
		t.Errorf("sessions = %+v", c.Sessions)
	}
	// An inline table sets only the keys it names.
	if c.Policy.Dialog != (DialogPolicy{Alert: "accept", Confirm: "accept", Prompt: "ask", BeforeUnload: "accept", AskTimeout: Duration(2 * time.Minute)}) {
		t.Errorf("dialog = %+v", c.Policy.Dialog)
	}
	if o, _ := l.Origin("policy.dialog.alert"); o.Source != SourceDefault {
		t.Errorf("policy.dialog.alert origin = %v", o)
	}
	if o, _ := l.Origin("policy.dialog.confirm"); o.Source != SourceFile {
		t.Errorf("policy.dialog.confirm origin = %v", o)
	}
	// A list in the file replaces the default list.
	if !slices.Equal(c.Uploads.AllowedRoots, []string{"/srv/files"}) {
		t.Errorf("allowed_roots = %v", c.Uploads.AllowedRoots)
	}
	if c.MCP.Tools != "open,snapshot,click" || c.Update.Check || c.Server.IdleExit.Std() != 45*time.Minute {
		t.Errorf("env values not applied: %+v %+v", c.MCP, c.Update)
	}
	if !slices.Equal(c.Webhooks.URLs, []string{"https://hooks.test/a", "https://hooks.test/b"}) {
		t.Errorf("webhooks = %v", c.Webhooks.URLs)
	}
	if c.Server.APIToken != "s3cret" {
		t.Errorf("api token alias not applied")
	}
	if o, _ := l.Origin("server.api_token"); o != (Origin{SourceEnv, "REYA_BROWSER_API_TOKEN"}) {
		t.Errorf("api token origin = %v", o)
	}
	if c.Downloads.Dir != filepath.Join(d.Data, "downloads") {
		t.Errorf("downloads.dir = %q", c.Downloads.Dir)
	}
	got := map[string]Entry{}
	for _, e := range l.Entries() {
		got[e.Key] = e
	}
	checks := map[string]string{
		"server.api_token":      `"********"`,
		"sessions.idle_timeout": `"1h30m"`,
		"server.idle_exit":      `"45m"`,
		"server.allowed_hosts":  `["rb.local"]`,
		"server.bind":           `"127.0.0.2"`,
		"update.check":          "false",
		"mcp.max_tokens":        "3000",
	}
	for k, want := range checks {
		if got[k].Value != want {
			t.Errorf("entry %s = %s, want %s", k, got[k].Value, want)
		}
	}
	if o := got["server.bind"].Origin; o != (Origin{SourceFlag, "--server.bind"}) || o.String() != "flag --server.bind" {
		t.Errorf("flag origin = %v", o)
	}
	if len(l.Entries()) != len(Keys()) {
		t.Error("Entries and Keys disagree")
	}
}

// TestUnknownKeys checks strict rejection with helpful messages.
//
// Unknown keys in the file and in flags are rejected, naming the key, the line, the closest valid
// key and the valid keys of the section.
func TestUnknownKeys(t *testing.T) {
	d := testDirs(t)
	path := writeConfig(t, d, "[sessions]\nmax = 3\nmaxx = 4\n\n[sesions]\nengine = \"chrome\"\n")
	_, err := Load(Options{Dirs: d, Getenv: envMap(nil)})
	if err == nil {
		t.Fatal("unknown keys accepted")
	}
	msg := err.Error()
	for _, want := range []string{
		path + `:3: unknown key "sessions.maxx" (did you mean "sessions.max"?); valid keys in [sessions]: max, idle_timeout, engine`,
		`unknown key "sesions" (did you mean "sessions"?); valid sections:`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q:\n%s", want, msg)
		}
	}

	writeConfig(t, d, "[server]\nmax = 3\n")
	if _, err := Load(Options{Dirs: d, Getenv: envMap(nil)}); err == nil || !strings.Contains(err.Error(), `did you mean "sessions.max"?`) {
		t.Errorf("misplaced key: %v", err)
	}

	writeConfig(t, d, "")
	_, err = Load(Options{Dirs: d, Getenv: envMap(nil), Flags: []Flag{{Key: "server.prot", Value: "1", Name: "--prot"}}})
	if err == nil || !strings.Contains(err.Error(), `flag --prot: unknown key "server.prot" (did you mean "server.port"?)`) {
		t.Errorf("unknown flag key: %v", err)
	}
}

// TestBadValues checks type and range errors, which name the key and the value's origin.
//
// Errors say where a bad value came from.
func TestBadValues(t *testing.T) {
	d := testDirs(t)
	cases := []struct {
		file  string
		env   map[string]string
		flags []Flag
		want  []string
	}{
		{file: "[server]\nport = \"abc\"\n", want: []string{"config.toml:2:"}},
		{file: "[sessions\n", want: []string{"config.toml:1:"}},
		{file: "[sessions]\nidle_timeout = \"soon\"\n", want: []string{`"soon" is not a duration`}},
		{env: map[string]string{"REYA_BROWSER_SESSIONS_MAX": "lots"}, want: []string{`environment variable REYA_BROWSER_SESSIONS_MAX: sessions.max: "lots" is not an integer`}},
		{env: map[string]string{"REYA_BROWSER_SESSIONS_MAX": "0"}, want: []string{"sessions.max: 0 must be at least 1 (set by env REYA_BROWSER_SESSIONS_MAX)"}},
		{file: "[sessions]\nengine = \"firefox\"\n", want: []string{`sessions.engine: "firefox" is not one of chrome (set by file `}},
		{file: "[sessions]\nengine = \"cloak\"\n", want: []string{`sessions.engine: "cloak" is not available in this build; use chrome (set by file `}},
		{flags: []Flag{{Key: "server.port", Value: "70000"}}, want: []string{"server.port: 70000 is not a TCP port (0-65535) (set by flag --server.port)"}},
		{flags: []Flag{{Key: "update.check", Value: "maybe"}}, want: []string{`flag --update.check: update.check: "maybe" is not true or false`}},
		{flags: []Flag{{Key: "mcp.max_tokens", Value: "50000"}, {Key: "policy.dialog.alert", Value: "ok"}},
			want: []string{"mcp.max_tokens: 50000 must be between 1 and 20000", `policy.dialog.alert: "ok" is not one of accept, dismiss`}},
		{flags: []Flag{{Key: "server.idle_exit", Value: "-5m"}}, want: []string{"must not be negative"}},
		{flags: []Flag{{Key: "webhooks.urls", Value: "[1,2]"}}, want: []string{"not a JSON list of strings"}},
	}
	for i, c := range cases {
		writeConfig(t, d, c.file)
		_, err := Load(Options{Dirs: d, Getenv: envMap(c.env), Flags: c.flags})
		if err == nil {
			t.Errorf("case %d: accepted", i)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("case %d: error lacks %q:\n%v", i, w, err)
			}
		}
	}
}

// TestDefaultsAreValid checks that the built-in defaults pass validation and round-trip lists.
//
// Defaults layer.
func TestDefaultsAreValid(t *testing.T) {
	d := testDirs(t)
	c := Default(d)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if !c.HITL.AgentReadsWhilePaused || !c.Policy.PauseOnCaptcha || c.Server.Port != 9333 || c.Server.Bind != "127.0.0.1" {
		t.Errorf("defaults = %+v", c)
	}
	for _, k := range []string{"server.port", "sessions.idle_timeout", "policy.dialog.beforeunload", "hitl.agent_reads_while_paused", "webhooks.urls"} {
		if !slices.Contains(Keys(), k) {
			t.Errorf("missing key %s", k)
		}
	}
	if EnvName("policy.dialog.alert") != "REYA_BROWSER_POLICY_DIALOG_ALERT" {
		t.Error("EnvName")
	}
	if Duration(0).String() != "0" || Duration(time.Hour).String() != "1h" || Duration(90*time.Second).String() != "1m30s" {
		t.Error("Duration.String")
	}
}

// TestExplicitFileAndCandidates checks file selection.
//
// Config file location per OS, including the macOS fallback under ~/.config.
func TestExplicitFileAndCandidates(t *testing.T) {
	home := t.TempDir()
	mac, err := resolve(envOf("darwin", home, nil))
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Dirs: mac, Home: home, GOOS: "darwin"}
	got := ConfigCandidates(opts, envMap(nil))
	want := []string{
		filepath.Join(home, "Library", "Application Support", "reya-browser", "config.toml"),
		filepath.Join(home, ".config", "reya-browser", "config.toml"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("candidates = %v, want %v", got, want)
	}
	if got := ConfigCandidates(opts, envMap(map[string]string{HomeEnv: "/x"})); len(got) != 1 {
		t.Errorf("REYA_BROWSER_HOME must disable the fallback: %v", got)
	}
	linux := Options{Dirs: mac, Home: home, GOOS: "linux"}
	if got := ConfigCandidates(linux, envMap(nil)); len(got) != 1 {
		t.Errorf("linux has one candidate: %v", got)
	}

	// Only the fallback exists: it is used.
	if err := os.MkdirAll(filepath.Dir(want[1]), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want[1], []byte("[sessions]\nmax = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Load(Options{Dirs: mac, Home: home, GOOS: "darwin", Getenv: envMap(nil)})
	if err != nil || l.File != want[1] || l.Config.Sessions.Max != 2 {
		t.Fatalf("fallback: %v %+v", err, l)
	}
	// Both exist: the primary wins, with a warning.
	if err := os.MkdirAll(filepath.Dir(want[0]), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want[0], []byte("[sessions]\nmax = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err = Load(Options{Dirs: mac, Home: home, GOOS: "darwin", Getenv: envMap(nil)})
	if err != nil || l.File != want[0] || l.Config.Sessions.Max != 3 || len(l.Warnings) != 1 {
		t.Fatalf("both: %v %+v", err, l)
	}
	// An explicit file must exist.
	if _, err := Load(Options{Dirs: mac, File: filepath.Join(home, "missing.toml"), Getenv: envMap(nil)}); err == nil {
		t.Error("missing explicit file accepted")
	}
	l, err = Load(Options{Dirs: mac, File: want[1], Getenv: envMap(nil)})
	if err != nil || l.Config.Sessions.Max != 2 {
		t.Errorf("explicit file: %v", err)
	}
}
