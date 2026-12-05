package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func TestResolvePolicy(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	mustPut(t, v, "SUB_PW", KindPassword, "sub-only-password-1", "*.app.test")
	mustPut(t, v, "HTTP_PW", KindPassword, "http-ok-password-1", "http://legacy.test")
	if _, err := v.Put(PutRequest{Name: "SCOPED", Kind: KindPassword, Value: []byte("scoped-password-1"), Scope: ScopeUpdate{
		Domains: StringList("app.test"), EmbedOrigins: StringList("portal.test"),
		Sessions: StringList("work-*", "profile:acme"), Agents: StringList("claude-code"),
	}}); err != nil {
		t.Fatal(err)
	}
	mustPut(t, v, "MY_NOTE", KindNote, "recovery codes 1 2 3", AnyDomain)

	cases := []struct {
		name string
		use  Use
		code action.Code // "" = allowed
	}{
		{"APP_PASSWORD", Use{Origins: []string{"https://app.test"}}, ""},
		{"APP_PASSWORD", Use{Origins: []string{"https://evil.test"}}, CodeDomainDenied},
		{"APP_PASSWORD", Use{Origins: []string{"https://sub.evil.test"}}, CodeDomainDenied},
		{"APP_PASSWORD", Use{Origins: []string{"https://sub.app.test"}}, CodeDomainDenied},
		{"APP_PASSWORD", Use{Origins: []string{"http://app.test"}}, CodeInsecureOrigin},
		{"APP_PASSWORD", Use{Origins: []string{"about:blank"}}, CodeDomainDenied},
		{"APP_PASSWORD", Use{Origins: []string{"null"}}, CodeDomainDenied},
		{"APP_PASSWORD", Use{}, CodeDomainDenied},
		//: an evil.test iframe inside app.test.
		{"APP_PASSWORD", Use{Origins: []string{"https://evil.test", "https://app.test"}}, CodeDomainDenied},
		//: an app.test iframe inside evil.test.
		{"APP_PASSWORD", Use{Origins: []string{"https://app.test", "https://evil.test"}}, CodeFrameDenied},
		{"APP_PASSWORD", Use{Origins: []string{"https://app.test", "data:text/html,x"}}, CodeFrameDenied},
		{"APP_PASSWORD", Use{Origins: []string{"https://app.test", "http://app.test"}}, CodeInsecureOrigin},
		//: same-origin iframe.
		{"APP_PASSWORD", Use{Origins: []string{"https://app.test", "https://app.test"}}, ""},
		{"SUB_PW", Use{Origins: []string{"https://login.app.test"}}, ""},
		{"SUB_PW", Use{Origins: []string{"https://app.test"}}, CodeDomainDenied},
		{"HTTP_PW", Use{Origins: []string{"http://legacy.test"}}, ""},
		{"SCOPED", Use{Session: "work-1", Agent: "claude-code", Origins: []string{"https://app.test", "https://portal.test"}}, ""},
		{"SCOPED", Use{Session: "s9", Profile: "acme", Agent: "claude-code", Origins: []string{"https://app.test"}}, ""},
		{"SCOPED", Use{Session: "play", Agent: "claude-code", Origins: []string{"https://app.test"}}, CodeSessionDenied},
		{"SCOPED", Use{Session: "work-1", Agent: "other", Origins: []string{"https://app.test"}}, CodeAgentDenied},
		{"SCOPED", Use{Session: "work-1", Origins: []string{"https://app.test"}}, CodeAgentDenied},
		{"SCOPED", Use{Session: "work-1", Agent: "claude-code", Origins: []string{"https://portal.test"}}, CodeDomainDenied},
		{"MY_NOTE", Use{Origins: []string{"https://app.test"}}, CodeKindMismatch},
		{"NOPE", Use{Origins: []string{"https://app.test"}}, CodeUnknown},
		{"bad name!", Use{Origins: []string{"https://app.test"}}, CodeUnknown},
	}
	for i, c := range cases {
		p, err := v.Resolve(c.name, c.use)
		if c.code == "" {
			if err != nil {
				t.Errorf("case %d %s: %v", i, c.name, err)
				continue
			}
			p.Wipe()
			continue
		}
		if p != nil || action.CodeOf(err) != c.code || !errorsIsRefused(err) {
			t.Errorf("case %d %s: got %v, want %s", i, c.name, err, c.code)
		}
	}
	// Refusal messages name secrets and origins, never values.
	_, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://evil.test"}})
	if !strings.Contains(err.Error(), "APP_PASSWORD") || !strings.Contains(err.Error(), "evil.test") {
		t.Errorf("message lacks context: %v", err)
	}
}

