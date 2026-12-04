package cookiestore

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Cookie table layouts the browser has used over the years, oldest first.
var cookieSchemas = []struct {
	version int
	sql     string
}{
	{9, `CREATE TABLE cookies (creation_utc INTEGER NOT NULL UNIQUE PRIMARY KEY,host_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,secure INTEGER NOT NULL,httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL, has_expires INTEGER NOT NULL DEFAULT 1, persistent INTEGER NOT NULL DEFAULT 1,priority INTEGER NOT NULL DEFAULT 1,encrypted_value BLOB DEFAULT '',firstpartyonly INTEGER NOT NULL DEFAULT 0)`},
	{10, `CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL DEFAULT 1,is_persistent INTEGER NOT NULL DEFAULT 1,priority INTEGER NOT NULL DEFAULT 1,encrypted_value BLOB DEFAULT '',samesite INTEGER NOT NULL DEFAULT -1,UNIQUE (host_key, name, path))`},
	{12, `CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL DEFAULT 1,is_persistent INTEGER NOT NULL DEFAULT 1,priority INTEGER NOT NULL DEFAULT 1,encrypted_value BLOB DEFAULT '',samesite INTEGER NOT NULL DEFAULT -1,source_scheme INTEGER NOT NULL DEFAULT 0,UNIQUE (host_key, name, path))`},
	{16, `CREATE TABLE cookies(creation_utc INTEGER NOT NULL,top_frame_site_key TEXT NOT NULL,host_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,encrypted_value BLOB DEFAULT '',path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL DEFAULT 1,is_persistent INTEGER NOT NULL DEFAULT 1,priority INTEGER NOT NULL DEFAULT 1,samesite INTEGER NOT NULL DEFAULT -1,source_scheme INTEGER NOT NULL DEFAULT 0,source_port INTEGER NOT NULL DEFAULT -1,is_same_party INTEGER NOT NULL DEFAULT 0,UNIQUE (top_frame_site_key, host_key, name, path))`},
	{21, `CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,top_frame_site_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,encrypted_value BLOB NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL,is_persistent INTEGER NOT NULL,priority INTEGER NOT NULL,samesite INTEGER NOT NULL,source_scheme INTEGER NOT NULL,source_port INTEGER NOT NULL,last_update_utc INTEGER NOT NULL)`},
	{23, `CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,top_frame_site_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,encrypted_value BLOB NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL,is_persistent INTEGER NOT NULL,priority INTEGER NOT NULL,samesite INTEGER NOT NULL,source_scheme INTEGER NOT NULL,source_port INTEGER NOT NULL,last_update_utc INTEGER NOT NULL,source_type INTEGER NOT NULL,has_cross_site_ancestor INTEGER NOT NULL)`},
	{24, `CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,top_frame_site_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,encrypted_value BLOB NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL,is_persistent INTEGER NOT NULL,priority INTEGER NOT NULL,samesite INTEGER NOT NULL,source_scheme INTEGER NOT NULL,source_port INTEGER NOT NULL,last_update_utc INTEGER NOT NULL,source_type INTEGER NOT NULL,has_cross_site_ancestor INTEGER NOT NULL)`},
}

const metaSQL = `CREATE TABLE meta(key LONGVARCHAR NOT NULL UNIQUE PRIMARY KEY, value LONGVARCHAR)`

// tc is a cookie to put in a test database.
type tc struct {
	host, name, value, path string
	enc                     []byte // encrypted_value; value is then ""
	expires                 time.Time
	secure, httpOnly        bool
	sameSite                int64
	topFrame                string
	crossSite               bool
}

func toChrome(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMicro() + chromeEpochOffset*1_000_000
}

