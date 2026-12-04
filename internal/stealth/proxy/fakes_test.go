package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Everything here runs on loopback. Fake upstreams resolve the made-up
// ".test" names through fakeNet, never through DNS, which is how the tests
// show that names travel to the upstream unresolved.

type fakeNet struct {
	mu    sync.Mutex
	hosts map[string]string
}

func newFakeNet() *fakeNet { return &fakeNet{hosts: map[string]string{}} }

func (n *fakeNet) add(hostport, addr string) {
	n.mu.Lock()
	n.hosts[hostport] = addr
	n.mu.Unlock()
}

var errFakeNoHost = errors.New("fake: unknown host")

func (n *fakeNet) dial(hostport string) (net.Conn, error) {
	n.mu.Lock()
	addr, ok := n.hosts[hostport]
	n.mu.Unlock()
	if !ok {
		return nil, errFakeNoHost
	}
	return net.Dial("tcp", addr)
}

// fakeServer owns a listener, its connections and goroutines.
type fakeServer struct {
	ln    net.Listener
	wg    sync.WaitGroup
	mu    sync.Mutex
	conns map[net.Conn]struct{}
	done  bool
}

func startFakeServer(t *testing.T, tlsCfg *tls.Config, handle func(net.Conn)) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if tlsCfg != nil {
		ln = tls.NewListener(ln, tlsCfg)
	}
	s := &fakeServer{ln: ln, conns: map[net.Conn]struct{}{}}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if s.done {
				s.mu.Unlock()
				c.Close()
				return
			}
			s.conns[c] = struct{}{}
			s.wg.Add(1)
			s.mu.Unlock()
			go func() {
				defer s.wg.Done()
				defer func() {
					c.Close()
					s.mu.Lock()
					delete(s.conns, c)
					s.mu.Unlock()
				}()
				handle(c)
			}()
		}
	}()
	t.Cleanup(s.close)
	return s
}

func (s *fakeServer) addr() string { return s.ln.Addr().String() }

func (s *fakeServer) close() {
	s.mu.Lock()
	s.done = true
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	s.ln.Close()
	s.wg.Wait()
}

func fakePipe(a net.Conn, ar io.Reader, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(b, ar); done <- struct{}{} }()
	go func() { io.Copy(a, b); done <- struct{}{} }()
	<-done
	a.Close()
	b.Close()
	<-done
}

// fakeHTTPProxy is an HTTP(S) proxy requiring Basic auth when user is set.
type fakeHTTPProxy struct {
	*fakeServer
	user, pass string
	fnet       *fakeNet

	mu        sync.Mutex
	connects  []string
	requests  []string
	usernames []string
	authSeen  []string
}

func newFakeHTTPProxy(t *testing.T, fnet *fakeNet, user, pass string, tlsCfg *tls.Config) *fakeHTTPProxy {
	p := &fakeHTTPProxy{user: user, pass: pass, fnet: fnet}
	p.fakeServer = startFakeServer(t, tlsCfg, p.handle)
	return p
}

func (p *fakeHTTPProxy) snapshot() (connects, requests, usernames, auths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...), append([]string(nil), p.requests...),
		append([]string(nil), p.usernames...), append([]string(nil), p.authSeen...)
}

func (p *fakeHTTPProxy) handle(c net.Conn) {
	br := bufio.NewReader(c)
	for {
		h, err := readHeaderBlock(br)
		if err != nil {
			return
		}
		method, target, proto, err := parseRequestLine(h.start)
		if err != nil {
			return
		}
		auth := ""
		if v := h.values("Proxy-Authorization"); len(v) > 0 {
			auth = v[0]
		}
		user := ""
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic ")); err == nil {
			user, _, _ = strings.Cut(string(raw), ":")
		}
		p.mu.Lock()
		p.authSeen = append(p.authSeen, auth)
		p.usernames = append(p.usernames, user)
		if method == "CONNECT" {
			p.connects = append(p.connects, target)
		} else {
			p.requests = append(p.requests, h.start)
		}
		p.mu.Unlock()
		if p.user != "" {
			want := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.pass))
			// Accept any username with the right password, so sticky
			// usernames work against this fake.
			okPass := false
			if raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic ")); err == nil {
				_, pw, _ := strings.Cut(string(raw), ":")
				okPass = pw == p.pass && strings.HasPrefix(auth, "Basic ")
			}
			if auth != want && !okPass {
				io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"fake\"\r\nContent-Length: 0\r\n\r\n")
				return
			}
		}
		if method == "CONNECT" {
			oc, err := p.fnet.dial(target)
			if err != nil {
				io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
				return
			}
			io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
			fakePipe(c, br, oc)
			return
		}
		_, tgt, path, ok := splitAbsoluteHTTP(target)
		if !ok {
			io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
			return
		}
		oc, err := p.fnet.dial(tgt)
		if err != nil {
			io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
			return
		}
		out := &headerBlock{start: method + " " + path + " " + proto}
		for _, l := range h.lines {
			n := lineName(l)
			if strings.EqualFold(n, "Proxy-Authorization") || strings.EqualFold(n, "Proxy-Connection") {
				continue
			}
			out.lines = append(out.lines, l)
		}
		if !relayOnce(c, br, oc, out, h, method) {
			oc.Close()
			return
		}
		oc.Close()
	}
}

