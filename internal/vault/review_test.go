package vault

// Independent review tests. Tests whose comment starts with "Fixed" were written to
// demonstrate a defect or gap found in review, and now guard against its return.
// All values are fake; failure messages report names, lengths and fingerprints.

import (
	"bytes"
	"context"
	"crypto/cipher"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// countingAEAD counts Open calls, to prove refusals never decrypt.
type countingAEAD struct {
	cipher.AEAD
	opens *atomic.Int64
}

func (c countingAEAD) Open(dst, nonce, ct, aad []byte) ([]byte, error) {
	c.opens.Add(1)
	return c.AEAD.Open(dst, nonce, ct, aad)
}

func instrumentOpens(v *Vault) *atomic.Int64 {
	var n atomic.Int64
	v.mu.Lock()
	v.keys = &keySet{aead: countingAEAD{AEAD: v.keys.aead, opens: &n}, keyID: v.keys.keyID}
	v.mu.Unlock()
	return &n
}

// TestReviewDomainAttacks: a secret scoped to app.test is refused on every
// look-alike origin and frame chain, with the specific code, and no refusal
// decrypts anything (the mask table is built beforehand, so any Open would come
// from the refusal path itself).
func TestReviewDomainAttacks(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	mustPut(t, v, "ANY_PW", KindPassword, "any-domain-password-1", AnyDomain)
	opens := instrumentOpens(v)
	v.Masker().MaskString("warm the mask table")
	opens.Store(0)

	refused := []struct {
		chain []string
		code  action.Code
	}{
		{[]string{"https://evil.test"}, CodeDomainDenied},
		{[]string{"https://app.test.evil.test"}, CodeDomainDenied},
		{[]string{"https://evilapp.test"}, CodeDomainDenied},
		{[]string{"https://sub.app.test"}, CodeDomainDenied},
		{[]string{"https://xn--pp-6kc.test"}, CodeDomainDenied}, // Cyrillic a homograph
		{[]string{"https://аpp.test"}, CodeDomainDenied},
		{[]string{"https://app.test.."}, CodeDomainDenied},
		{[]string{"https://127.0.0.1"}, CodeDomainDenied},
		{[]string{"https://[::1]"}, CodeDomainDenied},
		{[]string{"http://app.test"}, CodeInsecureOrigin},
		{[]string{"http://app.test:443"}, CodeInsecureOrigin},
		{[]string{"https://app.test@evil.test"}, CodeDomainDenied},
		{[]string{"https://app.test:pw@evil.test/"}, CodeDomainDenied},
		{[]string{"https://evil.test#@app.test"}, CodeDomainDenied},
		{[]string{"https://evil.test?@app.test"}, CodeDomainDenied},
		{[]string{`https://evil.test\@app.test`}, CodeDomainDenied},
		{[]string{"https://evil.test/https://app.test"}, CodeDomainDenied},
		{[]string{"https://app%2etest"}, CodeDomainDenied},
		{[]string{"app.test"}, CodeDomainDenied},
		{[]string{"//app.test"}, CodeDomainDenied},
		{[]string{"https:app.test"}, CodeDomainDenied},
		{[]string{"wss://app.test"}, CodeDomainDenied},
		{[]string{"blob:https://app.test/uuid"}, CodeDomainDenied},
		{[]string{"javascript:alert(1)//https://app.test"}, CodeDomainDenied},
		{[]string{" https://evil.test "}, CodeDomainDenied},
		{[]string{"https://app.test", "https://evil.test"}, CodeFrameDenied},
		{[]string{"https://app.test", "https://app.test", "https://evil.test"}, CodeFrameDenied},
		{[]string{"https://app.test", "null"}, CodeFrameDenied},
		{[]string{"https://app.test", ""}, CodeFrameDenied},
		{[]string{"https://app.test", "about:blank"}, CodeFrameDenied},
		{[]string{"https://app.test", "http://app.test"}, CodeInsecureOrigin},
		{[]string{"https://evil.test", "https://app.test"}, CodeDomainDenied},
		{nil, CodeDomainDenied},
	}
	for i, c := range refused {
		p, err := v.Resolve("APP_PASSWORD", Use{Session: "s", Origins: c.chain, Action: ActionFill})
		if p != nil || !errorsIsRefused(err) || action.CodeOf(err) != c.code {
			p.Wipe()
			t.Errorf("case %d %q: got code %q, want %q", i, c.chain, action.CodeOf(err), c.code)
		}
		segs, err := v.Expand(context.Background(), ExpandRequest{Use: Use{Origins: c.chain}, Text: "x<secret>APP_PASSWORD</secret>"})
		if segs != nil || action.CodeOf(err) != c.code {
			WipeSegments(segs)
			t.Errorf("expand case %d %q: got code %q", i, c.chain, action.CodeOf(err))
		}
	}
	// any-domain still refuses plain http and opaque frames.
	for _, chain := range [][]string{{"http://evil.test"}, {"data:text/html,x"}, {"https://evil.test", "http://evil.test"}} {
		if _, err := v.Resolve("ANY_PW", Use{Origins: chain}); !errorsIsRefused(err) {
			t.Errorf("any-domain released on %q", chain)
		}
	}
	if n := opens.Load(); n != 0 {
		t.Fatalf("refusal paths decrypted %d times", n)
	}

	allowed := [][]string{
		{"https://APP.TEST"},
		{"https://app.test."},     // DNS-equivalent; trailing dot stripped by design
		{"https://app.test:8443"}, // a bare host pattern allows any port (by design)
		{"https://app.test/login?next=%2F"},
		{"https://app.test", "https://app.test"},
	}
	for _, chain := range allowed {
		p, err := v.Resolve("APP_PASSWORD", Use{Origins: chain})
		if err != nil {
			t.Errorf("%q refused: %s", chain, action.CodeOf(err))
			continue
		}
		p.Wipe()
	}
	if n := opens.Load(); n != int64(len(allowed)) {
		t.Fatalf("allowed uses decrypted %d times, want %d", n, len(allowed))
	}

	// Public-suffix and malformed scopes are refused at add time.
	for _, pat := range []string{"*.com", ".com", "com", "*.co.uk", ".co.uk", "co.uk", "*.github.io", "github.io",
		"*.blogspot.com", "*.test", "*.localhost", "http://*", "*.*.app.test", "app.test/*", "*.xn--p1ai", "xn--p1ai",
		"*.ck", "foo.ck", "*.app.test@evil.test"} {
		_, err := v.Put(PutRequest{Name: "PSL_TEST", Kind: KindPassword, Value: []byte("psl-test-password"),
			Scope: ScopeUpdate{Domains: StringList(pat)}})
		if action.CodeOf(err) != CodeScopeInvalid {
			t.Errorf("pattern %q accepted (code %q)", pat, action.CodeOf(err))
		}
	}
}

// TestReviewTamperMatrix: header and record edits that must not authenticate.
func TestReviewTamperMatrix(t *testing.T) {
	use := Use{Origins: []string{"https://app.test"}}
	cases := []struct {
		name string
		edit func(f map[string]any)
	}{
		{"widen embed_origins", func(f map[string]any) { recordByName(f, "SECRET_A")["embed_origins"] = []any{"evil.test"} }},
		{"drop sessions", func(f map[string]any) { recordByName(f, "SECRET_A")["sessions"] = []any{} }},
		{"bump version", func(f map[string]any) { recordByName(f, "SECRET_A")["version"] = 9 }},
		{"retired ct into record", func(f map[string]any) {
			ret := f["retired"].([]any)[0].(map[string]any)
			a := recordByName(f, "SECRET_A")
			a["ct"], a["nonce"] = ret["ct"], ret["nonce"]
		}},
		{"other record's ct with its metadata copied", func(f map[string]any) {
			a, b := recordByName(f, "SECRET_A"), recordByName(f, "SECRET_B")
			for _, k := range []string{"ct", "nonce", "domains", "kind", "version", "sessions", "agents", "embed_origins"} {
				a[k] = b[k]
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			v := e.open()
			if _, err := v.Put(PutRequest{Name: "SECRET_A", Kind: KindPassword, Value: []byte("alpha-canary-value-1"),
				Scope: ScopeUpdate{Domains: StringList("app.test"), Sessions: StringList("s1")}}); err != nil {
				t.Fatal(err)
			}
			mustPut(t, v, "SECRET_A", "", "alpha-canary-value-2") // a retired row
			mustPut(t, v, "SECRET_B", KindPassword, "bravo-canary-value-1", "app.test", "evil.test")
			v.Close()
			editVault(t, e.dir, c.edit)
			v = e.open()
			defer v.Close()
			u := use
			u.Session = "s1"
			if p, err := v.Resolve("SECRET_A", u); err == nil {
				p.Wipe()
				t.Fatal("tampered record resolved")
			}
			if got := v.Status().Unreadable; len(got) != 1 || got[0] != "SECRET_A" {
				t.Fatalf("unreadable = %v", got)
			}
			if v.Masker().MaskString("bravo-canary-value-1") != Marker("SECRET_B") {
				t.Fatal("other record no longer masked")
			}
		})
	}

	t.Run("record moved to another vault with the same key", func(t *testing.T) {
		e1 := newEnv(t)
		v1 := e1.open()
		mustPut(t, v1, "SECRET_A", KindPassword, "alpha-canary-value-1", "evil.test")
		v1.Close()
		e2 := newEnv(t)
		e2.key, e2.sources = e1.key, e1.sources
		v2 := e2.open()
		mustPut(t, v2, "SECRET_B", KindPassword, "bravo-canary-value-1", "app.test")
		v2.Close()
		var moved any
		editVault(t, e1.dir, func(f map[string]any) { moved = recordByName(f, "SECRET_A") })
		editVault(t, e2.dir, func(f map[string]any) { f["records"] = append(f["records"].([]any), moved) })
		v2 = e2.open()
		defer v2.Close()
		if p, err := v2.Resolve("SECRET_A", Use{Origins: []string{"https://evil.test"}}); err == nil {
			p.Wipe()
			t.Fatal("a record from another vault resolved")
		}
	})

	t.Run("header edits", func(t *testing.T) {
		for _, h := range []struct {
			field string
			val   any
			code  action.Code
		}{
			{"vault_id", "v_000000000000", CodeKeyUnavailable},
			{"key_id", "kid_0000000000000000", CodeKeyUnavailable},
			{"cipher", "aes256gcm", CodeCorrupt},
			{"format", "reya-vault/0", CodeCorrupt},
		} {
			e := setupABC(t)
			editVault(t, e.dir, func(f map[string]any) { f[h.field] = h.val })
			_, err := e.tryOpen()
			if action.CodeOf(err) != h.code {
				t.Errorf("%s edit: code %q, want %q", h.field, action.CodeOf(err), h.code)
			}
		}
		// A broken audit key: masking keeps working, every use is refused.
		e := setupABC(t)
		editVault(t, e.dir, func(f map[string]any) {
			f["audit_key"].(map[string]any)["nonce"] = base64.StdEncoding.EncodeToString(make([]byte, 24))
		})
		v := e.open()
		defer v.Close()
		if _, err := v.Resolve("SECRET_A", use); action.CodeOf(err) != CodeCorrupt {
			t.Errorf("use with a broken audit key: %q", action.CodeOf(err))
		}
		if v.Masker().MaskString("alpha-canary-value-1") != Marker("SECRET_A") {
			t.Error("masking stopped with a broken audit key")
		}
	})
}

// TestReviewNonceFreshness: sealing the same value twice never reuses a nonce.
func TestReviewNonceFreshness(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		mustPut(t, v, "SAME_VALUE", KindAPIKey, "same-value-every-time")
		v.mu.RLock()
		n := string(v.records["SAME_VALUE"].nonce)
		v.mu.RUnlock()
		if seen[n] {
			t.Fatal("nonce reused")
		}
		seen[n] = true
	}
}

// Fixed (should-fix): an older copy of vault.json, or of one record, still
// authenticates, so file write access can roll a secret back to a wider scope or
// to a value the user rotated away. Nothing detects the version going backwards.
func TestReviewRollback(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "APP_PASSWORD", KindPassword, "first-password-value", ".app.test")
	v.Close()
	old, _ := os.ReadFile(filepath.Join(e.dir, fileVault))

	v = e.open()
	if _, err := v.UpdateScope("APP_PASSWORD", ScopeUpdate{Domains: StringList("app.test")}, ActorCLI); err != nil {
		t.Fatal(err)
	}
	mustPut(t, v, "APP_PASSWORD", "", "second-password-value")
	v.Close()

	if err := os.WriteFile(filepath.Join(e.dir, fileVault), old, 0o600); err != nil {
		t.Fatal(err)
	}
	v = e.open()
	defer v.Close()
	p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://sub.app.test"}})
	if err == nil {
		rotatedAway := p.Equal([]byte("first-password-value"))
		p.Wipe()
		t.Fatalf("rolled-back file accepted: narrowed scope widened again, rotated-away value usable=%v", rotatedAway)
	}
}

