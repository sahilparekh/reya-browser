package cookiestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Chrome on Windows keeps no SingletonLock symbolic link; it holds a lockfile open instead")
	}
	s := cookieSchemas[len(cookieSchemas)-1]
	udd := writeProfile(t, 24, s.sql, []tc{{host: "a.test", name: "n", value: "v", path: "/"}}, wOpts{}, false)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(udd, "SingletonLock")
	setLock := func(target string) {
		os.Remove(lock)
		if err := os.Symlink(target, lock); err != nil {
			t.Fatal(err)
		}
	}
	// Held by a live process (this test).
	setLock(fmt.Sprintf("%s-%d", host, os.Getpid()))
	if _, err := Read(t.Context(), Options{UserDataDir: udd}); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("live lock: err = %v", err)
	}
	if _, err := Read(t.Context(), Options{ProfileDir: filepath.Join(udd, "Default")}); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("live lock via profile dir: err = %v", err)
	}
	// Another host's lock cannot be checked: it counts.
	setLock("some-other-host-12345")
	if _, err := Read(t.Context(), Options{UserDataDir: udd}); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("other host: err = %v", err)
	}
	setLock("garbage")
	if _, err := Read(t.Context(), Options{UserDataDir: udd}); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("garbage lock: err = %v", err)
	}
	// A stale lock (the process has exited) does not count.
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	setLock(fmt.Sprintf("%s-%d", host, cmd.Process.Pid))
	if _, err := Read(t.Context(), Options{UserDataDir: udd}); err != nil {
		t.Fatalf("stale lock: %v", err)
	}
	os.Remove(lock)
	// The caller's own check.
	_, err = Read(t.Context(), Options{UserDataDir: udd, InUse: func() error { return errors.New("leased by session s1") }})
	if !errors.Is(err, ErrProfileInUse) || !strings.Contains(err.Error(), "s1") {
		t.Fatalf("caller check: err = %v", err)
	}
	// A plain file named like the lock counts too.
	os.WriteFile(lock, nil, 0o600)
	if _, err := Read(t.Context(), Options{UserDataDir: udd}); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("lock file: err = %v", err)
	}
}

func TestSameHost(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"mac", "MAC", true}, {"mac.local", "mac", true}, {"mac.local", "mac.lan", false}, {"a", "b", false}} {
		if sameHost(c.a, c.b) != c.want {
			t.Errorf("sameHost(%q, %q) != %v", c.a, c.b, c.want)
		}
	}
}

const secretMarker = "SUPERSECRET-cookie-value-42"

func secretCookies(t *testing.T) []Cookie {
	s := cookieSchemas[len(cookieSchemas)-1]
	udd := writeProfile(t, 24, s.sql, []tc{
		{host: ".a.test", name: "plain", value: secretMarker, path: "/", expires: future, httpOnly: true, secure: true, sameSite: 2},
		{host: "b.test", name: "enc", enc: encryptValue("v10", "pw", 1003, "b.test", secretMarker, true), path: "/p", sameSite: 0},
		{host: "c.test", name: "part", value: secretMarker, path: "/", expires: future, topFrame: "https://top.test"},
	}, wOpts{}, false)
	res, err := Read(t.Context(), Options{UserDataDir: udd, Keys: []Key{StaticKey("k", "v10", 1003, []byte("pw"))}, Values: true})
	if err != nil {
		t.Fatal(err)
	}
	return res.Cookies
}

// TestValuesNeverPrinted: a revealed value still never shows in fmt, slog
// or JSON output of the cookie or the result.
func TestValuesNeverPrinted(t *testing.T) {
	cookies := secretCookies(t)
	if v, ok := cookies[1].Value.Reveal(); !ok || v != secretMarker {
		t.Fatal("value not revealed")
	}
	var buf bytes.Buffer
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		fmt.Fprintf(&buf, verb+"\n", cookies)
		fmt.Fprintf(&buf, verb+"\n", cookies[0].Value)
		fmt.Fprintf(&buf, verb+"\n", &cookies[1])
	}
	fmt.Fprint(&buf, cookies[0].Value.String(), cookies[0].Value.GoString())
	j, _ := json.Marshal(cookies)
	buf.Write(j)
	j, _ = json.Marshal(Result{Cookies: cookies})
	buf.Write(j)
	l := slog.New(slog.NewJSONHandler(&buf, nil))
	l.Info("x", "cookie", cookies[0], "value", cookies[0].Value, "all", cookies)
	l = slog.New(slog.NewTextHandler(&buf, nil))
	l.Info("x", "cookie", cookies[0], "value", cookies[0].Value)
	if strings.Contains(buf.String(), secretMarker) || strings.Contains(buf.String(), fmt.Sprintf("%x", secretMarker)) {
		t.Fatalf("value leaked:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), redacted) {
		t.Fatal("no redaction marker")
	}
}