// relayOnce sends one request head+body to oc and copies the response back.
func relayOnce(c net.Conn, br *bufio.Reader, oc net.Conn, out, h *headerBlock, method string) bool {
	if _, err := oc.Write(out.bytes()); err != nil {
		return false
	}
	k, n, err := requestFraming(h)
	if err != nil || copyBody(oc, br, k, n) != nil {
		return false
	}
	obr := bufio.NewReader(oc)
	rh, err := readHeaderBlock(obr)
	if err != nil {
		return false
	}
	_, code, err := parseStatusLine(rh.start)
	if err != nil {
		return false
	}
	if _, err := c.Write(rh.bytes()); err != nil {
		return false
	}
	rk, rn, err := responseFraming(rh, code, method)
	if err != nil || copyBody(c, obr, rk, rn) != nil {
		return false
	}
	return rk != bodyUntilClose
}

// fakeSOCKS5 is a SOCKS5 server; with user set it requires RFC 1929 auth.
type fakeSOCKS5 struct {
	*fakeServer
	user, pass string
	fnet       *fakeNet

	mu      sync.Mutex
	atyps   []byte
	targets []string
	users   []string
}

func newFakeSOCKS5(t *testing.T, fnet *fakeNet, user, pass string) *fakeSOCKS5 {
	s := &fakeSOCKS5{user: user, pass: pass, fnet: fnet}
	s.fakeServer = startFakeServer(t, nil, s.handle)
	return s
}

func (s *fakeSOCKS5) snapshot() (atyps []byte, targets, users []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.atyps...), append([]string(nil), s.targets...), append([]string(nil), s.users...)
}

func (s *fakeSOCKS5) handle(c net.Conn) {
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	offered := func(m byte) bool {
		for _, x := range methods {
			if x == m {
				return true
			}
		}
		return false
	}
	if s.user != "" {
		if !offered(2) {
			c.Write([]byte{5, 0xff})
			return
		}
		c.Write([]byte{5, 2})
		var vl [2]byte
		if _, err := io.ReadFull(c, vl[:]); err != nil {
			return
		}
		u := make([]byte, vl[1])
		io.ReadFull(c, u)
		var pl [1]byte
		io.ReadFull(c, pl[:])
		pw := make([]byte, pl[0])
		io.ReadFull(c, pw)
		s.mu.Lock()
		s.users = append(s.users, string(u))
		s.mu.Unlock()
		if string(pw) != s.pass {
			c.Write([]byte{1, 1})
			return
		}
		c.Write([]byte{1, 0})
	} else {
		c.Write([]byte{5, 0})
	}
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		io.ReadFull(c, b)
		host = net.IP(b).String()
	case 4:
		b := make([]byte, 16)
		io.ReadFull(c, b)
		host = net.IP(b).String()
	case 3:
		var l [1]byte
		io.ReadFull(c, l[:])
		b := make([]byte, l[0])
		io.ReadFull(c, b)
		host = string(b)
	default:
		return
	}
	var pb [2]byte
	if _, err := io.ReadFull(c, pb[:]); err != nil {
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb[:]))))
	s.mu.Lock()
	s.atyps = append(s.atyps, req[3])
	s.targets = append(s.targets, target)
	s.mu.Unlock()
	oc, err := s.fnet.dial(target)
	if err != nil {
		c.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	// Reply with a domain-type bound address to exercise that parse path.
	c.Write([]byte{5, 0, 0, 3, 4, 'b', 'n', 'd', 'x', 0x1f, 0x90})
	fakePipe(c, c, oc)
}

// rawOrigin is a plain HTTP server that records each request head verbatim.
type rawOrigin struct {
	*fakeServer
	mu    sync.Mutex
	heads []string
	conns int
}

func newRawOrigin(t *testing.T) *rawOrigin {
	o := &rawOrigin{}
	o.fakeServer = startFakeServer(t, nil, o.handle)
	return o
}

func (o *rawOrigin) snapshot() ([]string, int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.heads...), o.conns
}

