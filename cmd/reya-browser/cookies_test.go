package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/cookiestore"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

const cookieSecret = "Cookie-Value-Secret-4471"

// encryptCookie encrypts a value the way the browser does with a v10 key.
func encryptCookie(t *testing.T, password, value string) string {
	t.Helper()
	key, err := pbkdf2.Key(sha1.New, password, []byte("saltysalt"), 1, 16)
	if err != nil {
		t.Fatal(err)
	}
	pt := []byte(value)
	pad := aes.BlockSize - len(pt)%aes.BlockSize
	pt = append(pt, bytes.Repeat([]byte{byte(pad)}, pad)...)
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(pt))
	cipher.NewCBCEncrypter(blk, bytes.Repeat([]byte{' '}, aes.BlockSize)).CryptBlocks(out, pt)
	return "X'" + hex.EncodeToString(append([]byte("v10"), out...)) + "'"
}

// cookieFixture makes a kept profile whose cookie database (schema 23) holds an encrypted
// cookie, a plain one, one for another site, one no key decrypts and one with both kinds of
// value.
func cookieFixture(t *testing.T, dirs config.Dirs, name string) {
	t.Helper()
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 command not installed")
	}
	store, err := profile.Open(profile.Options{Root: filepath.Join(dirs.Data, "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(name, profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	udd, err := store.UserDataDir(name)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(udd, "Default", "Network")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const far = 13_500_000_000_000_000 // 2028 in the browser's epoch
	row := func(i int, host, name, value, enc string) string {
		return fmt.Sprintf("INSERT INTO cookies VALUES(%d,'%s','','%s','%s',%s,'/',%d,1,1,%d,1,1,1,1,2,443,%d,0,0);\n",
			13_300_000_000_000_000+i, host, name, value, enc, far, 13_300_000_000_000_001+i, 13_300_000_000_000_001+i)
	}
	script := `CREATE TABLE meta(key LONGVARCHAR NOT NULL UNIQUE PRIMARY KEY, value LONGVARCHAR);
INSERT INTO meta VALUES('version','23'),('last_compatible_version','23');
CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,top_frame_site_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,encrypted_value BLOB NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL,is_persistent INTEGER NOT NULL,priority INTEGER NOT NULL,samesite INTEGER NOT NULL,source_scheme INTEGER NOT NULL,source_port INTEGER NOT NULL,last_update_utc INTEGER NOT NULL,source_type INTEGER NOT NULL,has_cross_site_ancestor INTEGER NOT NULL);
` + row(1, ".app.test", "sid", "", encryptCookie(t, "test-pw", cookieSecret)) +
		row(2, "app.test", "theme", "dark-theme-value", "X''") +
		row(3, ".other.test", "track", "other-value", "X''") +
		row(4, "www.app.test", "lost", "", encryptCookie(t, "another-pw", "never-seen")) +
		row(5, "app.test", "both", "plain-half", encryptCookie(t, "test-pw", "enc-half"))
	cmd := exec.Command(sqlite, "-batch", filepath.Join(dir, "Cookies"))
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
}

// profile cookies exports a kept profile's cookies: no value is read without --values, values
// and the counts of what could not be read with it, filtered by site and name, and nothing at
// all while a session holds the profile.
func TestProfileCookiesExport(t *testing.T) {
	dirs := testDirs(t)
	cookieFixture(t, dirs, "shop")
	var asked []cookiestore.KeychainMode
	env := cookiesEnv{
		dirs: func() (config.Dirs, error) { return dirs, nil },
		keys: func(mode cookiestore.KeychainMode) []cookiestore.Key {
			asked = append(asked, mode)
			return []cookiestore.Key{cookiestore.StaticKey("test", "v10", 1, []byte("test-pw"))}
		},
	}
	run := func(want int, args ...string) (string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		if code := runCookies(args, env, &out, &errb); code != want {
			t.Fatalf("profile cookies %v: exit %d, want %d\n%s%s", args, code, want, out.String(), errb.String())
		}
		return out.String(), errb.String()
	}

	out, summary := run(0, "shop")
	if len(asked) != 0 {
		t.Error("a key source was asked for although no value was wanted")
	}
	for _, v := range []string{cookieSecret, "dark-theme-value", "other-value", "plain-half"} {
		if strings.Contains(out+summary, v) {
			t.Errorf("a cookie value shows without --values: %q\n%s", v, out)
		}
	}
	if !strings.Contains(out, `"sid"`) || !strings.Contains(out, `"track"`) || !strings.Contains(summary, "values not read") {
		t.Errorf("export without values:\n%s\n%s", out, summary)
	}

	out, summary = run(0, "shop", "--site", "www.app.test", "--values", "--format", "netscape")
	if len(asked) != 1 || asked[0] != cookiestore.KeychainMock {
		t.Errorf("keychain modes asked: %v (profiles launch with the mock keychain)", asked)
	}
	if !strings.Contains(out, cookieSecret) || !strings.Contains(out, "dark-theme-value") || strings.Contains(out, "other-value") {
		t.Errorf("netscape export:\n%s", out)
	}
	if !strings.Contains(summary, "1 undecryptable") || !strings.Contains(summary, "1 conflicting") || strings.Contains(summary, cookieSecret) {
		t.Errorf("summary: %s", summary)
	}

	out, _ = run(0, "--name", "theme", "--values", "shop")
	if !strings.Contains(out, "dark-theme-value") || strings.Contains(out, cookieSecret) {
		t.Errorf("name filter:\n%s", out)
	}

	run(2, "shop", "--format", "netscape")
	run(2, "shop", "--format", "xml")
	run(2)
	run(1, "no-such-profile")

	// A session holds the profile: nothing is read.
	store, err := profile.Open(profile.Options{Root: filepath.Join(dirs.Data, "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.Acquire("shop", "s_test")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	if out, msg := run(1, "shop", "--values"); out != "" || !strings.Contains(msg, "in use") {
		t.Errorf("profile in use:\n%s%s", out, msg)
	}
}

// The keys follow how profiles are launched: the fixed password of the mock keychain (macOS) or
// the basic store (Linux) first, the OS store first only for a profile using it.
func TestProfileKeysFollowLaunchMode(t *testing.T) {
	for _, c := range []struct {
		goos  string
		mode  cookiestore.KeychainMode
		first string
	}{
		{"darwin", cookiestore.KeychainMock, "mock-keychain"},
		{"darwin", cookiestore.KeychainReal, "keychain"},
		{"linux", cookiestore.KeychainMock, "basic"},
		{"linux", cookiestore.KeychainReal, "keyring"},
	} {
		keys := profileKeys(c.goos, c.mode)
		if len(keys) == 0 || keys[0].Name != c.first {
			t.Errorf("%s %s: first key %v", c.goos, c.mode, keys)
		}
	}
}
