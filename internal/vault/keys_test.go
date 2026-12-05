package vault

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// TestOSKeyringRefusedInTests proves the host keyring is unreachable from tests.
func TestOSKeyringRefusedInTests(t *testing.T) {
	b := OSKeyring()
	if _, err := b.Get(KeyringService, "vault:v_000000000000"); !errors.Is(err, errKeyringInTest) {
		t.Fatalf("Get reached a keyring: %v", err)
	}
	if err := b.Set(KeyringService, "vault:test", "x"); !errors.Is(err, errKeyringInTest) {
		t.Fatalf("Set reached a keyring: %v", err)
	}
	if err := b.Delete(KeyringService, "vault:test"); !errors.Is(err, errKeyringInTest) {
		t.Fatalf("Delete reached a keyring: %v", err)
	}
	// Even DefaultKeySources with the keyring enabled cannot create a vault through it.
	t.Setenv(EnvKey, "")
	t.Setenv(EnvKeyFile, "")
	srcs, err := DefaultKeySources(KeyConfig{Keyring: true, Configured: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Open(filepath.Join(t.TempDir(), "vault"), Options{Sources: srcs, Create: true, Logger: discardLogger()})
	wantCode(t, err, CodeKeyUnavailable)
}

func fileDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// Test06KEY01: an env key and a keyring key that differ fail with
// VAULT_KEY_CONFLICT; the message holds neither key; the vault file is unchanged.
func Test06KEY01(t *testing.T) {
	e := newEnv(t)
	kr := newFakeKeyring()
	v := e.open(func(o *Options) { o.Sources = []KeySource{NewKeyringSource(kr)} })
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	vaultID := v.Status().VaultID
	v.Close()

	before := fileDigest(t, filepath.Join(e.dir, fileVault))
	k1 := newKey()
	_, err := e.tryOpen(func(o *Options) {
		o.Sources = []KeySource{NewStaticKeySource("env", k1), NewKeyringSource(kr)}
	})
	wantCode(t, err, CodeKeyConflict)
	k2, _ := NewKeyringSource(kr).Load(KeyRequest{VaultID: vaultID})
	msg := err.Error() + fmt.Sprintf("%+v %#v", err, err)
	for _, k := range [][]byte{k1, k2} {
		for _, form := range []string{string(k), string(EncodeKey(k)), fmt.Sprintf("%x", k), fmt.Sprintf("%v", k)} {
			if strings.Contains(msg, form) {
				t.Fatalf("conflict error reveals a key (%s)", fp(k))
			}
		}
	}
	if !strings.Contains(msg, "env") || !strings.Contains(msg, "keyring") {
		t.Errorf("conflict message does not name the sources")
	}
	if after := fileDigest(t, filepath.Join(e.dir, fileVault)); after != before {
		t.Fatal("vault file changed on conflict")
	}
	if _, err := os.Stat(filepath.Join(e.dir, fileAudit)); err == nil {
		b, _ := os.ReadFile(filepath.Join(e.dir, fileAudit))
		if bytes.Count(b, []byte("\n")) != 1 { // only the add row from setup
			t.Fatal("audit log written on conflict")
		}
	}
}

// Test06KEY02: the keyring alone, the env key alone and a key file
// alone each open the vault; a key file inside the data directory, or readable by
// others, is refused.
func Test06KEY02(t *testing.T) {
	roundTrip := func(t *testing.T, e *testEnv, srcs func() []KeySource) {
		t.Helper()
		v := e.open(func(o *Options) { o.Sources = srcs() })
		mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
		v.Close()
		v = e.open(func(o *Options) { o.Sources = srcs(); o.Create = false })
		defer v.Close()
		p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Wipe()
		if !p.Equal([]byte(canary("APP_PASSWORD"))) {
			t.Fatal("resolved value differs")
		}
	}
	t.Run("keyring", func(t *testing.T) {
		kr := newFakeKeyring()
		roundTrip(t, newEnv(t), func() []KeySource { return []KeySource{NewKeyringSource(kr)} })
	})
	t.Run("env", func(t *testing.T) {
		key := newKey()
		t.Setenv(EnvKey, string(EncodeKey(key)))
		src, err := TakeEnvKey()
		if err != nil || src == nil {
			t.Fatalf("TakeEnvKey: %v", err)
		}
		if _, ok := os.LookupEnv(EnvKey); ok {
			t.Fatal("env key left in the environment")
		}
		roundTrip(t, newEnv(t), func() []KeySource { return []KeySource{src} })
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vault.key")
		if err := writeKeyFile(path, newKey()); err != nil {
			t.Fatal(err)
		}
		roundTrip(t, newEnv(t), func() []KeySource { return []KeySource{NewFileKeySource(path)} })
	})
	t.Run("file inside data dir refused", func(t *testing.T) {
		e := newEnv(t)
		path := filepath.Join(e.data, "vault.key")
		if err := writeKeyFile(path, newKey()); err != nil {
			t.Fatal(err)
		}
		_, err := e.tryOpen(func(o *Options) { o.Sources = []KeySource{NewFileKeySource(path)} })
		wantCode(t, err, CodeKeyUnavailable)
		_, err = Init(e.dir, InitOptions{Source: InitFile, KeyFile: filepath.Join(e.data, "k2"), DataDir: e.data, Logger: discardLogger()})
		wantCode(t, err, CodeKeyUnavailable)
		if _, err := os.Stat(filepath.Join(e.data, "k2")); err == nil {
			t.Fatal("key file written inside the data dir")
		}
	})
	t.Run("file too open refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vault.key")
		if err := writeKeyFile(path, newKey()); err != nil {
			t.Fatal(err)
		}
		permtest.Chmod(path, 0o644)
		_, err := newEnv(t).tryOpen(func(o *Options) { o.Sources = []KeySource{NewFileKeySource(path)} })
		wantCode(t, err, CodeKeyUnavailable)
	})
	t.Run("bad env key", func(t *testing.T) {
		t.Setenv(EnvKey, "not-a-key")
		_, err := TakeEnvKey()
		wantCode(t, err, CodeKeyUnavailable)
		if strings.Contains(err.Error(), "not-a-key") {
			t.Fatal("error echoes the env value")
		}
	})
	t.Run("wrong key", func(t *testing.T) {
		e := newEnv(t)
		v := e.open()
		v.Close()
		_, err := e.tryOpen(func(o *Options) { o.Sources = []KeySource{NewStaticKeySource("env", newKey())} })
		wantCode(t, err, CodeKeyUnavailable)
		_, err = e.tryOpen(func(o *Options) { o.Sources = nil })
		wantCode(t, err, CodeKeyUnavailable)
	})
}