func TestExpand(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	ctx := context.Background()
	use := Use{Session: "s", Origins: []string{"https://app.test"}, Action: ActionType}

	segs, err := v.Expand(ctx, ExpandRequest{Use: use, Text: "plain text only"})
	if err != nil || len(segs) != 1 || segs[0].IsSecret() || segs[0].Literal != "plain text only" {
		t.Fatalf("plain: %+v %v", segs, err)
	}
	segs, err = v.Expand(ctx, ExpandRequest{Use: use, Text: "u=<secret>APP_BASIC.username</secret> p=<secret>APP_BASIC.password</secret>"})
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 4 || segs[1].Secret.Field() != "username" || !segs[1].Secret.Equal([]byte("basicuser01")) ||
		!segs[3].Secret.Equal([]byte("Basic-Canary-77")) || segs[2].Literal != " p=" {
		t.Fatal("basic auth parts")
	}
	WipeSegments(segs)
	if segs[1].Secret.Len() != 0 {
		t.Fatal("wipe did not clear the value")
	}

	// One refused placeholder: nothing is returned, so nothing gets typed.
	_, err = v.Expand(ctx, ExpandRequest{Use: use, Text: "<secret>APP_USER</secret> <secret>MISSING_ONE</secret>"})
	wantCode(t, err, CodeUnknown)

	// The built-in generator gives a six-digit code as a secret segment.
	segs, err = v.Expand(ctx, ExpandRequest{Use: use, Text: "<totp>APP_TOTP</totp>"})
	if err != nil || len(segs) != 1 || !segs[0].TOTP || segs[0].Secret.Len() != 6 {
		t.Fatalf("built-in totp: %v", err)
	}
	WipeSegments(segs)
	// Without a generator, <totp> is refused; a replacement generator is used instead.
	v.SetTOTP(nil)
	_, err = v.Expand(ctx, ExpandRequest{Use: use, Text: "<totp>APP_TOTP</totp>"})
	wantCode(t, err, CodePlaceholderInvalid)
	v.SetTOTP(func(seed *Plain, _ time.Time) (*Plain, error) {
		return &Plain{name: seed.Name(), kind: KindTOTPSeed, b: []byte("123456")}, nil
	})
	segs, err = v.Expand(ctx, ExpandRequest{Use: use, Text: "<totp>APP_TOTP</totp>"})
	if err != nil || !segs[0].TOTP || !segs[0].Secret.Equal([]byte("123456")) {
		t.Fatalf("totp: %v", err)
	}
	WipeSegments(segs)
}

