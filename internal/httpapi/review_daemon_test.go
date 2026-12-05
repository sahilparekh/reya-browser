package httpapi

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Listen never opens a non-loopback TCP listener, whatever form the address takes.
func TestReviewListenRefusesEveryRemoteForm(t *testing.T) {
	for _, a := range []string{":0", "0.0.0.0:0", "[::]:0", "[::ffff:0.0.0.0]:0", "example.com:0", "localhost.:0", "[fe80::1%lo0]:0"} {
		if l, err := Listen(a); err == nil {
			l.Close()
			t.Errorf("%s: listened on %s", a, l.Addr())
		}
	}
	l, err := Listen("[::ffff:127.0.0.1]:0")
	if err != nil {
		t.Skipf("no IPv4 loopback: %v", err)
	}
	defer l.Close()
	if ip := l.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		t.Errorf("an IPv4-mapped loopback address listens on %s", ip)
	}
}

// A token file is never written through a symbolic link, and a written one is private.
func TestReviewTokenFileReplacesALinkNotItsTarget(t *testing.T) {
	dir := shortDir(t)
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "api-token")
	permtest.Symlink(t, target, path)
	if _, err := ReadTokenFile(path); err == nil {
		t.Error("a token was read through a symbolic link")
	}
	tok, _ := NewToken()
	if err := WriteTokenFile(path, tok); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep\n" {
		t.Error("the link's target was overwritten")
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || permtest.Perm(t, path) != 0o600 {
		t.Errorf("token file: %v %v", fi.Mode(), err)
	}
	if got, err := ReadTokenFile(path); err != nil || got != tok {
		t.Errorf("read back: %v", err)
	}
}

// A tool can fail with CANCELLED for its own reasons (the page's context ended, a batch step
// noticed a cancellation) while the HTTP client is still there and waiting. That client gets
// an ordinary answer, not 499, a status meant only for the log of a client that went away.
func TestReviewCancelledToolAnswers499ToALiveClient(t *testing.T) {
	f := newFixture(t, func(o *Options) {
		r := fakeRegistry(t)
		r.MustRegister(&tools.ToolSpec{Name: "innercancel", Title: "Inner cancel", Description: "Fail as cancelled.", Params: echoParams{},
			Handler: func(context.Context, *tools.Call) (*tools.Result, error) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return nil, ctx.Err()
			}})
		o.Registry = r
	})
	c := f.client("")
	r := f.call(c, "innercancel", "{}")
	if r.code() != string(tools.CodeCancelled) {
		t.Fatalf("code %q: %s", r.code(), r.body)
	}
	if r.status == statusClientClosed {
		t.Errorf("a client that is still reading got status %d", r.status)
	}
}

// macOS answers a connection to a Unix socket whose accept queue is full with ECONNREFUSED,
// the same error as a socket nobody listens on. ListenUnix must not take that as proof the
// socket is stale and replace a live server's socket.
func TestReviewUnixSocketWithFullQueueTakenForStale(t *testing.T) {
	path := filepath.Join(shortDir(t), "rb.sock")
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
	// A live server that is slow to accept: a queue of one, nothing accepted.
	if err := syscall.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	var full error
	for range 64 {
		c, err := net.DialTimeout("unix", path, 200*time.Millisecond)
		if err != nil {
			full = err
			break
		}
		conns = append(conns, c)
	}
	if full == nil {
		t.Skip("the queue never filled")
	}
	t.Logf("a connection to the busy socket fails with: %v (refused: %v)", full, errors.Is(full, syscall.ECONNREFUSED))
	l, err := ListenUnix(path)
	if err == nil {
		l.Close()
		t.Fatal("the socket of a live, busy server was replaced")
	}
	if !strings.Contains(err.Error(), "could not be checked") && !strings.Contains(err.Error(), "another server") {
		t.Errorf("error: %v", err)
	}
}
