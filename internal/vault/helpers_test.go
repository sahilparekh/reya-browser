package vault

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/zalando/go-keyring"
)

// TestMain swaps go-keyring's global provider for its in-memory mock before any
// test runs. Together with OSKeyring refusing every call inside test binaries, no
// test can reach the developer's Keychain or Secret Service.
func TestMain(m *testing.M) {
	keyring.MockInit()
	os.Exit(m.Run())
}

// Canary values from the fixture set. They are fake; assertions still report names,
// lengths and hashes only, never the values.
var canaries = []struct {
	name    string
	kind    Kind
	value   string
	domains []string
}{
	{"APP_USER", KindUsername, "canary.user+1@app.test", []string{"app.test"}},
	{"APP_PASSWORD", KindPassword, `Cn7!&<"'é-pw-9f3a`, []string{"app.test"}},
	{"APP_API_KEY", KindAPIKey, "sk-canary-0123456789abcdefABCD", []string{"app.test"}},
	{"APP_TOTP", KindTOTPSeed, "otpauth://totp/App:u?secret=JBSWY3DPEHPK3PXP&issuer=App", []string{"app.test"}},
	{"APP_BASIC", KindBasicAuth, string(BasicAuthValue("basicuser01", "Basic-Canary-77")), []string{"app.test"}},
}

func canary(name string) string {
	for _, c := range canaries {
		if c.name == name {
			return c.value
		}
	}
	panic("no canary " + name)
}

// fp is a short fingerprint for messages about secret-derived bytes.
func fp(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:4])
}

// fakeKeyring is an in-memory KeyringBackend that counts calls and can fail.
type fakeKeyring struct {
	mu      sync.Mutex
	m       map[string]string
	err     error
	gets    int
	sets    int
	deletes int
}

func newFakeKeyring() *fakeKeyring { return &fakeKeyring{m: map[string]string{}} }

func (f *fakeKeyring) Get(service, user string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if f.err != nil {
		return "", f.err
	}
	v, ok := f.m[service+"|"+user]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

func (f *fakeKeyring) Set(service, user, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets++
	if f.err != nil {
		return f.err
	}
	f.m[service+"|"+user] = password
	return nil
}

func (f *fakeKeyring) Delete(service, user string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	if f.err != nil {
		return f.err
	}
	k := service + "|" + user
	if _, ok := f.m[k]; !ok {
		return keyring.ErrNotFound
	}
	delete(f.m, k)
	return nil
}

func (f *fakeKeyring) has(user string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.m[KeyringService+"|"+user]
	return ok
}

func (f *fakeKeyring) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets + f.sets + f.deletes
}

// discardLogger drops log output; logBuffer captures it.
func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuffer) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// testEnv is a data dir with a vault dir under it and a static key.
type testEnv struct {
	t       *testing.T
	data    string
	dir     string
	key     []byte
	sources []KeySource
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	data := t.TempDir()
	key := newKey()
	return &testEnv{t: t, data: data, dir: filepath.Join(data, "vault"), key: key,
		sources: []KeySource{NewStaticKeySource("env", key)}}
}

func (e *testEnv) open(mut ...func(*Options)) *Vault {
	e.t.Helper()
	v, err := e.tryOpen(mut...)
	if err != nil {
		e.t.Fatalf("open vault: %v", err)
	}
	return v
}

func (e *testEnv) tryOpen(mut ...func(*Options)) (*Vault, error) {
	o := Options{Sources: e.sources, Create: true, DataDir: e.data, Logger: discardLogger()}
	for _, f := range mut {
		f(&o)
	}
	return Open(e.dir, o)
}

func mustPut(t *testing.T, v *Vault, name string, kind Kind, value string, domains ...string) {
	t.Helper()
	req := PutRequest{Name: name, Kind: kind, Value: []byte(value), Actor: ActorCLI}
	if len(domains) == 1 && domains[0] == AnyDomain {
		req.Scope.AnyDomain = true
	} else if domains != nil {
		req.Scope.Domains = StringList(domains...)
	}
	if _, err := v.Put(req); err != nil {
		t.Fatalf("put %s: %v", name, err)
	}
}

func putCanaries(t *testing.T, v *Vault) {
	t.Helper()
	for _, c := range canaries {
		mustPut(t, v, c.name, c.kind, c.value, c.domains...)
	}
}

func wantCode(t *testing.T, err error, code action.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error %s, got nil", code)
	}
	if got := action.CodeOf(err); got != code {
		t.Fatalf("want code %s, got %s (%v)", code, got, err)
	}
}

// allForms returns every masked form of every canary value (after the per-kind
// expansion), for leak sweeps.
func allForms() map[string][][]byte {
	out := map[string][][]byte{}
	for _, c := range canaries {
		for _, e := range maskEntries(c.name, c.kind, []byte(c.value)) {
			forms, _ := valueForms(e.Value)
			out[c.name] = append(out[c.name], forms...)
		}
	}
	return out
}

// sweepDir greps every file under dir for every form; it returns "file: NAME (fingerprint)" hits.
func sweepDir(t *testing.T, dir string, forms map[string][][]byte) []string {
	t.Helper()
	var hits []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for name, fs := range forms {
			for _, f := range fs {
				if bytes.Contains(b, f) {
					hits = append(hits, filepath.Base(path)+": "+name+" ("+fp(f)+")")
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func errorsIsRefused(err error) bool { return errors.Is(err, ErrRefused) }

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if x != "" && strings.Contains(s, x) {
			return true
		}
	}
	return false
}