func TestPutAndScope(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()

	// Domains are required for typed credential kinds.
	_, err := v.Put(PutRequest{Name: "pw", Value: []byte("long-enough-pw")})
	wantCode(t, err, CodeScopeInvalid)
	_, err = v.Put(PutRequest{Name: "pw", Value: []byte("long-enough-pw"), Scope: ScopeUpdate{Domains: StringList("*")}})
	wantCode(t, err, CodeScopeInvalid)
	res, err := v.Put(PutRequest{Name: "acme pw", Value: []byte("long-enough-pw"), Scope: ScopeUpdate{AnyDomain: true}})
	if err != nil || res.Meta.Name != "ACME_PW" || !res.Meta.AnyDomain || len(res.Warnings) == 0 {
		t.Fatalf("any-domain put: %+v %v", res, err)
	}
	// api_key and note may have no domains at all.
	if _, err := v.Put(PutRequest{Name: "API_K", Kind: KindAPIKey, Value: []byte("k-123456789")}); err != nil {
		t.Fatal(err)
	}

	// Invalid values.
	for _, bad := range []PutRequest{
		{Name: "X1", Kind: KindAPIKey},
		{Name: "X1", Kind: KindAPIKey, Value: []byte{0xff, 0xfe}},
		{Name: "X1", Kind: KindAPIKey, Value: []byte("a\x00b")},
		{Name: "X1", Kind: KindBasicAuth, Value: []byte("user:pass"), Scope: ScopeUpdate{AnyDomain: true}},
		{Name: "X1", Kind: KindTOTPSeed, Value: []byte("JBSWY3DPEHPK3PXP"), Scope: ScopeUpdate{AnyDomain: true}},
		{Name: "X1", Kind: "bogus", Value: []byte("x")},
	} {
		_, err := v.Put(bad)
		wantCode(t, err, CodeValueInvalid)
	}
	for _, scope := range []ScopeUpdate{
		{Domains: StringList("*.com")},
		{Domains: StringList("app.test"), Sessions: StringList("a[")},
		{Domains: StringList("app.test"), Agents: StringList("has space")},
		{Domains: StringList("app.test"), EmbedOrigins: StringList("*")},
	} {
		_, err := v.Put(PutRequest{Name: "X2", Value: []byte("long-enough-pw"), Scope: scope})
		wantCode(t, err, CodeScopeInvalid)
	}

	// Value rotation keeps the scope the human did not restate.
	mustPut(t, v, "APP_PASSWORD", KindPassword, "first-password-1", "app.test", ".app.test")
	if _, err := v.UpdateScope("APP_PASSWORD", ScopeUpdate{Sessions: StringList("work"), Note: ptr("main login")}, ActorCLI); err != nil {
		t.Fatal(err)
	}
	res, err = v.Put(PutRequest{Name: "APP_PASSWORD", Value: []byte("second-password-2")})
	// Versions: 1 at add, 2 for the scope change, 3 for the new value.
	if err != nil || res.Created || res.Meta.Version != 3 || res.Meta.Note != "main login" ||
		strings.Join(res.Meta.Domains, ",") != ".app.test,app.test" || strings.Join(res.Meta.Sessions, ",") != "work" {
		t.Fatalf("rotation: %+v %v", res.Meta, err)
	}
	// Removing all domains of a password is refused.
	_, err = v.UpdateScope("APP_PASSWORD", ScopeUpdate{Domains: StringList()}, ActorCLI)
	wantCode(t, err, CodeScopeInvalid)

	// Short values come with warnings.
	res, _ = v.Put(PutRequest{Name: "PIN", Kind: KindNote, Value: []byte("482")})
	if len(res.Warnings) == 0 {
		t.Error("no too-short warning")
	}

	list, total := v.List(0, 2)
	if total != 4 || len(list) != 2 || list[0].Name != "ACME_PW" {
		t.Fatalf("list: %d %d", total, len(list))
	}
	if _, total = v.List(10, 5); total != 4 {
		t.Fatal("list total")
	}
	if err := v.Delete("pin", ActorCLI); err != nil {
		t.Fatal(err)
	}
	wantCode(t, v.Delete("PIN", ActorCLI), CodeUnknown)
	_, err = v.Describe("PIN")
	wantCode(t, err, CodeUnknown)

	// Metadata never carries the value, in any encoding.
	m, _ := v.Describe("APP_PASSWORD")
	b, _ := json.Marshal(m)
	if bytes.Contains(b, []byte("second-password")) || strings.Contains(fmt.Sprintf("%+v", m), "second-password") {
		t.Fatal("metadata leaks the value")
	}
}

func ptr[T any](v T) *T { return &v }

