package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Forwarder defaults.
const (
	DefaultClientHandshakeTimeout = 15 * time.Second
	DefaultIdleTimeout            = 120 * time.Second
	DefaultMaxHeaderBytes         = 64 << 10
	DefaultMaxConns               = 512
	DefaultWriteStallTimeout      = 60 * time.Second
	// After one direction of a tunnel ends, the other gets this long to
	// finish before both are closed, so a peer that never closes its half
	// cannot pin the tunnel forever.
	tunnelHalfCloseGrace = 30 * time.Second
)

// Options configures a Forwarder.
type Options struct {
	// Upstream is where traffic goes. Required.
	Upstream *Upstream
	// ListenAddr must be a loopback IP with a port; default "127.0.0.1:0",
	// which gives every session its own random port.
	ListenAddr string
	// AllowPeer, if set, runs after the loopback check and may refuse more.
	AllowPeer func(remote net.Addr) bool
	// HandshakeTimeout bounds reading the browser's request head (a slow or
	// stalled client is dropped after it). Default 15s.
	HandshakeTimeout time.Duration
	// IdleTimeout bounds the wait for the next request on a kept-alive
	// plain HTTP connection. Default 120s. Tunnels have no idle limit.
	IdleTimeout time.Duration
	// MaxHeaderBytes bounds the browser's request head. Default 64 KiB.
	MaxHeaderBytes int
	// MaxConns bounds simultaneous browser connections. Default 512.
	MaxConns int
	// WriteStallTimeout bounds each write of a plain HTTP response to the
	// browser; a browser that stops reading is dropped. Default 60s.
	// Tunnels are not affected.
	WriteStallTimeout time.Duration
	// OnUpstreamResult is told the outcome of every new upstream connection
	// (nil on success). It runs on the connection's goroutine and must be
	// quick; Pool.Observer fits here.
	OnUpstreamResult func(u *Upstream, err error)
	// Logger receives debug and warning lines; nil discards them. Nothing
	// logged contains credentials.
	Logger *slog.Logger
}

// RotateMode says what SetUpstream does with connections already open.
type RotateMode int

const (
	// RotateDrain leaves open tunnels on the old upstream until they end.
	RotateDrain RotateMode = iota
	// RotateCut closes every connection still using an older upstream, so
	// the browser reconnects through the new one at once.
	RotateCut
)

// Stats is a snapshot of a forwarder's counters.
type Stats struct {
	Accepted       uint64 // browser connections accepted
	Rejected       uint64 // refused: non-loopback peer, AllowPeer, MaxConns
	Active         int64  // browser connections open now
	Tunnels        uint64 // CONNECT tunnels established
	ActiveTunnels  int64  // tunnels open now
	Requests       uint64 // plain HTTP requests forwarded
	UpstreamErrors uint64 // failed upstream connections
	BytesUp        uint64 // browser -> upstream bytes relayed (tunnel data, plain HTTP heads and bodies)
	BytesDown      uint64 // upstream -> browser bytes relayed
}

type upstreamRef struct {
	u   *Upstream
	gen uint64
}

// Forwarder is a per-session HTTP proxy on loopback that relays everything
// through one (swappable) upstream. Create it with NewForwarder and always
// Close it when the session ends.
type Forwarder struct {
	ln     net.Listener
	opts   Options
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc

	up     atomic.Pointer[upstreamRef]
	minGen atomic.Uint64 // connections bound to an older generation get cut

	mu     sync.Mutex
	conns  map[*clientConn]struct{}
	closed bool
	wg     sync.WaitGroup

	closeOnce sync.Once
	closeErr  error

	accepted, rejected, tunnels, requests, upErrs, bytesUp, bytesDown atomic.Uint64
	active, activeTunnels                                             atomic.Int64
}

// NewForwarder starts listening and serving at once.
func NewForwarder(opts Options) (*Forwarder, error) {
	if opts.ListenAddr == "" {
		opts.ListenAddr = "127.0.0.1:0"
	}
	ap, err := netip.ParseAddrPort(opts.ListenAddr)
	if err != nil || !ap.Addr().IsLoopback() {
		return nil, fmt.Errorf("proxy: listen address %q must be a loopback IP and port", opts.ListenAddr)
	}
	if opts.Upstream == nil {
		return nil, errors.New("proxy: an upstream is required")
	}
	ln, err := net.Listen("tcp", opts.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("proxy: listen: %w", err)
	}
	return newForwarder(opts, ln), nil
}