// cookieRow lays out c in the column order of schema sql.
func cookieRow(t testing.TB, sql string, c tc, created int64) []any {
	t.Helper()
	td, ok := parseCreateTable(sql)
	if !ok {
		t.Fatalf("bad schema %s", sql)
	}
	var row []any
	for _, col := range td.columns {
		var v any
		switch col.name {
		case "creation_utc":
			v = created
			if col.rowid {
				v = nil
			}
		case "host_key":
			v = c.host
		case "top_frame_site_key":
			v = c.topFrame
		case "name":
			v = c.name
		case "value":
			v = c.value
		case "encrypted_value":
			if c.enc != nil {
				v = c.enc
			} else {
				v = []byte{}
			}
		case "path":
			v = c.path
		case "expires_utc":
			v = toChrome(c.expires)
		case "secure", "is_secure":
			v = c.secure
		case "httponly", "is_httponly":
			v = c.httpOnly
		case "has_expires", "persistent", "is_persistent":
			v = !c.expires.IsZero()
		case "samesite", "firstpartyonly":
			v = c.sameSite
		case "priority":
			v = int64(1)
		case "source_scheme":
			v = int64(2)
		case "source_port":
			v = int64(443)
		case "last_access_utc", "last_update_utc":
			v = created + 1
		case "has_cross_site_ancestor":
			v = c.crossSite
		default:
			v = int64(0)
		}
		row = append(row, v)
	}
	return row
}

// writeProfile writes a profile directory holding a cookie database and
// returns the user data directory.
func writeProfile(t testing.TB, version int, sql string, cookies []tc, o wOpts, network bool) string {
	t.Helper()
	udd := t.TempDir()
	dir := filepath.Join(udd, "Default")
	if network {
		dir = filepath.Join(dir, "Network")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var rows [][]any
	var ids []int64
	base := toChrome(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	for i, c := range cookies {
		rows = append(rows, cookieRow(t, sql, c, base+int64(i)))
		ids = append(ids, base+int64(i))
	}
	tbl := wTable{name: "cookies", sql: sql, rows: rows}
	if td, _ := parseCreateTable(sql); td.columns[0].rowid {
		tbl.rowids = ids
	}
	img := buildDB(t, o,
		wTable{name: "meta", sql: metaSQL, rows: [][]any{{"mmap_status", "-1"}, {"version", fmt.Sprint(version)}, {"last_compatible_version", fmt.Sprint(version)}}, index: true},
		tbl)
	if err := os.WriteFile(filepath.Join(dir, "Cookies"), img, 0o600); err != nil {
		t.Fatal(err)
	}
	return udd
}

func deriveKey(password string, iters int) []byte {
	return deriveKeySalt(password, iters, "saltysalt")
}

func deriveKeySalt(password string, iters int, salt string) []byte {
	k, err := pbkdf2.Key(sha1.New, password, []byte(salt), iters, 16)
	if err != nil {
		panic(err)
	}
	return k
}

// encryptValue encrypts value as the browser does for host.
func encryptValue(prefix, password string, iters int, host, value string, hashPrefix bool) []byte {
	return encryptValueSalt(prefix, password, iters, "saltysalt", host, value, hashPrefix)
}

func encryptValueSalt(prefix, password string, iters int, salt, host, value string, hashPrefix bool) []byte {
	pt := []byte(value)
	if hashPrefix {
		sum := sha256.Sum256([]byte(host))
		pt = append(sum[:], pt...)
	}
	return append([]byte(prefix), cbcEncrypt(deriveKeySalt(password, iters, salt), pt)...)
}

var future = time.Date(2099, 6, 1, 12, 0, 0, 0, time.UTC)

func TestSchemaVersions(t *testing.T) {
	for _, s := range cookieSchemas {
		for _, network := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d-network%v", s.version, network), func(t *testing.T) {
				hash := s.version >= 24
				cookies := []tc{
					{host: ".example.com", name: "sid", value: "plain-sid", path: "/", expires: future, secure: true, httpOnly: true, sameSite: 1},
					{host: "www.example.com", name: "enc", enc: encryptValue("v10", MockKeychainPassword, 1003, "www.example.com", "secret-value-1", hash), path: "/app", sameSite: 2},
					{host: "other.test", name: "x", value: "y", path: "/", expires: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)},
				}
				if s.version >= 16 {
					cookies = append(cookies, tc{host: "embed.test", name: "chip", value: "c", path: "/", expires: future, topFrame: "https://top.test", crossSite: true, sameSite: 0})
				}
				udd := writeProfile(t, s.version, s.sql, cookies, wOpts{}, network)
				res, err := Read(t.Context(), Options{UserDataDir: udd, Keys: DefaultKeys("darwin", KeychainMock, BrandChrome)[:1], Values: true})
				if err != nil {
					t.Fatal(err)
				}
				if res.Version != s.version {
					t.Fatalf("version %d", res.Version)
				}
				if res.Expired != 1 || res.Undecryptable != 0 || res.Rows != len(cookies) {
					t.Fatalf("rows %d expired %d undecryptable %d", res.Rows, res.Expired, res.Undecryptable)
				}
				byName := map[string]Cookie{}
				for _, c := range res.Cookies {
					byName[c.Name] = c
				}
				sid := byName["sid"]
				if v, _ := sid.Value.Reveal(); v != "plain-sid" || sid.State != ValuePlain || !sid.Secure || !sid.HTTPOnly || sid.HostOnly() ||
					!sid.Expires.Equal(future) || sid.Session || !sid.Persistent || sid.SameSite != SameSiteLax || sid.Path != "/" {
					t.Fatalf("sid = %+v", sid)
				}
				if !sid.Created.Equal(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)) {
					t.Fatalf("created = %v", sid.Created)
				}
				enc := byName["enc"]
				if v, _ := enc.Value.Reveal(); v != "secret-value-1" || enc.State != ValueDecrypted || enc.DecryptedWith != "mock-keychain" ||
					!enc.Session || !enc.HostOnly() || enc.SameSite != SameSiteStrict {
					t.Fatalf("enc = %+v", enc)
				}
				if s.version >= 16 {
					chip := byName["chip"]
					if !chip.Partitioned() || chip.PartitionKey != "https://top.test" || chip.SameSite != SameSiteNone {
						t.Fatalf("chip = %+v", chip)
					}
					if chip.CrossSiteAncestor != (s.version >= 23) {
						t.Fatalf("chip cross-site = %v", chip.CrossSiteAncestor)
					}
				}
				if s.version >= 12 && sid.SourceScheme != "secure" {
					t.Fatalf("source scheme %q", sid.SourceScheme)
				}
			})
		}
	}
}

