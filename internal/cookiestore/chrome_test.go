package cookiestore

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
)

// TestRealBrowserRoundTrip stores cookies through a real browser launched
// the way the daemon launches it (mock keychain on macOS, basic password
// store on Linux), closes it, and reads them back offline. It pins the
// fixed passwords and salts: if the browser ever changes them, this
// fails. (A test profile is not in the default user data directory, so on
// macOS the values carry the "v11" prefix.)
func TestRealBrowserRoundTrip(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("cookie encryption is only handled on macOS and Linux")
	}
	chrometest.Require(t)
	browserslot.Acquire(t)
	o := chrometest.Options(t, nil)
	udd := filepath.Join(o.ManagedRoots[0], "profile")
	o.UserDataDir = udd
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	b, err := launcher.Launch(ctx, o)
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	closed := false
	closeBrowser := func() {
		if closed {
			return
		}
		closed = true
		if _, err := b.Close(context.Background(), launcher.CloseOptions{}); err != nil {
			t.Errorf("close: %v", err)
		}
	}
	t.Cleanup(closeBrowser)

	exp := float64(time.Now().Add(48 * time.Hour).Unix())
	cookies := []map[string]any{
		{"name": "host_only", "value": "value-one", "domain": "cookie.test", "path": "/", "expires": exp, "secure": true, "httpOnly": true, "sameSite": "Lax"},
		{"name": "domain_wide", "value": "value two=with stuff", "domain": ".cookie.test", "path": "/app", "expires": exp, "secure": false, "sameSite": "Strict"},
		{"name": "other", "value": "value-three", "domain": "other.test", "path": "/", "expires": exp},
		{"name": "chip", "value": "value-four", "domain": "embed.test", "path": "/", "expires": exp, "secure": true, "sameSite": "None",
			"partitionKey": map[string]any{"topLevelSite": "https://top.test", "hasCrossSiteAncestor": true}},
	}
	for _, c := range cookies {
		if err := b.Conn().Browser().Call(ctx, "Storage.setCookies", map[string]any{"cookies": []any{c}}, nil); err != nil {
			t.Fatalf("set cookie %s: %v", c["name"], err)
		}
	}

	// While the browser runs, the profile is refused.
	if _, err := Read(ctx, Options{UserDataDir: udd}); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("read while running: err = %v", err)
	}
	closeBrowser()

	// Only the fixed passwords: a test must never reach the OS store.
	var keys []Key
	for _, k := range DefaultKeys(runtime.GOOS, KeychainMock, BrandChrome) {
		if k.Name != "keychain" && k.Name != "keyring" {
			keys = append(keys, k)
		}
	}
	res, err := Read(ctx, Options{UserDataDir: udd, Keys: keys, Values: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("database %s, schema version %d, %d rows", res.Database, res.Version, res.Rows)
	got := map[string]Cookie{}
	for _, c := range res.Cookies {
		got[c.Name] = c
	}
	want := map[string]string{"host_only": "value-one", "domain_wide": "value two=with stuff", "other": "value-three", "chip": "value-four"}
	for name, v := range want {
		c, ok := got[name]
		if !ok {
			t.Fatalf("cookie %s missing (have %d cookies)", name, len(res.Cookies))
		}
		val, ok := c.Value.Reveal()
		if c.State == ValuePlain {
			t.Logf("cookie %s stored unencrypted", name)
		}
		if !ok || val != v {
			t.Errorf("cookie %s: state %s, key %q, value matches: %v", name, c.State, c.DecryptedWith, val == v)
		}
	}
	h := got["host_only"]
	if !h.HostOnly() || !h.Secure || !h.HTTPOnly || h.SameSite != SameSiteLax || h.Session || h.Expires.Unix() != int64(exp) {
		t.Fatalf("host_only = %+v", h)
	}
	d := got["domain_wide"]
	if d.HostOnly() || d.Path != "/app" || d.SameSite != SameSiteStrict || d.Host != ".cookie.test" {
		t.Fatalf("domain_wide = %+v", d)
	}
	if c := got["chip"]; !c.Partitioned() || c.PartitionKey != "https://top.test" {
		t.Fatalf("chip = %+v", c)
	}
	for _, c := range res.Cookies {
		if c.State == ValueDecrypted {
			wantKey := "mock-keychain"
			if runtime.GOOS == "linux" {
				wantKey = "basic"
			}
			if c.DecryptedWith != wantKey {
				t.Fatalf("%s decrypted with %q, want %q", c.Name, c.DecryptedWith, wantKey)
			}
		}
	}
	f, err := ReadFile(ctx, res.Database, Options{Filter: Filter{Hosts: []string{"www.cookie.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Cookies) != 1 || f.Cookies[0].Name != "domain_wide" {
		t.Fatalf("filter www.cookie.test: %d cookies", len(f.Cookies))
	}
}
