package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type upstreamCase struct {
	name     string
	up       *Upstream
	dialer   *recordingDialer
	proxyAdr string // the only address the forwarder may dial
	targets  func() []string
}

// upstreamMatrix builds one authenticated upstream of each kind.
func upstreamMatrix(t *testing.T, tb *testbed) []upstreamCase {
	t.Helper()
	var out []upstreamCase

	hp := newFakeHTTPProxy(t, tb.fnet, secretUser, secretPass, nil)
	d1 := &recordingDialer{}
	u1, err := ParseUpstream("http://"+hp.addr(), WithCredentials(secretUser, secretPass), WithDialer(d1.dial))
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, upstreamCase{"http", u1, d1, hp.addr(), func() []string {
		c, r, _, _ := hp.snapshot()
		return append(c, r...)
	}})

	hsp := newFakeHTTPProxy(t, tb.fnet, secretUser, secretPass, tb.proxyTLS)
	d2 := &recordingDialer{}
	u2, err := ParseUpstream("https://"+secretUser+":"+secretPass+"@"+hsp.addr(),
		WithTLSConfig(tb.clientTL), WithDialer(d2.dial))
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, upstreamCase{"https", u2, d2, hsp.addr(), func() []string {
		c, r, _, _ := hsp.snapshot()
		return append(c, r...)
	}})

	sp := newFakeSOCKS5(t, tb.fnet, secretUser, secretPass)
	d3 := &recordingDialer{}
	u3, err := ParseUpstream("socks5h://"+secretUser+":"+secretPass+"@"+sp.addr(), WithDialer(d3.dial))
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, upstreamCase{"socks5", u3, d3, sp.addr(), func() []string {
		_, tg, _ := sp.snapshot()
		return tg
	}})

	out = append(out, upstreamCase{name: "direct", up: Direct(WithDialer(tb.directDialer()))})
	return out
}

func TestForwarderThroughEachUpstream(t *testing.T) {
	tb := newTestbed(t)
	for _, uc := range upstreamMatrix(t, tb) {
		t.Run(uc.name, func(t *testing.T) {
			f := startForwarder(t, Options{Upstream: uc.up})
			cl := tb.httpsClient(f)

			// CONNECT: HTTPS end to end; the browser's TLS goes to the origin.
			resp, err := cl.Get("https://app.test/hello")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) != "secure /hello" {
				t.Fatalf("CONNECT body %q", body)
			}

			// Plain absolute-URI HTTP.
			resp, err = cl.Get("http://plain.test/p?q=1")
			if err != nil {
				t.Fatal(err)
			}
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) != "path=/p?q=1 body=0" {
				t.Fatalf("plain body %q", body)
			}

			if uc.dialer == nil {
				return
			}
			// No local name resolution: the only dials go to the proxy's IP.
			for _, a := range uc.dialer.snapshot() {
				if a != uc.proxyAdr {
					t.Errorf("forwarder dialed %q; only %q allowed", a, uc.proxyAdr)
				}
			}
			// The upstream received the names unresolved.
			got := strings.Join(uc.targets(), " ")
			if !strings.Contains(got, "app.test:443") || !strings.Contains(got, "plain.test") {
				t.Errorf("upstream saw %q", got)
			}
			st := f.Stats()
			if st.Tunnels != 1 || st.Requests != 1 || st.BytesUp == 0 || st.BytesDown == 0 || st.Accepted < 2 {
				t.Errorf("stats %+v", st)
			}
		})
	}
}

func TestSOCKSUsesDomainAddressType(t *testing.T) {
	tb := newTestbed(t)
	sp := newFakeSOCKS5(t, tb.fnet, secretUser, secretPass)
	u, _ := ParseUpstream("socks5://"+sp.addr(), WithCredentials(secretUser, secretPass))
	f := startForwarder(t, Options{Upstream: u})
	c, br, code := rawConnect(t, f, "echo.test:7")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if err := echoRoundTrip(c, br, "ping"); err != nil {
		t.Fatal(err)
	}
	atyps, targets, users := sp.snapshot()
	if len(atyps) != 1 || atyps[0] != 0x03 || targets[0] != "echo.test:7" || users[0] != secretUser {
		t.Fatalf("socks saw atyp=%v targets=%v users=%v", atyps, targets, users)
	}
}

