package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Independent review tests.

// rvServer is a loopback TCP server whose connections are all closed when
// the test ends.
type rvServer struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
	wg    sync.WaitGroup
}

func rvListen(t *testing.T, handle func(net.Conn)) *rvServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &rvServer{ln: ln}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer c.Close()
				handle(c)
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

func (s *rvServer) addr() string { return s.ln.Addr().String() }

// rvReadHead reads one request or response head and returns it raw.
func rvReadHead(br *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		line, err := br.ReadString('\n')
		b.WriteString(line)
		if err != nil {
			return b.String(), err
		}
		if line == "\r\n" || line == "\n" {
			return b.String(), nil
		}
	}
}

func rvDirectForwarder(t *testing.T) *Forwarder {
	t.Helper()
	f, err := NewForwarder(Options{Upstream: Direct()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func rvDialForwarder(t *testing.T, f *Forwarder) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", f.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	return c, bufio.NewReader(c)
}

// An origin may nominate Transfer-Encoding in its Connection header. If the
// forwarder framed the body as chunked but then dropped Transfer-Encoding
// and kept Content-Length, the browser would frame by the origin's chosen
// Content-Length and read the surplus as the response to its next request
// on that proxy socket, possibly for a different origin.
func TestReviewConnectionCannotNominateFramingHeaders(t *testing.T) {
	injected := "HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\ninjected"
	evil := rvListen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		if _, err := rvReadHead(br); err != nil {
			return
		}
		data := "hello" + injected
		sizeLine := strconv.FormatInt(int64(len(data)), 16) + "\r\n"
		cl := len(sizeLine) + len("hello")
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Length: %d\r\nConnection: transfer-encoding\r\n\r\n%s%s\r\n0\r\n\r\n", cl, sizeLine, data)
		_, _ = io.Copy(io.Discard, br)
	})
	victim := rvListen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		if _, err := rvReadHead(br); err != nil {
			return
		}
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nreal!")
		_, _ = io.Copy(io.Discard, br)
	})
	f := rvDirectForwarder(t)
	c, br := rvDialForwarder(t, f)

	fmt.Fprintf(c, "GET http://%s/evil HTTP/1.1\r\nHost: %s\r\nProxy-Connection: keep-alive\r\n\r\n", evil.addr(), evil.addr())
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	time.Sleep(200 * time.Millisecond)

	fmt.Fprintf(c, "GET http://%s/victim HTTP/1.1\r\nHost: %s\r\nProxy-Connection: keep-alive\r\n\r\n", victim.addr(), victim.addr())
	resp2, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatalf("second response: %v", err)
	}
	body, _ := io.ReadAll(resp2.Body)
	if string(body) != "real!" {
		t.Fatalf("response for the second origin was %q; the first origin injected it", body)
	}
}

// RFC 9112 section 6.3: a message with both Transfer-Encoding and
// Content-Length must have Content-Length removed before it is forwarded.
func TestReviewContentLengthDroppedWithTransferEncoding(t *testing.T) {
	origin := rvListen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		if _, err := rvReadHead(br); err != nil {
			return
		}
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n")
		_, _ = io.Copy(io.Discard, br)
	})
	f := rvDirectForwarder(t)
	c, br := rvDialForwarder(t, f)
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: %s\r\n\r\n", origin.addr(), origin.addr())
	head, err := rvReadHead(br)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(head), "content-length") {
		t.Fatalf("Content-Length forwarded next to Transfer-Encoding:\n%s", head)
	}
}

// A browser that gives up on a stalled origin must not leave the forwarder
// holding both sockets and a goroutine until Close; enough of them would
// hit MaxConns.
func TestReviewBrowserLeavingReleasesStalledOrigin(t *testing.T) {
	got := make(chan struct{}, 1)
	origin := rvListen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		if _, err := rvReadHead(br); err != nil {
			return
		}
		got <- struct{}{}
		_, _ = io.Copy(io.Discard, br) // never answers
	})
	f := rvDirectForwarder(t)
	c, err := net.Dial("tcp", f.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: %s\r\n\r\n", origin.addr(), origin.addr())
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("origin never got the request")
	}
	c.Close()
	deadline := time.Now().Add(3 * time.Second)
	for f.Stats().Active != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("browser closed its socket 3s ago but the forwarder still holds %d connection(s)", f.Stats().Active)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A pool's sticky template can build a username longer than 255 bytes.
