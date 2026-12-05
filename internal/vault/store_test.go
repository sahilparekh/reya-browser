package vault

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// Test06STORE01: after adding the canaries (and using them, so the
// audit log and usage.json exist), no file in the vault directory holds any canary
// in raw form or in any masked encoding; vault.json holds ciphertext only.
func Test06STORE01(t *testing.T) {
	e := newEnv(t)
	v := e.open(func(o *Options) { o.Sources = []KeySource{NewKeyringSource(newFakeKeyring())} })
	putCanaries(t, v)
	// Rotate one value so retired entries exist too, and use a few secrets.
	mustPut(t, v, "APP_PASSWORD", "", canary("APP_PASSWORD")+"-v2")
	for _, n := range []string{"APP_USER", "APP_API_KEY"} {
		p, err := v.Resolve(n, Use{Session: "s", Origins: []string{"https://app.test"}, Action: ActionFill})
		if err != nil {
			t.Fatal(err)
		}
		p.Wipe()
	}
	v.Close()

	forms := allForms()
	forms["APP_PASSWORD_V2"], _ = valueForms([]byte(canary("APP_PASSWORD") + "-v2"))
	if hits := sweepDir(t, e.data, forms); len(hits) > 0 {
		t.Fatalf("canary forms found at rest: %v", hits)
	}

	raw, err := os.ReadFile(filepath.Join(e.dir, fileVault))
	if err != nil {
		t.Fatal(err)
	}
	f, err := parseVaultFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Records) != len(canaries) || len(f.Retired) != 1 {
		t.Fatalf("records=%d retired=%d", len(f.Records), len(f.Retired))
	}
	for _, r := range f.Records {
		if r.CT == "" || r.Nonce == "" {
			t.Errorf("record %s has no ciphertext", r.Name)
		}
	}
	for _, name := range []string{fileVault, fileAudit, fileUsage} {
		if _, err := os.Stat(filepath.Join(e.dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Test06STORE02: files are 0600 and the directory 0700; a vault
// created too open is tightened with a warning; files owned by another uid fail
// with VAULT_PERMISSIONS.
func Test06STORE02(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
	if err != nil {
		t.Fatal(err)
	}
	p.Wipe()
	v.Close()

	checkMode := func(path string, want os.FileMode) {
		t.Helper()
		if got := permtest.Perm(t, path); got != want {
			t.Errorf("%s mode %v, want %v", filepath.Base(path), got, want)
		}
	}
	checkMode(e.dir, 0o700)
	for _, n := range []string{fileVault, fileLock, fileAudit, fileUsage} {
		checkMode(filepath.Join(e.dir, n), 0o600)
	}

	// Loosen everything, then reopen: tightened, with a warning.
	if err := permtest.Chmod(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(filepath.Join(e.dir, fileVault), 0o644); err != nil {
		t.Fatal(err)
	}
	var logs logBuffer
	v = e.open(func(o *Options) { o.Logger = logs.logger() })
	v.Close()
	checkMode(e.dir, 0o700)
	checkMode(filepath.Join(e.dir, fileVault), 0o600)
	if !strings.Contains(logs.String(), "tightened permissions") {
		t.Errorf("no warning logged when tightening permissions")
	}

	// A file owned by someone else (Windows decides by the owner SID, which a test cannot fake).
	if runtime.GOOS != "windows" {
		orig := currentUID
		currentUID = func() int { return orig() + 1 }
		t.Cleanup(func() { currentUID = orig })
		_, err = e.tryOpen()
		wantCode(t, err, CodePermissions)
		currentUID = orig
	}

	// A symlinked vault.json is refused.
	e2 := newEnv(t)
	v2 := e2.open()
	v2.Close()
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.Rename(filepath.Join(e2.dir, fileVault), target); err != nil {
		t.Fatal(err)
	}
	permtest.Symlink(t, target, filepath.Join(e2.dir, fileVault))
	_, err = e2.tryOpen()
	wantCode(t, err, CodePermissions)
}

// editVault rewrites vault.json through fn, keeping it 0600.
func editVault(t *testing.T, dir string, fn func(f map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, fileVault)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	fn(f)
	out, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func recordByName(f map[string]any, name string) map[string]any {
	for _, r := range f["records"].([]any) {
		m := r.(map[string]any)
		if m["name"] == name {
			return m
		}
	}
	panic("no record " + name)
}

func setupABC(t *testing.T) *testEnv {
	t.Helper()
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "SECRET_A", KindPassword, "alpha-canary-value-1", "app.test")
	mustPut(t, v, "SECRET_B", KindPassword, "bravo-canary-value-2", "app.test")
	mustPut(t, v, "SECRET_C", KindAPIKey, "charlie-canary-value-3", "app.test")
	v.Close()
	return e
}

// Test06STORE03: widening a record's domains, renaming it, or
// swapping ciphertexts between records makes exactly those records unreadable and
// reported in status.unreadable; the others keep working.
func Test06STORE03(t *testing.T) {
	use := func(origin string) Use { return Use{Session: "s", Origins: []string{origin}, Action: ActionFill} }

	t.Run("widen domains", func(t *testing.T) {
		e := setupABC(t)
		editVault(t, e.dir, func(f map[string]any) {
			recordByName(f, "SECRET_A")["domains"] = []any{"app.test", "evil.test"}
		})
		v := e.open()
		defer v.Close()
		if got := v.Status().Unreadable; !slices.Equal(got, []string{"SECRET_A"}) {
			t.Fatalf("unreadable = %v, want [SECRET_A]", got)
		}
		_, err := v.Resolve("SECRET_A", use("https://evil.test"))
		if !errorsIsRefused(err) {
			t.Fatalf("widened record resolved on evil.test: %v", err)
		}
		_, err = v.Resolve("SECRET_A", use("https://app.test"))
		wantCode(t, err, CodeCorrupt)
		for _, n := range []string{"SECRET_B", "SECRET_C"} {
			p, err := v.Resolve(n, use("https://app.test"))
			if err != nil {
				t.Fatalf("%s: %v", n, err)
			}
			p.Wipe()
		}
		m, err := v.Describe("SECRET_A")
		if err != nil || m.Readable {
			t.Fatalf("describe A: readable=%v err=%v", m.Readable, err)
		}
	})

	t.Run("swap ciphertexts", func(t *testing.T) {
		e := setupABC(t)
		editVault(t, e.dir, func(f map[string]any) {
			a, b := recordByName(f, "SECRET_A"), recordByName(f, "SECRET_B")
			a["ct"], b["ct"] = b["ct"], a["ct"]
			a["nonce"], b["nonce"] = b["nonce"], a["nonce"]
		})
		v := e.open()
		defer v.Close()
		if got := v.Status().Unreadable; !slices.Equal(got, []string{"SECRET_A", "SECRET_B"}) {
			t.Fatalf("unreadable = %v, want [SECRET_A SECRET_B]", got)
		}
		p, err := v.Resolve("SECRET_C", use("https://app.test"))
		if err != nil {
			t.Fatal(err)
		}
		p.Wipe()
	})

	t.Run("rename and kind change", func(t *testing.T) {
		e := setupABC(t)
		editVault(t, e.dir, func(f map[string]any) {
			recordByName(f, "SECRET_A")["name"] = "SECRET_Z"
			recordByName(f, "SECRET_B")["kind"] = "note"
		})
		v := e.open()
		defer v.Close()
		if got := v.Status().Unreadable; !slices.Equal(got, []string{"SECRET_B", "SECRET_Z"}) {
			t.Fatalf("unreadable = %v", got)
		}
	})

	t.Run("edit while open is ignored", func(t *testing.T) {
		e := setupABC(t)
		v := e.open()
		defer v.Close()
		editVault(t, e.dir, func(f map[string]any) {
			recordByName(f, "SECRET_A")["sessions"] = []any{}
			recordByName(f, "SECRET_A")["agents"] = []any{}
			recordByName(f, "SECRET_A")["domains"] = []any{"*"}
		})
		v.lastCheck.Store(0)
		// The running process keeps its authenticated state: the edit neither widens
		// SECRET_A nor makes it unusable or unmasked.
		_, err := v.Resolve("SECRET_A", use("https://evil.test"))
		wantCode(t, err, CodeDomainDenied)
		p, err := v.Resolve("SECRET_A", use("https://app.test"))
		if err != nil {
			t.Fatalf("SECRET_A after an outside edit: %v", err)
		}
		p.Wipe()
		if v.Masker().MaskString("alpha-canary-value-1") != Marker("SECRET_A") {
			t.Fatal("SECRET_A no longer masked")
		}
		// The next change writes the good state back over the edit.
		if _, err := v.UpdateScope("SECRET_C", ScopeUpdate{Note: new(string)}, ActorCLI); err != nil {
			t.Fatal(err)
		}
		v.Close()
		v = e.open()
		if got := v.Status().Unreadable; len(got) != 0 {
			t.Fatalf("unreadable after the overwrite: %v", got)
		}
		m, _ := v.Describe("SECRET_A")
		if strings.Join(m.Domains, ",") != "app.test" {
			t.Fatalf("SECRET_A domains = %v", m.Domains)
		}
	})

	t.Run("structural damage is VAULT_CORRUPT", func(t *testing.T) {
		e := setupABC(t)
		path := filepath.Join(e.dir, fileVault)
		raw, _ := os.ReadFile(path)
		for _, bad := range [][]byte{
			raw[:len(raw)/2],
			bytes.Replace(raw, []byte(`"reya-vault/1"`), []byte(`"reya-vault/9"`), 1),
			bytes.Replace(raw, []byte(`"format"`), []byte(`"extra": 1, "format"`), 1),
			append(bytes.Clone(raw), []byte(`{}`)...),
		} {
			os.WriteFile(path, bad, 0o600)
			_, err := e.tryOpen()
			wantCode(t, err, CodeCorrupt)
		}
	})
}

// Test06STORE04: with record A unreadable, masking of the other
// records continues.
func Test06STORE04(t *testing.T) {
	e := setupABC(t)
	editVault(t, e.dir, func(f map[string]any) {
		recordByName(f, "SECRET_A")["domains"] = []any{"evil.test"}
	})
	v := e.open()
	defer v.Close()
	m := v.Masker()
	out := m.MaskString("log: charlie-canary-value-3 and bravo-canary-value-2 end")
	if out != "log: [secret:SECRET_C] and [secret:SECRET_B] end" {
		t.Fatalf("masking with one unreadable record: got %d bytes, markers C=%v B=%v",
			len(out), strings.Contains(out, Marker("SECRET_C")), strings.Contains(out, Marker("SECRET_B")))
	}
}