func TestPlainNeverPrints(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	mustPut(t, v, "APP_PASSWORD", KindPassword, "printable-password-42", "app.test")
	p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Wipe()
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "p", p, "seg", Segment{Secret: p, Name: "APP_PASSWORD"})
	j, _ := json.Marshal(map[string]any{"p": p, "seg": Segment{Secret: p}})
	text, _ := p.MarshalText()
	all := fmt.Sprintf("%v %+v %#v %s %q %x %X %d", p, p, p, p, p, p, p, p) +
		fmt.Sprintf("%v %+v %#v", Segment{Secret: p}, []*Plain{p}, map[string]*Plain{"k": p}) +
		logs.String() + string(j) + string(text)
	for _, form := range []string{"printable-password-42", "7072696e74", "cHJpbnRhYmxl"} {
		if strings.Contains(all, form) {
			t.Fatalf("Plain leaks through formatting (%s)", fp([]byte(form)))
		}
	}
	if !strings.Contains(all, "[secret:APP_PASSWORD]") {
		t.Error("redacted form missing")
	}
	n := 0
	p.WithValue(func(b []byte) error { n = len(b); return nil })
	if n != len("printable-password-42") || p.RuneLen() != n || p.Digest() == [32]byte{} {
		t.Fatal("WithValue")
	}
}

func TestLockingAndReadOnly(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "APP_PASSWORD", KindPassword, "locked-password-1", "app.test")
	_, err := e.tryOpen()
	wantCode(t, err, CodeBusy)
	v.Close()
	if _, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}}); err == nil {
		t.Fatal("closed vault resolved")
	}

	ro1 := e.open(func(o *Options) { o.ReadOnly = true; o.Create = false })
	ro2 := e.open(func(o *Options) { o.ReadOnly = true; o.Create = false })
	defer ro1.Close()
	defer ro2.Close()
	if got := ro1.Masker().MaskString("x locked-password-1"); got != "x [secret:APP_PASSWORD]" {
		t.Fatal("read-only masker")
	}
	_, err = ro1.Put(PutRequest{Name: "A1", Value: []byte("x")})
	wantCode(t, err, CodeReadOnly)
	_, err = ro1.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
	wantCode(t, err, CodeReadOnly)
	_, err = e.tryOpen()
	wantCode(t, err, CodeBusy)

	_, err = Open(t.TempDir(), Options{Sources: e.sources, Logger: discardLogger()})
	wantCode(t, err, CodeNotFound)
}

func TestConcurrentUse(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	mustPut(t, v, "APP_PASSWORD", KindPassword, "concurrent-password-1", "app.test")
	m := v.Masker()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				switch g % 4 {
				case 0:
					if p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}}); err == nil {
						p.Wipe()
					}
				case 1:
					m.MaskString("a concurrent-password-1 b")
				case 2:
					if _, err := v.Put(PutRequest{Name: fmt.Sprintf("K_%d_%d", g, i), Kind: KindAPIKey, Value: []byte(fmt.Sprintf("value-%d-%d-xyz", g, i))}); err != nil {
						t.Error(err)
					}
				case 3:
					v.List(0, 10)
					v.Status()
				}
			}
		}(g)
	}
	wg.Wait()
	if res, err := v.VerifyAudit(); err != nil || !res.OK {
		t.Fatalf("audit after concurrent use: %+v %v", res, err)
	}
}

// TestTOTPOutsideLock: the TOTP generator runs without the vault lock, so it may call
// back into the vault (even a write) without deadlocking; a generator failure is
// audited as a TOTP use.
func TestTOTPOutsideLock(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	use := Use{Session: "s", Origins: []string{"https://app.test"}, Action: ActionType}
	v.SetTOTP(func(seed *Plain, _ time.Time) (*Plain, error) {
		if _, err := v.UpdateScope("APP_USER", ScopeUpdate{Note: ptr("touched")}, ActorCLI); err != nil {
			return nil, err
		}
		v.Status()
		return &Plain{name: seed.Name(), kind: KindTOTPSeed, b: []byte("654321")}, nil
	})
	done := make(chan error, 1)
	go func() {
		segs, err := v.Expand(context.Background(), ExpandRequest{Use: use, Text: "<totp>APP_TOTP</totp>"})
		WipeSegments(segs)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Expand deadlocked when the TOTP generator called back into the vault")
	}

	v.SetTOTP(func(*Plain, time.Time) (*Plain, error) { return nil, errors.New("bad seed") })
	_, err := v.Expand(context.Background(), ExpandRequest{Use: use, Text: "<totp>APP_TOTP</totp>"})
	wantCode(t, err, CodeCorrupt)
	rows, _ := v.AuditRows(AuditFilter{Name: "APP_TOTP"})
	if last := rows[len(rows)-1]; last.Event != AuditRefuse || last.Action != ActionTOTP {
		t.Fatalf("TOTP failure audited as %s/%s", last.Event, last.Action)
	}
}