func TestNetscape(t *testing.T) {
	cookies := secretCookies(t)
	var buf bytes.Buffer
	rep, err := WriteNetscape(&buf, cookies)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Written != 2 || rep.Partitioned != 1 {
		t.Fatalf("report %+v", rep)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	want := []string{
		"#HttpOnly_.a.test\tTRUE\t/\tTRUE\t" + fmt.Sprint(future.Unix()) + "\tplain\t" + secretMarker,
		"b.test\tFALSE\t/p\tFALSE\t0\tenc\t" + secretMarker,
	}
	got := lines[len(lines)-2:]
	if got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("lines:\n%q\nwant\n%q", got, want)
	}
	if !strings.HasPrefix(lines[0], "# Netscape HTTP Cookie File") {
		t.Fatal("header")
	}
	// Without values the export refuses.
	for i := range cookies {
		cookies[i].Value = Value{}
	}
	if _, err := WriteNetscape(&bytes.Buffer{}, cookies); !errors.Is(err, ErrValuesHidden) {
		t.Fatalf("err = %v", err)
	}
	// Undecryptable values are skipped and counted.
	cookies[1].State = ValueUndecryptable
	cookies = cookies[1:2]
	rep, err = WriteNetscape(&bytes.Buffer{}, cookies)
	if err != nil || rep.Unreadable != 1 || rep.Written != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestJSONExport(t *testing.T) {
	cookies := secretCookies(t)
	var buf bytes.Buffer
	if err := WriteJSON(&buf, cookies, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), secretMarker) {
		t.Fatal("value in JSON without values")
	}
	var got []JSONCookie
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Value != nil || got[0].Domain != ".a.test" || got[0].SameSite != "Strict" || !got[0].HTTPOnly ||
		got[0].Expires != float64(future.Unix()) || got[1].Expires != -1 || !got[1].Session || got[1].SameSite != "None" ||
		got[2].PartitionKey == nil || got[2].PartitionKey.TopLevelSite != "https://top.test" {
		t.Fatalf("%s", buf.String())
	}
	buf.Reset()
	if err := WriteJSON(&buf, cookies, true); err != nil {
		t.Fatal(err)
	}
	got = nil
	json.Unmarshal(buf.Bytes(), &got)
	if got[1].Value == nil || *got[1].Value != secretMarker || got[1].ValueState != ValueDecrypted {
		t.Fatalf("%s", buf.String())
	}
}

func TestChromeTime(t *testing.T) {
	if !chromeTime(0).IsZero() {
		t.Fatal("zero")
	}
	// 13_000_000_000_000_000 µs after 1601 is 2012-12-14 23:06:40 UTC (Unix 1355526400).
	if got := chromeTime(13_000_000_000_000_000); !got.Equal(time.Date(2012, 12, 14, 23, 6, 40, 0, time.UTC)) {
		t.Fatalf("got %v", got)
	}
}

// TestRedactionMatrix prints revealed values through every common verb and
// container, including ones where fmt cannot call methods (unexported
// fields, pointers under a verb that does not fit them).
func TestRedactionMatrix(t *testing.T) {
	v := newValue(secretMarker)
	c := Cookie{Host: "a.test", Name: "n", Path: "/", Value: v, State: ValuePlain}
	type exported struct {
		V Value
		C Cookie
		P *Cookie
	}
	type unexported struct {
		v Value
		c Cookie
		p *Cookie
		l []Cookie
		m map[string]Value
	}
	args := map[string]any{
		"Value": v, "*Value": &v, "Cookie": c, "*Cookie": &c, "[]*Cookie": []*Cookie{&c}, "[]Cookie": []Cookie{c},
		"map": map[string]*Cookie{"k": &c}, "map of values": map[string]Value{"k": v},
		"exported": exported{v, c, &c}, "unexported": unexported{v, c, &c, []Cookie{c}, map[string]Value{"k": v}},
		"*unexported": &unexported{v, c, &c, nil, nil}, "[]any": []any{v, &v, c, &c}, "Result": Result{Cookies: []Cookie{c}},
	}
	hexed := fmt.Sprintf("%x", secretMarker)
	for name, a := range args {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t", "%e", "%10.4v", "%T"} {
			out := fmt.Sprintf(verb, a)
			if strings.Contains(out, secretMarker) || strings.Contains(strings.ToLower(out), hexed) {
				t.Errorf("%s with %s: %.160s", name, verb, out)
			}
		}
		var buf bytes.Buffer
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("m", "x", a)
		slog.New(slog.NewTextHandler(&buf, nil)).Info("m", "x", a)
		if j, err := json.Marshal(a); err == nil {
			buf.Write(j)
		}
		if strings.Contains(buf.String(), secretMarker) {
			t.Errorf("%s via slog/json: %.200s", name, buf.String())
		}
	}
	if got, ok := v.Reveal(); !ok || got != secretMarker {
		t.Fatal("Reveal lost the value")
	}
}

