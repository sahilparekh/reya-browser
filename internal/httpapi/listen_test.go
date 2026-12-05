package httpapi

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// shortDir is a private directory with a path short enough for a socket.
func shortDir(t *testing.T) string {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = "" // the temp folder: socket paths there stay well within Windows' 108 bytes
	}
	d, err := os.MkdirTemp(root, "rbapi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	if err := permtest.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestListenLoopbackOnly(t *testing.T) {
	for _, a := range []string{"0.0.0.0:0", ":0", "192.0.2.1:0", "example.com:0", "[::]:0", "nonsense"} {
		if l, err := Listen(a); err == nil {
			l.Close()
			t.Errorf("%s accepted", a)
		}
	}
	for _, a := range []string{"127.0.0.1:0", "localhost:0"} {
		l, err := Listen(a)
		if err != nil {
			t.Errorf("%s: %v", a, err)
			continue
		}
		if ip := l.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
			t.Errorf("%s listens on %s", a, ip)
		}
		l.Close()
	}
}

func TestUnixSocket(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "rb.sock")
	f := newFixture(t, nil)
	l, err := ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || permtest.Perm(t, path) != 0o600 || fi.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket mode: %v %v", fi.Mode(), err)
	}
	served := make(chan error, 1)
	go func() { served <- f.srv.Serve(l) }()

	// A second server on the same path is refused while the first answers.
	if l2, err := ListenUnix(path); err == nil {
		l2.Close()
		t.Error("a live socket was taken over")
	}

	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	hr, _ := http.NewRequest("GET", "http://localhost/v1/health", nil)
	hr.Header.Set("Authorization", "Bearer "+agentTok)
	res, err := hc.Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), "reya-browser") {
		t.Errorf("health over the socket: %d %s", res.StatusCode, b)
	}
	hr, _ = http.NewRequest("GET", "http://localhost/v1/health", nil)
	if res, err := hc.Do(hr); err != nil || res.StatusCode != 401 {
		t.Errorf("the socket still needs a token: %v", err)
	} else {
		res.Body.Close()
	}
	hc.CloseIdleConnections()
	f.srv.Close()
	if err := <-served; err != nil {
		t.Errorf("serve: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Error("the socket was not removed when the server closed")
	}
}

func TestUnixSocketStaleAndRefusals(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "rb.sock")
	// A socket a dead server left behind (with its free lock file) is replaced.
	deadServerSocket(t, path)
	l2, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	l2.Close()

	// Anything else at the path is left alone.
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenUnix(path); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("a regular file: %v", err)
	}
	os.Remove(path)

	// The directory must be private and real.
	open := shortDir(t)
	if err := permtest.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenUnix(filepath.Join(open, "rb.sock")); err == nil || !strings.Contains(err.Error(), "open to other users") {
		t.Errorf("an open directory: %v", err)
	}
	link := filepath.Join(shortDir(t), "ln")
	permtest.Symlink(t, dir, link)
	if _, err := ListenUnix(filepath.Join(link, "rb.sock")); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("a linked directory: %v", err)
	}
	long := filepath.Join(dir, strings.Repeat("x", 120))
	if _, err := ListenUnix(long); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Errorf("a long path: %v", err)
	}
}

func TestTokenFile(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "api-token")
	a, err := NewToken()
	if err != nil || len(a) < 40 {
		t.Fatalf("token %q: %v", a, err)
	}
	if b, _ := NewToken(); a == b {
		t.Fatal("two tokens are equal")
	}
	if err := WriteTokenFile(path, a); err != nil {
		t.Fatal(err)
	}
	if permtest.Perm(t, path) != 0o600 {
		t.Error("the token file is not private")
	}
	if got, err := ReadTokenFile(path); err != nil || got != a {
		t.Errorf("read back %q: %v", got, err)
	}
	// Replacing it leaves no temporary files behind.
	b, _ := NewToken()
	if err := WriteTokenFile(path, b); err != nil {
		t.Fatal(err)
	}
	if got, _ := ReadTokenFile(path); got != b {
		t.Error("the token was not replaced")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("files left: %v", entries)
	}
	if err := WriteTokenFile(path, "two words"); err == nil {
		t.Error("a token with a space was written")
	}
	if err := permtest.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTokenFile(path); err == nil {
		t.Error("a token others can read was accepted")
	}
	permtest.Chmod(path, 0o600)
	link := filepath.Join(dir, "link")
	permtest.Symlink(t, path, link)
	if _, err := ReadTokenFile(link); err == nil {
		t.Error("a linked token file was accepted")
	}
	open := shortDir(t)
	permtest.Chmod(open, 0o755)
	if err := WriteTokenFile(filepath.Join(open, "api-token"), a); err == nil {
		t.Error("a token was written into a directory others can read")
	}
}

// deadServerSocket leaves at path what a server that died leaves: its socket, and its lock file
// with nobody holding the lock.
func deadServerSocket(t *testing.T, path string) {
	t.Helper()
	l, err := ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	ll := l.(*lockedListener)
	ll.Listener.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("no stale socket to test with")
	}
	if _, err := os.Lstat(path + ".lock"); err != nil {
		t.Fatal("no lock file left")
	}
}
