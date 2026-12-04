package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

const (
	secretUser = "acct-zx81"
	secretPass = "s3cr3t-Pa55"
)

func TestParseUpstream(t *testing.T) {
	cases := []struct {
		raw    string
		scheme Scheme
		addr   string
		auth   bool
		str    string
	}{
		{"http://u:p@proxy.example:8080", SchemeHTTP, "proxy.example:8080", true, "http://***@proxy.example:8080"},
		{"HTTPS://proxy.example", SchemeHTTPS, "proxy.example:443", false, "https://proxy.example:443"},
		{"socks5://10.0.0.1:1080", SchemeSOCKS5, "10.0.0.1:1080", false, "socks5://10.0.0.1:1080"},
		{"socks5h://u:p@[::1]:9050/", SchemeSOCKS5H, "[::1]:9050", true, "socks5h://***@[::1]:9050"},
		{"socks5://u@h", SchemeSOCKS5, "h:1080", true, "socks5://***@h:1080"},
		{"direct", SchemeDirect, "", false, "direct"},
	}
	for _, c := range cases {
		u, err := ParseUpstream(c.raw)
		if err != nil {
			t.Fatalf("%s: %v", c.raw, err)
		}
		if u.Scheme() != c.scheme || u.Addr() != c.addr || u.HasCredentials() != c.auth || u.String() != c.str {
			t.Errorf("%s: got %s %s %v %s", c.raw, u.Scheme(), u.Addr(), u.HasCredentials(), u)
		}
	}
	for _, bad := range []string{
		"ftp://h:1", "http://", "http://h:0", "http://h:99999", "http://h:1/path", "http://h:1?x=y",
		"socks5://" + strings.Repeat("a", 300) + ":p@h:1",
	} {
		if _, err := ParseUpstream(bad); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

func TestCredentialsSuppliedSeparately(t *testing.T) {
	u, err := ParseUpstream("http://ignored:ignored@h:1", WithCredentials(secretUser, secretPass))
	if err != nil {
		t.Fatal(err)
	}
	if u.user != secretUser || u.pass != secretPass {
		t.Fatal("WithCredentials did not replace URL credentials")
	}
	u, _ = ParseUpstream("socks5://h:1", WithCredentials(secretUser, secretPass))
	if !u.HasCredentials() || u.String() != "socks5://***@h:1" {
		t.Fatalf("got %s", u)
	}
}

func TestCredentialsNeverPrinted(t *testing.T) {
	raw := "socks5://" + secretUser + ":" + secretPass + "@127.0.0.1:1"
	u, err := ParseUpstream(raw, WithDialTimeout(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("x", "upstream", u, "ptr", any(u))
	_, dialErr := u.DialContext(context.Background(), "tcp", "app.test:443")
	if dialErr == nil {
		t.Fatal("dial to a closed port should fail")
	}
	_, parseErr := ParseUpstream("http://" + secretUser + ":" + secretPass + "@h:notaport")
	_, parseErr2 := ParseUpstream("http://" + secretUser + ":" + secretPass + "@h:1/%zz")
	type holder struct{ U *Upstream }
	outputs := []string{
		u.String(), fmt.Sprint(u), fmt.Sprintf("%v %+v %#v %s %q", u, u, u, u, u),
		fmt.Sprintf("%+v", holder{u}), fmt.Sprintf("%#v", holder{u}), fmt.Sprintf("%v", *u),
		logBuf.String(), dialErr.Error(), fmt.Sprintf("%+v", dialErr),
		parseErr.Error(), parseErr2.Error(), MaskURL(raw), MaskURL("http://a:b/c#d@host:1"),
	}
	for _, s := range outputs {
		if strings.Contains(s, secretPass) || strings.Contains(s, secretUser) || strings.Contains(s, "b/c#d") {
			t.Errorf("credential leaked in %q", s)
		}
	}
	if MaskURL(raw) != "socks5://***@127.0.0.1:1" {
		t.Errorf("MaskURL = %q", MaskURL(raw))
	}
}

func TestDialUnreachableAndTimeout(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closedAddr := ln.Addr().String()
	ln.Close()
	for _, s := range []string{"http", "https", "socks5"} {
		u, _ := ParseUpstream(s + "://" + closedAddr)
		_, err := u.DialContext(context.Background(), "tcp", "app.test:443")
		if !errors.Is(err, ErrUnreachable) {
			t.Errorf("%s: want ErrUnreachable, got %v", s, err)
		}
		var ue *UpstreamError
		if !errors.As(err, &ue) || ue.HTTPStatus() != 502 {
			t.Errorf("%s: want 502 mapping, got %v", s, err)
		}
	}
	// A server that accepts and then says nothing.
	silent := startFakeServer(t, nil, func(c net.Conn) { io.Copy(io.Discard, c) })
	for _, s := range []string{"http", "https", "socks5"} {
		u, _ := ParseUpstream(s+"://"+silent.addr(), WithHandshakeTimeout(150*time.Millisecond))
		start := time.Now()
		_, err := u.DialContext(context.Background(), "tcp", "app.test:443")
		if !errors.Is(err, ErrTimeout) || StatusForError(err) != 504 {
			t.Errorf("%s: want ErrTimeout/504, got %v", s, err)
		}
		if time.Since(start) > time.Second {
			t.Errorf("%s: handshake timeout not enforced", s)
		}
	}
}

func TestDialHonoursContextCancel(t *testing.T) {
	silent := startFakeServer(t, nil, func(c net.Conn) { io.Copy(io.Discard, c) })
	u, _ := ParseUpstream("socks5://" + silent.addr())
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if _, err := u.DialContext(ctx, "tcp", "app.test:443"); err == nil {
		t.Fatal("want error")
	}
	if time.Since(start) > time.Second {
		t.Fatal("cancel did not interrupt the handshake")
	}
}

func TestSOCKSRequestEncoding(t *testing.T) {
	req, _ := socksConnectRequest("app.test", 443)
	if req[3] != socksAtypDomain || string(req[5:5+8]) != "app.test" {
		t.Fatalf("domain not sent as ATYP 3: % x", req)
	}
	req, _ = socksConnectRequest("192.0.2.1", 80)
	if req[3] != socksAtypIPv4 || len(req) != 10 {
		t.Fatalf("bad IPv4 request: % x", req)
	}
	req, _ = socksConnectRequest("2001:db8::1", 80)
	if req[3] != socksAtypIPv6 || len(req) != 22 {
		t.Fatalf("bad IPv6 request: % x", req)
	}
	if _, err := socksConnectRequest(strings.Repeat("a", 256), 80); err == nil {
		t.Fatal("overlong name accepted")
	}
}
