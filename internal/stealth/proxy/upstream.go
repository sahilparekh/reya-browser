package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Scheme names the protocol spoken to an upstream proxy.
type Scheme string

// Supported upstream schemes. SchemeSOCKS5 and SchemeSOCKS5H behave the same:
// hostnames are always sent to the SOCKS server and never resolved here.
const (
	SchemeHTTP    Scheme = "http"
	SchemeHTTPS   Scheme = "https"
	SchemeSOCKS5  Scheme = "socks5"
	SchemeSOCKS5H Scheme = "socks5h"
	SchemeDirect  Scheme = "direct"
)

// Default timeouts for reaching an upstream. They bound only connection
// setup; an established tunnel has no deadline.
const (
	DefaultDialTimeout      = 10 * time.Second
	DefaultHandshakeTimeout = 15 * time.Second
)

// DialFunc opens a network connection. It has the shape of
// net.Dialer.DialContext so tests and callers can observe or redirect every
// outbound dial the package makes.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Upstream is one upstream proxy (or the direct route used in tests). It is
// immutable once built and safe for concurrent use. Its printed forms never
// contain credentials.
type Upstream struct {
	scheme           Scheme
	addr             string // host:port of the proxy; empty for direct
	host             string // proxy host without port, used for TLS SNI
	user, pass       string
	hasAuth          bool
	tlsConfig        *tls.Config
	dial             DialFunc
	dialTimeout      time.Duration
	handshakeTimeout time.Duration
	origin           *Upstream // pool member this copy was derived from
}

// UpstreamOption adjusts an Upstream while it is being built.
type UpstreamOption func(*Upstream)

// WithCredentials sets the username and password, replacing any user info in
// the URL. This lets callers keep secrets out of URLs entirely.
func WithCredentials(username, password string) UpstreamOption {
	return func(u *Upstream) {
		u.user, u.pass = username, password
		u.hasAuth = username != "" || password != ""
	}
}

// WithTLSConfig sets the TLS configuration used to reach an https:// proxy.
// The config is cloned. ServerName defaults to the proxy host.
func WithTLSConfig(c *tls.Config) UpstreamOption {
	return func(u *Upstream) {
		if c != nil {
			u.tlsConfig = c.Clone()
		}
	}
}

// WithDialer replaces the function used for every outbound dial.
func WithDialer(d DialFunc) UpstreamOption {
	return func(u *Upstream) { u.dial = d }
}

// WithDialTimeout bounds the TCP dial to the upstream.
func WithDialTimeout(d time.Duration) UpstreamOption {
	return func(u *Upstream) {
		if d > 0 {
			u.dialTimeout = d
		}
	}
}

// WithHandshakeTimeout bounds the TLS and proxy-protocol handshake with the
// upstream, after the TCP dial.
func WithHandshakeTimeout(d time.Duration) UpstreamOption {
	return func(u *Upstream) {
		if d > 0 {
			u.handshakeTimeout = d
		}
	}
}

// Direct returns an upstream that connects straight to the target. It
// resolves target hostnames locally, so it exists for tests and for sessions
// that deliberately run without a proxy.
func Direct(opts ...UpstreamOption) *Upstream {
	u := &Upstream{scheme: SchemeDirect}
	u.applyDefaults(opts)
	return u
}

// ParseUpstream parses an upstream URL such as http://user:pass@host:8080,
// https://host:443, socks5://host:1080 or socks5h://user:pass@host:1080.
// "direct" yields Direct(). Credentials may be given in the URL or through
// WithCredentials, which wins. Errors never echo the credentials.
func ParseUpstream(raw string, opts ...UpstreamOption) (*Upstream, error) {
	raw = strings.TrimSpace(raw)
	if raw == "direct" || raw == "direct://" {
		return Direct(opts...), nil
	}
	pu, err := url.Parse(raw)
	if err != nil {
		// url.Parse errors quote the whole input, password included; nothing of it is shown.
		return nil, errors.New("proxy: invalid upstream URL (not shown, as it may hold credentials)")
	}
	// Errors show the scheme, the host and whether credentials were given, nothing else: a
	// path, query or fragment may hold a password too.
	shown := pu.Scheme + "://"
	if pu.User != nil {
		shown += "***@"
	}
	shown += pu.Host
	masked := MaskURL(shown)
	u := &Upstream{scheme: Scheme(strings.ToLower(pu.Scheme))}
	defPort := ""
	switch u.scheme {
	case SchemeHTTP:
		defPort = "80"
	case SchemeHTTPS:
		defPort = "443"
	case SchemeSOCKS5, SchemeSOCKS5H:
		defPort = "1080"
	default:
		// Not even the scheme is shown: without one, the user name reads as the scheme.
		return nil, errors.New("proxy: unsupported upstream scheme (want http, https, socks5 or socks5h)")
	}
	if pu.Opaque != "" || (pu.Path != "" && pu.Path != "/") || pu.RawQuery != "" || pu.Fragment != "" {
		return nil, fmt.Errorf("proxy: upstream URL %q must not have a path, query or fragment", masked)
	}
	host := pu.Hostname()
	if host == "" {
		return nil, fmt.Errorf("proxy: upstream URL %q has no host", masked)
	}
	port := pu.Port()
	if port == "" {
		port = defPort
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return nil, fmt.Errorf("proxy: upstream URL %q has an invalid port", masked)
	}
	u.host = host
	u.addr = net.JoinHostPort(host, port)
	if pu.User != nil {
		u.user = pu.User.Username()
		u.pass, _ = pu.User.Password()
		u.hasAuth = u.user != "" || u.pass != ""
	}
	u.applyDefaults(opts)
	if u.isSOCKS() && u.hasAuth {
		if len(u.user) < 1 || len(u.user) > 255 || len(u.pass) > 255 {
			return nil, fmt.Errorf("proxy: upstream %s: SOCKS5 username must be 1-255 bytes and password at most 255", u)
		}
	}
	if strings.ContainsAny(u.user, "\r\n") || strings.ContainsAny(u.pass, "\r\n") {
		return nil, fmt.Errorf("proxy: upstream %s: credentials contain a line break", u)
	}
	return u, nil
}