// Fixed (should-fix): editing vault.json while the daemon holds the lock makes the
// daemon reload it, and a record that no longer authenticates (or was deleted from
// the file) silently drops out of the mask table: tampering switches masking off
// for that secret in the running process.
func TestReviewLiveTamperUnmasks(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(f map[string]any)
	}{
		{"widen domains", func(f map[string]any) { recordByName(f, "SECRET_A")["domains"] = []any{"*"} }},
		{"remove record", func(f map[string]any) {
			var keep []any
			for _, r := range f["records"].([]any) {
				if r.(map[string]any)["name"] != "SECRET_A" {
					keep = append(keep, r)
				}
			}
			f["records"] = keep
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setupABC(t)
			v := e.open()
			defer v.Close()
			m := v.Masker()
			if m.MaskString("alpha-canary-value-1") != Marker("SECRET_A") {
				t.Fatal("setup")
			}
			editVault(t, e.dir, c.edit)
			v.lastCheck.Store(0) // the next read path stats the file
			if got := m.MaskString("log alpha-canary-value-1"); got != "log "+Marker("SECRET_A") {
				t.Fatalf("value no longer masked after an outside edit (%d bytes out)", len(got))
			}
		})
	}
}

// Fixed (should-fix): RotateKey re-seals retired values into the new file but keeps
// the old-key ciphertexts in memory. Until restart those values are not masked,
// and the next write persists the stale ciphertexts, so after a restart they are
// gone for good (inside their 24 h masking window).
func TestReviewRotateKeyDropsRetired(t *testing.T) {
	e := newEnv(t)
	kr := newFakeKeyring()
	e.sources = []KeySource{NewKeyringSource(kr)}
	v := e.open()
	mustPut(t, v, "APP_API_KEY", KindAPIKey, "sk-old-value-000111", "app.test")
	mustPut(t, v, "APP_API_KEY", "", "sk-new-value-222333")
	if _, err := v.RotateKey(RotateOptions{}); err != nil {
		t.Fatal(err)
	}
	inProcess := v.Masker().MaskString("sk-old-value-000111") == Marker("APP_API_KEY")
	mustPut(t, v, "OTHER", KindAPIKey, "other-value-4455") // any write after the rotation
	v.Close()
	v = e.open(func(o *Options) { o.Create = false })
	defer v.Close()
	afterRestart := v.Masker().MaskString("sk-old-value-000111") == Marker("APP_API_KEY")
	if !inProcess || !afterRestart {
		t.Fatalf("retired value masked after key rotation: in process=%v, after a write and restart=%v", inProcess, afterRestart)
	}
}