// TestRollbackAnchor: replaying an older vault.json leaves the records it rolled back
// stale (masked, never released, metadata not inherited, scope changes refused);
// adding the value again repairs them; and an audit log cut short while the vault
// was closed is reported after the restart.
func TestRollbackAnchor(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "APP_PASSWORD", KindPassword, "first-password-value", ".app.test")
	mustPut(t, v, "OTHER_KEY", KindAPIKey, "other-key-value-123", "app.test")
	v.Close()
	path := filepath.Join(e.dir, fileVault)
	old, _ := os.ReadFile(path)

	v = e.open()
	if _, err := v.UpdateScope("APP_PASSWORD", ScopeUpdate{Domains: StringList("app.test")}, ActorCLI); err != nil {
		t.Fatal(err)
	}
	if p, err := v.Resolve("OTHER_KEY", Use{Origins: []string{"https://app.test"}}); err == nil {
		p.Wipe()
	}
	v.Close()
	os.WriteFile(path, old, 0o600)

	v = e.open()
	m, _ := v.Describe("APP_PASSWORD")
	if !m.Stale || m.Readable {
		t.Fatalf("rolled-back record: stale=%v readable=%v", m.Stale, m.Readable)
	}
	if got := v.Status().Unreadable; len(got) != 1 || got[0] != "APP_PASSWORD" {
		t.Fatalf("unreadable = %v", got)
	}
	_, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
	wantCode(t, err, CodeCorrupt)
	if v.Masker().MaskString("first-password-value") != Marker("APP_PASSWORD") {
		t.Fatal("stale value not masked")
	}
	_, err = v.UpdateScope("APP_PASSWORD", ScopeUpdate{Domains: StringList(".app.test")}, ActorCLI)
	wantCode(t, err, CodeCorrupt)
	// A record the replay did not touch keeps working.
	p, err := v.Resolve("OTHER_KEY", Use{Origins: []string{"https://app.test"}})
	if err != nil {
		t.Fatalf("untouched record: %v", err)
	}
	p.Wipe()
	// Re-adding does not inherit the rolled-back (wider) scope.
	_, err = v.Put(PutRequest{Name: "APP_PASSWORD", Value: []byte("third-password-value")})
	wantCode(t, err, CodeScopeInvalid)
	res, err := v.Put(PutRequest{Name: "APP_PASSWORD", Value: []byte("third-password-value"), Scope: ScopeUpdate{Domains: StringList("app.test")}})
	if err != nil || res.Meta.Version <= 2 || res.Meta.Stale {
		t.Fatalf("re-added record: version %d stale %v (%v)", res.Meta.Version, res.Meta.Stale, err)
	}
	if v.Masker().MaskString("first-password-value") != Marker("APP_PASSWORD") {
		t.Fatal("replaced stale value not masked")
	}
	if vr, err := v.VerifyAudit(); err != nil || !vr.OK {
		t.Fatalf("audit after repair: %+v %v", vr, err)
	}
	v.Close()

	// Cut the audit log while the vault is closed: the next open says so, and
	// VerifyAudit fails even after new rows are written.
	apath := filepath.Join(e.dir, fileAudit)
	raw, _ := os.ReadFile(apath)
	lines := bytes.SplitAfter(raw, []byte("\n"))
	os.WriteFile(apath, bytes.Join(lines[:2], nil), 0o600)
	var logs logBuffer
	v = e.open(func(o *Options) { o.Logger = logs.logger() })
	defer v.Close()
	if !strings.Contains(logs.String(), "rows were removed") {
		t.Fatal("truncated audit log not reported at open")
	}
	v.Audit(AuditEntry{Event: AuditRequest, Name: "X", Result: "ok"})
	if vr, _ := v.VerifyAudit(); vr.OK {
		t.Fatal("truncated audit log verifies")
	}
}
