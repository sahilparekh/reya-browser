package config

import (
	"strings"
	"testing"
)

// server.tls_*, trusted_proxies, insecure_remote, *_remote and key_rate: defaults, sources and
// refusals.
func TestRemoteKeys(t *testing.T) {
	c := Default(testDirs(t))
	s := c.Server
	if s.TLS() || s.InsecureRemote || s.AgentTokenRemote || s.OperatorRemote || len(s.TrustedProxies) != 0 || s.KeyRate != 600 {
		t.Fatalf("defaults = %+v", s)
	}
	if p := s.TransportProblem(); p != "" {
		t.Fatalf("loopback default: %s", p)
	}
	l, err := rload(t, `[server]
tls_cert = "/etc/rb/cert.pem"
tls_key = "/etc/rb/key.pem"
trusted_proxies = ["127.0.0.1", "10.0.0.0/8", "::1"]
insecure_remote = true
agent_token_remote = true
operator_remote = true
key_rate = 120
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	s = l.Config.Server
	if !s.TLS() || !s.InsecureRemote || !s.AgentTokenRemote || !s.OperatorRemote || s.KeyRate != 120 || len(s.TrustedProxies) != 3 {
		t.Fatalf("loaded = %+v", s)
	}
	l, err = rload(t, "", map[string]string{"REYA_BROWSER_SERVER_INSECURE_REMOTE": "true",
		"REYA_BROWSER_SERVER_AGENT_TOKEN_REMOTE": "true", "REYA_BROWSER_SERVER_KEY_RATE": "60"})
	if err != nil {
		t.Fatal(err)
	}
	if s := l.Config.Server; !s.InsecureRemote || !s.AgentTokenRemote || s.KeyRate != 60 {
		t.Fatalf("from the environment = %+v", s)
	}
	for _, tc := range []struct{ file, key string }{
		{"[server]\ntls_cert = \"cert.pem\"\ntls_key = \"/k.pem\"\n", "server.tls_cert"},
		{"[server]\ntls_cert = \"/c.pem\"\n", "server.tls_key"},
		{"[server]\ntls_key = \"/k.pem\"\n", "server.tls_key"},
		{"[server]\ntrusted_proxies = [\"proxy.local\"]\n", "server.trusted_proxies"},
		{"[server]\ntrusted_proxies = [\"10.0.0.0/33\"]\n", "server.trusted_proxies"},
		{"[server]\nkey_rate = 0\n", "server.key_rate"},
		{"[server]\nkey_rate = 100001\n", "server.key_rate"},
	} {
		if _, err := rload(t, tc.file, nil); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%q: err = %v, want one about %s", tc.file, err, tc.key)
		}
	}
}

// A listener other machines reach must carry TLS, or say plainly that it does not.
func TestTransportProblem(t *testing.T) {
	for _, tc := range []struct {
		s    Server
		want bool
	}{
		{Server{Bind: "127.0.0.1"}, false},
		{Server{Bind: "::1"}, false},
		{Server{Bind: "localhost"}, false},
		{Server{Bind: "0.0.0.0"}, true},
		{Server{Bind: "192.168.1.5"}, true},
		{Server{Bind: "0.0.0.0", TLSCert: "/c", TLSKey: "/k"}, false},
		{Server{Bind: "0.0.0.0", InsecureRemote: true}, false},
	} {
		if got := tc.s.TransportProblem() != ""; got != tc.want {
			t.Errorf("%+v: problem %v, want %v", tc.s, got, tc.want)
		}
	}
}

func TestParseNet(t *testing.T) {
	for in, want := range map[string]string{"10.1.2.3": "10.1.2.3/32", "10.1.2.3/8": "10.0.0.0/8", " ::1 ": "::1/128",
		"::ffff:10.0.0.1": "10.0.0.1/32", "2001:db8::1/64": "2001:db8::/64"} {
		p, err := ParseNet(in)
		if err != nil || p.String() != want {
			t.Errorf("%q: %v %v", in, p, err)
		}
	}
	for _, in := range []string{"", "x", "10.0.0.0/40", "host:80"} {
		if _, err := ParseNet(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}