// Fixed (should-fix): exported types whose redacting methods have pointer receivers
// print their secret bytes when formatted by value (*p), and *Vault / *Stream print
// key material or a held-back value prefix through %v.
func TestReviewFormattingLeaks(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	const val = "format-leak-value-77"
	mustPut(t, v, "APP_PASSWORD", KindPassword, val, "app.test")
	p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Wipe()
	var leaks []string
	if s := fmt.Sprintf("%v", *p); strings.Contains(s, fmt.Sprint([]byte(val)[:8])[1:20]) {
		leaks = append(leaks, "Plain by value")
	}
	res, err := Init(filepath.Join(t.TempDir(), "vault"), InitOptions{Source: InitEnv, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if s := fmt.Sprintf("%+v", *res.Key); strings.Contains(s, strings.Trim(fmt.Sprint(res.Key.b[:6]), "[]")) {
		leaks = append(leaks, "KeyMaterial by value")
	}
	res.Key.Wipe()
	v.mu.RLock()
	ak := strings.Trim(fmt.Sprint(v.auditKey[:8]), "[]")
	v.mu.RUnlock()
	if strings.Contains(fmt.Sprintf("%+v", v), ak) {
		leaks = append(leaks, "*Vault prints the audit key")
	}
	var sink bytes.Buffer
	s := v.Masker().NewStream(&sink)
	s.Write([]byte("partial " + val[:12]))
	if strings.Contains(fmt.Sprintf("%v", s), strings.Trim(fmt.Sprint([]byte(val[:6])), "[]")) {
		leaks = append(leaks, "*Stream prints its held-back value prefix")
	}
	if len(leaks) > 0 {
		t.Fatalf("formatting leaks: %s", strings.Join(leaks, "; "))
	}
}

// Fixed (nit): refusal messages echo the normalized name, so a value an agent puts
// where a name belongs comes back transformed ("-" → "_", upper-cased) in a form
// the masker does not know.
func TestReviewNameEcho(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	mustPut(t, v, "APP_PASSWORD", KindPassword, "hunter-2-pass-word", "app.test")
	_, err := v.Resolve("hunter-2-pass-word", Use{Origins: []string{"https://app.test"}})
	var leaks []string
	if strings.Contains(err.Error(), "HUNTER_2_PASS_WORD") && v.Masker().MaskString(err.Error()) == err.Error() {
		leaks = append(leaks, "refusal message")
	}
	if b, _ := os.ReadFile(filepath.Join(e.dir, fileAudit)); bytes.Contains(b, []byte("HUNTER_2_PASS_WORD")) {
		leaks = append(leaks, "audit row name")
	}
	if len(leaks) > 0 {
		t.Fatalf("a value passed as a name is echoed, normalized past the masker, in: %s", strings.Join(leaks, ", "))
	}
}

// Fixed (should-fix): Resolve releases a totp_seed (the otpauth URL) or the whole
// basic_auth JSON for a type/fill use; only Expand checks the kind. The narrow
// path should refuse kinds that are never typed as-is.
func TestReviewResolveKind(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	for _, n := range []string{"APP_TOTP", "APP_BASIC"} {
		p, err := v.Resolve(n, Use{Origins: []string{"https://app.test"}, Action: ActionFill})
		if err == nil {
			p.Wipe()
			t.Errorf("Resolve(%s, fill) released the raw %s", n, p.Kind())
		}
	}
}

// Fixed (should-fix): after Close the live masker passes text through unmasked
// (fail open) instead of keeping the last table or refusing.
func TestReviewMaskAfterClose(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "APP_API_KEY", KindAPIKey, canary("APP_API_KEY"), "app.test")
	m := v.Masker()
	v.Close()
	if m.MaskString(canary("APP_API_KEY")) == canary("APP_API_KEY") {
		t.Fatal("masker returns values unmasked after Close")
	}
}

// Encoders that browsers and JS really use.

func innerHTMLText(s string) string { // HTML serialization of a text node
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", " ", "&nbsp;").Replace(s)
}

func innerHTMLAttr(s string) string { // HTML serialization of an attribute value
	return strings.NewReplacer("&", "&amp;", `"`, "&quot;", " ", "&nbsp;").Replace(s)
}

func pctEncode(s string, keep func(c byte) bool, spacePlus bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case spacePlus && c == ' ':
			b.WriteByte('+')
		case keep(c):
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func encodeURIComponent(s string) string {
	return pctEncode(s, func(c byte) bool { return isAlnum(c) || strings.IndexByte("-_.!~*'()", c) >= 0 }, false)
}

func formURLEncode(s string) string { // WHATWG application/x-www-form-urlencoded (form POST, URLSearchParams)
	return pctEncode(s, func(c byte) bool { return isAlnum(c) || strings.IndexByte("*-._", c) >= 0 }, true)
}

func chromeQuery(s string) string { // WHATWG special-query percent-encode set (what Chrome puts in a URL)
	return pctEncode(s, func(c byte) bool { return c > 0x20 && c < 0x7f && strings.IndexByte(`"#<>'`, c) < 0 }, false)
}

// Fixed (should-fix): common real-world encodings of a value are not masked:
// innerHTML serialization (escapes & < > but not quotes), encodeURIComponent, the
// browser's form encoding for values with '*' or '~', and Chrome's URL
// canonicalization. The fixture canary was built with &<"' to catch exactly this
// (cases: DOM text, URL, evaluate innerHTML, form bodies in network
// captures).
func TestReviewMissingEncodings(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	mustPut(t, v, "STAR_PW", KindPassword, "Tilde~Star*Pass99", "app.test")
	m := v.Masker()
	var miss []string
	for _, c := range []struct{ name, val string }{{"APP_PASSWORD", canary("APP_PASSWORD")}, {"STAR_PW", "Tilde~Star*Pass99"}} {
		for label, enc := range map[string]string{
			"innerHTML text":      "<p>" + innerHTMLText(c.val) + "</p>",
			"innerHTML attribute": `<input value="` + innerHTMLAttr(c.val) + `">`,
			"encodeURIComponent":  "https://app.test/r?pw=" + encodeURIComponent(c.val) + "&x=1",
			"form urlencoded":     "user=a&pw=" + formURLEncode(c.val) + "&remember=1",
			"chrome URL query":    "https://app.test/r?pw=" + chromeQuery(c.val),
		} {
			if out := m.MaskString(enc); !strings.Contains(out, Marker(c.name)) {
				miss = append(miss, c.name+"/"+label)
			}
		}
	}
	if len(miss) > 0 {
		t.Fatalf("not masked: %s", strings.Join(miss, ", "))
	}
}

// Fixed (nit): with overlapping values, leftmost-longest masks the first and leaves
// the rest of the second in clear (here 6 of its 10 characters).
func TestReviewOverlapPartialLeak(t *testing.T) {
	tbl := NewMaskTable([]MaskEntry{{Name: "A", Value: []byte("abcdefgh12")}, {Name: "B", Value: []byte("gh12345678")}})
	out := tbl.MaskString("x abcdefgh12345678 y")
	if strings.Contains(out, "345678") {
		t.Fatalf("overlapping value partly left in clear: %q", out)
	}
}

// TestReviewMaskerForms: correct-masking checks the author's tests do not cover.
func TestReviewMaskerForms(t *testing.T) {
	m, done := canaryMasker(t)
	defer done()

	// Base64 of every canary entry inside a longer stream, every alignment and
	// every alphabet/padding combination.
	r := rand.New(rand.NewPCG(11, 12))
	for _, c := range canaries {
		for _, ent := range maskEntries(c.name, c.kind, []byte(c.value)) {
			if utf8.RuneCount(ent.Value) < minEncodedRunes {
				continue
			}
			for pre := 0; pre < 3; pre++ {
				data := make([]byte, 0, 64)
				for i := 0; i < 30+pre; i++ {
					data = append(data, byte(r.IntN(256)))
				}
				data = append(data, ent.Value...)
				data = append(data, 1, 2, 3, 4, 5)
				for name, enc := range map[string]*base64.Encoding{"std": base64.StdEncoding, "url": base64.URLEncoding,
					"rawstd": base64.RawStdEncoding, "rawurl": base64.RawURLEncoding} {
					if out := m.MaskString("b64=" + enc.EncodeToString(data)); !strings.Contains(out, Marker(c.name)) {
						t.Errorf("%s at alignment %d in %s base64 not masked", c.name, pre, name)
					}
				}
			}
		}
	}
	pw := canary("APP_PASSWORD")
	for label, text := range map[string]string{
		"python json.dumps":   `{"pw": "Cn7!&<\"'\u00e9-pw-9f3a"}`,
		"JS JSON.stringify":   `{"pw":"Cn7!&<\"'é-pw-9f3a"}`,
		"Go %q ASCII":         fmt.Sprintf("%+q", pw),
		"html.EscapeString":   "&lt;p&gt;" + strings.NewReplacer("&", "&amp;", "<", "&lt;", `"`, "&#34;", "'", "&#39;").Replace(pw),
		"percent lower hex":   strings.ToLower(pctEncode(pw, func(byte) bool { return false }, false)),
		"upper-case API key":  strings.ToUpper(canary("APP_API_KEY")),
		"hex upper":           fmt.Sprintf("%X", canary("APP_API_KEY")),
		"basic header lower":  "authorization: basic " + base64.StdEncoding.EncodeToString([]byte("basicuser01:Basic-Canary-77")),
		"totp seed alone":     "secret is JBSWY3DPEHPK3PXP ok",
		"basic password only": "pw=Basic-Canary-77;",
	} {
		if out := m.MaskString(text); !strings.Contains(out, "[secret:APP_") {
			t.Errorf("%s: not masked", label)
		}
	}
}

// TestReviewShortAndEdgeValues: the length rules, multi-byte values, very long
// values and values that contain the marker text.
func TestReviewShortAndEdgeValues(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	put := func(name, val string) {
		t.Helper()
		if _, err := v.Put(PutRequest{Name: name, Kind: KindNote, Value: []byte(val)}); err != nil {
			t.Fatalf("put %s: %v", name, action.CodeOf(err))
		}
	}
	put("ONE", "q")
	put("TWO", "qz")
	put("THREE", "qzx")
	put("FOUR", "k7m2")
	put("FIVE", "k7m2p")
	put("SIX", "w9v8u7")
	put("UNI", "пароль-ключ") // 11 runes, 21 bytes
	put("MARKER", "[secret:SIX]-tail")
	long := strings.Repeat("Lv0-", 1024) // 4 KiB; the 64 KiB cap is measured in TestReviewLongValueBuild
	put("LONG", long)
	if _, err := v.Put(PutRequest{Name: "TOO_LONG", Kind: KindNote, Value: bytes.Repeat([]byte("x"), maxValueSize+1)}); action.CodeOf(err) != CodeValueInvalid {
		t.Errorf("65537-byte value: %q", action.CodeOf(err))
	}
	if _, err := v.Put(PutRequest{Name: "EMPTY", Kind: KindNote, Value: nil}); action.CodeOf(err) != CodeValueInvalid {
		t.Errorf("empty value: %q", action.CodeOf(err))
	}
	m := v.Masker()
	cases := map[string]string{
		"q qz qzx":               "q qz qzx",
		"k7m2 xk7m2 k7m2x k7m2p": "[secret:FOUR] xk7m2 k7m2x [secret:FIVE]",
		"(k7m2p)":                "([secret:FIVE])",
		"aw9v8u7b":               "a[secret:SIX]b",
		"W9V8U7":                 "[secret:SIX]",
		"x пароль-ключ y":        "x [secret:UNI] y",
		"[secret:SIX]-tail":      "[secret:MARKER]",
		"%D0%BF%D0%B0%D1%80%D0%BE%D0%BB%D1%8C-%D0%BA%D0%BB%D1%8E%D1%87": "[secret:UNI]",
		`пароль-ключ`: "[secret:UNI]",
	}
	for in, want := range cases {
		if got := m.MaskString(in); got != want {
			t.Errorf("MaskString(%q) = %q, want %q", in, got, want)
		}
	}
	if got := m.MaskString("<" + long + ">"); got != "<[secret:LONG]>" {
		t.Errorf("4 KiB value not masked (%d bytes out)", len(got))
	}
	// Masking is idempotent on its own output.
	for in := range cases {
		once := m.MaskString(in)
		if twice := m.MaskString(once); twice != once {
			t.Errorf("not idempotent on %q: %q then %q", in, once, twice)
		}
	}
}

// TestReviewNoOverMasking: ordinary text passes byte-identical through a vault of
// 50 unrelated random secrets (the unit half of.
func TestReviewNoOverMasking(t *testing.T) {
	r := rand.New(rand.NewPCG(21, 22))
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_!@#$%^&*"
	var entries []MaskEntry
	for i := 0; i < 50; i++ {
		b := make([]byte, 4+r.IntN(30))
		for j := range b {
			b[j] = chars[r.IntN(len(chars))]
		}
		entries = append(entries, MaskEntry{Name: fmt.Sprintf("S%02d", i), Value: b})
	}
	tbl := NewMaskTable(entries)
	text := `<!doctype html><html><head><title>Sign in</title></head><body>
<form action="/login" method="post"><label>Email <input name="email" type="email"></label>
<label>Password <input type="password" name="password" autocomplete="current-password"></label>
<button>Sign in</button></form><p>Forgot your password? © 2026 Example Inc. — All rights reserved.</p>
<script>{"user":null,"csrf":"a1b2c3d4","items":[1,2,3],"next":"/home?tab=1&sort=desc"}</script>
GET /api/v1/items?page=2&limit=50 HTTP/1.1 200 OK Content-Type: application/json; charset=utf-8
1234 5678 2019 2026 0000 9999 abcd ABCD test TEST password PASSWORD admin root user</body></html>`
	if out := tbl.MaskString(text); out != text {
		t.Fatalf("ordinary text changed (%d -> %d bytes)", len(text), len(out))
	}
}

// TestReviewStreamAllSplits: every 2- and 3-way split of a text holding several
// canary forms streams to exactly the one-shot output; the carry stays bounded and
// a held-back prefix is never emitted early.
func TestReviewStreamAllSplits(t *testing.T) {
	m, done := canaryMasker(t)
	defer done()
	b64 := base64.StdEncoding.EncodeToString([]byte("basicuser01:Basic-Canary-77"))
	text := []byte("a 4821 " + canary("APP_API_KEY") + " " + b64 + " " + jsonEscape(canary("APP_PASSWORD"), true) + " 4821")
	want := m.MaskBytes(bytes.Clone(text))
	for i := 0; i <= len(text); i++ {
		for j := i; j <= len(text); j++ {
			var out bytes.Buffer
			s := m.NewStream(&out)
			s.Write(text[:i])
			s.Write(text[i:j])
			s.Write(text[j:])
			s.Close()
			if !bytes.Equal(out.Bytes(), want) {
				t.Fatalf("split %d/%d differs from one-shot", i, j)
			}
		}
	}

	// Nothing that could still become a value is emitted early.
	key := canary("APP_API_KEY")
	var out bytes.Buffer
	s := m.NewStream(&out)
	s.Write([]byte("head " + key[:len(key)-1]))
	if bytes.Contains(out.Bytes(), []byte(key[:minTailLen])) {
		t.Fatal("a value prefix was emitted before the value was decided")
	}
	s.Write([]byte(key[len(key)-1:] + " tail"))
	s.Close()
	if out.String() != "head "+Marker("APP_API_KEY")+" tail" {
		t.Fatalf("stream output %d bytes", out.Len())
	}

	// The carry is bounded by the longest form, whatever is written.
	tbl := m.(liveMasker).v.table()
	maxLen := tbl.m.maxLen
	s = m.NewStream(&bytes.Buffer{})
	chunk := bytes.Repeat([]byte(key[:len(key)-1]+" "), 200)
	for i := 0; i < 100; i++ {
		s.Write(chunk)
		if len(s.carry) >= maxLen {
			t.Fatalf("carry %d >= longest form %d", len(s.carry), maxLen)
		}
	}
	s.Close()
	if _, err := s.Write([]byte("x")); err == nil {
		t.Fatal("write after Close accepted")
	}
}

// TestReviewConcurrency: Put/Delete/UpdateScope/Resolve/Expand/Mask/Stream/Audit/
// RotateKey race under -race; a value is masked as soon as Put returns, in any
// goroutine; and everything finishes (no deadlock) before Close.
func TestReviewConcurrency(t *testing.T) {
	e := newEnv(t)
	e.sources = []KeySource{NewKeyringSource(newFakeKeyring())}
	v := e.open()
	mustPut(t, v, "APP_PASSWORD", KindPassword, "concurrent-password-1", "app.test")
	m := v.Masker()
	ctx := context.Background()
	stop := make(chan struct{})
	added := make(chan [2]string, 64)
	var wg sync.WaitGroup
	var failures atomic.Int64
	worker := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				fn(i)
			}
		}()
	}
	worker(func(i int) {
		name, val := fmt.Sprintf("NEW_%d", i), fmt.Sprintf("fresh-value-%06d-zz", i)
		if _, err := v.Put(PutRequest{Name: name, Kind: KindAPIKey, Value: []byte(val)}); err != nil {
			failures.Add(1)
			return
		}
		select {
		case added <- [2]string{name, val}:
		default:
		}
		if i%3 == 0 { // add and delete other names, never checked by the masking worker
			del := fmt.Sprintf("DEL_%d", i)
			if _, err := v.Put(PutRequest{Name: del, Kind: KindAPIKey, Value: []byte("del-value-" + del)}); err == nil {
				v.Delete(del, ActorCLI)
			}
		}
	})
	worker(func(int) {
		select {
		case nv := <-added:
			// Put has returned for this value: it must be masked now.
			if m.MaskString("<"+nv[1]+">") != "<"+Marker(nv[0])+">" {
				failures.Add(1)
			}
		case <-time.After(10 * time.Millisecond):
		}
	})
	worker(func(int) {
		if p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}}); err == nil {
			p.Wipe()
		}
		segs, _ := v.Expand(ctx, ExpandRequest{Use: Use{Origins: []string{"https://app.test"}}, Text: "<secret>APP_PASSWORD</secret>!"})
		WipeSegments(segs)
	})
	worker(func(i int) {
		var b bytes.Buffer
		s := m.NewStream(&b)
		s.Write([]byte("x concurrent-pass"))
		s.Write([]byte("word-1 y"))
		s.Close()
		if !strings.Contains(b.String(), Marker("APP_PASSWORD")) {
			failures.Add(1)
		}
		m.MaskJSON(map[string]any{"k": []any{"concurrent-password-1"}})
	})
	worker(func(i int) {
		v.UpdateScope("APP_PASSWORD", ScopeUpdate{Note: ptr(fmt.Sprint(i))}, ActorCLI)
		v.Status()
		v.List(0, 5)
		v.Audit(AuditEntry{Event: AuditRequest, Name: "X_REQ", Result: "ok"})
	})
	worker(func(i int) {
		if i%20 == 0 {
			if _, err := v.RotateKey(RotateOptions{}); err != nil {
				failures.Add(1)
			}
		}
		time.Sleep(time.Millisecond)
	})
	time.Sleep(1500 * time.Millisecond)
	close(stop)
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock: workers did not stop")
	}
	if n := failures.Load(); n > 0 {
		t.Fatalf("%d failed operations or unmasked fresh values", n)
	}
	if res, err := v.VerifyAudit(); err != nil || !res.OK {
		t.Fatalf("audit chain: %+v %v", res, err)
	}
	// Close while maskers and resolvers are still running.
	var wg2 sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			for i := 0; i < 200; i++ {
				m.MaskString("concurrent-password-1")
				if p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}}); err == nil {
					p.Wipe()
				}
			}
		}()
	}
	v.Close()
	wg2.Wait()
}