func (u *Upstream) applyDefaults(opts []UpstreamOption) {
	u.dialTimeout = DefaultDialTimeout
	u.handshakeTimeout = DefaultHandshakeTimeout
	for _, o := range opts {
		o(u)
	}
}

func (u *Upstream) isSOCKS() bool { return u.scheme == SchemeSOCKS5 || u.scheme == SchemeSOCKS5H }

func (u *Upstream) isHTTP() bool { return u.scheme == SchemeHTTP || u.scheme == SchemeHTTPS }

// Scheme reports the upstream protocol.
func (u *Upstream) Scheme() Scheme { return u.scheme }

// Addr reports the proxy's host:port, or "" for the direct route.
func (u *Upstream) Addr() string { return u.addr }

// HasCredentials reports whether a username or password is set.
func (u *Upstream) HasCredentials() bool { return u.hasAuth }

// String returns scheme://host:port, with "***@" in place of any credentials.
//
// String, GoString, Format and LogValue use value receivers so that printing
// a dereferenced Upstream is masked too.
func (u Upstream) String() string {
	if u.scheme == SchemeDirect {
		return "direct"
	}
	if u.hasAuth {
		return string(u.scheme) + "://***@" + u.addr
	}
	return string(u.scheme) + "://" + u.addr
}

// GoString keeps %#v from dumping the struct fields.
func (u Upstream) GoString() string { return "proxy.Upstream(" + u.String() + ")" }

// Format makes every fmt verb print the masked form.
func (u Upstream) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, u.String()) }

// LogValue makes slog print the masked form.
func (u Upstream) LogValue() slog.Value { return slog.StringValue(u.String()) }

// withUsername returns a copy that authenticates with a different username
// (same password) and remembers which pool member it came from.
func (u *Upstream) withUsername(name string) (*Upstream, error) {
	if strings.ContainsAny(name, "\r\n") {
		return nil, fmt.Errorf("proxy: upstream %s: username contains a line break", u)
	}
	if u.isSOCKS() && (len(name) < 1 || len(name) > 255) {
		return nil, fmt.Errorf("proxy: upstream %s: SOCKS5 username would be %d bytes; the limit is 255", u, len(name))
	}
	c := *u
	c.user = name
	c.hasAuth = c.user != "" || c.pass != ""
	c.origin = u.root()
	return &c, nil
}

func (u *Upstream) root() *Upstream {
	if u.origin != nil {
		return u.origin
	}
	return u
}

// DialContext opens a byte stream to addr (host:port) through the upstream.
// The host is handed to the upstream as given and is not resolved here.
// It matches net.Dialer.DialContext, so it can back an http.Transport.
// Errors are *UpstreamError.
func (u *Upstream) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: addr, Err: fmt.Errorf("network %q not supported", network)}
	}
	if _, err := splitTarget(addr); err != nil {
		return nil, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: addr, Err: err}
	}
	switch u.scheme {
	case SchemeDirect:
		return u.dialRaw(ctx, addr, addr)
	case SchemeHTTP, SchemeHTTPS:
		return u.connectHTTP(ctx, addr)
	case SchemeSOCKS5, SchemeSOCKS5H:
		return u.connectSOCKS(ctx, addr)
	}
	return nil, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: addr, Err: errors.New("unknown scheme")}
}

