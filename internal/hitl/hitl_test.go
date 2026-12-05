package hitl

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

func TestParseAndMatchConditions(t *testing.T) {
	const login = "https://id.app.test/signin?next=%2F"
	tabs := []Tab{{URL: "about:blank"}, {URL: "https://app.test/home?x=1", Title: "Inbox (3)"}}
	cookies := []CookieName{{Name: "sid", Domain: ".app.test"}, {Name: "theme", Domain: "other.test"}}
	for _, c := range []struct {
		until string
		want  bool
		str   string
	}{
		{"url_contains:/home", true, "url_contains:/home"},
		{"url:/nowhere", false, "url_contains:/nowhere"},
		{`url_matches:^https://app\.test/h`, true, `url_matches:^https://app\.test/h`},
		{"title_contains:Inbox", true, "title_contains:Inbox"},
		{"title:Outbox", false, "title_contains:Outbox"},
		{"cookie:sid", true, "cookie:sid@app.test"},
		{"cookie:sid@www.app.test", true, "cookie:sid@app.test"},
		{"cookie:theme", false, "cookie:theme@app.test"},
		{"cookie:theme@other.test", true, "cookie:theme@other.test"},
		{"", true, "left the page id.app.test/signin"},
	} {
		cond, err := ParseUntil(c.until, login)
		if err != nil {
			t.Fatalf("%q: %v", c.until, err)
		}
		if got := cond.Match(tabs, cookies); got != c.want {
			t.Errorf("%q matched %v", c.until, got)
		}
		if cond.String() != c.str {
			t.Errorf("%q reads as %q, want %q", c.until, cond.String(), c.str)
		}
		if cond.NeedsCookies() != strings.HasPrefix(c.until, "cookie") {
			t.Errorf("%q NeedsCookies = %v", c.until, cond.NeedsCookies())
		}
	}
	left, _ := ParseUntil("", login)
	if left.Match([]Tab{{URL: "https://id.app.test/signin/?next=%2Fother"}}, nil) {
		t.Error("left the page while still on it (another query)")
	}
	if left.Match([]Tab{{URL: "about:blank"}}, nil) || left.Match(nil, nil) {
		t.Error("blank tabs count as having left the page")
	}
	for _, bad := range []string{"url_matches:(", "cookie:", "cookie:a b", "smell:x", "url_contains", "cookie:x@"} {
		if _, err := ParseUntil(bad, login); action.CodeOf(err) != CodeConditionInvalid {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
	if _, err := ParseUntil("cookie:sid", "not a url"); err == nil {
		t.Error("a cookie condition without a site was accepted")
	}
}

// cookieDB makes a kept profile whose cookie database holds rows (host, name, flags, expiry).
type row struct {
	host, name         string
	secure, httpOnly   bool
	persistent         bool
	expires            time.Time
	encrypted, private bool
}

func chromeTime(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMicro() + 11_644_473_600_000_000
}

func fixtureProfile(t *testing.T, store *profile.Store, name string, rows []row) {
	t.Helper()
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 command not installed")
	}
	if _, err := store.Create(name, profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if rows == nil {
		return
	}
	udd, err := store.UserDataDir(name)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(udd, "Default", "Network")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	var sb strings.Builder
	sb.WriteString(`CREATE TABLE meta(key LONGVARCHAR NOT NULL UNIQUE PRIMARY KEY, value LONGVARCHAR);
INSERT INTO meta VALUES('version','23'),('last_compatible_version','23');
CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,top_frame_site_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,encrypted_value BLOB NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL,is_persistent INTEGER NOT NULL,priority INTEGER NOT NULL,samesite INTEGER NOT NULL,source_scheme INTEGER NOT NULL,source_port INTEGER NOT NULL,last_update_utc INTEGER NOT NULL,source_type INTEGER NOT NULL,has_cross_site_ancestor INTEGER NOT NULL);
`)
	for i, r := range rows {
		value, enc := "Cookie-Value-"+r.name, "X''"
		if r.encrypted {
			// Ciphertext no key opens: a check never needs one.
			value, enc = "", "X'763130"+strings.Repeat("ab", 32)+"'"
		}
		fmt.Fprintf(&sb, "INSERT INTO cookies VALUES(%d,'%s','','%s','%s',%s,'/',%d,%d,%d,%d,%d,%d,1,2,2,443,%d,0,0);\n",
			13_300_000_000_000_000+i, r.host, r.name, value, enc, chromeTime(r.expires), b(r.secure), b(r.httpOnly),
			13_300_000_000_000_001+i, b(r.persistent), b(r.persistent), 13_300_000_000_000_001+i)
	}
	cmd := exec.Command(sqlite, "-batch", filepath.Join(dir, "Cookies"))
	cmd.Stdin = strings.NewReader(sb.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
}

func TestCheckProfile(t *testing.T) {
	store, err := profile.Open(profile.Options{Root: filepath.Join(t.TempDir(), "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	future, past := now.Add(30*24*time.Hour), now.Add(-time.Hour)
	fixtureProfile(t, store, "live", []row{
		{host: ".app.test", name: "sid", secure: true, httpOnly: true, persistent: true, expires: future, encrypted: true},
		{host: "app.test", name: "theme", persistent: true, expires: future},
		{host: ".app.test", name: "__cf_bm", secure: true, httpOnly: true, persistent: true, expires: future},
		{host: ".app.test", name: "old", secure: true, httpOnly: true, persistent: true, expires: past},
		{host: ".other.test", name: "sid", secure: true, httpOnly: true, persistent: true, expires: future},
	})
	fixtureProfile(t, store, "stale", []row{
		{host: ".app.test", name: "sid", secure: true, httpOnly: true, persistent: true, expires: past},
		{host: ".app.test", name: "__cf_bm", secure: true, httpOnly: true, persistent: true, expires: future},
	})
	fixtureProfile(t, store, "guest", []row{
		{host: ".app.test", name: "cf_clearance", secure: true, httpOnly: true, persistent: true, expires: future},
		{host: "app.test", name: "theme", persistent: true, expires: future},
	})
	fixtureProfile(t, store, "fresh", nil)
	fixtureProfile(t, store, "broken", []row{})
	udd, _ := store.UserDataDir("broken")
	if err := os.WriteFile(filepath.Join(udd, "Default", "Network", "Cookies"), []byte("this is not a database at all, not even close......."), 0o600); err != nil {
		t.Fatal(err)
	}

	check := func(name, site string, cookies ...string) CheckResult {
		t.Helper()
		r, err := CheckProfile(context.Background(), store, CheckOptions{Profile: name, Site: site, Cookies: cookies, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("%s %s: %v", name, site, err)
		}
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), "Cookie-Value") || strings.Contains(r.Summary(), "Cookie-Value") {
			t.Fatalf("a cookie value leaked: %s", b)
		}
		return r
	}
	for _, c := range []struct {
		r         CheckResult
		want      Status
		heuristic bool
		says      string
	}{
		{check("live", "www.app.test"), StatusLive, true, "probably live"},
		{check("live", "app.test", "sid"), StatusLive, false, ": live"},
		{check("live", "app.test", "sid", "old"), StatusExpired, false, "expired"},
		{check("live", "app.test", "sid", "nope"), StatusAbsent, false, "absent"},
		{check("stale", "app.test"), StatusExpired, true, "probably expired"},
		{check("guest", "app.test"), StatusAbsent, true, "absent"},
		{check("live", "third.test"), StatusAbsent, true, "absent"},
		{check("fresh", "app.test", "sid"), StatusAbsent, false, "no cookies yet"},
		{check("broken", "app.test"), StatusUnreadable, true, "damaged"},
	} {
		if c.r.Status != c.want || c.r.Heuristic != c.heuristic || !strings.Contains(c.r.Summary(), c.says) {
			t.Errorf("%s %s: %+v (%s)", c.r.Profile, c.r.Site, c.r, c.r.Summary())
		}
	}
	r := check("live", "app.test")
	if len(r.Cookies) != 1 || r.Cookies[0].Name != "sid" {
		t.Errorf("the heuristic counted %+v; only sid is a sign-in cookie", r.Cookies)
	}
	// A profile in use is refused, not read.
	b, err := store.Acquire("live", "session s_x")
	if err != nil {
		t.Fatal(err)
	}
	_, err = CheckProfile(context.Background(), store, CheckOptions{Profile: "live", Site: "app.test"})
	b.Release()
	if action.CodeOf(err) != profile.CodeInUse {
		t.Errorf("in use: %v", err)
	}
	if _, err := CheckProfile(context.Background(), store, CheckOptions{Profile: "live", Site: "not a host"}); action.CodeOf(err) != "INVALID_PARAMS" {
		t.Errorf("bad site: %v", err)
	}
	if _, err := CheckProfile(context.Background(), store, CheckOptions{Profile: "nobody", Site: "app.test"}); err == nil {
		t.Error("an unknown profile was checked")
	}
}
