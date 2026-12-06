package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/secretlog"
)

func TestIsHITLCommand(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"login", "work", "https://a.test"}, true},
		{[]string{"session", "pause", "a"}, true},
		{[]string{"session", "takeover", "a"}, true},
		{[]string{"session", "handback", "a"}, true},
		{[]string{"session", "resume", "a"}, true},
		{[]string{"session", "list"}, false},
		{[]string{"profile", "check", "p", "a.test"}, true},
		{[]string{"profile", "list"}, false},
		{[]string{"secret", "provide"}, true},
		{[]string{"secret", "log"}, true},
		{[]string{"secret", "request", "X"}, false},
		{[]string{"session"}, false},
	} {
		if got := isHITLCommand(c.args); got != c.want {
			t.Errorf("%q: %v", c.args, got)
		}
	}
}

func TestProvideBodyKeepsTheValueExact(t *testing.T) {
	for _, v := range []string{`plain`, `quo"te\back`, "tab\tnew\nline", "ünï—code", "\x01ctl"} {
		b := provideBody([]byte(v), []string{"a.test", "*.b.test"})
		var got struct {
			Value   string   `json:"value"`
			Domains []string `json:"domains"`
		}
		if err := json.Unmarshal(b, &got); err != nil || got.Value != v || len(got.Domains) != 2 {
			t.Errorf("%q -> %s (%v)", v, b, err)
		}
	}
}

func TestOneLineStripsControls(t *testing.T) {
	got := oneLine("a\x1b[2Jb\nc‮d", 100)
	if strings.ContainsAny(got, "\x1b\n‮") {
		t.Errorf("%q", got)
	}
	if got := oneLine(strings.Repeat("x", 20), 5); got != "xxxxx…" {
		t.Errorf("%q", got)
	}
}

// A provide never takes the value from its arguments, and never prints a stray argument back.
func TestSecretProvideRefusesAValueArgument(t *testing.T) {
	var out, errb bytes.Buffer
	if code := runSecretProvide([]string{"work", "ACME_PASS", "Planted-Value-1"}, nil, &out, &errb); code != hitlExitUsage {
		t.Fatalf("code %d", code)
	}
	if strings.Contains(out.String()+errb.String(), "Planted-Value-1") {
		t.Errorf("the stray argument was printed: %s", errb.String())
	}
}

// cookieDB writes a cookie database with one row per name for host into the profile.
func cookieDB(t *testing.T, store *profile.Store, name, host string, expires time.Time, cookies ...string) {
	t.Helper()
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 command not installed")
	}
	udd, err := store.UserDataDir(name)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(udd, "Default", "Network")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	sb.WriteString(`CREATE TABLE meta(key LONGVARCHAR NOT NULL UNIQUE PRIMARY KEY, value LONGVARCHAR);
INSERT INTO meta VALUES('version','23'),('last_compatible_version','23');
CREATE TABLE cookies(creation_utc INTEGER NOT NULL,host_key TEXT NOT NULL,top_frame_site_key TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,encrypted_value BLOB NOT NULL,path TEXT NOT NULL,expires_utc INTEGER NOT NULL,is_secure INTEGER NOT NULL,is_httponly INTEGER NOT NULL,last_access_utc INTEGER NOT NULL,has_expires INTEGER NOT NULL,is_persistent INTEGER NOT NULL,priority INTEGER NOT NULL,samesite INTEGER NOT NULL,source_scheme INTEGER NOT NULL,source_port INTEGER NOT NULL,last_update_utc INTEGER NOT NULL,source_type INTEGER NOT NULL,has_cross_site_ancestor INTEGER NOT NULL);
`)
	exp := expires.UnixMicro() + 11_644_473_600_000_000
	for i, c := range cookies {
		fmt.Fprintf(&sb, "INSERT INTO cookies VALUES(%d,'%s','','%s','Cookie-Value-%s',X'','/',%d,1,1,%d,1,1,1,2,2,443,%d,0,0);\n",
			13_300_000_000_000_000+i, host, c, c, exp, 13_300_000_000_000_001+i, 13_300_000_000_000_001+i)
	}
	cmd := exec.Command(sqlite, "-batch", filepath.Join(dir, "Cookies"))
	cmd.Stdin = strings.NewReader(sb.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
}

