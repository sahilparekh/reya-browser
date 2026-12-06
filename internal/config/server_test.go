package config

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/testpath"
)

const (
	agentTokenValue    = "agent-token-value-0123456789"
	operatorTokenValue = "operator-token-value-0123456789"
)

// TestServerKeys covers the listener keys of the background service: defaults, the file and
// the environment, and how the token values stay hidden.
func TestServerKeys(t *testing.T) {
	c := Default(testDirs(t))
	if c.Server.Socket != "" || c.Server.AllowRemote || c.Server.APITokenFile != "" || c.Server.OperatorTokenFile != "" ||
		len(c.Server.AllowedOrigins) != 0 || c.Server.OperatorToken != "" {
		t.Errorf("defaults = %+v", c.Server)
	}
	l, err := rload(t, `[server]
socket = "/tmp/rb-test/api.sock"
api_token_file = "/etc/rb/agent"
operator_token_file = "/etc/rb/operator"
allowed_origins = ["http://127.0.0.1:9333", "https://ui.example.test"]
allow_remote = true
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := l.Config.Server
	if s.Socket != testpath.Abs("/tmp/rb-test/api.sock") || s.APITokenFile != testpath.Abs("/etc/rb/agent") ||
		s.OperatorTokenFile != testpath.Abs("/etc/rb/operator") ||
		!s.AllowRemote || len(s.AllowedOrigins) != 2 {
		t.Errorf("server = %+v", s)
	}

	l, err = rload(t, "", map[string]string{"REYA_BROWSER_OPERATOR_TOKEN": operatorTokenValue})
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Server.OperatorToken.Reveal() != operatorTokenValue {
		t.Error("the operator token alias is not read")
	}
	if o, _ := l.Origin("server.operator_token"); o != (Origin{SourceEnv, "REYA_BROWSER_OPERATOR_TOKEN"}) {
		t.Errorf("operator token origin = %v", o)
	}
	for _, e := range l.Entries() {
		if strings.Contains(e.Value, operatorTokenValue) {
			t.Errorf("entry %s shows the operator token", e.Key)
		}
	}
}

// TestServerKeyValidation covers the refusals of the listener keys.
func TestServerKeyValidation(t *testing.T) {
	cases := []struct {
		file, key, want string
	}{
		{`socket = "api.sock"`, "server.socket", "absolute"},
		{`socket = "/` + strings.Repeat("a", 120) + `"`, "server.socket", "longer than"},
		{`api_token_file = "tokens/agent"`, "server.api_token_file", "absolute"},
		{`operator_token_file = "op"`, "server.operator_token_file", "absolute"},
		{`api_token = "` + agentTokenValue + `"` + "\n" + `api_token_file = "/x/agent"`, "server.api_token_file", "not both"},
		{`operator_token = "` + operatorTokenValue + `"` + "\n" + `operator_token_file = "/x/op"`, "server.operator_token_file", "not both"},
		{`api_token_file = "/x/same"` + "\n" + `operator_token_file = "/x/same"`, "server.operator_token_file", "agent token's file"},
		{`allowed_origins = ["*"]`, "server.allowed_origins", "http"},
		{`allowed_origins = ["null"]`, "server.allowed_origins", "http"},
		{`allowed_origins = ["http://a.test/path"]`, "server.allowed_origins", "without a path"},
		{`allowed_origins = ["http://*:80"]`, "server.allowed_origins", "single origin"},
		{`allowed_origins = ["http://a.test:0"]`, "server.allowed_origins", "port"},
		{`allowed_origins = ["ftp://a.test"]`, "server.allowed_origins", "http"},
	}
	for _, c := range cases {
		_, err := rload(t, "[server]\n"+c.file+"\n", nil)
		if err == nil || !strings.Contains(err.Error(), c.key) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v (want %s: %s)", c.file, err, c.key, c.want)
			continue
		}
		for _, v := range []string{agentTokenValue, operatorTokenValue} {
			if strings.Contains(err.Error(), v) {
				t.Errorf("%s: the error shows a token", c.file)
			}
		}
	}
	for _, ok := range []string{"http://127.0.0.1:9333", "https://ui.example.test", "http://[::1]:8080", "http://localhost"} {
		if _, err := rload(t, "[server]\nallowed_origins = [\""+ok+"\"]\n", nil); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
}

// TestCheckListen covers the start-up rule for listening beyond this machine and the token
// values the service accepts.
func TestCheckListen(t *testing.T) {
	both := Server{Bind: "0.0.0.0", APIToken: agentTokenValue, OperatorToken: operatorTokenValue}
	cases := []struct {
		name string
		s    Server
		want string // empty: accepted
	}{
		{"loopback", Server{Bind: "127.0.0.1"}, ""},
		{"localhost with generated tokens", Server{Bind: "localhost"}, ""},
		{"remote without allow_remote", both, "allow_remote"},
		{"remote without tokens", Server{Bind: "0.0.0.0", AllowRemote: true}, "explicitly"},
		{"remote with the agent token only", Server{Bind: "10.0.0.5", AllowRemote: true, APIToken: agentTokenValue}, "operator_token"},
		{"remote with token files", Server{Bind: "10.0.0.5", AllowRemote: true, APITokenFile: "/x/a", OperatorTokenFile: "/x/o"}, ""},
		{"remote with both tokens", func() Server { s := both; s.AllowRemote = true; return s }(), ""},
		{"short agent token", Server{Bind: "127.0.0.1", APIToken: "short"}, "server.api_token"},
		{"short operator token", Server{Bind: "127.0.0.1", OperatorToken: "short"}, "server.operator_token"},
		{"equal tokens", Server{Bind: "127.0.0.1", APIToken: agentTokenValue, OperatorToken: agentTokenValue}, "must differ"},
	}
	for _, c := range cases {
		err := c.s.CheckListen()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v (want %q)", c.name, err, c.want)
		case err != nil && (strings.Contains(err.Error(), agentTokenValue) || strings.Contains(err.Error(), operatorTokenValue)):
			t.Errorf("%s: the error shows a token", c.name)
		}
	}
	if !IsLoopback("::1") || IsLoopback("0.0.0.0") {
		t.Error("IsLoopback")
	}
}
