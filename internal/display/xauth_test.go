//go:build unix

package display

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testCookie = []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f}

// The Xauthority format, byte by byte: family, then address, number, name and data, each with a
// big-endian 16-bit length.
func TestEncodeXauthorityKnownBytes(t *testing.T) {
	got, err := EncodeXauthority([]XauthEntry{
		{Family: FamilyLocal, Address: "host", Number: "7", Name: CookieName, Data: testCookie},
		{Family: FamilyWild, Name: CookieName, Data: testCookie},
	})
	if err != nil {
		t.Fatal(err)
	}
	name := []byte("MIT-MAGIC-COOKIE-1")
	var want []byte
	want = append(want, 0x01, 0x00) // FamilyLocal = 256
	want = append(want, 0x00, 0x04, 'h', 'o', 's', 't')
	want = append(want, 0x00, 0x01, '7')
	want = append(want, 0x00, 0x12)
	want = append(want, name...)
	want = append(want, 0x00, 0x10)
	want = append(want, testCookie...)
	want = append(want, 0xff, 0xff) // FamilyWild = 65535
	want = append(want, 0x00, 0x00) // no address
	want = append(want, 0x00, 0x00) // any display
	want = append(want, 0x00, 0x12)
	want = append(want, name...)
	want = append(want, 0x00, 0x10)
	want = append(want, testCookie...)
	if !bytes.Equal(got, want) {
		t.Fatalf("encoded\n% x\nwant\n% x", got, want)
	}
	back, err := ParseXauthority(got)
	if err != nil || len(back) != 2 || back[0].Address != "host" || back[0].Number != "7" || back[1].Family != FamilyWild ||
		!bytes.Equal(back[1].Data, testCookie) || back[1].Name != CookieName {
		t.Fatalf("parsed back %+v %v", back, err)
	}
	for _, cut := range []int{1, 3, 7, len(got) - 1} {
		if _, err := ParseXauthority(got[:cut]); err == nil {
			t.Errorf("a file cut at %d parsed", cut)
		}
	}
	if _, err := EncodeXauthority([]XauthEntry{{Address: strings.Repeat("a", 70000)}}); err == nil {
		t.Error("an oversized field was encoded")
	}
}

func TestCookieFile(t *testing.T) {
	c1, err := newCookie()
	if err != nil {
		t.Fatal(err)
	}
	c2, _ := newCookie()
	if len(c1) != 16 || bytes.Equal(c1, c2) {
		t.Fatalf("cookies %x %x", c1, c2)
	}
	if es := cookieEntries(c1, ""); len(es) != 1 || es[0].Family != FamilyWild {
		t.Errorf("before the number is known: %+v", es)
	}
	es := cookieEntries(c1, "3")
	host, _ := os.Hostname()
	if len(es) != 2 || es[0].Family != FamilyLocal || es[0].Address != host || es[0].Number != "3" || es[1].Family != FamilyWild {
		t.Errorf("entries %+v", es)
	}
	p := filepath.Join(t.TempDir(), "Xauthority")
	if err := writeXauthority(p, es); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	b, _ := os.ReadFile(p)
	back, err := ParseXauthority(b)
	if err != nil || len(back) != 2 || !bytes.Equal(back[0].Data, c1) {
		t.Errorf("file holds %+v %v", back, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".xauth-*")); len(left) > 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// The X connection set-up: the request carries the cookie in the layout servers read, and the
// answer is told apart.
func TestXSetup(t *testing.T) {
	sock := filepath.Join(shortDir(t), "X0")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go fakeServe(l, testCookie)
	try := func(cookie []byte) error {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return xSetup(c, cookie, 2*time.Second)
	}
	if err := try(testCookie); err != nil {
		t.Errorf("the right cookie: %v", err)
	}
	err = try([]byte("0123456789abcdef"))
	if err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "No protocol specified") {
		t.Errorf("a wrong cookie: %v", err)
	}

	// The request bytes.
	a, b := net.Pipe()
	go func() { _ = xSetup(a, testCookie, time.Second); a.Close() }()
	req := make([]byte, 12+20+16)
	if _, err := io.ReadFull(b, req); err != nil {
		t.Fatal(err)
	}
	b.Close()
	wantHead := []byte{'l', 0, 11, 0, 0, 0, 18, 0, 16, 0, 0, 0}
	if !bytes.Equal(req[:12], wantHead) || string(req[12:30]) != CookieName || !bytes.Equal(req[30:32], []byte{0, 0}) ||
		!bytes.Equal(req[32:], testCookie) {
		t.Errorf("request % x", req)
	}
}