// Writing byte(len) as the SOCKS5 length would make the server parse a
// truncated username and read part of it as the password length; it must
// be refused instead.
func TestReviewSOCKSOverlongUsernameRefused(t *testing.T) {
	type authMsg struct {
		ulen int
		raw  []byte
	}
	seen := make(chan authMsg, 1)
	srv := rvListen(t, func(c net.Conn) {
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		var g [2]byte
		if _, err := io.ReadFull(c, g[:]); err != nil {
			return
		}
		methods := make([]byte, g[1])
		if _, err := io.ReadFull(c, methods); err != nil {
			return
		}
		c.Write([]byte{5, 2})
		var h [2]byte
		if _, err := io.ReadFull(c, h[:]); err != nil {
			return
		}
		seen <- authMsg{ulen: int(h[1])}
		c.Write([]byte{1, 1})
	})
	base, err := ParseUpstream("socks5://"+strings.Repeat("u", 200)+":pw@"+srv.addr(), WithDialTimeout(2*time.Second), WithHandshakeTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPool("p", []*Upstream{base}, PoolOptions{StickyTemplate: "{user}-session-{sticky}"})
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("k", 100)
	u, err := p.Pick(key)
	if err != nil {
		return // refusing an over-long name is a fix
	}
	want := 200 + len("-session-") + len(key)
	_, derr := u.DialContext(context.Background(), "tcp", "example.test:443")
	select {
	case m := <-seen:
		if m.ulen != want {
			t.Fatalf("username is %d bytes but the SOCKS5 auth message announced %d (err %v)", want, m.ulen, derr)
		}
	case <-time.After(3 * time.Second):
		if derr == nil {
			t.Fatal("no auth message and no error")
		}
	}
}

// Header lines with a bare CR must not be relayed. RFC 9112 section 2.2
// requires a recipient to reject such a message or replace each bare CR with
// SP before processing or forwarding; servers that treat CR as a line end
// would see a header the forwarder did not.
func TestReviewBareCRInHeaderRefused(t *testing.T) {
	heads := make(chan string, 1)
	origin := rvListen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		h, err := rvReadHead(br)
		if err != nil {
			return
		}
		heads <- h
		io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\n")
	})
	f := rvDirectForwarder(t)
	c, br := rvDialForwarder(t, f)
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: %s\r\nX-A: a\rTransfer-Encoding: chunked\r\n\r\n", origin.addr(), origin.addr())
	select {
	case h := <-heads:
		if strings.Contains(strings.ReplaceAll(h, "\r\n", ""), "\r") {
			t.Fatalf("bare CR reached the origin: %q", h)
		}
	case <-time.After(5 * time.Second):
		// Refused before reaching the origin: fine.
		_, _ = rvReadHead(br)
	}
}