// newForwarder serves on an existing listener (tests use it to fake peers).
func newForwarder(opts Options, ln net.Listener) *Forwarder {
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = DefaultClientHandshakeTimeout
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}
	if opts.MaxHeaderBytes <= 0 {
		opts.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	if opts.MaxConns <= 0 {
		opts.MaxConns = DefaultMaxConns
	}
	if opts.WriteStallTimeout <= 0 {
		opts.WriteStallTimeout = DefaultWriteStallTimeout
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &Forwarder{ln: ln, opts: opts, log: log, ctx: ctx, cancel: cancel, conns: map[*clientConn]struct{}{}}
	f.up.Store(&upstreamRef{u: opts.Upstream, gen: 1})
	f.wg.Add(1)
	go f.serve()
	return f
}

// Addr is the listening address (127.0.0.1:port).
func (f *Forwarder) Addr() net.Addr { return f.ln.Addr() }

// ProxyURL is the value for Chrome's --proxy-server flag.
func (f *Forwarder) ProxyURL() string { return "http://" + f.ln.Addr().String() }

// Upstream is the upstream new connections use.
func (f *Forwarder) Upstream() *Upstream { return f.up.Load().u }

// SetUpstream swaps the upstream for new connections. With RotateCut, every
// connection still bound to an older upstream is closed; the count is
// returned. Plain HTTP keep-alive connections switch at their next request
// either way.
func (f *Forwarder) SetUpstream(u *Upstream, mode RotateMode) (int, error) {
	if u == nil {
		return 0, errors.New("proxy: an upstream is required")
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return 0, errors.New("proxy: forwarder closed")
	}
	gen := f.up.Load().gen + 1
	f.up.Store(&upstreamRef{u: u, gen: gen})
	var victims []*clientConn
	if mode == RotateCut {
		f.minGen.Store(gen)
		for cc := range f.conns {
			victims = append(victims, cc)
		}
	}
	f.mu.Unlock()
	n := 0
	for _, cc := range victims {
		if cc.cutIfOlder(gen) {
			n++
		}
	}
	f.log.Debug("proxy upstream rotated", "upstream", u, "cut", n)
	return n, nil
}

// CloseTunnels closes every open browser connection without changing the
// upstream, and reports how many were closed.
func (f *Forwarder) CloseTunnels() int {
	f.mu.Lock()
	victims := make([]*clientConn, 0, len(f.conns))
	for cc := range f.conns {
		victims = append(victims, cc)
	}
	f.mu.Unlock()
	for _, cc := range victims {
		cc.closeAll()
	}
	return len(victims)
}

// Stats returns the current counters.
func (f *Forwarder) Stats() Stats {
	return Stats{
		Accepted:       f.accepted.Load(),
		Rejected:       f.rejected.Load(),
		Active:         f.active.Load(),
		Tunnels:        f.tunnels.Load(),
		ActiveTunnels:  f.activeTunnels.Load(),
		Requests:       f.requests.Load(),
		UpstreamErrors: f.upErrs.Load(),
		BytesUp:        f.bytesUp.Load(),
		BytesDown:      f.bytesDown.Load(),
	}
}

// Close stops listening, closes every connection and waits until all of the
// forwarder's goroutines have returned. It is safe to call more than once.
func (f *Forwarder) Close() error {
	f.closeOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		victims := make([]*clientConn, 0, len(f.conns))
		for cc := range f.conns {
			victims = append(victims, cc)
		}
		f.mu.Unlock()
		f.cancel()
		f.closeErr = f.ln.Close()
		for _, cc := range victims {
			cc.closeAll()
		}
		f.wg.Wait()
	})
	return f.closeErr
}

func (f *Forwarder) serve() {
	defer f.wg.Done()
	backoff := 5 * time.Millisecond
	for {
		c, err := f.ln.Accept()
		if err != nil {
			if f.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// Usually fd exhaustion; back off instead of spinning.
			f.log.Warn("proxy accept failed", "err", err)
			select {
			case <-f.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Second)
			continue
		}
		backoff = 5 * time.Millisecond
		if !f.peerAllowed(c.RemoteAddr()) {
			f.rejected.Add(1)
			f.log.Warn("proxy refused a connection from a disallowed peer", "peer", c.RemoteAddr().String())
			_ = c.Close()
			continue
		}
		cc := &clientConn{f: f, c: c}
		f.mu.Lock()
		if f.closed || len(f.conns) >= f.opts.MaxConns {
			f.mu.Unlock()
			f.rejected.Add(1)
			_ = c.Close()
			continue
		}
		f.conns[cc] = struct{}{}
		f.wg.Add(1)
		f.mu.Unlock()
		f.accepted.Add(1)
		f.active.Add(1)
		go f.handle(cc)
	}
}