// TestReviewAuditChain: reordering or duplicating rows is detected; no row
// carries a value or key material after a mix of operations.
func TestReviewAuditChain(t *testing.T) {
	e := newEnv(t)
	e.sources = []KeySource{NewKeyringSource(newFakeKeyring())}
	v := e.open()
	putCanaries(t, v)
	for _, origin := range []string{"https://app.test", "https://evil.test"} {
		if p, err := v.Resolve("APP_PASSWORD", Use{Session: "s", Origins: []string{origin + "/?pw=" + canary("APP_PASSWORD")}}); err == nil {
			p.Wipe()
		}
	}
	v.Audit(AuditEntry{Event: AuditRequest, Name: "NEW", Purpose: "please store " + canary("APP_API_KEY"), Session: canary("APP_USER"), Result: "ok"})
	if _, err := v.RotateKey(RotateOptions{}); err != nil {
		t.Fatal(err)
	}
	if p, err := v.Resolve("APP_USER", Use{Origins: []string{"https://app.test"}}); err == nil {
		p.Wipe()
	}
	res, err := v.VerifyAudit()
	if err != nil || !res.OK {
		t.Fatalf("chain across key rotation: %+v %v", res, err)
	}
	v.Close()
	forms := allForms()
	if hits := sweepDir(t, e.dir, forms); len(hits) > 0 {
		t.Fatalf("value forms in vault files: %v", hits)
	}

	path := filepath.Join(e.dir, fileAudit)
	orig, _ := os.ReadFile(path)
	lines := bytes.Split(bytes.TrimRight(orig, "\n"), []byte("\n"))
	v = e.open(func(o *Options) { o.Create = false })
	defer v.Close()
	for label, ls := range map[string][][]byte{
		"swap two rows":   append(append(append([][]byte{}, lines[:2]...), lines[3], lines[2]), lines[4:]...),
		"duplicate a row": append(append([][]byte{}, lines[:3]...), lines[2:]...),
		"blank line":      append(append([][]byte{}, lines[:3]...), append([][]byte{{}}, lines[3:]...)...),
	} {
		os.WriteFile(path, append(bytes.Join(ls, []byte("\n")), '\n'), 0o600)
		if res, _ := v.VerifyAudit(); res.OK {
			t.Errorf("%s not detected", label)
		}
	}
	os.WriteFile(path, orig, 0o600)
}