func TestReviewCredentialsMaskedInAllForms(t *testing.T) {
	const user, pass = "sekretuser", "p4ss#/@?word"
	u, err := ParseUpstream("http://h.test:8080", WithCredentials(user, pass))
	if err != nil {
		t.Fatal(err)
	}
	type holder struct {
		U  *Upstream
		V  Upstream
		Us []Upstream
	}
	var logBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("x", "u", u, "v", *u, "e", &UpstreamError{Kind: ErrAuthFailed, Upstream: u.String()})
	jsonB, _ := json.Marshal(holder{U: u, V: *u, Us: []Upstream{*u}})
	outs := []string{
		fmt.Sprint(u), fmt.Sprintf("%v %+v %#v %s %q %x %d", u, u, u, u, u, u, u),
		fmt.Sprintf("%v %+v %#v", *u, holder{U: u, V: *u, Us: []Upstream{*u}}, holder{U: u, V: *u}),
		logBuf.String(), string(jsonB),
	}
	for _, s := range outs {
		if strings.Contains(s, user) || strings.Contains(s, "p4ss") {
			t.Fatalf("credential leaked: %s", s)
		}
	}
	for _, raw := range []string{
		"sekretuser:p4ssword@h.test:1",
		"http:/sekretuser:p4ssword@h.test:1",
		"ftp://sekretuser:p4ssword@h.test:1",
		"http://sekretuser:p4ss%zzword@h.test:1",
		"http://sekretuser:p4ss#word@h.test:1",
		"http://sekretuser:p4ss/word@h.test:1",
		"socks5://sekretuser:p4ss\nword@h.test:1",
		"socks5://sekretuser:" + strings.Repeat("p4ss", 70) + "@h.test:1",
		"http://sekretuser:p4ssword@h.test:99999",
		"http://sekretuser:p4ssword@h.test:1/path",
	} {
		_, err := ParseUpstream(raw)
		if err == nil {
			continue
		}
		if strings.Contains(err.Error(), "sekretuser") || strings.Contains(err.Error(), "p4ss") {
			t.Fatalf("ParseUpstream(%q) leaked: %v", raw, err)
		}
	}
	p, _ := NewPool("p", []*Upstream{u}, PoolOptions{StickyTemplate: "{user}-s-{sticky}"})
	pu, _ := p.Pick("abc")
	p.Record(pu, &UpstreamError{Kind: ErrUnreachable, Upstream: pu.String()})
	st, _ := json.Marshal(p.Status())
	if s := string(st) + fmt.Sprintf("%+v %#v", pu, p); strings.Contains(s, user) || strings.Contains(s, "p4ss") {
		t.Fatalf("pool leaked: %s", s)
	}
}

// Browser-supplied Proxy-Authorization never reaches the origin, and our own
// upstream credentials are not added for non-HTTP upstreams.
func TestReviewProxyAuthorizationNotForwardedToOrigin(t *testing.T) {
	heads := make(chan string, 1)
	origin := rvListen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		h, err := rvReadHead(br)
		if err != nil {
			return
		}
		heads <- h
		io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\n")
	})
	f := rvDirectForwarder(t)
	c, br := rvDialForwarder(t, f)
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: %s\r\nproxy-authorization: Basic Zm9vOmJhcg==\r\nProxy-Connection: keep-alive\r\nConnection: proxy-authorization\r\n\r\n", origin.addr(), origin.addr())
	h := <-heads
	if strings.Contains(strings.ToLower(h), "authorization") || strings.Contains(strings.ToLower(h), "proxy-") {
		t.Fatalf("origin saw proxy headers: %q", h)
	}
	if _, err := http.ReadResponse(br, &http.Request{Method: "GET"}); err != nil {
		t.Fatal(err)
	}
}

// A failing upstream never falls back to a direct connection.
func TestReviewNoDirectFallbackWhenUpstreamFails(t *testing.T) {
	var mu sync.Mutex
	var dials []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dials = append(dials, addr)
		mu.Unlock()
		return nil, errors.New("refused")
	}
	for _, raw := range []string{"socks5://u:p@10.255.255.1:1080", "http://u:p@10.255.255.1:3128"} {
		up, err := ParseUpstream(raw, WithDialer(dial))
		if err != nil {
			t.Fatal(err)
		}
		f, err := NewForwarder(Options{Upstream: up})
		if err != nil {
			t.Fatal(err)
		}
		c, br := rvDialForwarder(t, f)
		io.WriteString(c, "GET http://origin.test/ HTTP/1.1\r\nHost: origin.test\r\n\r\n")
		resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
		if err != nil || resp.StatusCode != 502 {
			t.Fatalf("%s: want 502, got %v %v", raw, resp, err)
		}
		c2, br2 := rvDialForwarder(t, f)
		io.WriteString(c2, "CONNECT origin.test:443 HTTP/1.1\r\nHost: origin.test:443\r\n\r\n")
		resp, err = http.ReadResponse(br2, &http.Request{Method: "CONNECT"})
		if err != nil || resp.StatusCode != 502 {
			t.Fatalf("%s CONNECT: want 502, got %v %v", raw, resp, err)
		}
		f.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	for _, d := range dials {
		if strings.Contains(d, "origin.test") {
			t.Fatalf("dialled the target directly: %v", dials)
		}
	}
}