func TestSchemaEdgeCases(t *testing.T) {
	sqlite3Path(t)
	// A table-level PRIMARY KEY with DESC still makes an INTEGER column the
	// rowid; a composite one does not.
	for tail, alias := range map[string]bool{"PRIMARY KEY(creation_utc DESC)": true, "PRIMARY KEY(creation_utc, name)": false} {
		td, ok := parseCreateTable("CREATE TABLE cookies(creation_utc INTEGER, name TEXT, " + tail + ")")
		if !ok || td.columns[0].rowid != alias {
			t.Errorf("%s: alias = %v", tail, !alias)
		}
	}
	// A STORED generated column has a record slot; a VIRTUAL one does not.
	db := filepath.Join(t.TempDir(), "g.db")
	runSQLite(t, db, `CREATE TABLE cookies(host_key TEXT, s TEXT AS (host_key || '?') STORED, v TEXT GENERATED ALWAYS AS (host_key || '!'), name TEXT, value TEXT, path TEXT);
INSERT INTO cookies(host_key, name, value, path) VALUES ('h.test', 'n', 'val', '/');`)
	res, err := ReadFile(t.Context(), db, Options{Values: true})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := res.Cookies[0].Value.Reveal(); res.Cookies[0].Name != "n" || v != "val" || res.Cookies[0].Path != "/" {
		t.Fatalf("%+v", res.Cookies[0])
	}
}

func TestFilterHostForms(t *testing.T) {
	for in, want := range map[string]string{"Bücher.Example:8443": "xn--bcher-kva.example", "[::1]:3000": "[::1]", "::1": "[::1]",
		"127.0.0.1:80": "127.0.0.1", ".Example.COM.": "example.com", "localhost": "localhost"} {
		if got, err := NormalizeHost(in); err != nil || got != want {
			t.Errorf("NormalizeHost(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", ".", "a..b", "a b", "a/b", "user@a.test", "a.test:http", "-", "\x00"} {
		if got, err := NormalizeHost(in); !errors.Is(err, ErrInvalidHost) && !(in == "-" && err == nil) {
			t.Errorf("NormalizeHost(%q) = %q, %v; want ErrInvalidHost", in, got, err)
		}
	}
}

func TestScanHonoursContext(t *testing.T) {
	s := cookieSchemas[len(cookieSchemas)-1]
	var cookies []tc
	for i := 0; i < 300; i++ {
		cookies = append(cookies, tc{host: fmt.Sprintf("h%d.test", i), name: "n", value: "v", path: "/"})
	}
	udd := writeProfile(t, 24, s.sql, cookies, wOpts{pageSize: 1024}, false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Read(ctx, Options{UserDataDir: udd}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// TestOnlyRegularFiles: a link or a pipe in place of the database or a
// file beside it is refused without being opened.
func TestOnlyRegularFiles(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.db")
	img := buildDB(t, wOpts{}, wTable{name: "cookies", sql: "CREATE TABLE cookies(host_key, name, value)", rows: [][]any{{"a.test", "n", "v"}}})
	if err := os.WriteFile(real, img, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "Cookies")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(t.Context(), link, Options{}); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("symlinked database: err = %v", err)
	}
	mkfifo, err := exec.LookPath("mkfifo")
	if runtime.GOOS == "windows" {
		err = errors.New("Windows has no FIFOs (an MSYS mkfifo makes an emulation that is a regular file)")
	}
	if err != nil {
		t.Skip("no mkfifo")
	}
	for _, side := range []string{"-journal", "-wal", ""} {
		d := t.TempDir()
		p := filepath.Join(d, "Cookies")
		if side != "" {
			os.WriteFile(p, img, 0o600)
		}
		if out, err := exec.Command(mkfifo, p+side).CombinedOutput(); err != nil {
			t.Skipf("mkfifo: %v %s", err, out)
		}
		done := make(chan error, 1)
		go func() { _, err := ReadFile(context.Background(), p, Options{}); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, ErrNotRegular) {
				t.Errorf("pipe at %q: err = %v", side, err)
			}
		case <-time.After(5 * time.Second):
			if f, err := os.OpenFile(p+side, os.O_WRONLY, 0); err == nil {
				f.Close()
			}
			t.Fatalf("blocked on a pipe at %q", side)
		}
	}
}
