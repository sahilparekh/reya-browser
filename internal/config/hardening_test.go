package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// TestSecret checks that the API token never prints and is still usable.
//
// Secrets: String, GoString, JSON and text encodings are masked; Reveal is not.
func TestSecret(t *testing.T) {
	s := Secret("hunter2")
	j, _ := json.Marshal(s)
	txt, _ := s.MarshalText()
	for _, out := range []string{s.String(), s.GoString(), string(j), string(txt), fmt.Sprintf("%v %+v %#v %s %q", s, s, s, s, s)} {
		if strings.Contains(out, "hunter2") {
			t.Errorf("leak: %s", out)
		}
	}
	if s.Reveal() != "hunter2" {
		t.Errorf("Reveal = %q", s.Reveal())
	}
	if Secret("").String() != "" {
		t.Error("empty secret should print empty")
	}
}

// TestBindValidation covers server.bind syntax and the remote-bind requirements.
//
// Server.bind: IP or hostname, no port or scheme; non-loopback needs allow_remote and both tokens.
func TestBindValidation(t *testing.T) {
	ok := []string{"127.0.0.1", "127.0.0.2", "::1", "[::1]", "localhost", "LOCALHOST"}
	for _, b := range ok {
		if _, err := rload(t, "", map[string]string{"REYA_BROWSER_SERVER_BIND": b}); err != nil {
			t.Errorf("%q: %v", b, err)
		}
	}
	// A non-loopback bind needs allow_remote and both tokens, by value or by file.
	withToken := map[string]string{"REYA_BROWSER_SERVER_BIND": "0.0.0.0", "REYA_BROWSER_API_TOKEN": "t",
		"REYA_BROWSER_OPERATOR_TOKEN": "o", "REYA_BROWSER_SERVER_ALLOW_REMOTE": "true"}
	if _, err := rload(t, "", withToken); err != nil {
		t.Errorf("non-loopback with allow_remote and tokens: %v", err)
	}
	withToken["REYA_BROWSER_SERVER_BIND"] = "box.example.internal"
	if _, err := rload(t, "", withToken); err != nil {
		t.Errorf("hostname with allow_remote and tokens: %v", err)
	}
	delete(withToken, "REYA_BROWSER_OPERATOR_TOKEN")
	if _, err := rload(t, "", withToken); err == nil || !strings.Contains(err.Error(), "operator_token") {
		t.Errorf("non-loopback without the operator token: %v", err)
	}
	cases := map[string]string{
		"0.0.0.0":        "allow_remote",
		"10.0.0.5":       "allow_remote",
		"127.0.0.1:9333": "port",
		"http://x":       "not a URL",
		"a b":            "not an IP address or hostname",
		" localhost":     "spaces",
	}
	for b, want := range cases {
		_, err := rload(t, "", map[string]string{"REYA_BROWSER_SERVER_BIND": b})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "server.bind") {
			t.Errorf("%q: %v (want %q)", b, err, want)
		}
	}
}

// TestFileTypeErrors checks that type mismatches name the dotted key, never a Go field path.
//
// File type errors name the key; bare integers for durations are rejected.
func TestFileTypeErrors(t *testing.T) {
	cases := map[string]string{
		"[server]\nport = \"9333\"\n":        "config.toml:2: server.port: expected an integer, got a string",
		"[sessions]\nidle_timeout = 30\n":    `write "30m"`,
		"[server]\nidle_exit = 5\n":          "server.idle_exit",
		"policy = 1\n":                       "policy: expected a table",
		"[update]\ncheck = \"yes\"\n":        "update.check: expected true or false",
		"[webhooks]\nurls = [1]\n":           "webhooks.urls: expected a list of strings",
		"[server]\nport = 1.5\n":             "got a float",
		"[server]\nport = \"x\"\nbind = 1\n": "server.bind",
	}
	for body, want := range cases {
		_, err := rload(t, body, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v (want %q)", body, err, want)
			continue
		}
		if strings.Contains(err.Error(), "Config.") || strings.Contains(err.Error(), "Server.") {
			t.Errorf("%q: Go path in %v", body, err)
		}
	}
}

// TestFileBOM checks that a leading UTF-8 byte order mark is ignored.
//
// Files saved by editors that add a BOM still load.
func TestFileBOM(t *testing.T) {
	l, err := rload(t, "\uFEFF[sessions]\nmax = 7\n", nil)
	if err != nil || l.Config.Sessions.Max != 7 {
		t.Fatalf("max = %v, %v", l, err)
	}
}

// TestEnvExtras covers the update opt-out variable and unknown variable warnings.
//
// REYA_BROWSER_NO_UPDATE_CHECK; unknown REYA_BROWSER_* variables warn with a suggestion.
func TestEnvExtras(t *testing.T) {
	l, err := rload(t, "", map[string]string{NoUpdateCheckEnv: "1"})
	if err != nil || l.Config.Update.Check {
		t.Fatalf("check = %v, %v", l.Config.Update.Check, err)
	}
	if o, _ := l.Origin("update.check"); o.Name != NoUpdateCheckEnv {
		t.Errorf("origin %v", o)
	}
	l, err = rload(t, "", map[string]string{NoUpdateCheckEnv: "1", "REYA_BROWSER_UPDATE_CHECK": "true"})
	if err != nil || !l.Config.Update.Check {
		t.Errorf("explicit update.check should win: %v, %v", l.Config.Update.Check, err)
	}
	if _, err := rload(t, "", map[string]string{NoUpdateCheckEnv: "maybe"}); err == nil {
		t.Error("bad NO_UPDATE_CHECK accepted")
	}

	env := []string{"PATH=/bin", "REYA_BROWSER_SESIONS_MAX=3", "REYA_BROWSER_HOME=/x", "REYA_BROWSER_SESSIONS_MAX=2", "REYA_BROWSER_VAULT_KEY=k"}
	l, err = Load(Options{Dirs: testDirs(t), Getenv: envMap(nil), Environ: func() []string { return env }})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Warnings) != 1 || !strings.Contains(l.Warnings[0], "REYA_BROWSER_SESIONS_MAX") ||
		!strings.Contains(l.Warnings[0], "did you mean REYA_BROWSER_SESSIONS_MAX") {
		t.Errorf("warnings %q", l.Warnings)
	}
}

// TestEntriesAreValidTOML checks that `config show` output parses back and masks URL secrets.
//
// Entries renders valid TOML; webhook userinfo and query strings are masked.
func TestEntriesAreValidTOML(t *testing.T) {
	l, err := rload(t, `[server]
api_token = "tok"
[sessions]
engine = "chrome"
[webhooks]
urls = ["https://user:pw@hooks.test/x?token=abc#frag", "https://hooks.test/plain", "not a url \"\\ \u0001"]
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l.Entries() {
		var doc map[string]any
		if err := toml.Unmarshal([]byte("v = "+e.Value), &doc); err != nil {
			t.Errorf("%s = %s is not TOML: %v", e.Key, e.Value, err)
		}
		for _, secret := range []string{"tok\"", "pw", "abc", "frag"} {
			if strings.Contains(e.Value, secret) {
				t.Errorf("%s leaks %q: %s", e.Key, secret, e.Value)
			}
		}
		if e.Key == "webhooks.urls" && !strings.Contains(e.Value, "https://hooks.test/plain") {
			t.Errorf("clean URL changed: %s", e.Value)
		}
	}
	if got := tomlString("a\"b\\c\n\x01\x7f"); got != `"a\"b\\c\n\u0001\u007F"` {
		t.Errorf("tomlString = %s", got)
	}
}
