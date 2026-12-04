package config

import (
	"strings"
	"testing"
)

// Every bind form that reaches beyond this machine needs allow_remote and both tokens; every
// loopback form needs neither.
func TestReviewCheckListenBindForms(t *testing.T) {
	remote := []string{"0.0.0.0", "::", "[::]", "::ffff:0.0.0.0", "192.168.1.10", "fe80::1", "example.com", "localhost.", "my-host"}
	for _, b := range remote {
		if IsLoopback(b) {
			t.Errorf("%q is taken for loopback", b)
		}
		if err := (Server{Bind: b}).CheckListen(); err == nil || !strings.Contains(err.Error(), "allow_remote") {
			t.Errorf("%q without allow_remote: %v", b, err)
		}
		if err := (Server{Bind: b, AllowRemote: true, APIToken: "agent-token-value-0123456789"}).CheckListen(); err == nil {
			t.Errorf("%q with allow_remote and only the agent token was accepted", b)
		}
	}
	for _, b := range []string{"127.0.0.1", "127.9.9.9", "::1", "[::1]", "localhost", "LOCALHOST", "::ffff:127.0.0.1"} {
		if !IsLoopback(b) {
			t.Errorf("%q is not taken for loopback", b)
		}
		if err := (Server{Bind: b}).CheckListen(); err != nil {
			t.Errorf("%q: %v", b, err)
		}
	}
}

// Token values never appear in validation errors of the server keys.
func TestReviewServerErrorsHideTokens(t *testing.T) {
	_, err := rload(t, "[server]\napi_token = \"short\"\noperator_token = \"short\"\nbind = \"0.0.0.0\"\n", nil)
	if err != nil && strings.Contains(err.Error(), `"short"`) {
		t.Errorf("an error shows a token value: %v", err)
	}
	s := Server{APIToken: "same-token-value-0123456789", OperatorToken: "same-token-value-0123456789"}
	if err := s.CheckListen(); err == nil || strings.Contains(err.Error(), "same-token-value") {
		t.Errorf("equal tokens: %v", err)
	}
}

// The config documents token files as a way to set both tokens for a remote bind (allow_remote
// and CheckListen both say "api_token (or api_token_file)"): Validate accepts them too.
func TestReviewRemoteBindWithTokenFilesRefused(t *testing.T) {
	l, err := rload(t, `[server]
bind = "0.0.0.0"
allow_remote = true
api_token_file = "/srv/rb/agent-token"
operator_token_file = "/srv/rb/operator-token"
`, nil)
	if err != nil {
		t.Fatalf("a remote bind with both token files is refused: %v", err)
	}
	if err := l.Config.Server.CheckListen(); err != nil {
		t.Errorf("CheckListen: %v", err)
	}
}

// The two token files must differ, and the same file spelled differently is the same file.
func TestReviewSameTokenFileSpelledDifferently(t *testing.T) {
	_, err := rload(t, "[server]\napi_token_file = \"/srv/rb/token\"\noperator_token_file = \"/srv/rb/./token\"\n", nil)
	if err == nil {
		t.Error("one file for both tokens is accepted when its path is not clean")
	}
}