func (f *Forwarder) peerAllowed(a net.Addr) bool {
	ta, ok := a.(*net.TCPAddr)
	if !ok || !ta.IP.IsLoopback() {
		return false
	}
	return f.opts.AllowPeer == nil || f.opts.AllowPeer(a)
}

func (f *Forwarder) report(u *Upstream, err error) {
	if err != nil && f.ctx.Err() != nil {
		// Dials cut short by Close say nothing about the upstream.
		return
	}
	if err != nil {
		f.upErrs.Add(1)
		f.log.Warn("proxy upstream connection failed", "err", err)
	}
	if f.opts.OnUpstreamResult != nil {
		f.opts.OnUpstreamResult(u, err)
	}
}

// clientConn is one browser connection and the upstream connection it is
// currently using, if any.
type clientConn struct {
	f *Forwarder
	c net.Conn

	mu     sync.Mutex
	dead   bool
	up     net.Conn
	upLR   *limitedReader
	upBR   *bufio.Reader
	upKey  string
	upGen  uint64
	tunnel bool
}

func (cc *clientConn) closeAll() {
	cc.mu.Lock()
	cc.dead = true
	up := cc.up
	cc.mu.Unlock()
	_ = cc.c.Close()
	if up != nil {
		_ = up.Close()
	}
}

// cutIfOlder closes the connection if it is bound to an upstream older than gen.
func (cc *clientConn) cutIfOlder(gen uint64) bool {
	cc.mu.Lock()
	old := cc.up != nil && cc.upGen < gen
	cc.mu.Unlock()
	if old {
		cc.closeAll()
	}
	return old
}

// attach records the upstream connection. It refuses (and the caller must
// close everything) if the connection was closed meanwhile or a cut rotation
// happened while the dial was in flight.
func (cc *clientConn) attach(up net.Conn, lr *limitedReader, br *bufio.Reader, key string, gen uint64, tunnel bool) bool {
	cc.mu.Lock()
	if cc.dead {
		cc.mu.Unlock()
		_ = up.Close()
		return false
	}
	cc.up, cc.upLR, cc.upBR, cc.upKey, cc.upGen, cc.tunnel = up, lr, br, key, gen, tunnel
	cc.mu.Unlock()
	if gen < cc.f.minGen.Load() {
		cc.closeAll()
		return false
	}
	return true
}

func (cc *clientConn) detach() {
	cc.mu.Lock()
	up := cc.up
	cc.up, cc.upLR, cc.upBR, cc.upKey = nil, nil, nil, ""
	cc.mu.Unlock()
	if up != nil {
		_ = up.Close()
	}
}

func (f *Forwarder) handle(cc *clientConn) {
	defer func() {
		cc.closeAll()
		f.mu.Lock()
		delete(f.conns, cc)
		f.mu.Unlock()
		f.active.Add(-1)
		f.wg.Done()
	}()
	lr := &limitedReader{r: cc.c}
	br := bufio.NewReaderSize(lr, 4096)
	for first := true; ; first = false {
		lr.limit(f.opts.MaxHeaderBytes)
		if first {
			_ = cc.c.SetReadDeadline(time.Now().Add(f.opts.HandshakeTimeout))
		} else {
			_ = cc.c.SetReadDeadline(time.Now().Add(f.opts.IdleTimeout))
			if _, err := br.Peek(1); err != nil {
				return
			}
			_ = cc.c.SetReadDeadline(time.Now().Add(f.opts.HandshakeTimeout))
		}
		h, err := readHeaderBlock(br)
		if err != nil {
			switch {
			case errors.Is(err, errHeaderTooLarge):
				f.refuse(cc, simpleResponse(431, "Request Header Fields Too Large", "request header too large\n"))
			case errors.Is(err, errBadMessage):
				f.refuse(cc, simpleResponse(400, "Bad Request", "malformed request\n"))
			}
			return
		}
		lr.unlimit()
		_ = cc.c.SetReadDeadline(time.Time{})
		method, target, proto, err := parseRequestLine(h.start)
		if err != nil {
			f.reply(cc, simpleResponse(400, "Bad Request", "malformed request line\n"))
			return
		}
		if method == "CONNECT" {
			f.handleConnect(cc, br, target)
			return
		}
		if !f.handlePlain(cc, br, h, method, target, proto) {
			return
		}
	}
}