// Test06KEY03: a vault outside the configured data directory never
// touches the keyring, even when a keyring source is passed in.
func Test06KEY03(t *testing.T) {
	kr := newFakeKeyring()
	t.Setenv(EnvKey, "")
	t.Setenv(EnvKeyFile, "")
	srcs, err := DefaultKeySources(KeyConfig{Keyring: true, Configured: false, Backend: kr})
	if err != nil {
		t.Fatal(err)
	}
	if len(srcs) != 0 {
		t.Fatalf("non-configured dir got %d key sources", len(srcs))
	}
	e := newEnv(t)
	v := e.open(func(o *Options) {
		o.Scratch = true
		o.Sources = []KeySource{NewKeyringSource(kr)}
	})
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
	if err != nil {
		t.Fatal(err)
	}
	p.Wipe()
	if st := v.Status(); st.KeySource != "memory" || !st.Scratch {
		t.Errorf("scratch status = %+v", st)
	}
	v.Close()
	if kr.calls() != 0 {
		t.Fatalf("scratch vault made %d keyring calls", kr.calls())
	}
}

// Test06KEY04: key rotation interrupted after each step leaves a vault
// that opens, reads every secret, has a key id consistent with its key source, and
// no leftover :next entry or vault.json.new.
func Test06KEY04(t *testing.T) {
	secrets := map[string]string{"APP_PASSWORD": canary("APP_PASSWORD"), "APP_API_KEY": canary("APP_API_KEY")}
	setup := func(t *testing.T, srcs []KeySource) *testEnv {
		e := newEnv(t)
		e.sources = srcs
		v := e.open()
		for n, val := range secrets {
			mustPut(t, v, n, "", val, "app.test")
		}
		mustPut(t, v, "APP_API_KEY", "", secrets["APP_API_KEY"]+"-2") // leaves a retired value
		secrets["APP_API_KEY"] += "-2"
		v.Close()
		return e
	}
	check := func(t *testing.T, e *testEnv, srcs []KeySource) string {
		t.Helper()
		v, err := e.tryOpen(func(o *Options) { o.Sources = srcs; o.Create = false })
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer v.Close()
		st := v.Status()
		if len(st.Unreadable) > 0 {
			t.Fatalf("unreadable after recovery: %v", st.Unreadable)
		}
		for n, val := range secrets {
			p, err := v.Resolve(n, Use{Origins: []string{"https://app.test"}})
			if err != nil {
				t.Fatalf("%s: %v", n, err)
			}
			if !p.Equal([]byte(val)) {
				t.Fatalf("%s value changed", n)
			}
			p.Wipe()
		}
		// The retired value is still masked.
		if out := v.Masker().MaskString("x " + canary("APP_API_KEY") + " y"); !strings.Contains(out, Marker("APP_API_KEY")) {
			t.Fatal("retired value not masked after rotation")
		}
		if _, err := os.Stat(filepath.Join(e.dir, fileNew)); err == nil {
			t.Fatal("vault.json.new left behind")
		}
		if v.audit != nil {
			res, err := v.VerifyAudit()
			if err != nil || !res.OK {
				t.Fatalf("audit chain after rotation: %+v %v", res, err)
			}
		}
		return st.KeyID
	}
	crash := errors.New("simulated crash")

	for step := 1; step <= 4; step++ {
		t.Run(fmt.Sprintf("keyring crash after step %d", step), func(t *testing.T) {
			secrets = map[string]string{"APP_PASSWORD": canary("APP_PASSWORD"), "APP_API_KEY": canary("APP_API_KEY")}
			kr := newFakeKeyring()
			srcs := []KeySource{NewKeyringSource(kr)}
			e := setup(t, srcs)
			v := e.open(func(o *Options) { o.Create = false })
			oldKID := v.Status().KeyID
			vaultID := v.Status().VaultID
			v.fault = func(n int) error {
				if n == step {
					return crash
				}
				return nil
			}
			if _, err := v.RotateKey(RotateOptions{}); !errors.Is(err, crash) {
				t.Fatalf("rotate: %v", err)
			}
			v.Close() // the lock goes away as when the process dies

			kid := check(t, e, srcs)
			cur, err := NewKeyringSource(kr).Load(KeyRequest{VaultID: vaultID})
			if err != nil {
				t.Fatal(err)
			}
			if want, _ := keyIDOf(cur, vaultID); kid != want {
				t.Fatalf("key id %s does not match the keyring key %s", kid, want)
			}
			if kr.has("vault:" + vaultID + ":next") {
				t.Fatal(":next left in the keyring")
			}
			if step <= 2 && kid != oldKID {
				t.Fatalf("rotation stopped before the switch but the key changed")
			}
			if step >= 3 && kid == oldKID {
				t.Fatalf("rotation passed the switch but the key did not change")
			}
		})
	}

	t.Run("keyring complete", func(t *testing.T) {
		secrets = map[string]string{"APP_PASSWORD": canary("APP_PASSWORD"), "APP_API_KEY": canary("APP_API_KEY")}
		kr := newFakeKeyring()
		srcs := []KeySource{NewKeyringSource(kr)}
		e := setup(t, srcs)
		v := e.open(func(o *Options) { o.Create = false })
		old := v.Status().KeyID
		kid, err := v.RotateKey(RotateOptions{})
		if err != nil || kid == old {
			t.Fatalf("rotate: %v", err)
		}
		// The open vault keeps working with the new key.
		p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
		if err != nil {
			t.Fatal(err)
		}
		p.Wipe()
		v.Close()
		if got := check(t, e, srcs); got != kid {
			t.Fatalf("key id after reopen %s, want %s", got, kid)
		}
		entries, _ := os.ReadDir(filepath.Join(e.dir, dirBackups))
		if len(entries) != 1 {
			t.Fatalf("%d backups, want 1", len(entries))
		}
	})

	for _, step := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("env crash after step %d", step), func(t *testing.T) {
			secrets = map[string]string{"APP_PASSWORD": canary("APP_PASSWORD"), "APP_API_KEY": canary("APP_API_KEY")}
			k1 := newKey()
			e := setup(t, []KeySource{NewStaticKeySource("env", k1)})
			v := e.open(func(o *Options) { o.Create = false })
			if _, err := v.RotateKey(RotateOptions{}); err == nil {
				t.Fatal("rotation of an env key without NewKeyOut succeeded")
			}
			var out bytes.Buffer
			v.fault = func(n int) error {
				if n == step {
					return crash
				}
				return nil
			}
			if _, err := v.RotateKey(RotateOptions{NewKeyOut: &out}); !errors.Is(err, crash) {
				t.Fatalf("rotate: %v", err)
			}
			v.Close()
			if step == 1 {
				check(t, e, []KeySource{NewStaticKeySource("env", k1)})
				return
			}
			k2, err := decodeKey(out.Bytes())
			if err != nil {
				t.Fatal("no new key printed")
			}
			if step == 2 {
				// Printed but not switched: the old key still opens it (and discards
				// the new file), or the new key completes the switch. Try the new key.
				check(t, e, []KeySource{NewStaticKeySource("env", k2)})
				_, err := e.tryOpen(func(o *Options) { o.Sources = []KeySource{NewStaticKeySource("env", k1)}; o.Create = false })
				wantCode(t, err, CodeKeyUnavailable)
				return
			}
			_, err = e.tryOpen(func(o *Options) { o.Sources = []KeySource{NewStaticKeySource("env", k1)}; o.Create = false })
			wantCode(t, err, CodeKeyUnavailable)
			check(t, e, []KeySource{NewStaticKeySource("env", k2)})
		})
	}

	t.Run("env crash after print, old key kept", func(t *testing.T) {
		secrets = map[string]string{"APP_PASSWORD": canary("APP_PASSWORD"), "APP_API_KEY": canary("APP_API_KEY")}
		k1 := newKey()
		e := setup(t, []KeySource{NewStaticKeySource("env", k1)})
		v := e.open(func(o *Options) { o.Create = false })
		v.fault = func(n int) error {
			if n == 2 {
				return crash
			}
			return nil
		}
		var out bytes.Buffer
		v.RotateKey(RotateOptions{NewKeyOut: &out})
		v.Close()
		// The user never updated the key: the old one still works and the new file goes.
		check(t, e, []KeySource{NewStaticKeySource("env", k1)})
	})
}