func TestWrongCredentialsGive502Not407(t *testing.T) {
	tb := newTestbed(t)
	hp := newFakeHTTPProxy(t, tb.fnet, secretUser, secretPass, nil)
	sp := newFakeSOCKS5(t, tb.fnet, secretUser, secretPass)
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, raw := range []string{"http://" + hp.addr(), "socks5://" + sp.addr()} {
		u, _ := ParseUpstream(raw, WithCredentials(secretUser, "wrong-"+secretPass))
		var seen []error
		var mu sync.Mutex
		f := startForwarder(t, Options{Upstream: u, Logger: logger, OnUpstreamResult: func(_ *Upstream, err error) {
			mu.Lock()
			seen = append(seen, err)
			mu.Unlock()
		}})
		_, _, code := rawConnect(t, f, "app.test:443")
		if code != 502 {
			t.Errorf("%s: CONNECT status %d, want 502", raw, code)
		}
		// Plain HTTP must not relay the 407 either.
		c, _ := net.Dial("tcp", f.Addr().String())
		fmt.Fprintf(c, "GET http://plain.test/ HTTP/1.1\r\nHost: plain.test\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		c.Close()
		if resp.StatusCode != 502 || resp.Header.Get("Proxy-Authenticate") != "" || !strings.Contains(string(b), "authentication") {
			t.Errorf("%s: plain status %d body %q", raw, resp.StatusCode, b)
		}
		_, err = u.DialContext(context.Background(), "tcp", "app.test:443")
		if !isKind(err, ErrAuthFailed) {
			t.Errorf("%s: want ErrAuthFailed, got %v", raw, err)
		}
		mu.Lock()
		if len(seen) == 0 || !isKind(seen[0], ErrAuthFailed) {
			t.Errorf("%s: OnUpstreamResult saw %v", raw, seen)
		}
		for _, e := range seen {
			if e != nil && (strings.Contains(e.Error(), secretPass) || strings.Contains(e.Error(), secretUser)) {
				t.Errorf("credential in error %q", e)
			}
		}
		mu.Unlock()
		f.Close()
	}
	if s := logBuf.String(); strings.Contains(s, secretPass) || strings.Contains(s, secretUser) || s == "" {
		t.Errorf("log leaked credentials or was empty: %q", s)
	}
}

func TestRefusedTargetMapsTo502(t *testing.T) {
	tb := newTestbed(t)
	sp := newFakeSOCKS5(t, tb.fnet, "", "")
	u, _ := ParseUpstream("socks5://" + sp.addr())
	f := startForwarder(t, Options{Upstream: u})
	if _, _, code := rawConnect(t, f, "nowhere.test:443"); code != 502 {
		t.Fatalf("status %d", code)
	}
	_, err := u.DialContext(context.Background(), "tcp", "nowhere.test:443")
	if !isKind(err, ErrTargetRefused) {
		t.Fatalf("want ErrTargetRefused, got %v", err)
	}
	hp := newFakeHTTPProxy(t, tb.fnet, "", "", nil)
	hu, _ := ParseUpstream("http://" + hp.addr())
	_, err = hu.DialContext(context.Background(), "tcp", "nowhere.test:443")
	if !isKind(err, ErrTargetRefused) {
		t.Fatalf("want ErrTargetRefused, got %v", err)
	}
}

func TestUpstreamTimeoutMapsTo504(t *testing.T) {
	silent := startFakeServer(t, nil, func(c net.Conn) { io.Copy(io.Discard, c) })
	u, _ := ParseUpstream("http://"+silent.addr(), WithHandshakeTimeout(100*time.Millisecond))
	f := startForwarder(t, Options{Upstream: u})
	if _, _, code := rawConnect(t, f, "app.test:443"); code != 504 {
		t.Fatalf("status %d", code)
	}
}

func TestNoHeadersAddedAndCasePreserved(t *testing.T) {
	tb := newTestbed(t)
	for _, uc := range upstreamMatrix(t, tb) {
		t.Run(uc.name, func(t *testing.T) {
			before, _ := tb.origin.snapshot()
			f := startForwarder(t, Options{Upstream: uc.up})
			c, err := net.Dial("tcp", f.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			req := "GET http://plain.test/a?b=1 HTTP/1.1\r\n" +
				"Host: plain.test\r\n" +
				"Proxy-Connection: keep-alive\r\n" +
				"sec-ch-ua: \"Chromium\";v=\"140\"\r\n" +
				"Proxy-Authorization: Basic Y2xpZW50OnNlbnQ=\r\n" +
				"Upgrade-Insecure-Requests: 1\r\n" +
				"Accept: */*\r\n\r\n"
			io.WriteString(c, req)
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatal(err)
			}
			io.ReadAll(resp.Body)
			if resp.Header.Get("Keep-Alive") != "" {
				t.Error("hop-by-hop Keep-Alive leaked to the browser")
			}
			heads, _ := tb.origin.snapshot()
			head := heads[len(before)]
			want := "GET /a?b=1 HTTP/1.1\r\nHost: plain.test\r\n"
			if !strings.HasPrefix(head, want) {
				t.Fatalf("origin head %q", head)
			}
			lower := strings.ToLower(head)
			for _, bad := range []string{"via:", "x-forwarded-for:", "forwarded:", "proxy-authorization:", "proxy-connection:", "user-agent:", "x-real-ip:"} {
				if strings.Contains(lower, bad) {
					t.Errorf("origin saw %q in %q", bad, head)
				}
			}
			if !strings.Contains(head, "sec-ch-ua: \"Chromium\";v=\"140\"\r\nUpgrade-Insecure-Requests: 1\r\nAccept: */*\r\n") {
				t.Errorf("header order or case changed: %q", head)
			}
			if uc.name == "socks5" || uc.name == "direct" {
				// Talking straight to the server, Proxy-Connection becomes
				// Connection in the same place, as a browser would send it.
				if !strings.Contains(head, "Host: plain.test\r\nConnection: keep-alive\r\nsec-ch-ua") {
					t.Errorf("connection header not translated in place: %q", head)
				}
			}
		})
	}
}

func TestPlainHTTPKeepAliveChunkedAndClose(t *testing.T) {
	tb := newTestbed(t)
	sp := newFakeSOCKS5(t, tb.fnet, "", "")
	u, _ := ParseUpstream("socks5://" + sp.addr())
	f := startForwarder(t, Options{Upstream: u})
	_, conns0 := tb.origin.snapshot()
	c, _ := net.Dial("tcp", f.Addr().String())
	defer c.Close()
	br := bufio.NewReader(c)
	read := func() (*http.Response, string) {
		t.Helper()
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	io.WriteString(c, "POST http://plain.test/up HTTP/1.1\r\nHost: plain.test\r\nContent-Length: 5\r\n\r\nhello")
	if _, b := read(); b != "path=/up body=5" {
		t.Fatalf("got %q", b)
	}
	chunked := "3\r\nabc\r\n4;ext=1\r\ndefg\r\n0\r\nX-T: 1\r\n\r\n"
	io.WriteString(c, "POST http://plain.test/chunk HTTP/1.1\r\nHost: plain.test\r\nTransfer-Encoding: chunked\r\nX-Chunked-Response: 1\r\n\r\n"+chunked)
	resp, b := read()
	// The origin counts raw framed bytes: chunk extensions and trailers
	// arrive byte for byte.
	if b != fmt.Sprintf("path=/chunk body=%d", len(chunked)) || resp.Trailer.Get("X-Done") != "yes" {
		t.Fatalf("got %q trailer %v", b, resp.Trailer)
	}
	_, conns1 := tb.origin.snapshot()
	if conns1-conns0 != 1 {
		t.Errorf("keep-alive not reused: %d origin connections", conns1-conns0)
	}
	io.WriteString(c, "GET http://plain.test/end HTTP/1.1\r\nHost: plain.test\r\nX-Close-Delimited: 1\r\n\r\n")
	resp, b = read()
	if b != "path=/end body=0" || !resp.Close {
		t.Fatalf("got %q close=%v", b, resp.Close)
	}
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("connection should close after a close-delimited body")
	}
}

func TestBadRequestsRejected(t *testing.T) {
	tb := newTestbed(t)
	f := startForwarder(t, Options{Upstream: Direct(WithDialer(tb.directDialer()))})
	for _, req := range []string{
		"GET / HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET https://plain.test/ HTTP/1.1\r\nHost: x\r\n\r\n",
		"CONNECT nohost HTTP/1.1\r\n\r\n",
		"POST http://plain.test/ HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n",
		"GET http://plain.test/ HTTP/1.1\r\nBad Header: x\r\n\r\n",
		"GET http://plain.test/ HTTP/1.1\r\nA: b\r\n folded\r\n\r\n",
	} {
		c, _ := net.Dial("tcp", f.Addr().String())
		io.WriteString(c, req)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		c.Close()
		if err != nil || resp.StatusCode != 400 {
			t.Errorf("%q: got %v %v", req, resp, err)
		}
	}
}

func TestOversizedAndSlowHeadersBounded(t *testing.T) {
	tb := newTestbed(t)
	f := startForwarder(t, Options{
		Upstream:         Direct(WithDialer(tb.directDialer())),
		MaxHeaderBytes:   1024,
		HandshakeTimeout: 200 * time.Millisecond,
	})
	c, _ := net.Dial("tcp", f.Addr().String())
	defer c.Close()
	go io.WriteString(c, "GET http://plain.test/ HTTP/1.1\r\nX-Big: "+strings.Repeat("a", 64<<10)+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != 431 {
		t.Fatalf("oversized header: %v %v", resp, err)
	}

	// Slow loris: a head that never finishes is dropped after the timeout.
	s, _ := net.Dial("tcp", f.Addr().String())
	defer s.Close()
	io.WriteString(s, "GET http://plain.test/ HTTP/1.1\r\nHost: plain.test\r\n")
	start := time.Now()
	s.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := s.Read(make([]byte, 64))
	if err == nil || n != 0 {
		t.Fatalf("slow client not dropped: n=%d err=%v", n, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("slow client held for %v", time.Since(start))
	}

	// An established tunnel has no deadline: it outlives HandshakeTimeout.
	tc, tbr, code := rawConnect(t, f, "echo.test:7")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	time.Sleep(400 * time.Millisecond)
	if err := echoRoundTrip(tc, tbr, "still-open"); err != nil {
		t.Fatal(err)
	}
}

// fakeAddrListener reports every accepted connection as coming from a
// non-loopback address.
type fakeAddrListener struct {
	net.Listener
	remote net.Addr
}

type fakeAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c *fakeAddrConn) RemoteAddr() net.Addr { return c.remote }

func (l *fakeAddrListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &fakeAddrConn{Conn: c, remote: l.remote}, nil
}

func TestNonLoopbackPeersRefused(t *testing.T) {
	tb := newTestbed(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	var logBuf syncBuffer
	u, _ := ParseUpstream("http://"+secretUser+":"+secretPass+"@127.0.0.1:1", WithDialer(tb.directDialer()))
	f := newForwarder(Options{Upstream: u, Logger: slog.New(slog.NewTextHandler(&logBuf, nil))},
		&fakeAddrListener{Listener: ln, remote: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 5555}})
	defer f.Close()
	c, _ := net.Dial("tcp", ln.Addr().String())
	defer c.Close()
	io.WriteString(c, "CONNECT echo.test:7 HTTP/1.1\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _ := c.Read(make([]byte, 16))
	if n != 0 {
		t.Fatal("non-loopback peer got a response")
	}
	if st := f.Stats(); st.Rejected != 1 || st.Accepted != 0 {
		t.Fatalf("stats %+v", st)
	}
	if s := logBuf.String(); !strings.Contains(s, "10.1.2.3") || strings.Contains(s, secretPass) || strings.Contains(s, secretUser) {
		t.Fatalf("log %q", s)
	}

	// AllowPeer can refuse loopback peers too.
	g := startForwarder(t, Options{Upstream: Direct(), AllowPeer: func(net.Addr) bool { return false }})
	d, _ := net.Dial("tcp", g.Addr().String())
	defer d.Close()
	d.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, _ := d.Read(make([]byte, 1)); n != 0 || g.Stats().Rejected != 1 {
		t.Fatal("AllowPeer not applied")
	}

	if _, err := NewForwarder(Options{Upstream: Direct(), ListenAddr: "0.0.0.0:0"}); err == nil {
		t.Fatal("non-loopback listen address accepted")
	}
	if _, err := NewForwarder(Options{Upstream: Direct(), ListenAddr: "localhost:0"}); err == nil {
		t.Fatal("host name listen address accepted")
	}
}

func TestRotateCutAndDrain(t *testing.T) {
	tb := newTestbed(t)
	pa := newFakeHTTPProxy(t, tb.fnet, "", "", nil)
	pb := newFakeHTTPProxy(t, tb.fnet, "", "", nil)
	ua, _ := ParseUpstream("http://" + pa.addr())
	ub, _ := ParseUpstream("http://" + pb.addr())

	f := startForwarder(t, Options{Upstream: ua})
	c1, br1, _ := rawConnect(t, f, "echo.test:7")
	if err := echoRoundTrip(c1, br1, "a1"); err != nil {
		t.Fatal(err)
	}
	// Drain: the old tunnel keeps working, new ones go to B.
	if n, err := f.SetUpstream(ub, RotateDrain); err != nil || n != 0 {
		t.Fatalf("drain cut %d %v", n, err)
	}
	if err := echoRoundTrip(c1, br1, "a2"); err != nil {
		t.Fatalf("drained tunnel broke: %v", err)
	}
	c2, br2, _ := rawConnect(t, f, "echo.test:7")
	if err := echoRoundTrip(c2, br2, "b1"); err != nil {
		t.Fatal(err)
	}
	if ca, _, _, _ := pa.snapshot(); len(ca) != 1 {
		t.Fatalf("A saw %v", ca)
	}
	if cb, _, _, _ := pb.snapshot(); len(cb) != 1 {
		t.Fatalf("B saw %v", cb)
	}

	// Cut: everything on an older upstream closes at once.
	start := time.Now()
	n, err := f.SetUpstream(ua, RotateCut)
	if err != nil || n != 2 {
		t.Fatalf("cut %d %v", n, err)
	}
	for _, c := range []net.Conn{c1, c2} {
		c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatal("tunnel survived a cut rotation")
		}
	}
	c3, br3, _ := rawConnect(t, f, "echo.test:7")
	if err := echoRoundTrip(c3, br3, "a3"); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("rotation took %v", time.Since(start))
	}
	if ca, _, _, _ := pa.snapshot(); len(ca) != 2 {
		t.Fatalf("A saw %v", ca)
	}
	if f.Upstream() != ua {
		t.Fatal("Upstream() not updated")
	}
}

func TestCloseShutsTunnelsAndGoroutines(t *testing.T) {
	tb := newTestbed(t)
	sp := newFakeSOCKS5(t, tb.fnet, "", "")
	u, _ := ParseUpstream("socks5://" + sp.addr())
	f, err := NewForwarder(Options{Upstream: u})
	if err != nil {
		t.Fatal(err)
	}
	var tunnels []net.Conn
	var tunnelReaders []io.Reader
	for i := 0; i < 5; i++ {
		c, br, _ := rawConnect(t, f, "echo.test:7")
		if err := echoRoundTrip(c, br, "x"); err != nil {
			t.Fatal(err)
		}
		tunnels = append(tunnels, c)
		tunnelReaders = append(tunnelReaders, br)
	}
	// A keep-alive plain connection and an idle connection mid-head.
	k, _ := net.Dial("tcp", f.Addr().String())
	defer k.Close()
	io.WriteString(k, "GET http://plain.test/ HTTP/1.1\r\nHost: plain.test\r\n\r\n")
	kbr := bufio.NewReader(k)
	resp, err := http.ReadResponse(kbr, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Consume the whole response: its body may arrive in a later segment
	// than the head, and bytes sent before Close are not a leak.
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	idle, _ := net.Dial("tcp", f.Addr().String())
	defer idle.Close()
	io.WriteString(idle, "GET http://pl")
	time.Sleep(50 * time.Millisecond)
	if st := f.Stats(); st.ActiveTunnels != 5 || st.Active != 7 {
		t.Fatalf("stats before close %+v", st)
	}

	done := make(chan struct{})
	go func() { f.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung")
	}
	readers := append(append([]io.Reader{}, tunnelReaders...), kbr, idle)
	for i, c := range append(tunnels, k, idle) {
		c.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 256)
		if n, err := readers[i].Read(buf); err == nil {
			t.Fatalf("connection %d carried %q after Close", i, buf[:n])
		}
	}
	if st := f.Stats(); st.Active != 0 || st.ActiveTunnels != 0 {
		t.Fatalf("stats after close %+v", st)
	}
	if _, err := net.Dial("tcp", f.Addr().String()); err == nil {
		t.Fatal("still listening after Close")
	}
	if err := f.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := f.SetUpstream(u, RotateCut); err == nil {
		t.Fatal("SetUpstream after Close should fail")
	}
	waitNoForwarderGoroutines(t)
}

func TestConcurrentUseWithRotation(t *testing.T) {
	tb := newTestbed(t)
	s1 := newFakeSOCKS5(t, tb.fnet, secretUser, secretPass)
	s2 := newFakeSOCKS5(t, tb.fnet, secretUser, secretPass)
	h1 := newFakeHTTPProxy(t, tb.fnet, secretUser, secretPass, nil)
	var ups []*Upstream
	for _, raw := range []string{"socks5://" + s1.addr(), "socks5://" + s2.addr(), "http://" + h1.addr()} {
		u, _ := ParseUpstream(raw, WithCredentials(secretUser, secretPass))
		ups = append(ups, u)
	}
	f := startForwarder(t, Options{Upstream: ups[0]})
	cl := tb.httpsClient(f)
	stop := make(chan struct{})
	var rot sync.WaitGroup
	rot.Add(1)
	go func() {
		defer rot.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			f.SetUpstream(ups[i%len(ups)], RotateDrain)
			_ = f.Stats()
		}
	}()
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				resp, err := cl.Get("https://app.test/c")
				if err != nil {
					errs <- err
					continue
				}
				io.ReadAll(resp.Body)
				resp.Body.Close()
				resp, err = cl.Get("http://plain.test/c")
				if err != nil {
					errs <- err
					continue
				}
				io.ReadAll(resp.Body)
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	close(stop)
	rot.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	// A cut under load must not panic or race either.
	for i := 0; i < 3; i++ {
		f.SetUpstream(ups[i%len(ups)], RotateCut)
		f.CloseTunnels()
	}
}