// Every SOCKS5 bound-address form is consumed exactly, so the tunnel starts
// at the first byte after the reply.
func TestReviewSOCKSReplyAddressTypes(t *testing.T) {
	cases := map[string][]byte{
		"ipv4":      {1, 1, 2, 3, 4},
		"ipv6":      append([]byte{4}, make([]byte, 16)...),
		"domain0":   {3, 0},
		"domain255": append([]byte{3, 255}, bytes.Repeat([]byte{'d'}, 255)...),
	}
	for name, addr := range cases {
		t.Run(name, func(t *testing.T) {
			srv := rvListen(t, func(c net.Conn) {
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				var g [3]byte
				if _, err := io.ReadFull(c, g[:]); err != nil {
					return
				}
				c.Write([]byte{5, 0})
				var h [5]byte
				if _, err := io.ReadFull(c, h[:]); err != nil {
					return
				}
				rest := make([]byte, int(h[4])+2)
				if _, err := io.ReadFull(c, rest); err != nil {
					return
				}
				reply := append([]byte{5, 0, 0}, addr...)
				reply = binary.BigEndian.AppendUint16(reply, 1080)
				reply = append(reply, "TUNNEL"...)
				c.Write(reply)
			})
			up, err := ParseUpstream("socks5://" + srv.addr())
			if err != nil {
				t.Fatal(err)
			}
			conn, err := up.DialContext(context.Background(), "tcp", "example.test:443")
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			buf := make([]byte, 6)
			if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "TUNNEL" {
				t.Fatalf("tunnel start %q %v", buf, err)
			}
		})
	}
}

// Requests carrying ambiguous framing are refused before anything is sent.
func TestReviewAmbiguousRequestFramingRefused(t *testing.T) {
	hits := make(chan struct{}, 8)
	origin := rvListen(t, func(c net.Conn) {
		hits <- struct{}{}
		_, _ = io.Copy(io.Discard, c)
	})
	f := rvDirectForwarder(t)
	for _, extra := range []string{
		"Content-Length: 5\r\nTransfer-Encoding: chunked\r\n",
		"Content-Length: 5\r\nContent-Length: 6\r\n",
		"Content-Length: +5\r\n",
		"Transfer-Encoding: chunked, identity\r\n",
		"Foo: a\r\n bar\r\n",
		"Foo : a\r\n",
	} {
		c, br := rvDialForwarder(t, f)
		fmt.Fprintf(c, "POST http://%s/ HTTP/1.1\r\nHost: x\r\n%s\r\nhello", origin.addr(), extra)
		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil || resp.StatusCode != 400 {
			t.Fatalf("%q: want 400, got %v %v", extra, resp, err)
		}
	}
	select {
	case <-hits:
		t.Fatal("an ambiguous request reached the origin")
	case <-time.After(100 * time.Millisecond):
	}
}

// A loopback listen address in IPv4-mapped form is accepted and still only
// loopback; non-loopback forms are refused.
func TestReviewListenAddrForms(t *testing.T) {
	for _, a := range []string{"0.0.0.0:0", "[::]:0", "localhost:0", "[::ffff:0.0.0.0]:0", "10.0.0.1:0", ":0"} {
		if f, err := NewForwarder(Options{Upstream: Direct(), ListenAddr: a}); err == nil {
			f.Close()
			t.Fatalf("%s accepted", a)
		}
	}
}