// Test06KEY05: with no reachable keyring (Linux without a D-Bus
// session), key init fails with VAULT_KEY_UNAVAILABLE and an env/file hint, and no
// key is written anywhere.
func Test06KEY05(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "vault")
	kr := newFakeKeyring()
	kr.err = errors.New("dbus: no session bus")
	_, err := Init(dir, InitOptions{Source: InitKeyring, Keyring: kr, DataDir: data, Logger: discardLogger()})
	wantCode(t, err, CodeKeyUnavailable)
	if !strings.Contains(err.Error(), "REYA_BROWSER_VAULT_KEY_FILE") || !strings.Contains(err.Error(), "REYA_BROWSER_VAULT_KEY ") {
		t.Errorf("no env/file hint in: %v", err)
	}
	if strings.Contains(err.Error(), "dbus") {
		t.Errorf("error leaks the backend message")
	}
	filepath.WalkDir(data, func(path string, d os.DirEntry, err error) error {
		if d != nil && !d.IsDir() && d.Name() != fileLock {
			t.Errorf("file written: %s", path)
		}
		return nil
	})
	if len(kr.m) != 0 {
		t.Error("keyring entry written")
	}

	// Env init prints a key once; the vault then opens with exactly that key.
	res, err := Init(dir, InitOptions{Source: InitEnv, DataDir: data, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	res.Key.WriteTo(&buf)
	if s := fmt.Sprintf("%v %+v %#v %s", res.Key, res, res, res.Key); strings.Contains(s, buf.String()) {
		t.Fatal("KeyMaterial prints its key")
	}
	key, err := decodeKey(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	res.Key.Wipe()
	v, err := Open(dir, Options{Sources: []KeySource{NewStaticKeySource("env", key)}, DataDir: data, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if v.Status().KeyID != res.KeyID {
		t.Fatal("key id mismatch")
	}
	v.Close()
	_, err = Init(dir, InitOptions{Source: InitEnv, DataDir: data})
	wantCode(t, err, CodeExists)

	// File init writes a private key file outside the data dir.
	data2 := t.TempDir()
	keyPath := filepath.Join(t.TempDir(), "k")
	if _, err := Init(filepath.Join(data2, "vault"), InitOptions{Source: InitFile, KeyFile: keyPath, DataDir: data2}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keyPath); err != nil || permtest.Perm(t, keyPath) != 0o600 {
		t.Fatalf("key file: %v", err)
	}
}

// TestKeyFileRule checks the ownership and permission rule for key files.
func TestKeyFileRule(t *testing.T) {
	const me = 501
	for _, c := range []struct {
		name             string
		fileUID, dirUID  uint32
		fileMode, dirMod os.FileMode
		ok               bool
	}{
		{"own 0600", me, me, 0o600, 0o700, true},
		{"own 0400", me, me, 0o400, 0o755, true},
		{"own 0640", me, me, 0o640, 0o700, false},
		{"own 0644", me, me, 0o644, 0o700, false},
		{"own 0444", me, me, 0o444, 0o700, false},
		{"container secret: root 0444 in root 0755", 0, 0, 0o444, 0o755, true},
		{"root 0400 in root dir", 0, 0, 0o400, 0o700, true},
		{"root 0440 (group-readable) in own dir", 0, me, 0o440, 0o700, true},
		{"root 0644 (root may write) in root dir", 0, 0, 0o644, 0o755, true},
		{"root 0464 (group-writable)", 0, 0, 0o464, 0o755, false},
		{"root 0446 (world-writable)", 0, 0, 0o446, 0o755, false},
		{"root 0444 in a world-writable dir", 0, 0, 0o444, 0o777 | os.ModeSticky, false},
		{"root 0444 in a group-writable dir", 0, 0, 0o444, 0o775, false},
		{"root 0444 in another user's dir", 0, 1000, 0o444, 0o755, false},
		{"another user's 0400", 1000, 1000, 0o400, 0o700, false},
	} {
		err := keyFileAllowed(c.fileUID, c.fileMode, c.dirUID, c.dirMod, me)
		if (err == nil) != c.ok {
			t.Errorf("%s: allowed=%v, want %v", c.name, err == nil, c.ok)
		}
	}

	// A key file reached through a symlink is resolved first (orchestrators mount
	// secrets that way); a FIFO is refused without blocking.
	dir := t.TempDir()
	real := filepath.Join(dir, "key")
	if err := writeKeyFile(real, newKey()); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "key-link")
	permtest.Symlink(t, real, link)
	if _, err := NewFileKeySource(link).Load(KeyRequest{VaultID: "v_000000000000"}); err != nil {
		t.Fatalf("symlinked key file: %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := mkfifo(fifo); err == nil {
		if _, err := NewFileKeySource(fifo).Load(KeyRequest{}); action.CodeOf(err) != CodeKeyUnavailable {
			t.Fatalf("fifo key file: %v", err)
		}
	}
}