// TestOldSameSiteZero: before version 11, 0 meant no attribute.
func TestOldSameSiteZero(t *testing.T) {
	udd := writeProfile(t, 9, cookieSchemas[0].sql, []tc{{host: "a.test", name: "n", value: "v", path: "/", sameSite: 0}}, wOpts{}, false)
	res, err := Read(t.Context(), Options{UserDataDir: udd})
	if err != nil {
		t.Fatal(err)
	}
	if res.Cookies[0].SameSite != SameSiteUnspecified {
		t.Fatalf("samesite %q", res.Cookies[0].SameSite)
	}
}

// TestAddedColumns reads rows written before ALTER TABLE ADD COLUMN: the
// record is shorter than the table and the defaults apply.
func TestAddedColumns(t *testing.T) {
	sql := `CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL, samesite INTEGER NOT NULL DEFAULT 2, source_scheme INTEGER NOT NULL DEFAULT 1, top_frame_site_key TEXT NOT NULL DEFAULT '')`
	for _, enc := range []int{encUTF8, encUTF16LE, encUTF16BE} {
		udd := t.TempDir()
		os.MkdirAll(filepath.Join(udd, "Default"), 0o700)
		img := buildDB(t, wOpts{enc: enc}, wTable{name: "cookies", sql: sql, rows: [][]any{{int64(5), "old.test", "n", "v", "/", int64(0), true, false, int64(0)}}})
		os.WriteFile(filepath.Join(udd, "Default", "Cookies"), img, 0o600)
		res, err := Read(t.Context(), Options{UserDataDir: udd, Values: true})
		if err != nil {
			t.Fatal(err)
		}
		c := res.Cookies[0]
		if c.SameSite != SameSiteStrict || c.SourceScheme != "non-secure" || c.Partitioned() || c.Host != "old.test" || !c.Secure {
			t.Fatalf("enc %d: %+v", enc, c)
		}
	}
}

