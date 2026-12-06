package runtime

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

const hostValue = "h0st-Secret-Value-91"

func newHost(t *testing.T) (*HostSecrets, *[]vault.AuditEntry) {
	t.Helper()
	var rows []vault.AuditEntry
	h := newHostSecrets(func(e vault.AuditEntry) error { rows = append(rows, e); return nil }, slog.New(slog.DiscardHandler))
	t.Cleanup(h.Close)
	openTestSessions(h)
	return h, &rows
}

// testSessions are the live sessions the tests' stores know, as the runtime registers them when
// a session starts.
var testSessions = []string{"work", "play", "other", "s"}

// sid is the id of a test session. Secrets are set by id and looked up by name.
func sid(name string) string { return "s_id_" + name }

func openTestSessions(h *HostSecrets) {
	for _, n := range testSessions {
		h.Open(sid(n), n)
	}
}

func use(session string, origins ...string) vault.Use {
	return vault.Use{Session: session, Origins: origins, Action: vault.ActionFill, Actor: vault.ActorAgent}
}

func joined(segs []SecretSegment) string {
	var b strings.Builder
	for _, s := range segs {
		if s.Secret {
			b.Write(s.Value)
		} else {
			b.WriteString(s.Literal)
		}
	}
	return b.String()
}

func TestHostSecretsScope(t *testing.T) {
	h, rows := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "APP_PASS", Value: hostValue, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	segs, err := h.Expand(ctx, use("work", "https://app.test"), "pw=<secret>APP_PASS</secret>")
	if err != nil {
		t.Fatal(err)
	}
	if joined(segs) != "pw="+hostValue || !segs[1].Secret || segs[1].Name != "APP_PASS" {
		t.Errorf("segments = %+v", segs)
	}
	WipeSecretSegments(segs)

	cases := []struct {
		name string
		u    vault.Use
		text string
		code action.Code
	}{
		{"other site", use("work", "https://evil.test"), "<secret>APP_PASS</secret>", vault.CodeDomainDenied},
		{"embedded in another site", use("work", "https://app.test", "https://evil.test"), "<secret>APP_PASS</secret>", vault.CodeFrameDenied},
		{"plain http", use("work", "http://app.test"), "<secret>APP_PASS</secret>", vault.CodeInsecureOrigin},
		{"other session", use("play", "https://app.test"), "<secret>APP_PASS</secret>", vault.CodeUnknown},
		{"unknown name", use("work", "https://app.test"), "<secret>NOPE</secret>", vault.CodeUnknown},
		{"field of a plain value", use("work", "https://app.test"), "<secret>APP_PASS.password</secret>", vault.CodeKindMismatch},
		{"no origin", use("work"), "<secret>APP_PASS</secret>", vault.CodeDomainDenied},
	}
	for _, c := range cases {
		_, err := h.Expand(ctx, c.u, c.text)
		if action.CodeOf(err) != c.code {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.code)
		}
		if err != nil && strings.Contains(err.Error(), hostValue) {
			t.Errorf("%s: the error shows the value", c.name)
		}
	}
	if len(*rows) != 1+len(cases)-0 {
		t.Errorf("audit rows = %d, want one per use or refusal", len(*rows))
	}
	for _, r := range *rows {
		if r.Name == "" || r.Result == "" {
			t.Errorf("audit row without name or result: %+v", r)
		}
	}
}

func TestHostSecretsMaskAndForget(t *testing.T) {
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "APP_PASS", Value: hostValue, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	out := h.MaskString("value " + hostValue + " and url-encoded " + strings.ReplaceAll(hostValue, "-", "%2D"))
	if strings.Contains(out, hostValue) || !strings.Contains(out, vault.Marker("APP_PASS")) {
		t.Errorf("masked = %q", out)
	}
	if got := h.List("work"); len(got) != 1 || got[0].Name != "APP_PASS" || got[0].Kind != vault.KindPassword {
		t.Errorf("list = %+v", got)
	}
	h.Forget(sid("work"))
	if h.Knows("work", "APP_PASS") {
		t.Error("a forgotten secret is still known")
	}
	if _, err := h.Expand(context.Background(), use("work", "https://app.test"), "<secret>APP_PASS</secret>"); action.CodeOf(err) != vault.CodeUnknown {
		t.Errorf("a forgotten secret can still be typed: %v", err)
	}
	// A page, a log or another tab may still show it: it stays masked.
	if out := h.MaskString(hostValue); strings.Contains(out, hostValue) {
		t.Errorf("a forgotten value is no longer masked: %q", out)
	}
}