// reply writes a response of our own, bounded in time, before the caller
// closes the connection.
func (f *Forwarder) reply(cc *clientConn, b []byte) {
	_ = cc.c.SetWriteDeadline(time.Now().Add(f.opts.HandshakeTimeout))
	_, _ = cc.c.Write(b)
	_ = cc.c.SetWriteDeadline(time.Time{})
}

// refuseDrainBytes and refuseDrainTime bound how much of a refused request is read and thrown
// away after the answer (refuse).
const (
	refuseDrainBytes = 1 << 20
	refuseDrainTime  = time.Second
)

// refuse answers a request whose head was not read to its end, and makes sure the answer
// arrives. Closing a connection that still has unread bytes from the client resets it, and a
// reset can discard the answer before the client has read it (always on Windows, sometimes
// elsewhere). So the answer is followed by the end of our side only, and what the client is
// still sending is read and thrown away, within refuseDrainBytes and the shorter of
// refuseDrainTime and the handshake timeout, before the caller closes the connection.
func (f *Forwarder) refuse(cc *clientConn, b []byte) {
	f.reply(cc, b)
	if hc, ok := cc.c.(interface{ CloseWrite() error }); ok {
		_ = hc.CloseWrite()
	}
	_ = cc.c.SetReadDeadline(time.Now().Add(min(refuseDrainTime, f.opts.HandshakeTimeout)))
	_, _ = io.CopyN(io.Discard, cc.c, refuseDrainBytes)
}

// replyError turns an upstream failure into a neutral 502/504. The upstream's
// own status (407 above all) never reaches the browser.
func (f *Forwarder) replyError(cc *clientConn, err error) {
	code := StatusForError(err)
	reason := "Bad Gateway"
	if code == 504 {
		reason = "Gateway Timeout"
	}
	body := "upstream proxy error\n"
	switch {
	case errors.Is(err, ErrAuthFailed):
		body = "upstream proxy authentication failed\n"
	case errors.Is(err, ErrUnreachable):
		body = "upstream proxy unreachable\n"
	case errors.Is(err, ErrTimeout):
		body = "upstream proxy timed out\n"
	case errors.Is(err, ErrTargetRefused):
		body = "upstream proxy could not reach the destination\n"
	}
	f.reply(cc, simpleResponse(code, reason, body))
}

func (f *Forwarder) handleConnect(cc *clientConn, br *bufio.Reader, target string) {
	if _, err := splitTarget(target); err != nil {
		f.reply(cc, simpleResponse(400, "Bad Request", "invalid CONNECT target\n"))
		return
	}
	ref := f.up.Load()
	up, err := ref.u.DialContext(f.ctx, "tcp", target)
	f.report(ref.u, err)
	if err != nil {
		f.log.Debug("proxy CONNECT failed", "target", target, "err", err)
		f.replyError(cc, err)
		return
	}
	if !cc.attach(up, nil, nil, target, ref.gen, true) {
		return
	}
	f.reply(cc, []byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	f.tunnels.Add(1)
	f.activeTunnels.Add(1)
	defer f.activeTunnels.Add(-1)
	f.pipe(cc, br, up)
}

// pipe copies both ways until both directions end, half-closing as each
// side finishes. No deadlines apply while data flows.
func (f *Forwarder) pipe(cc *clientConn, br *bufio.Reader, up net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(&countingWriter{w: up, n: &f.bytesUp}, br)
		closeWrite(up)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(&countingWriter{w: cc.c, n: &f.bytesDown}, up)
		closeWrite(cc.c)
		done <- struct{}{}
	}()
	<-done
	t := time.NewTimer(tunnelHalfCloseGrace)
	select {
	case <-done:
		t.Stop()
	case <-t.C:
		cc.closeAll()
		<-done
	}
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

type countingWriter struct {
	w io.Writer
	n *atomic.Uint64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(uint64(n))
	return n, err
}

// Hop-by-hop request headers that never leave the forwarder. Connection and
// Proxy-Connection are handled separately.
var hopRequestHeaders = []string{"Keep-Alive", "Proxy-Authorization", "Proxy-Authenticate", "TE", "Upgrade"}

// Hop-by-hop response headers removed before the browser sees them.
var hopResponseHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Upgrade", "TE"}

// splitAbsoluteHTTP takes "http://authority/path?q" apart. User info and the
// fragment are dropped; the authority gets the default port when needed.
func splitAbsoluteHTTP(uri string) (authority, target, path string, ok bool) {
	if len(uri) < 7 || !strings.EqualFold(uri[:7], "http://") {
		return "", "", "", false
	}
	rest := uri[7:]
	if i := strings.IndexByte(rest, '#'); i >= 0 {
		rest = rest[:i]
	}
	end := strings.IndexAny(rest, "/?")
	if end < 0 {
		end = len(rest)
	}
	authority, path = rest[:end], rest[end:]
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		authority = authority[i+1:]
	}
	if path == "" || path[0] == '?' {
		path = "/" + path
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		host, port = strings.TrimSuffix(strings.TrimPrefix(authority, "["), "]"), "80"
	}
	if host == "" {
		return "", "", "", false
	}
	target = net.JoinHostPort(host, port)
	if _, err := splitTarget(target); err != nil {
		return "", "", "", false
	}
	return authority, target, path, true
}