// Fixed (should-fix, limitation): cutting rows off the end of the audit log, or
// deleting the log files, passes VerifyAudit, and new rows chain on seamlessly.
// Nothing anchors the head of the chain.
func TestReviewAuditTruncation(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	for _, o := range []string{"https://app.test", "https://evil.test", "https://evil.test"} {
		if p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{o}}); err == nil {
			p.Wipe()
		}
	}
	path := filepath.Join(e.dir, fileAudit)
	orig, _ := os.ReadFile(path)
	lines := bytes.Split(bytes.TrimRight(orig, "\n"), []byte("\n"))
	var undetected []string
	os.WriteFile(path, append(bytes.Join(lines[:2], []byte("\n")), '\n'), 0o600) // drop the two refusals
	if res, _ := v.VerifyAudit(); res.OK {
		undetected = append(undetected, "tail truncation")
	}
	os.Remove(path)
	if res, _ := v.VerifyAudit(); res.OK {
		undetected = append(undetected, "deleted log")
	}
	if len(undetected) > 0 {
		t.Fatalf("not detected: %s", strings.Join(undetected, ", "))
	}
}

// TestReviewFiles: stale temp files are cleaned, files stay private, a symlinked
// audit log makes use fail closed, a key file reached through a symlink into the
// data dir is refused.
func TestReviewFiles(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	v.Close()
	stale := filepath.Join(e.dir, ".tmp-123456")
	os.WriteFile(stale, []byte("torn write"), 0o600)
	v = e.open()
	if _, err := os.Stat(stale); err == nil {
		t.Error("stale temp file left after open")
	}
	v.Close()

	// Symlinked audit log: use is refused rather than writing elsewhere unchecked.
	target := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	os.Rename(filepath.Join(e.dir, fileAudit), target)
	permtest.Symlink(t, target, filepath.Join(e.dir, fileAudit))
	v = e.open()
	if p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}}); err == nil {
		p.Wipe()
		t.Error("secret released while the audit log is a symlink")
	}
	v.Close()

	// Key file reached through a symlinked directory inside the data dir.
	e2 := newEnv(t)
	real := filepath.Join(e2.data, "keys")
	os.MkdirAll(real, 0o700)
	if err := writeKeyFile(filepath.Join(real, "k"), newKey()); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	permtest.Symlink(t, real, link)
	_, err := e2.tryOpen(func(o *Options) { o.Sources = []KeySource{NewFileKeySource(filepath.Join(link, "k"))} })
	if action.CodeOf(err) != CodeKeyUnavailable {
		t.Errorf("key file inside the data dir via a symlink: %q", action.CodeOf(err))
	}
}