func TestProfileCheckCommand(t *testing.T) {
	d := testDirs(t)
	store, err := profile.Open(profile.Options{Root: filepath.Join(d.Data, "profiles")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("work", profile.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The profile keeps the site's sign-in cookie name: no guess is needed.
	if _, err := store.Create("kept", profile.CreateOptions{AuthCookies: map[string][]string{"acme.test": {"sid"}}}); err != nil {
		t.Fatal(err)
	}
	cookieDB(t, store, "work", ".acme.test", time.Now().Add(24*time.Hour), "sid", "pref")
	cookieDB(t, store, "kept", ".acme.test", time.Now().Add(24*time.Hour), "other")
	dirs := func() (config.Dirs, error) { return d, nil }
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runProfileCheck(args, dirs, &out, &errb)
		return code, out.String() + errb.String()
	}
	if code, out := run("work", "app.acme.test"); code != 0 || !strings.Contains(out, "probably live") {
		t.Errorf("heuristic: %d %s", code, out)
	}
	if code, out := run("work", "acme.test", "--cookie", "sid"); code != 0 || strings.Contains(out, "probably") {
		t.Errorf("named: %d %s", code, out)
	}
	if code, out := run("work", "acme.test", "--cookie", "sid,gone"); code != hitlExitNotSigned || !strings.Contains(out, "absent") {
		t.Errorf("missing: %d %s", code, out)
	}
	if code, out := run("kept", "acme.test"); code != hitlExitNotSigned || strings.Contains(out, "probably") || !strings.Contains(out, "sid") {
		t.Errorf("kept names: %d %s", code, out)
	}
	if code, out := run("work", "other.test", "--json"); code != hitlExitNotSigned || !strings.Contains(out, `"status": "absent"`) {
		t.Errorf("other site: %d %s", code, out)
	}
	if code, _ := run("work"); code != hitlExitUsage {
		t.Errorf("usage: %d", code)
	}
	b, err := store.Acquire("work", "a test session")
	if err != nil {
		t.Fatal(err)
	}
	if code, out := run("work", "acme.test"); code != hitlExitFailed || !strings.Contains(out, "PROFILE_IN_USE") {
		t.Errorf("in use: %d %s", code, out)
	}
	b.Release()
	for _, args := range [][]string{{"work", "acme.test"}, {"work", "acme.test", "--json"}} {
		if _, out := run(args...); strings.Contains(out, "Cookie-Value-") {
			t.Errorf("a cookie value was printed: %s", out)
		}
	}
}

func TestSecretLogCommand(t *testing.T) {
	d := testDirs(t)
	dirs := func() (config.Dirs, error) { return d, nil }
	var out, errb bytes.Buffer
	if code := runSecretLog(nil, dirs, &out, &errb); code != 0 || !strings.Contains(out.String(), "empty") {
		t.Fatalf("empty: %d %s %s", code, out.String(), errb.String())
	}
	l, err := secretlog.Open(d.Logs, secretlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Append(secretlog.Entry{Action: secretlog.ActionRequested, Name: "ACME_PASS", Session: "work", Site: "acme.test"})
	_ = l.Append(secretlog.Entry{Action: secretlog.ActionUsed, Name: "ACME_PASS", Session: "work", Site: "acme.test"})
	out.Reset()
	if code := runSecretLog([]string{"--limit", "1"}, dirs, &out, &errb); code != 0 ||
		!strings.Contains(out.String(), "used") || strings.Contains(out.String(), "requested") {
		t.Errorf("text: %d %s", code, out.String())
	}
	out.Reset()
	if code := runSecretLog([]string{"--json"}, dirs, &out, &errb); code != 0 || strings.Count(out.String(), "\n") != 2 ||
		!strings.Contains(out.String(), `"action":"requested"`) {
		t.Errorf("json: %d %s", code, out.String())
	}
}

func TestSplitBySite(t *testing.T) {
	// The service marks which requested sites are exactly the page's https origin; every other
	// one (a sibling host, a wildcard, plain http, another site) needs confirming.
	own, extra := splitBySite([]string{"app.test", "login.app.test", "*.app.test", "http://app.test", "evil.test"}, []string{"app.test"})
	if strings.Join(own, ",") != "app.test" || strings.Join(extra, ",") != "login.app.test,*.app.test,http://app.test,evil.test" {
		t.Errorf("own %v extra %v", own, extra)
	}
	// A session with no web page: every site needs confirming.
	if own, extra := splitBySite([]string{"app.test"}, nil); len(own) != 0 || len(extra) != 1 {
		t.Errorf("no page: own %v extra %v", own, extra)
	}
}

func TestOneLineStripsInvisibleFormatCharacters(t *testing.T) {
	for _, r := range []rune{0x200e, 0x200f, 0x061c, 0x200b, 0x200d, 0x2060, 0xfeff, 0x202e, 0x2066} {
		if got := oneLine("a"+string(r)+"b", 10); strings.ContainsRune(got, r) {
			t.Errorf("%U kept: %q", r, got)
		}
	}
}