// outgoingRequest rewrites the browser's request head for the next hop:
// origin-form for SOCKS and direct, absolute-form plus our credentials for
// HTTP upstreams. Header lines stay verbatim and in order; only hop-by-hop
// ones are touched.
func outgoingRequest(h *headerBlock, method, authority, path, proto string, u *Upstream) *headerBlock {
	viaHTTP := u.isHTTP()
	out := &headerBlock{}
	if viaHTTP {
		out.start = method + " http://" + authority + path + " " + proto
	} else {
		out.start = method + " " + path + " " + proto
	}
	named := nominatedHeaders(h.tokens("Connection", "Proxy-Connection"))
	hasConnection := h.has("Connection")
	for _, l := range h.lines {
		name := lineName(l)
		lname := strings.ToLower(name)
		if named[lname] {
			continue
		}
		drop := false
		for _, hop := range hopRequestHeaders {
			if strings.EqualFold(name, hop) {
				drop = true
				break
			}
		}
		if drop {
			continue
		}
		switch lname {
		case "connection", "proxy-connection":
			// Keep only plain keep-alive/close semantics.
			v := strings.ToLower(lineValue(l))
			if v != "keep-alive" && v != "close" {
				continue
			}
			if lname == "proxy-connection" && !viaHTTP {
				// A browser talking straight to a server sends Connection,
				// not Proxy-Connection; keep the line where it was.
				if hasConnection {
					continue
				}
				l = "Connection: " + lineValue(l)
			}
		}
		out.lines = append(out.lines, l)
	}
	kind, n, _ := requestFraming(h) // already validated by the caller
	out.lines = normalizeFraming(out.lines, kind, n)
	if !h.has("Host") {
		out.lines = append(out.lines, "Host: "+authority)
	}
	if viaHTTP {
		if a := u.proxyAuthorization(); a != "" {
			out.lines = append(out.lines, a)
		}
	}
	return out
}