// Fixed (nit): vault.lock and audit.jsonl are opened with O_CREATE before the
// symlink check, so a symlink planted in the vault dir makes us create (empty,
// 0600) files at its target even though the open is then refused. Use O_NOFOLLOW.
func TestReviewSymlinkCreate(t *testing.T) {
	e := newEnv(t)
	os.MkdirAll(e.dir, 0o700)
	target := filepath.Join(t.TempDir(), "created-by-vault")
	permtest.Symlink(t, target, filepath.Join(e.dir, fileLock))
	_, err := e.tryOpen()
	if action.CodeOf(err) != CodePermissions {
		t.Fatalf("symlinked lock: %q", action.CodeOf(err))
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("open followed the vault.lock symlink and created its target")
	}
}

// Fixed (nit): the scanner restarts from the root after each match, so with a crafted
// pair of values (a short one that is a prefix of a long one) text that keeps
// following the long value costs O(len(long)) per short match: O(n*m) overall.
func TestReviewMaskComplexity(t *testing.T) {
	plain := NewMaskTable([]MaskEntry{{Name: "S", Value: []byte("aaaaaa")}})
	crafted := NewMaskTable([]MaskEntry{{Name: "S", Value: []byte("aaaaaa")},
		{Name: "L", Value: append(bytes.Repeat([]byte("a"), 4096), 'b')}})
	text := bytes.Repeat([]byte("a"), 256<<10)
	measure := func(tb *MaskTable) time.Duration {
		start := time.Now()
		tb.MaskBytes(text)
		return time.Since(start)
	}
	base, slow := measure(plain), measure(crafted)
	ratio := float64(slow) / float64(max(base, time.Microsecond))
	t.Logf("256 KiB of 'a': plain %v, crafted %v (%.0fx)", base, slow, ratio)
	if ratio > 20 {
		t.Fatalf("crafted values make masking %.0fx slower", ratio)
	}
}