func TestHostSecretsGrantAndValidation(t *testing.T) {
	h, _ := newHost(t)
	if err := h.Grant("mcp:a", []HostSecret{{Name: "api_key", Kind: "api_key", Value: hostValue, Domains: []string{"*.app.test"}}}); err != nil {
		t.Fatal(err)
	}
	if h.Knows("work", "API_KEY") {
		t.Error("a grant reached a session before its agent used it")
	}
	if out := h.MaskString(hostValue); strings.Contains(out, hostValue) {
		t.Error("a granted value is not masked from the start")
	}
	h.Attach("mcp:b", sid("other"))
	h.Attach("mcp:a", sid("work"))
	if !h.Knows("work", "API_KEY") || h.Knows("other", "API_KEY") {
		t.Error("a grant must reach the sessions of its own agent only")
	}
	h.Revoke("mcp:a")
	h.Forget(sid("work"))
	if h.Knows("work", "API_KEY") {
		t.Error("a forgotten session keeps its secrets")
	}
	bad := [][]HostSecret{
		{{Name: "", Value: "value-1234", Domains: []string{"app.test"}}},
		{{Name: "A", Value: "", Domains: []string{"app.test"}}},
		{{Name: "A", Value: "value-1234"}},
		{{Name: "A", Kind: "note", Value: "value-1234", Domains: []string{"app.test"}}},
		{{Name: "A", Value: "value-1234", Domains: []string{"app.test"}}, {Name: "a", Value: "value-5678", Domains: []string{"app.test"}}},
		{{Name: "A", Value: "value-1234", Domains: []string{"*"}}},
		{{Name: "A", Value: "value-1234", Domains: []string{"app.test"}, AnyDomain: true}},
		{{Name: "PIN", Value: "739", Domains: []string{"app.test"}}},
	}
	for i, b := range bad {
		if err := h.Set(sid("s"), b); err == nil {
			t.Errorf("case %d accepted", i)
		} else if strings.Contains(err.Error(), "value-") || strings.Contains(err.Error(), "739") {
			t.Errorf("case %d: error shows a value", i)
		}
	}
	if err := h.Set(sid("s"), []HostSecret{{Name: "ANY", Value: "value-1234", AnyDomain: true}}); err != nil {
		t.Errorf("explicit any_domain refused: %v", err)
	}
	if _, err := ParseHostSecrets([]byte(`[{"name":"A","value":"v","domains":["a.test"],"extra":1}]`)); err == nil {
		t.Error("unknown fields accepted")
	}
	l, err := ParseHostSecrets([]byte(`[{"name":"A","value":"v","domains":["a.test"]}]`))
	if err != nil || len(l) != 1 {
		t.Errorf("parse = %v, %v", l, err)
	}
	if s := (HostSecret{Name: "A", Value: hostValue}).String(); strings.Contains(s, hostValue) {
		t.Error("HostSecret prints its value")
	}
	if _, err := h.Describe("s", "NOT_THERE_X"); err == nil || strings.Contains(err.Error(), "NOT_THERE_X") {
		t.Errorf("describe echoes an unknown name: %v", err)
	}
}

func scratchVault(t *testing.T) *vault.Vault {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	v, err := vault.Open(filepath.Join(t.TempDir(), "vault"), vault.Options{
		Sources: []vault.KeySource{vault.NewStaticKeySource("test", key)}, Create: true, Scratch: true,
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}

func TestLayeredShadowsVault(t *testing.T) {
	v := scratchVault(t)
	domains := []string{"app.test"}
	for name, val := range map[string]string{"APP_PASS": "vault-Value-7781", "OTHER": "other-Value-5521"} {
		if _, err := v.Put(vault.PutRequest{Name: name, Value: []byte(val), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
			t.Fatal(err)
		}
	}
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "APP_PASS", Value: hostValue, Domains: domains}}); err != nil {
		t.Fatal(err)
	}
	l := &layered{host: h, vault: &vaultSource{v: v}}
	ctx := context.Background()
	segs, err := l.Expand(ctx, use("work", "https://app.test"), "<secret>APP_PASS</secret>/<secret>OTHER</secret>")
	if err != nil {
		t.Fatal(err)
	}
	if got := joined(segs); got != hostValue+"/other-Value-5521" {
		t.Errorf("work session got %q", got)
	}
	segs, err = l.Expand(ctx, use("play", "https://app.test"), "<secret>APP_PASS</secret>")
	if err != nil {
		t.Fatal(err)
	}
	if got := joined(segs); got != "vault-Value-7781" {
		t.Errorf("another session got %q; the host value must shadow only its own session", got)
	}
	out := l.MaskString(hostValue + " vault-Value-7781")
	if strings.Contains(out, hostValue) || strings.Contains(out, "vault-Value-7781") {
		t.Errorf("masked = %q", out)
	}
	if names := l.List("work"); len(names) != 2 {
		t.Errorf("list = %+v", names)
	}
}