// handlePlain relays one absolute-URI HTTP request and its response. It
// reports whether the browser connection can carry another request.
func (f *Forwarder) handlePlain(cc *clientConn, br *bufio.Reader, h *headerBlock, method, uri, proto string) bool {
	authority, target, path, ok := splitAbsoluteHTTP(uri)
	if !ok {
		f.reply(cc, simpleResponse(400, "Bad Request", "this is a proxy: send absolute http:// URLs or CONNECT\n"))
		return false
	}
	reqKind, reqLen, err := requestFraming(h)
	if err != nil {
		f.reply(cc, simpleResponse(400, "Bad Request", "invalid request body framing\n"))
		return false
	}
	ctoks := h.tokens("Connection", "Proxy-Connection")
	clientClose := hasToken(ctoks, "close") || (proto == "HTTP/1.0" && !hasToken(ctoks, "keep-alive"))

	ref := f.up.Load()
	key := target
	if ref.u.isHTTP() {
		key = "upstream-proxy"
	}
	head := outgoingRequest(h, method, authority, path, proto, ref.u).bytes()

	// Reuse the cached upstream connection when it matches; a stale one is
	// retried once with a fresh dial, only for bodiless idempotent requests.
	for attempt := 0; ; attempt++ {
		cc.mu.Lock()
		up, ulr, ubr := cc.up, cc.upLR, cc.upBR
		reused := up != nil && cc.upKey == key && cc.upGen == ref.gen
		cc.mu.Unlock()
		if !reused {
			cc.detach()
			var err error
			if ref.u.isHTTP() {
				up, err = ref.u.dialProxy(f.ctx, target)
			} else {
				up, err = ref.u.DialContext(f.ctx, "tcp", target)
			}
			f.report(ref.u, err)
			if err != nil {
				f.replyError(cc, err)
				return false
			}
			ulr = &limitedReader{r: up, unlimited: true}
			ubr = bufio.NewReaderSize(ulr, 4096)
			if !cc.attach(up, ulr, ubr, key, ref.gen, false) {
				return false
			}
		}
		f.requests.Add(1)
		keep, retry := f.exchange(cc, br, up, ulr, ubr, head, method, reqKind, reqLen, ref.u)
		if retry && reused && attempt == 0 && reqKind == bodyNone && (method == "GET" || method == "HEAD" || method == "OPTIONS") {
			cc.detach()
			continue
		}
		if retry {
			f.replyError(cc, &UpstreamError{Kind: ErrUnreachable, Upstream: ref.u.String(), Target: target, Err: errors.New("connection closed before a response")})
			return false
		}
		return keep && !clientClose
	}
}

// exchange sends one request and relays its response. retry means nothing
// was sent to the browser yet and the upstream connection died before
// answering.
func (f *Forwarder) exchange(cc *clientConn, br *bufio.Reader, up net.Conn, ulr *limitedReader, ubr *bufio.Reader,
	head []byte, method string, reqKind bodyKind, reqLen int64, u *Upstream) (keep, retry bool) {
	upW := &countingWriter{w: up, n: &f.bytesUp}
	if _, err := upW.Write(head); err != nil {
		return false, true
	}
	// One goroutine streams the request body (so a server that answers
	// early, or sends 100 Continue, does not deadlock us) and then watches
	// the browser socket: if the browser goes away while the origin is
	// still thinking, both sockets are released at once instead of being
	// held until the origin answers.
	bodyDone := make(chan error, 1)
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		var err error
		if reqKind != bodyNone {
			err = copyBody(upW, br, reqKind, reqLen)
		}
		bodyDone <- err
		if err != nil {
			return
		}
		_, perr := br.Peek(1)
		select {
		case <-watchStop:
			return
		default:
		}
		if perr != nil {
			cc.closeAll()
		}
		// Data means a pipelined next request; it stays buffered.
	}()
	// stopWatch runs once bodyDone has been received (or the connection is
	// closed), so the past deadline cannot cut a body copy short.
	defer func() {
		close(watchStop)
		_ = cc.c.SetReadDeadline(time.Unix(1, 0))
		<-watchDone
		_ = cc.c.SetReadDeadline(time.Time{})
	}()
	finish := func(ok bool) (bool, bool) {
		if !ok {
			cc.closeAll()
			<-bodyDone
			return false, false
		}
		t := time.NewTimer(2 * time.Second)
		defer t.Stop()
		select {
		case err := <-bodyDone:
			return err == nil, false
		case <-t.C:
			// The response is done but the request body is still arriving:
			// the connection state is unknowable, so end it.
			cc.closeAll()
			<-bodyDone
			return false, false
		}
	}

	// Writes to the browser must make progress: a browser that stops
	// reading cannot pin the connection forever.
	toBrowser := &countingWriter{w: &stallWriter{c: cc.c, d: f.opts.WriteStallTimeout}, n: &f.bytesDown}
	sentAny := false
	for {
		ulr.limit(maxResponseHeaderSize)
		rh, err := readHeaderBlock(ubr)
		ulr.unlimit()
		if err != nil {
			if !sentAny && reqKind == bodyNone && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || isConnReset(err)) {
				<-bodyDone
				return false, true
			}
			if !sentAny {
				f.replyError(cc, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Err: err})
			}
			return finish(false)
		}
		rproto, code, err := parseStatusLine(rh.start)
		if err != nil {
			if !sentAny {
				f.replyError(cc, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Err: err})
			}
			return finish(false)
		}
		if code == 407 {
			// Never let the browser see a proxy auth challenge, whether our
			// HTTP upstream sent it or an origin reached through SOCKS did:
			// either would raise a credentials prompt.
			ue := &UpstreamError{Kind: ErrTargetRefused, Upstream: u.String(), Code: code, Err: errors.New("destination demanded proxy authentication")}
			if u.isHTTP() {
				ue.Kind, ue.Err = ErrAuthFailed, nil
				f.report(u, ue)
			}
			if !sentAny {
				f.replyError(cc, ue)
			}
			return finish(false)
		}
		if code == 101 {
			if !sentAny {
				f.replyError(cc, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Code: code, Err: errors.New("unexpected protocol switch")})
			}
			return finish(false)
		}
		kind, n, err := responseFraming(rh, code, method)
		if err != nil {
			if !sentAny {
				f.replyError(cc, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Err: err})
			}
			return finish(false)
		}
		rtoks := rh.tokens("Connection")
		upKeep := kind != bodyUntilClose && !hasToken(rtoks, "close") && (rproto == "HTTP/1.1" || hasToken(rtoks, "keep-alive"))
		out := &headerBlock{start: rh.start}
		named := nominatedHeaders(rtoks)
		for _, l := range rh.lines {
			name := lineName(l)
			drop := named[strings.ToLower(name)]
			for _, hop := range hopResponseHeaders {
				if strings.EqualFold(name, hop) {
					drop = true
				}
			}
			if !drop {
				out.lines = append(out.lines, l)
			}
		}
		out.lines = normalizeFraming(out.lines, kind, n)
		informational := code >= 100 && code < 200
		if !informational && kind == bodyUntilClose {
			out.lines = append(out.lines, "Connection: close")
		}
		sentAny = true
		if _, err := toBrowser.Write(out.bytes()); err != nil {
			return finish(false)
		}
		if informational {
			continue
		}
		if err := copyBody(toBrowser, ubr, kind, n); err != nil {
			return finish(false)
		}
		if !upKeep {
			cc.detach()
			if kind == bodyUntilClose {
				// The browser learns the body ended only from the close.
				return finish(false)
			}
		}
		return finish(true)
	}
}