func isKind(err, kind error) bool {
	ue, ok := err.(*UpstreamError)
	return ok && ue.Kind == kind
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// scriptedOrigin answers every request head with the given raw response and
// records the heads it saw.
func scriptedOrigin(t *testing.T, response string) (*fakeServer, chan string) {
	heads := make(chan string, 16)
	s := startFakeServer(t, nil, func(c net.Conn) {
		br := bufio.NewReader(c)
		for {
			h, err := readHeaderBlock(br)
			if err != nil {
				return
			}
			heads <- string(h.bytes())
			io.WriteString(c, response)
		}
	})
	return s, heads
}

func TestConnectionCannotNominateContentLength(t *testing.T) {
	o, heads := scriptedOrigin(t, "HTTP/1.1 200 OK\r\nContent-Length: 3\r\nConnection: content-length\r\n\r\nabc")
	f := startForwarder(t, Options{Upstream: Direct()})
	c, _ := net.Dial("tcp", f.Addr().String())
	defer c.Close()
	fmt.Fprintf(c, "POST http://%s/ HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\nConnection: content-length\r\n\r\nhi", o.addr())
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != "abc" || resp.ContentLength != 3 {
		t.Fatalf("response %q cl=%d", b, resp.ContentLength)
	}
	if h := <-heads; !strings.Contains(h, "Content-Length: 2\r\n") {
		t.Fatalf("origin head lost Content-Length: %q", h)
	}
}

func TestOrigin407NeverReachesBrowser(t *testing.T) {
	o, _ := scriptedOrigin(t, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=x\r\nContent-Length: 0\r\n\r\n")
	var reported []error
	var mu sync.Mutex
	f := startForwarder(t, Options{Upstream: Direct(), OnUpstreamResult: func(_ *Upstream, err error) {
		mu.Lock()
		reported = append(reported, err)
		mu.Unlock()
	}})
	c, _ := net.Dial("tcp", f.Addr().String())
	defer c.Close()
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: x\r\n\r\n", o.addr())
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != 502 || resp.Header.Get("Proxy-Authenticate") != "" {
		t.Fatalf("got %v %v", resp, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, e := range reported {
		if e != nil {
			t.Fatalf("an origin 407 was blamed on the upstream: %v", e)
		}
	}
}

func TestBareCRInResponseHeaderGives502(t *testing.T) {
	o, _ := scriptedOrigin(t, "HTTP/1.1 200 OK\r\nX-A: a\rSet-Cookie: x=1\r\nContent-Length: 0\r\n\r\n")
	f := startForwarder(t, Options{Upstream: Direct()})
	c, _ := net.Dial("tcp", f.Addr().String())
	defer c.Close()
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: x\r\n\r\n", o.addr())
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != 502 {
		t.Fatalf("got %v %v", resp, err)
	}
}

func TestCloseCancelledDialNotReported(t *testing.T) {
	accepted := make(chan struct{}, 1)
	silent := startFakeServer(t, nil, func(c net.Conn) { accepted <- struct{}{}; io.Copy(io.Discard, c) })
	u, _ := ParseUpstream("socks5://" + silent.addr())
	var mu sync.Mutex
	var reported []error
	f, _ := NewForwarder(Options{Upstream: u, OnUpstreamResult: func(_ *Upstream, err error) {
		mu.Lock()
		reported = append(reported, err)
		mu.Unlock()
	}})
	c, _ := net.Dial("tcp", f.Addr().String())
	defer c.Close()
	io.WriteString(c, "CONNECT app.test:443 HTTP/1.1\r\n\r\n")
	<-accepted
	f.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(reported) != 0 {
		t.Fatalf("cancelled dial reported: %v", reported)
	}
}

func TestStaleConnectionRetryOnlyForIdempotent(t *testing.T) {
	// The origin answers one request per connection without saying so,
	// then closes: the next request on the cached connection finds it dead.
	var mu sync.Mutex
	var methods []string
	o := startFakeServer(t, nil, func(c net.Conn) {
		h, err := readHeaderBlock(bufio.NewReader(c))
		if err != nil {
			return
		}
		m, _, _, _ := parseRequestLine(h.start)
		mu.Lock()
		methods = append(methods, m)
		mu.Unlock()
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	})
	f := startForwarder(t, Options{Upstream: Direct()})
	run := func(method string) int {
		c, _ := net.Dial("tcp", f.Addr().String())
		defer c.Close()
		br := bufio.NewReader(c)
		for i := 0; i < 2; i++ {
			fmt.Fprintf(c, "%s http://%s/ HTTP/1.1\r\nHost: x\r\n\r\n", method, o.addr())
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}
			io.ReadAll(resp.Body)
			if i == 1 {
				return resp.StatusCode
			}
			time.Sleep(50 * time.Millisecond)
		}
		return 0
	}
	if code := run("GET"); code != 200 {
		t.Fatalf("GET retry: %d", code)
	}
	if code := run("DELETE"); code != 502 {
		t.Fatalf("DELETE must not be replayed: %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(strings.Join(methods, " "), "DELETE"); n != 1 {
		t.Fatalf("DELETE reached the origin %d times", n)
	}
}

func TestBrowserThatStopsReadingIsDropped(t *testing.T) {
	big := strings.Repeat("x", 8<<20)
	o, _ := scriptedOrigin(t, fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(big), big))
	f := startForwarder(t, Options{Upstream: Direct(), WriteStallTimeout: 200 * time.Millisecond})
	c, _ := net.DialTCP("tcp", nil, f.Addr().(*net.TCPAddr))
	defer c.Close()
	c.SetReadBuffer(4096)
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: x\r\n\r\n", o.addr())
	deadline := time.Now().Add(5 * time.Second)
	for f.Stats().Active != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a browser that never reads still holds the connection")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
