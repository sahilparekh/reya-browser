package config

// Independent review tests, including regression tests for defects found in review.

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/testpath"
)

func rload(t *testing.T, file string, env map[string]string, flags ...Flag) (*Loaded, error) {
	t.Helper()
	d := testDirs(t)
	if file != "" {
		writeConfig(t, d, windowsPaths(file))
	}
	return Load(Options{Dirs: d, Getenv: envMap(env), Flags: flags})
}

// unixPathValue matches a TOML basic string holding a Unix absolute path.
var unixPathValue = regexp.MustCompile(`"(/[^"]*)"`)

// windowsPaths rewrites, on Windows, the Unix absolute paths of a test config file into
// absolute paths there (as TOML literal strings, so backslashes need no escaping); elsewhere it
// returns file unchanged.
func windowsPaths(file string) string {
	if runtime.GOOS != "windows" {
		return file
	}
	return unixPathValue.ReplaceAllStringFunc(file, func(m string) string {
		return "'" + testpath.Abs(m[1:len(m)-1]) + "'"
	})
}

const token = "tok-SUPERSECRET-123"

func TestReviewSecretMaskedEverywhere(t *testing.T) {
	l, err := rload(t, "[server]\napi_token = \""+token+"\"\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries() {
		if strings.Contains(e.Value, token) || strings.Contains(e.Origin.String(), token) {
			t.Errorf("entry %s leaks: %+v", e.Key, e)
		}
	}
	// Env and flag sources, and an error elsewhere in the same load.
	_, err = rload(t, "", map[string]string{"REYA_BROWSER_API_TOKEN": token, "REYA_BROWSER_SESSIONS_MAX": "0"})
	if err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("error path: %v", err)
	}
	_, err = rload(t, "", nil, Flag{Key: "server.api_token", Value: token}, Flag{Key: "server.port", Value: "x"})
	if err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("flag error path: %v", err)
	}
	// A file whose syntax error is on the token line.
	_, err = rload(t, "[server]\napi_token = \""+token+"\n", nil)
	if err == nil {
		t.Fatal("unterminated string accepted")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("parse error leaks the token: %v", err)
	}
	// Both env spellings reach the field; the longer derived name wins.
	l, err = rload(t, "", map[string]string{"REYA_BROWSER_API_TOKEN": "a", "REYA_BROWSER_SERVER_API_TOKEN": "b"})
	if err != nil || l.Config.Server.APIToken != "b" {
		t.Errorf("token = %q, %v", l.Config.Server.APIToken, err)
	}
}