// dialRaw makes the TCP connection to addr (the proxy, or the target for the
// direct route). target is only used for error messages.
func (u *Upstream) dialRaw(ctx context.Context, addr, target string) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, u.dialTimeout)
	defer cancel()
	dial := u.dial
	if dial == nil {
		dial = (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext
	}
	c, err := dial(dctx, "tcp", addr)
	if err != nil {
		kind := ErrUnreachable
		if isTimeout(err) || errors.Is(dctx.Err(), context.DeadlineExceeded) {
			kind = ErrTimeout
		}
		return nil, &UpstreamError{Kind: kind, Upstream: u.String(), Target: target, Err: err}
	}
	return c, nil
}

// handshakeDeadline arms a deadline on c for the setup phase and cuts it short
// if ctx ends first. The returned func clears both.
func (u *Upstream) handshakeDeadline(ctx context.Context, c net.Conn) func() {
	d := time.Now().Add(u.handshakeTimeout)
	if cd, ok := ctx.Deadline(); ok && cd.Before(d) {
		d = cd
	}
	_ = c.SetDeadline(d)
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Unix(1, 0)) })
	return func() {
		stop()
		_ = c.SetDeadline(time.Time{})
	}
}

// handshakeError classifies an I/O failure during the setup phase.
func (u *Upstream) handshakeError(ctx context.Context, target string, err error) *UpstreamError {
	kind := ErrUnreachable
	switch {
	case isTimeout(err) || ctx.Err() != nil:
		kind = ErrTimeout
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		err = fmt.Errorf("upstream closed the connection during the handshake: %w", err)
	}
	return &UpstreamError{Kind: kind, Upstream: u.String(), Target: target, Err: err}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// splitTarget validates host:port and returns the port.
func splitTarget(addr string) (int, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, fmt.Errorf("invalid target %q", addr)
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/@") {
		return 0, fmt.Errorf("invalid target host in %q", addr)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("invalid target port in %q", addr)
	}
	return p, nil
}

// bufferedConn returns bytes a handshake reader already buffered before
// reading from the connection itself.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// CloseWrite half-closes when the underlying connection supports it.
func (b *bufferedConn) CloseWrite() error {
	if cw, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return b.Conn.Close()
}

// MaskURL returns raw with any user info replaced by "***", for logging
// proxy URLs that have not been (or cannot be) parsed.
func MaskURL(raw string) string {
	i := strings.Index(raw, "://")
	start := 0
	if i >= 0 {
		start = i + 3
	}
	rest := raw[start:]
	// Proxy URLs have no path, and a password may itself contain '/', '?' or
	// '#', so the last '@' anywhere ends the user info.
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return raw
	}
	return raw[:start] + "***" + rest[at:]
}

// Typed upstream failures. Test with errors.Is; *UpstreamError carries detail.
var (
	// ErrAuthFailed: the upstream rejected (or demanded) credentials.
	ErrAuthFailed = errors.New("upstream proxy rejected the credentials")
	// ErrUnreachable: the upstream could not be reached or dropped the connection.
	ErrUnreachable = errors.New("upstream proxy unreachable")
	// ErrTimeout: the upstream, or the upstream reaching the target, took too long.
	ErrTimeout = errors.New("upstream proxy timed out")
	// ErrTargetRefused: the upstream works but would not connect to the target.
	ErrTargetRefused = errors.New("upstream proxy refused the target")
	// ErrProtocol: the upstream answered with something we could not parse.
	ErrProtocol = errors.New("upstream proxy protocol error")
)

// UpstreamError describes a failure talking to an upstream. It never holds
// credentials: Upstream is the masked form.
type UpstreamError struct {
	Kind     error  // one of the Err* sentinels above
	Upstream string // masked scheme://host:port
	Target   string // host:port the browser asked for, if any
	Code     int    // HTTP status from an HTTP upstream or SOCKS5 reply code; 0 if none
	Err      error  // underlying cause, if any
}

func (e *UpstreamError) Error() string {
	var b strings.Builder
	b.WriteString("proxy: ")
	b.WriteString(e.Upstream)
	b.WriteString(": ")
	b.WriteString(e.Kind.Error())
	if e.Target != "" {
		b.WriteString(" (target ")
		b.WriteString(e.Target)
		b.WriteString(")")
	}
	if e.Code != 0 {
		fmt.Fprintf(&b, " [code %d]", e.Code)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

// Unwrap exposes both the kind sentinel and the cause to errors.Is/As.
func (e *UpstreamError) Unwrap() []error {
	if e.Err == nil {
		return []error{e.Kind}
	}
	return []error{e.Kind, e.Err}
}

// HTTPStatus is the status the forwarder sends the browser for this failure.
func (e *UpstreamError) HTTPStatus() int { return StatusForError(e) }

// StatusForError maps an upstream failure to the HTTP status returned to the
// browser: 504 for timeouts, 502 for everything else. It never returns 407,
// which would make the browser prompt for credentials.
func StatusForError(err error) int {
	if errors.Is(err, ErrTimeout) {
		return 504
	}
	return 502
}