// Fixed (nit): building the mask table for one value at the 64 KiB cap (a note,
// e.g. a recovery-code list) creates a trie node per byte of ~30 forms; the table
// is rebuilt after every write. It logs time and memory; fails above 64 MiB.
func TestReviewLongValueBuild(t *testing.T) {
	for _, n := range []int{4 << 10, 16 << 10, maxValueSize} {
		val := bytes.Repeat([]byte("Lv0-"), n/4)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		tbl := NewMaskTable([]MaskEntry{{Name: "LONG", Value: val}})
		d := time.Since(start)
		runtime.ReadMemStats(&after)
		t.Logf("value %d KiB: %d patterns, build %v, %d MiB allocated", n>>10, tbl.Len(), d, (after.TotalAlloc-before.TotalAlloc)>>20)
		if mib := (after.TotalAlloc - before.TotalAlloc) >> 20; mib > 64 {
			t.Errorf("building the table for a %d KiB value allocated %d MiB (%v)", n>>10, mib, d)
		}
	}
}

// Fixed (nit): the 4–5 character standalone rule only looks at ASCII letters and
// digits, so a short non-Latin value is masked inside longer words.
func TestReviewUnicodeBoundary(t *testing.T) {
	tbl := NewMaskTable([]MaskEntry{{Name: "UNI4", Value: []byte("ключ")}})
	if got := tbl.MaskString("ключи"); got != "ключи" {
		t.Fatalf("4-rune value masked inside a longer word: %q", got)
	}
}