func isConnReset(err error) bool {
	var ne *net.OpError
	return errors.As(err, &ne) && !ne.Timeout()
}

// nominatedHeaders turns Connection tokens into the set of extra hop-by-hop
// headers to drop. Framing and Host can never be nominated: dropping them
// after the body framing was decided from them would let a peer make the
// next hop frame the message differently from us.
func nominatedHeaders(toks []string) map[string]bool {
	named := map[string]bool{}
	for _, t := range toks {
		switch t {
		case "close", "keep-alive", "content-length", "transfer-encoding", "host":
		default:
			named[t] = true
		}
	}
	return named
}

// normalizeFraming makes the forwarded framing headers say exactly what we
// relay. A chunked (or otherwise transfer-coded) body loses any
// Content-Length; a length-framed body keeps a single Content-Length line
// with the agreed value, in the position of the first one.
func normalizeFraming(lines []string, kind bodyKind, n int64) []string {
	hasTE := false
	for _, l := range lines {
		if strings.EqualFold(lineName(l), "Transfer-Encoding") {
			hasTE = true
			break
		}
	}
	out := lines[:0:0]
	seenCL := false
	for _, l := range lines {
		if !strings.EqualFold(lineName(l), "Content-Length") {
			out = append(out, l)
			continue
		}
		switch {
		case kind == bodyChunked || hasTE:
			// dropped
		case kind == bodyLength:
			if !seenCL {
				if v := lineValue(l); v == strconv.FormatInt(n, 10) {
					out = append(out, l)
				} else {
					out = append(out, lineName(l)+": "+strconv.FormatInt(n, 10))
				}
			}
		default:
			if !seenCL {
				out = append(out, l)
			}
		}
		seenCL = true
	}
	return out
}

// stallWriter arms a write deadline for each write and clears it after, so
// the same connection can later become a tunnel with no deadline.
type stallWriter struct {
	c net.Conn
	d time.Duration
}

func (w *stallWriter) Write(p []byte) (int, error) {
	_ = w.c.SetWriteDeadline(time.Now().Add(w.d))
	n, err := w.c.Write(p)
	_ = w.c.SetWriteDeadline(time.Time{})
	return n, err
}
