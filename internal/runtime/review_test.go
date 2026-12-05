package runtime

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

func putVault(t testing.TB, v *vault.Vault, name, value string, domains, embed []string) {
	t.Helper()
	su := vault.ScopeUpdate{Domains: &domains}
	if len(domains) == 1 && domains[0] == "*" {
		su.AnyDomain = true
	}
	if embed != nil {
		su.EmbedOrigins = &embed
	}
	if _, err := v.Put(vault.PutRequest{Name: name, Value: []byte(value), Scope: su, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
}

// With vault+host, a host value that contains a vault value is masked by the vault table first;
// the host table then no longer sees its own value, so the rest of the host value is shown.
func TestReviewLayeredMaskLeaksHostAroundVault(t *testing.T) {
	v := scratchVault(t)
	putVault(t, v, "CORE", "Core-Value-7781", []string{"app.test"}, nil)
	h, _ := newHost(t)
	const hostVal = "hostPrefix-Core-Value-7781-hostSuffix"
	if err := h.Set(sid("work"), []HostSecret{{Name: "API_TOKEN", Value: hostVal, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	l := &layered{host: h, vault: &vaultSource{v: v}}
	out := l.MaskString("token=" + hostVal)
	if strings.Contains(out, "hostPrefix") || strings.Contains(out, "hostSuffix") {
		t.Errorf("parts of the host value survive masking: %q", out)
	}
}

// The host check keeps the "largest" MatchResult, and Insecure (2) > Matched (1): a host secret
// allowed on both app.test and http://app.test is refused on http://app.test, while the vault
// (which returns on the first Matched) allows the same scope.
func TestReviewHostOriginRuleDiffersFromVault(t *testing.T) {
	domains := []string{"app.test", "http://app.test"}
	v := scratchVault(t)
	putVault(t, v, "PW", "Vault-Value-55123", domains, nil)
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "PW", Value: "Host-Value-88231", Domains: domains}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	u := use("work", "http://app.test")
	_, verr := (&vaultSource{v: v}).Expand(ctx, u, "<secret>PW</secret>")
	_, herr := h.Expand(ctx, u, "<secret>PW</secret>")
	if action.CodeOf(verr) != action.CodeOf(herr) {
		t.Errorf("vault: %v; host: %v — the same scope must give the same answer", action.CodeOf(verr), action.CodeOf(herr))
	}
}

// A forgotten (or replaced) host value is dropped from the mask table at once, although the page
// may still show it (a persistent profile, an open tab of another session, a stored log). The
// vault keeps retired values masked for a while for this reason.
func TestReviewHostValueUnmaskedAfterForgetOrReplace(t *testing.T) {
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "PW", Value: hostValue, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := h.Set(sid("work"), []HostSecret{{Name: "PW", Value: "Rotated-Value-0001", Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	if out := h.MaskString("echo " + hostValue); strings.Contains(out, hostValue) {
		t.Errorf("the replaced value is no longer masked: %q", out)
	}
	h.Forget(sid("work"))
	if out := h.MaskString("echo Rotated-Value-0001"); strings.Contains(out, "Rotated-Value-0001") {
		t.Errorf("the forgotten value is no longer masked: %q", out)
	}
}

// Host values shorter than the masker's minimum are accepted silently and are never masked;
// the vault at least warns.
func TestReviewHostShortValueAcceptedUnmasked(t *testing.T) {
	h, _ := newHost(t)
	err := h.Set(sid("work"), []HostSecret{{Name: "PIN", Value: "739", Domains: []string{"app.test"}}})
	if err == nil && h.MaskString("pin is 739") == "pin is 739" {
		t.Error("a 3-character host secret was accepted, and it is never masked")
	}
}

// ---- properties that hold ----

// The host and vault scope checks agree on frame chains for scopes that do not mix an http and
// an https pattern for one host.
func TestReviewHostAndVaultOriginsAgree(t *testing.T) {
	v := scratchVault(t)
	h, _ := newHost(t)
	scopes := reviewScopes()
	var hs []HostSecret
	for name, sc := range scopes {
		putVault(t, v, name, "Vault-"+name+"-value-1", sc[0], sc[1])
		hs = append(hs, hostScope(name, sc))
	}
	if err := h.Set(sid("work"), hs); err != nil {
		t.Fatal(err)
	}
	chains := [][]string{
		{"https://app.test"}, {"http://app.test"}, {"https://app.test:8443"}, {"https://a.app.test"},
		{"https://app.test."}, {"https://APP.test"}, {"https://evil.test"}, {"https://app.test.evil.test"},
		{"https://app.test", "https://evil.test"}, {"https://app.test", "https://idp.test"},
		{"https://app.test", "http://idp.test"}, {"http://127.0.0.1:8080"}, {"http://localhost:3000"},
		{"https://[::1]"}, {"https://127.0.0.1"}, {"null"}, {"about:blank"}, {"data:text/html,x"},
		{"file:///etc/passwd"}, {"https://app.test", "null"}, {"blob:https://app.test/1"}, {},
		{"https://xn--bcher-kva.test"}, {"https://bücher.test"}, {"https://app.test:443"}, {"http://app.test:80"},
	}
	for name := range scopes {
		for _, ch := range chains {
			compareOrigins(t, v, h, name, ch)
		}
	}
}

// hostScope is the host secret for a review scope; "*" is spelled out as any_domain, as the vault
// requires.
func hostScope(name string, sc [2][]string) HostSecret {
	hs := HostSecret{Name: name, Value: "Host-" + name + "-value-1", Domains: sc[0], EmbedOrigins: sc[1]}
	if len(sc[0]) == 1 && sc[0][0] == "*" {
		hs.Domains, hs.AnyDomain = nil, true
	}
	return hs
}

func reviewScopes() map[string][2][]string {
	return map[string][2][]string{
		"EXACT":    {{"app.test"}, nil},
		"SUB":      {{"*.app.test"}, nil},
		"APEXSUB":  {{".app.test"}, nil},
		"PORT":     {{"app.test:8443"}, nil},
		"HTTPONLY": {{"http://app.test"}, nil},
		"EMBED":    {{"app.test"}, {"idp.test"}},
		"IP":       {{"127.0.0.1"}, nil},
		"LOCAL":    {{"localhost"}, nil},
		"IDN":      {{"bücher.test"}, nil},
		"ANY":      {{"*"}, nil},
	}
}

func compareOrigins(t testing.TB, v *vault.Vault, h *HostSecrets, name string, chain []string) {
	t.Helper()
	ctx := context.Background()
	u := use("work", chain...)
	vs, verr := (&vaultSource{v: v}).Expand(ctx, u, "<secret>"+name+"</secret>")
	WipeSecretSegments(vs)
	hs, herr := h.Expand(ctx, u, "<secret>"+name+"</secret>")
	WipeSecretSegments(hs)
	if action.CodeOf(verr) != action.CodeOf(herr) {
		t.Errorf("%s on %q: vault %q, host %q", name, chain, action.CodeOf(verr), action.CodeOf(herr))
	}
}

// Mixed host and vault placeholders: a refusal of a later placeholder returns no segment at all,
// so nothing (not even the literal parts or the earlier value) is typed.
func TestReviewMixedRefusalReturnsNothing(t *testing.T) {
	v := scratchVault(t)
	putVault(t, v, "VPASS", "Vault-Pass-112233", []string{"evil.test"}, nil)
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "HUSER", Value: "Host-User-445566", Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	l := &layered{host: h, vault: &vaultSource{v: v}}
	segs, err := l.Expand(context.Background(), use("work", "https://app.test"), "u=<secret>HUSER</secret>&p=<secret>VPASS</secret>")
	if err == nil || segs != nil {
		t.Fatalf("segs=%d err=%v; the vault refusal must return nothing", len(segs), err)
	}
	if action.CodeOf(err) != vault.CodeDomainDenied {
		t.Errorf("code = %s", action.CodeOf(err))
	}
	if strings.Contains(err.Error(), "Host-User-445566") || strings.Contains(err.Error(), "Vault-Pass-112233") {
		t.Error("the refusal shows a value")
	}
}

// A host secret of one session is neither usable, listed, described nor known in another.
func TestReviewHostSecretsStayInTheirSession(t *testing.T) {
	h, _ := newHost(t)
	if err := h.Set(sid("work"), []HostSecret{{Name: "PW", Value: hostValue, Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	if h.Knows("play", "PW") || len(h.List("play")) != 0 {
		t.Error("another session sees the secret")
	}
	if _, err := h.Describe("play", "PW"); action.CodeOf(err) != vault.CodeUnknown {
		t.Errorf("describe from another session: %v", err)
	}
	if _, err := h.Expand(context.Background(), use("play", "https://app.test"), "<secret>PW</secret>"); action.CodeOf(err) != vault.CodeUnknown {
		t.Errorf("expand from another session: %v", err)
	}
	for _, m := range h.List("work") {
		if strings.Contains(m.Note+m.Name+strings.Join(m.Domains, ","), hostValue) {
			t.Error("metadata shows the value")
		}
	}
}

// Fuzz: the host and the vault scope checks give the same code for any frame chain.
func FuzzReviewHostVsVaultOrigins(f *testing.F) {
	for _, s := range []string{"https://app.test", "http://app.test https://idp.test", "https://a.b.app.test:8443",
		"http://127.0.0.1:9", "https://app.test.", "https://[::ffff:127.0.0.1]", "https://%61pp.test", "https://app.test/x?y#z"} {
		f.Add(s)
	}
	v := scratchVaultTB(f)
	h := newHostSecrets(nil, slog.New(slog.DiscardHandler))
	openTestSessions(h)
	f.Cleanup(h.Close)
	scopes := reviewScopes()
	var hs []HostSecret
	for name, sc := range scopes {
		putVault(f, v, name, "Vault-"+name+"-value-1", sc[0], sc[1])
		hs = append(hs, hostScope(name, sc))
	}
	if err := h.Set(sid("work"), hs); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, chain string) {
		origins := strings.Fields(chain)
		if len(origins) > 4 {
			origins = origins[:4]
		}
		for name := range scopes {
			compareOrigins(t, v, h, name, origins)
		}
	})
}

func scratchVaultTB(t testing.TB) *vault.Vault {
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