// Regression: Config carries the API token as a plain string with no redaction, so any %v/%+v log
// line or json.Marshal of the Config prints it.
func TestReviewConfigFormatsMaskToken(t *testing.T) {
	l, err := rload(t, "[server]\napi_token = \""+token+"\"\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(l.Config)
	for name, s := range map[string]string{
		"%v": fmt.Sprintf("%v", l.Config), "%+v": fmt.Sprintf("%+v", l.Config), "%#v": fmt.Sprintf("%#v", l.Config),
		"json": string(b), "loaded %+v": fmt.Sprintf("%+v", l),
	} {
		if strings.Contains(s, token) {
			t.Errorf("%s leaks the token", name)
		}
	}
}

// Regression: a config file holding api_token that is group/world readable loads silently.
func TestReviewWarnsOnLooseTokenFile(t *testing.T) {
	d := testDirs(t)
	p := writeConfig(t, d, "[server]\napi_token = \"x\"\n")
	if err := permtest.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Load(Options{Dirs: d, Getenv: envMap(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Warnings) == 0 {
		t.Error("no warning for a 0644 file containing api_token")
	}
}

// Regression: non-loopback bind and malformed bind values validate fine; a non-loopback
// bind needs an API token. (Validate is the only gate in this package.)
func TestReviewBindValidated(t *testing.T) {
	for _, b := range []string{"0.0.0.0", "not an address!", "127.0.0.1:9333", "http://x"} {
		if _, err := rload(t, "", map[string]string{"REYA_BROWSER_SERVER_BIND": b}); err == nil {
			t.Errorf("bind %q accepted (with no api token)", b)
		}
	}
}

// Regression: webhook URLs often embed tokens; Entries prints them verbatim.
func TestReviewWebhookURLsMasked(t *testing.T) {
	l, err := rload(t, `[webhooks]
urls = ["https://hooks.test/x?token=abc123"]
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries() {
		if strings.Contains(e.Value, "abc123") {
			t.Errorf("%s prints %s", e.Key, e.Value)
		}
	}
}

func TestReviewEnvParsing(t *testing.T) {
	ok := []struct {
		env  map[string]string
		key  string
		want string
	}{
		{map[string]string{"REYA_BROWSER_BROWSER_RAISE_WINDOW": "TRUE"}, "browser.raise_window", "true"},
		{map[string]string{"REYA_BROWSER_BROWSER_RAISE_WINDOW": " 1 "}, "browser.raise_window", "true"},
		{map[string]string{"REYA_BROWSER_SERVER_PORT": " 0 "}, "server.port", "0"},
		{map[string]string{"REYA_BROWSER_SERVER_ALLOWED_HOSTS": "a.test, b.test,,"}, "server.allowed_hosts", `["a.test", "b.test"]`},
		{map[string]string{"REYA_BROWSER_SERVER_ALLOWED_HOSTS": `["a.test"]`}, "server.allowed_hosts", `["a.test"]`},
		{map[string]string{"REYA_BROWSER_SESSIONS_IDLE_TIMEOUT": "0"}, "sessions.idle_timeout", `"0"`},
		{map[string]string{"REYA_BROWSER_SESSIONS_IDLE_TIMEOUT": "1h30m"}, "sessions.idle_timeout", `"1h30m"`},
		{map[string]string{"REYA_BROWSER_SESSIONS_IDLE_TIMEOUT": "90s"}, "sessions.idle_timeout", `"1m30s"`},
		{map[string]string{"REYA_BROWSER_POLICY_DIALOG_ALERT": "dismiss"}, "policy.dialog.alert", `"dismiss"`},
		{map[string]string{"REYA_BROWSER_MCP_MAX_TOKENS": "20000"}, "mcp.max_tokens", "20000"},
		// An empty variable is "unset": the file value stays.
		{map[string]string{"REYA_BROWSER_SESSIONS_MAX": ""}, "sessions.max", "4"},
	}
	for _, c := range ok {
		l, err := rload(t, "", c.env)
		if err != nil {
			t.Errorf("%v: %v", c.env, err)
			continue
		}
		var got string
		for _, e := range l.Entries() {
			if e.Key == c.key {
				got = e.Value
			}
		}
		if got != c.want {
			t.Errorf("%v: %s = %s, want %s", c.env, c.key, got, c.want)
		}
	}
	bad := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"REYA_BROWSER_SERVER_PORT": "65536"}, "server.port"},
		{map[string]string{"REYA_BROWSER_SERVER_PORT": "-1"}, "server.port"},
		{map[string]string{"REYA_BROWSER_SERVER_PORT": "80.5"}, "integer"},
		{map[string]string{"REYA_BROWSER_SERVER_PORT": "0x50"}, "integer"},
		{map[string]string{"REYA_BROWSER_SESSIONS_MAX": "0"}, "sessions.max"},
		{map[string]string{"REYA_BROWSER_BROWSER_RAISE_WINDOW": "yes"}, "true or false"},
		{map[string]string{"REYA_BROWSER_SESSIONS_IDLE_TIMEOUT": "-5m"}, "negative"},
		{map[string]string{"REYA_BROWSER_SESSIONS_IDLE_TIMEOUT": "30"}, "duration"},
		{map[string]string{"REYA_BROWSER_SESSIONS_IDLE_TIMEOUT": "1d"}, "duration"},
		{map[string]string{"REYA_BROWSER_SERVER_ALLOWED_HOSTS": `["a",1]`}, "JSON list"},
		{map[string]string{"REYA_BROWSER_SESSIONS_ENGINE": "firefox"}, "sessions.engine"},
		{map[string]string{"REYA_BROWSER_MCP_MAX_TOKENS": "20001"}, "mcp.max_tokens"},
		{map[string]string{"REYA_BROWSER_SERVER_BIND": "   "}, "server.bind"},
		{map[string]string{"REYA_BROWSER_UPDATE_CHANNEL": "nightly"}, "update.channel"},
	}
	for _, c := range bad {
		_, err := rload(t, "", c.env)
		if err == nil {
			t.Errorf("%v accepted", c.env)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %q lacks %q", c.env, err, c.want)
		}
	}
}

func TestReviewFileEdgeCases(t *testing.T) {
	cases := []struct {
		name, body, want string // want "" = must load
	}{
		{"empty file", "", ""},
		{"comments only", "# nothing\n", ""},
		{"dotted keys", "server.port = 1234\n", ""},
		{"inline table", "policy.dialog = {alert = \"dismiss\"}\n", ""},
		{"unknown section", "[sesions]\nmax = 1\n", "sesions"},
		{"unknown top key", "port = 1\n", `unknown key "port"`},
		{"unknown nested", "[policy.dialog]\nalrt = \"accept\"\n", "policy.dialog.alrt"},
		{"unknown in inline", "policy.dialog = {bogus = 1}\n", "bogus"},
		{"stealth is not config", "[stealth]\nlevel = 1\n", "stealth"},
		{"string for int", "[server]\nport = \"9333\"\n", "config.toml"},
		{"table for leaf", "[server.port]\nx = 1\n", "config.toml"},
		{"leaf for table", "policy = 1\n", "config.toml"},
		{"negative duration", "[sessions]\nidle_timeout = \"-1s\"\n", "negative"},
		{"duplicate key", "[server]\nport = 1\nport = 2\n", "port"},
		{"bad toml", "[server\n", "config.toml"},
		{"float port", "[server]\nport = 1e3\n", "config.toml"},
		{"huge port", "[server]\nport = 99999999999999999999\n", "config.toml"},
		{"bad engine", "[sessions]\nengine = \"x\"\n", "sessions.engine"},
	}
	for _, c := range cases {
		l, err := rload(t, c.body, nil)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && err == nil:
			t.Errorf("%s: accepted (%v)", c.name, l.Config.Server)
		case c.want != "" && !strings.Contains(err.Error(), c.want):
			t.Errorf("%s: %q lacks %q", c.name, err, c.want)
		}
	}
	// Every unknown key is reported in one error, with a line number and a suggestion.
	_, err := rload(t, "[server]\nprot = 1\n[sessions]\nmx = 2\n", nil)
	if err == nil || !strings.Contains(err.Error(), "server.prot") || !strings.Contains(err.Error(), "sessions.mx") ||
		!strings.Contains(err.Error(), "did you mean") || !strings.Contains(err.Error(), ":2:") {
		t.Errorf("multi unknown: %v", err)
	}
}

func TestReviewFlagsAndOrigins(t *testing.T) {
	l, err := rload(t, "[sessions]\nmax = 3\n", map[string]string{"REYA_BROWSER_SESSIONS_MAX": "4"},
		Flag{Key: "sessions.max", Value: "5"}, Flag{Key: "sessions.max", Value: "6", Name: "--max"})
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Sessions.Max != 6 {
		t.Errorf("later flag should win: %d", l.Config.Sessions.Max)
	}
	if o, _ := l.Origin("sessions.max"); o.Source != SourceFlag || o.Name != "--max" {
		t.Errorf("origin %v", o)
	}
	// Flag with empty list value clears a default list; env cannot (empty env = unset).
	l, err = rload(t, "", nil, Flag{Key: "uploads.allowed_roots", Value: ""})
	if err != nil || len(l.Config.Uploads.AllowedRoots) != 0 {
		t.Errorf("flag clear: %v %v", l.Config.Uploads.AllowedRoots, err)
	}
	if _, err = rload(t, "", nil, Flag{Key: "sessons.max", Value: "1"}); err == nil || !strings.Contains(err.Error(), "sessions.max") {
		t.Errorf("flag typo: %v", err)
	}
	// Validation errors name where the bad value came from.
	_, err = rload(t, "[sessions]\nmax = 0\n", nil)
	if err == nil || !strings.Contains(err.Error(), "sessions.max") || !strings.Contains(err.Error(), "file") {
		t.Errorf("origin in error: %v", err)
	}
	// Unknown REYA_BROWSER_* variables are silently ignored (typos in env are invisible).
	if _, err := rload(t, "", map[string]string{"REYA_BROWSER_SESION_MAX": "1"}); err != nil {
		t.Errorf("unknown env var should be ignored: %v", err)
	}
}

func TestReviewDurationRoundTrip(t *testing.T) {
	for _, s := range []string{"0", "1s", "30m", "1h30m", "24h", "1m30s", "100h"} {
		var d Duration
		if err := d.UnmarshalText([]byte(s)); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		b, _ := d.MarshalText()
		var back Duration
		if err := back.UnmarshalText(b); err != nil || back != d {
			t.Errorf("%s -> %s -> %v (%v)", s, b, back, err)
		}
	}
	var d Duration
	if err := d.UnmarshalText([]byte("")); err == nil {
		t.Error("empty duration accepted")
	}
	if err := d.UnmarshalText([]byte("NaN")); err == nil {
		t.Error("NaN accepted")
	}
	if Duration(90*time.Minute).String() != "1h30m" {
		t.Error("format")
	}
}

func TestReviewKeysAndEnvNames(t *testing.T) {
	seen := map[string]string{}
	for _, k := range Keys() {
		n := EnvName(k)
		if prev, dup := seen[n]; dup {
			t.Errorf("env name %s shared by %s and %s", n, prev, k)
		}
		seen[n] = k
	}
	// The extra alias must not collide with another key's derived name.
	for _, f := range fields() {
		if f.env != "" {
			if k, dup := seen[f.env]; dup && k != f.key {
				t.Errorf("alias %s collides with %s", f.env, k)
			}
		}
	}
}

// The directory form of a missing file and a file that is a directory.
func TestReviewFileIsDirectory(t *testing.T) {
	d := testDirs(t)
	if err := os.MkdirAll(d.ConfigFile(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{Dirs: d, Getenv: envMap(nil)}); err == nil {
		t.Error("directory accepted as config file")
	}
	if _, err := Load(Options{Dirs: d, File: d.Data + "/nope.toml", Getenv: envMap(nil)}); err == nil {
		t.Error("missing explicit file accepted")
	}
}

// Regression: a bare TOML integer for a duration key (idle_timeout = 30) is accepted and silently
// means 30 nanoseconds (go-toml decodes it straight into the int64), where the env/flag path
// rejects "30" with a helpful message. The session reaper would then close sessions instantly.
func TestReviewFileIntegerDurationRejected(t *testing.T) {
	l, err := rload(t, "[sessions]\nidle_timeout = 30\n", nil)
	if err == nil {
		t.Errorf("accepted; idle_timeout = %v", l.Config.Sessions.IdleTimeout.Std())
	}
}