func TestEncryptionVariants(t *testing.T) {
	sql := cookieSchemas[len(cookieSchemas)-1].sql
	cases := []struct {
		name     string
		version  int
		prefix   string
		password string
		iters    int
		salt     string
		keys     []Key
		wantKey  string
	}{
		{"mac-mock", 24, "v10", MockKeychainPassword, 1003, "", DefaultKeys("darwin", KeychainMock, BrandChrome), "mock-keychain"},
		{"mac-mock-custom-dir", 24, "v11", MockKeychainPassword, 1003, "pepper", DefaultKeys("darwin", KeychainMock, BrandChrome), "mock-keychain"},
		{"mac-real-custom-dir", 24, "v11", "Kx9vPq2RANDOMbase64==", 1003, "pepper",
			[]Key{{Name: "keychain", Prefix: "v11", Iterations: 1003, Salt: MacCustomDirSalt, Password: memoPassword(func(context.Context) ([]byte, error) { return []byte("Kx9vPq2RANDOMbase64=="), nil })}}, "keychain"},
		{"mac-real", 24, "v10", "Kx9vPq2RANDOMbase64==", 1003, "",
			[]Key{StaticKey("mock-keychain", "v10", 1003, []byte(MockKeychainPassword)), StaticKey("keychain", "v10", 1003, []byte("Kx9vPq2RANDOMbase64=="))}, "keychain"},
		{"mac-real-old", 21, "v10", "Kx9vPq2RANDOMbase64==", 1003, "",
			[]Key{StaticKey("mock-keychain", "v10", 1003, []byte(MockKeychainPassword)), StaticKey("keychain", "v10", 1003, []byte("Kx9vPq2RANDOMbase64=="))}, "keychain"},
		{"linux-basic", 24, "v10", BasicPassword, 1, "", DefaultKeys("linux", KeychainMock, BrandChrome)[:1], "basic"},
		{"linux-basic-old", 18, "v10", BasicPassword, 1, "", DefaultKeys("linux", KeychainMock, BrandChrome)[:1], "basic"},
		{"linux-keyring", 24, "v11", "ring-password", 1, "",
			[]Key{StaticKey("basic", "v10", 1, []byte(BasicPassword)), StaticKey("keyring", "v11", 1, []byte("ring-password")), StaticKey("empty", "v11", 1, nil)}, "keyring"},
		{"linux-empty", 24, "v11", "", 1, "",
			[]Key{StaticKey("basic", "v10", 1, []byte(BasicPassword)), StaticKey("empty", "v11", 1, nil)}, "empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hash := c.version >= 24
			var cookies []tc
			for i := 0; i < 20; i++ {
				host := fmt.Sprintf("h%d.example.org", i)
				val := strings.Repeat(fmt.Sprintf("val%d;", i), i%5+1)
				salt := c.salt
				if salt == "" {
					salt = "saltysalt"
				}
				cookies = append(cookies, tc{host: host, name: "c", path: "/", expires: future, enc: encryptValueSalt(c.prefix, c.password, c.iters, salt, host, val, hash)})
			}
			s := cookieSchemas[len(cookieSchemas)-1]
			s.sql = sql
			udd := writeProfile(t, c.version, s.sql, cookies, wOpts{}, true)
			res, err := Read(t.Context(), Options{UserDataDir: udd, Keys: c.keys, Values: true})
			if err != nil {
				t.Fatal(err)
			}
			if res.Undecryptable != 0 || len(res.Cookies) != 20 {
				t.Fatalf("undecryptable %d of %d", res.Undecryptable, len(res.Cookies))
			}
			for i, ck := range res.Cookies {
				want := strings.Repeat(fmt.Sprintf("val%d;", i), i%5+1)
				if v, _ := ck.Value.Reveal(); v != want || ck.DecryptedWith != c.wantKey {
					t.Fatalf("cookie %d: key %q state %s", i, ck.DecryptedWith, ck.State)
				}
			}
			// Without Values the state is checked but nothing is kept.
			res, err = Read(t.Context(), Options{UserDataDir: udd, Keys: c.keys})
			if err != nil {
				t.Fatal(err)
			}
			for _, ck := range res.Cookies {
				if ck.Value.Present() || ck.State != ValueDecrypted {
					t.Fatalf("value kept without Values: %s", ck.State)
				}
			}
			// Without keys nothing is decrypted.
			res, err = Read(t.Context(), Options{UserDataDir: udd, Values: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, ck := range res.Cookies {
				if ck.Value.Present() || ck.State != ValueEncrypted {
					t.Fatalf("no keys: %s", ck.State)
				}
			}
		})
	}
}

func TestWrongKeyAndLazyKeys(t *testing.T) {
	s := cookieSchemas[len(cookieSchemas)-1]
	udd := writeProfile(t, 24, s.sql, []tc{
		{host: "a.test", name: "n", path: "/", enc: encryptValue("v10", "right", 1003, "a.test", "v", true)},
		{host: "b.test", name: "n", path: "/", enc: append([]byte("v10"), make([]byte, 32)...)},
		{host: "d.test", name: "n", path: "/", enc: []byte("v10short")},
		{host: "c.test", name: "n", path: "/", enc: append([]byte("v20"), make([]byte, 32)...)},
	}, wOpts{}, false)
	asked := 0
	prompt := Key{Name: "prompting", Prefix: "v10", Iterations: 1003, Password: func(context.Context) ([]byte, error) {
		asked++
		return nil, errors.New("denied by the person")
	}}
	res, err := Read(t.Context(), Options{UserDataDir: udd, Keys: []Key{StaticKey("wrong", "v10", 1003, []byte("nope")), prompt}, Values: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Undecryptable != 4 || asked != 1 {
		t.Fatalf("undecryptable %d, asked %d", res.Undecryptable, asked)
	}
	if !strings.Contains(res.KeyErrors["prompting"], "denied") {
		t.Fatalf("key errors %v", res.KeyErrors)
	}
	// A key that works first means later ones are never asked.
	asked = 0
	res, err = Read(t.Context(), Options{UserDataDir: udd, Keys: []Key{StaticKey("right", "v10", 1003, []byte("right")), prompt}, Values: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Undecryptable != 3 || res.Cookies[0].DecryptedWith != "right" {
		t.Fatalf("undecryptable %d, %+v", res.Undecryptable, res.Cookies[0])
	}
	// The row the first key cannot decrypt asks the next key, once.
	if asked != 1 {
		t.Fatalf("asked %d", asked)
	}
	// A key whose value has a hash prefix for another host is rejected.
	udd = writeProfile(t, 24, s.sql, []tc{{host: "a.test", name: "n", path: "/", enc: encryptValue("v10", "k", 1003, "evil.test", "v", true)}}, wOpts{}, false)
	res, err = Read(t.Context(), Options{UserDataDir: udd, Keys: []Key{StaticKey("k", "v10", 1003, []byte("k"))}, Values: true})
	if err != nil || res.Undecryptable != 1 {
		t.Fatalf("hash mismatch accepted: %v %+v", err, res)
	}
}

func TestFilters(t *testing.T) {
	s := cookieSchemas[len(cookieSchemas)-1]
	cookies := []tc{
		{host: ".example.co.uk", name: "a", value: "1", path: "/", expires: future},
		{host: "www.example.co.uk", name: "b", value: "1", path: "/", expires: future},
		{host: "shop.example.co.uk", name: "c", value: "1", path: "/", expires: future},
		{host: "example.co.uk", name: "d", value: "1", path: "/", expires: future},
		{host: "notexample.co.uk", name: "e", value: "1", path: "/", expires: future},
		{host: ".co.uk", name: "f", value: "1", path: "/", expires: future},
		{host: "x.test", name: "g", value: "1", path: "/", expires: future, topFrame: "https://y.test"},
		{host: "x.test", name: "old", value: "1", path: "/", expires: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	udd := writeProfile(t, 24, s.sql, cookies, wOpts{}, false)
	names := func(f Filter) string {
		res, err := Read(t.Context(), Options{UserDataDir: udd, Filter: f})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range res.Cookies {
			out = append(out, c.Name)
		}
		return strings.Join(out, ",")
	}
	for _, c := range []struct {
		f    Filter
		want string
	}{
		{Filter{}, "a,b,c,d,e,f,g"},
		{Filter{Hosts: []string{"www.example.co.uk"}}, "a,b,f"},
		{Filter{Hosts: []string{"example.co.uk"}}, "a,b,c,d,f"},
		{Filter{Hosts: []string{"www.example.co.uk"}, Site: true}, "a,b,c,d,f"},
		{Filter{Hosts: []string{"WWW.Example.CO.UK."}, Names: []string{"b", "z"}}, "b"},
		{Filter{ExcludePartitioned: true, Hosts: []string{"x.test"}}, ""},
		{Filter{IncludeExpired: true, Hosts: []string{"x.test"}}, "g,old"},
	} {
		if got := names(c.f); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.f, got, c.want)
		}
	}
}

func TestHostApplies(t *testing.T) {
	for _, c := range []struct {
		host, d string
		want    bool
	}{
		{"example.com", "example.com", true},
		{".example.com", "www.example.com", true}, // parent domain cookie sent to the subdomain
		{"example.com", "www.example.com", false}, // host-only parent cookie is not sent
		{"www.example.com", "example.com", true},  // a subdomain's cookie concerns the site
		{"a.example.com", "b.example.com", false}, // siblings
		{"notexample.com", "example.com", false},  // look-alike
		{".example.com", "notexample.com", false}, // look-alike the other way
		{".EXAMPLE.com", "Example.COM.", true},    // case and trailing dot
		{"", "example.com", false},
	} {
		if got := HostApplies(c.host, c.d); got != c.want {
			t.Errorf("HostApplies(%q, %q) = %v", c.host, c.d, got)
		}
	}
	for in, want := range map[string]string{"www.a.b.example.co.uk": "example.co.uk", "WWW.App.Test.": "app.test", "127.0.0.1": "127.0.0.1", "localhost": "localhost", "co.uk": "co.uk"} {
		if got := Registrable(in); got != want {
			t.Errorf("Registrable(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProfilePaths(t *testing.T) {
	udd := writeProfile(t, 24, cookieSchemas[len(cookieSchemas)-1].sql, []tc{{host: "a.test", name: "n", value: "v", path: "/"}}, wOpts{}, true)
	for _, o := range []Options{{UserDataDir: udd}, {UserDataDir: udd, Profile: "Default"}, {ProfileDir: filepath.Join(udd, "Default")}} {
		res, err := Read(t.Context(), o)
		if err != nil || len(res.Cookies) != 1 || res.Database != filepath.Join(udd, "Default", "Network", "Cookies") {
			t.Fatalf("%+v: %v %+v", o, err, res)
		}
	}
	if _, err := Read(t.Context(), Options{UserDataDir: udd, Profile: "../x"}); err == nil {
		t.Fatal("bad profile name accepted")
	}
	if _, err := Read(t.Context(), Options{UserDataDir: udd, Profile: "Profile 2"}); !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("missing profile: %v", err)
	}
	if _, err := Read(t.Context(), Options{}); err == nil {
		t.Fatal("no profile accepted")
	}
}

func TestUnsupportedTables(t *testing.T) {
	p := filepath.Join(t.TempDir(), "Cookies")
	img := buildDB(t, wOpts{}, wTable{name: "other", sql: "CREATE TABLE other(a)", rows: [][]any{{1}}})
	os.WriteFile(p, img, 0o600)
	if _, err := ReadFile(t.Context(), p, Options{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	img = buildDB(t, wOpts{}, wTable{name: "cookies", sql: "CREATE TABLE cookies(a, b)", rows: [][]any{{1, 2}}})
	os.WriteFile(p, img, 0o600)
	if _, err := ReadFile(t.Context(), p, Options{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	os.WriteFile(p, []byte("not a database at all, just some text that is long enough to have a header......................................"), 0o600)
	if _, err := ReadFile(t.Context(), p, Options{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
}

func TestParseCreateTable(t *testing.T) {
	td, ok := parseCreateTable(`CREATE TABLE "x" ( [a b] INTEGER PRIMARY KEY, "c""d" TEXT DEFAULT 'it''s', e DECIMAL(10, 2) NOT NULL DEFAULT -3.5, -- comment, f
	/* g, */ f, CONSTRAINT pk UNIQUE (a, f), CHECK (e > 0))`)
	if !ok {
		t.Fatal("not parsed")
	}
	var names []string
	for _, c := range td.columns {
		names = append(names, c.name)
	}
	if strings.Join(names, "|") != `a b|c"d|e|f` {
		t.Fatalf("columns %q", names)
	}
	if !td.columns[0].rowid || td.columns[1].rowid {
		t.Fatal("rowid alias")
	}
	if d := td.columns[1].def; d == nil || string(d.b) != "it's" {
		t.Fatalf("text default %+v", d)
	}
	if d := td.columns[2].def; d == nil || d.kind != kindFloat || d.f != -3.5 {
		t.Fatalf("float default %+v", d)
	}
	for sql, alias := range map[string]bool{
		"CREATE TABLE t(a INTEGER PRIMARY KEY DESC)":            false,
		"CREATE TABLE t(a INT PRIMARY KEY)":                     false,
		"CREATE TABLE t(a integer not null unique primary key)": true,
		"CREATE TABLE t(a INTEGER PRIMARY KEY) WITHOUT ROWID":   false,
	} {
		td, ok := parseCreateTable(sql)
		if !ok || td.columns[0].rowid != alias {
			t.Errorf("%s: alias = %v", sql, !alias)
		}
	}
}