func TestOffSource(t *testing.T) {
	var s SecretSource = offSource{}
	if _, err := s.Expand(context.Background(), use("x", "https://app.test"), "<secret>A</secret>"); action.CodeOf(err) != CodeSecretsOff {
		t.Errorf("err = %v", err)
	}
	segs, err := s.Expand(context.Background(), use("x"), "plain")
	if err != nil || joined(segs) != "plain" {
		t.Errorf("plain text = %v, %v", segs, err)
	}
	if e := action.AsError(ErrSecretsOff()); e.Hint == "" {
		t.Error("no hint")
	}
}

func TestVaultSourceWithoutVault(t *testing.T) {
	s := &vaultSource{}
	if _, err := s.Expand(context.Background(), use("x", "https://app.test"), "<secret>APP_PASS</secret>"); action.CodeOf(err) != vault.CodeUnknown {
		t.Errorf("err = %v", err)
	}
	if _, err := s.Expand(context.Background(), use("x", "https://app.test"), "<secret>bad name!</secret>"); action.CodeOf(err) != vault.CodePlaceholderInvalid {
		t.Errorf("malformed placeholder err = %v", err)
	}
}

// Whole values are hidden for each source and for both together. The start of a value before an
// ellipsis is ordinary text: the masker cannot tell a value some layer cut short from a guess an
// agent wrote before an ellipsis of its own, and hiding it would confirm the guess.
func TestMaskClipped(t *testing.T) {
	v := scratchVault(t)
	domains := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "VPASS", Value: []byte("vault-Value-7781"), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "HPASS", Value: hostValue, Domains: domains}}); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]textMasker{"host": h, "vault": &vaultSource{v: v}, "both": &layered{host: h, vault: &vaultSource{v: v}}} {
		s := &Service{masker: m}
		for _, val := range []string{hostValue, "vault-Value-7781"} {
			if name == "host" && val != hostValue || name == "vault" && val == hostValue {
				continue
			}
			in := "# Title " + val[:9] + "… · url\nline two " + val + " and " + val[:7] + "…"
			out := s.MaskClipped(in)
			if strings.Contains(out, val) || !strings.Contains(out, "\nline two [secret:") {
				t.Errorf("%s: whole value: %q -> %q", name, in, out)
			}
			if !strings.HasPrefix(out, "# Title "+val[:9]+"… · url\n") || !strings.HasSuffix(out, " and "+val[:7]+"…") {
				t.Errorf("%s: a start before an ellipsis was told apart from other text: %q -> %q", name, in, out)
			}
		}
		if got := s.MaskClipped("plain… text"); got != "plain… text" {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// A session name is free again once its session closes. Secrets handed over for the old session
// never reach a new one with the same name, whichever order the close and the new start come in,
// and a late hand-over for the closed session is refused.
func TestHostSecretsFollowTheSessionNotTheName(t *testing.T) {
	h, _ := newHost(t)
	list := []HostSecret{{Name: "APP_PASS", Value: hostValue, Domains: []string{"app.test"}}}
	h.Open("s_old001", "reused")
	if err := h.Set("s_old001", list); err != nil {
		t.Fatal(err)
	}
	if !h.Knows("reused", "APP_PASS") || !h.Knows("REUSED", "APP_PASS") || !h.Knows("s_old001", "APP_PASS") {
		t.Fatal("a live session's secrets are not found by name or id")
	}
	// The new session starts before the old one's close is processed.
	h.Open("s_new001", "reused")
	if h.Knows("reused", "APP_PASS") {
		t.Error("a new session inherited the secrets of the old one with its name")
	}
	h.Forget("s_old001")
	if err := h.Set("s_old001", list); action.CodeOf(err) != session.CodeNotFound {
		t.Errorf("a hand-over for a closed session: %v", err)
	}
	if h.Knows("reused", "APP_PASS") || h.Knows("s_old001", "APP_PASS") {
		t.Error("a closed session's secrets are still found")
	}
	// The old close did not take the name from the new session.
	if err := h.Set("s_new001", list); err != nil {
		t.Fatal(err)
	}
	if !h.Knows("reused", "APP_PASS") {
		t.Error("the new session lost its name when the old one closed")
	}
	if err := h.Set("s_never01", list); action.CodeOf(err) != session.CodeNotFound {
		t.Errorf("a hand-over for an unknown session: %v", err)
	}
	h.Attach("mcp:a", "s_old001")
	if err := h.Grant("mcp:a", list); err != nil {
		t.Fatal(err)
	}
	h.Attach("mcp:a", "s_old001")
	if h.Knows("s_old001", "APP_PASS") {
		t.Error("a grant was attached to a closed session")
	}
}