func (o *rawOrigin) handle(c net.Conn) {
	o.mu.Lock()
	o.conns++
	o.mu.Unlock()
	br := bufio.NewReader(c)
	for {
		h, err := readHeaderBlock(br)
		if err != nil {
			return
		}
		o.mu.Lock()
		o.heads = append(o.heads, string(h.bytes()))
		o.mu.Unlock()
		k, n, err := requestFraming(h)
		if err != nil {
			return
		}
		cw := &countingWriter{w: io.Discard, n: new(atomic.Uint64)}
		if copyBody(cw, br, k, n) != nil {
			return
		}
		_, path, _, _ := parseRequestLine(h.start)
		body := fmt.Sprintf("path=%s body=%d", path, cw.n.Load())
		if len(h.values("X-Chunked-Response")) > 0 {
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-Done\r\n\r\n%x\r\n%s\r\n0\r\nX-Done: yes\r\n\r\n", len(body), body)
			continue
		}
		if len(h.values("X-Close-Delimited")) > 0 {
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n%s", body)
			return
		}
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nKeep-Alive: timeout=5\r\n\r\n%s", len(body), body)
	}
}

// testbed wires origins and the name map shared by the fake upstreams.
type testbed struct {
	fnet     *fakeNet
	tlsSrv   *httptest.Server
	clientTL *tls.Config // trusts tlsSrv; its cert is for example.com
	origin   *rawOrigin
	echo     *fakeServer
	proxyTLS *tls.Config // server side for https:// upstreams
}

func newTestbed(t *testing.T) *testbed {
	t.Helper()
	tb := &testbed{fnet: newFakeNet()}
	tb.tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ip":
			io.WriteString(w, "203.0.113.7\n")
		case "/json":
			io.WriteString(w, `{"ip":"198.51.100.4"}`)
		case "/fail":
			w.WriteHeader(503)
		default:
			io.WriteString(w, "secure "+r.URL.Path)
		}
	}))
	t.Cleanup(tb.tlsSrv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(tb.tlsSrv.Certificate())
	tb.clientTL = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	tb.proxyTLS = &tls.Config{Certificates: tb.tlsSrv.TLS.Certificates}
	tb.origin = newRawOrigin(t)
	tb.echo = startFakeServer(t, nil, func(c net.Conn) { io.Copy(c, c) })
	tb.fnet.add("app.test:443", tb.tlsSrv.Listener.Addr().String())
	tb.fnet.add("ip.test:443", tb.tlsSrv.Listener.Addr().String())
	tb.fnet.add("plain.test:80", tb.origin.addr())
	tb.fnet.add("echo.test:7", tb.echo.addr())
	return tb
}

// directDialer lets the direct upstream reach the made-up names.
func (tb *testbed) directDialer() DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return tb.fnet.dial(addr)
	}
}

// recordingDialer records every outbound dial an Upstream makes.
type recordingDialer struct {
	mu    sync.Mutex
	addrs []string
}

func (r *recordingDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	r.mu.Lock()
	r.addrs = append(r.addrs, addr)
	r.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func (r *recordingDialer) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.addrs...)
}

// startForwarder starts a forwarder and closes it at cleanup.
func startForwarder(t *testing.T, opts Options) *Forwarder {
	t.Helper()
	f, err := NewForwarder(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// httpsClient fetches through the forwarder; it never reuses connections.
func (tb *testbed) httpsClient(f *Forwarder) *http.Client {
	pu, _ := url.Parse(f.ProxyURL())
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(pu),
			TLSClientConfig:   tb.clientTL,
			DisableKeepAlives: true,
		},
	}
}

// rawConnect sends a CONNECT and returns the tunnel and the response status.
func rawConnect(t *testing.T, f *Forwarder, target string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	c, err := net.Dial("tcp", f.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	c.SetReadDeadline(time.Time{})
	if err != nil {
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	return c, br, resp.StatusCode
}

// echoRoundTrip writes msg into a tunnel to the echo server and reads it back.
func echoRoundTrip(c net.Conn, br *bufio.Reader, msg string) error {
	c.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.SetDeadline(time.Time{})
	if _, err := io.WriteString(c, msg); err != nil {
		return err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(br, buf); err != nil {
		return err
	}
	if string(buf) != msg {
		return fmt.Errorf("echo got %q want %q", buf, msg)
	}
	return nil
}

// waitNoForwarderGoroutines fails if any forwarder goroutine outlives Close.
func waitNoForwarderGoroutines(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		buf := make([]byte, 4<<20)
		s := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(s, "proxy.(*Forwarder)") && !strings.Contains(s, "proxy.(*clientConn)") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("forwarder goroutines still running:\n%s", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