// Fixed (nit): the IP-literal rules key on netip parsing, so a trailing dot or a
// pattern with numeric labels slips past them: "*.0.0.1" is accepted although
// wildcards over IPs are refused, and it matches "https://127.0.0.1." (parsed as
// a host name, not an IP). Chrome canonicalizes such hosts to IPv4, so this is
// reachable only through callers that pass non-canonical origins.
func TestReviewNumericHost(t *testing.T) {
	var problems []string
	if _, err := ParsePattern("*.0.0.1"); err == nil {
		problems = append(problems, `"*.0.0.1" accepted`)
		o, _ := ParseOrigin("https://127.0.0.1.")
		if MustParsePattern("*.0.0.1").Match(o) == Matched {
			problems = append(problems, `it matches https://127.0.0.1.`)
		}
	}
	if o, err := ParseOrigin("http://127.0.0.1."); err == nil && !o.Loopback() {
		problems = append(problems, "127.0.0.1. is not treated as an IP")
	}
	if len(problems) > 0 {
		t.Fatal(strings.Join(problems, "; "))
	}
}

// Fixed (nit): session and agent entries accept invalid UTF-8, which JSON (and so
// the AAD and the file) turns into U+FFFD: two different allow-lists seal alike,
// and the in-memory list differs from the one read back after a restart.
func TestReviewInvalidUTF8Globs(t *testing.T) {
	if _, err := validateGlobs([]string{"\x88"}, "agent"); err == nil {
		t.Fatal("invalid UTF-8 agent entry accepted")
	}
}
