// Package testsite is the shared fixture website for integration tests.
//
// It serves several virtual hosts (app.test, idp.test, evil.test, …) over both http:// and
// https:// on their default ports, entirely offline. Tests drive Chrome (or a Go http.Client)
// through the site's built-in forward proxy, so fixture URLs carry no port numbers:
//
//	site := testsite.Start(t)
//	chromeArgs := site.ChromeFlags()        // --proxy-server=…, --ignore-certificate-errors-spki-list=…
//	resp, _ := site.Client().Get("https://app.test/")
//
// Each host serves static files from testdata/site/<host>/ at the repository root, plus any
// handlers registered with Handle. Only hostnames ending in ".test" are served; everything else
// is refused by the proxy, so a test can never reach the real network through it.
//
// The TLS certificate is generated per run and never written to disk. Chrome trusts it only via
// the SPKI pin returned by ChromeFlags, which Chrome honors only with a custom --user-data-dir.
package testsite

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// DefaultHosts are the virtual hosts the TLS certificate covers by default.
var DefaultHosts = []string{"app.test", "*.app.test", "idp.test", "evil.test"}

// Site is a running fixture website.
type Site struct {
	files fs.FS

	mu       sync.RWMutex
	handlers map[string]*http.ServeMux // host → dynamic routes

	httpLn  net.Listener // plain-HTTP origin server
	tlsLn   net.Listener // HTTPS origin server
	proxyLn net.Listener // forward proxy (absolute-URI HTTP + CONNECT)

	caPool   *x509.CertPool
	spkiHash string
	servers  []*http.Server
}

// Option configures Start.
type Option func(*options)

type options struct {
	files fs.FS
	hosts []string
}

// WithFiles serves static fixtures from fsys (layout: <host>/<path>) instead of testdata/site.
func WithFiles(fsys fs.FS) Option { return func(o *options) { o.files = fsys } }

// WithHosts adds hostnames (or wildcards such as "*.shop.test") to the TLS certificate.
func WithHosts(hosts ...string) Option {
	return func(o *options) { o.hosts = append(o.hosts, hosts...) }
}

// Start launches the site and registers its shutdown with t.Cleanup.
func Start(t testing.TB, opts ...Option) *Site {
	t.Helper()
	s, err := New(opts...)
	if err != nil {
		t.Fatalf("testsite: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// New launches the site. Callers must Close it.
func New(opts ...Option) (*Site, error) {
	o := options{hosts: append([]string(nil), DefaultHosts...)}
	for _, opt := range opts {
		opt(&o)
	}
	if o.files == nil {
		dir, err := defaultFilesDir()
		if err != nil {
			return nil, err
		}
		o.files = os.DirFS(dir)
	}
	for _, h := range o.hosts {
		if !isTestHost(strings.TrimPrefix(h, "*.")) {
			return nil, fmt.Errorf("host %q must end in .test", h)
		}
	}

	s := &Site{files: o.files, handlers: map[string]*http.ServeMux{}}

	cert, pool, spki, err := generateCert(o.hosts)
	if err != nil {
		return nil, err
	}
	s.caPool, s.spkiHash = pool, spki

	if s.httpLn, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		return nil, err
	}
	rawTLS, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.Close()
		return nil, err
	}
	s.tlsLn = tls.NewListener(rawTLS, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})
	if s.proxyLn, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		s.Close()
		return nil, err
	}

	// Tests deliberately trigger TLS and proxy failures; keep them out of the test output.
	quiet := log.New(io.Discard, "", 0)
	newServer := func(h http.HandlerFunc) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet}
	}
	origin, originTLS, proxy := newServer(s.serveOrigin), newServer(s.serveOrigin), newServer(s.serveProxy)
	s.servers = []*http.Server{origin, originTLS, proxy}
	go origin.Serve(s.httpLn)   //nolint:errcheck // returns ErrServerClosed on Close
	go originTLS.Serve(s.tlsLn) //nolint:errcheck
	go proxy.Serve(s.proxyLn)   //nolint:errcheck
	return s, nil
}

// Close stops all listeners and drops open connections.
func (s *Site) Close() {
	for _, srv := range s.servers {
		srv.Close()
	}
	for _, ln := range []net.Listener{s.httpLn, s.tlsLn, s.proxyLn} {
		if ln != nil {
			ln.Close()
		}
	}
}

// Handle registers a dynamic handler for pattern (http.ServeMux syntax) on host. Dynamic routes
// take precedence over static files.
func (s *Site) Handle(host, pattern string, h http.Handler) {
	host = strings.ToLower(host)
	s.mu.Lock()
	defer s.mu.Unlock()
	mux := s.handlers[host]
	if mux == nil {
		mux = http.NewServeMux()
		s.handlers[host] = mux
	}
	mux.Handle(pattern, h)
}

// HandleFunc is Handle for a function.
func (s *Site) HandleFunc(host, pattern string, h http.HandlerFunc) { s.Handle(host, pattern, h) }

// ProxyURL is the forward proxy that maps *.test to this site.
func (s *Site) ProxyURL() string { return "http://" + s.proxyLn.Addr().String() }

// SPKIHash is the base64 SHA-256 of the TLS certificate's public key, in the form Chrome's
// --ignore-certificate-errors-spki-list expects.
func (s *Site) SPKIHash() string { return s.spkiHash }

// ChromeFlags returns the launch flags that route a Chrome instance to this site and make it
// trust the site's certificate. They must be combined with a non-default --user-data-dir.
func (s *Site) ChromeFlags() []string {
	return []string{
		"--proxy-server=" + s.ProxyURL(),
		// Chrome bypasses the proxy for loopback by default; fixtures never use loopback URLs,
		// and "<-loopback>" keeps that true even if a page tries.
		"--proxy-bypass-list=<-loopback>",
		"--ignore-certificate-errors-spki-list=" + s.spkiHash,
	}
}

// Client returns an http.Client that reaches the site the way Chrome does: through the proxy,
// trusting the site's certificate. Redirects are not followed, so tests can assert on them.
func (s *Site) Client() *http.Client {
	proxyURL, _ := url.Parse(s.ProxyURL())
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			TLSClientConfig:   &tls.Config{RootCAs: s.caPool, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       15 * time.Second,
	}
}

// serveOrigin answers a request for one virtual host: dynamic handler first, then static files.
func (s *Site) serveOrigin(w http.ResponseWriter, r *http.Request) {
	host := hostOnly(r.Host)
	if !isTestHost(host) {
		http.Error(w, "testsite: unknown host "+host, http.StatusMisdirectedRequest)
		return
	}
	s.mu.RLock()
	mux := s.handlers[host]
	s.mu.RUnlock()
	if mux != nil {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
	}
	sub, err := fs.Sub(s.files, host)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := fs.Stat(sub, "."); err != nil {
		http.NotFound(w, r)
		return
	}
	// Fixtures change between test runs; never let Chrome cache them.
	w.Header().Set("Cache-Control", "no-store")
	http.FileServerFS(sub).ServeHTTP(w, r)
}

// serveProxy implements the forward proxy: CONNECT for https://, absolute-URI requests for http://.
func (s *Site) serveProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.serveConnect(w, r)
		return
	}
	if r.URL.Scheme != "http" || !isTestHost(r.URL.Hostname()) {
		http.Error(w, "testsite proxy: only *.test hosts are reachable", http.StatusForbidden)
		return
	}
	if p := r.URL.Port(); p != "" && p != "80" {
		http.Error(w, "testsite proxy: http fixtures are served on port 80 only", http.StatusBadGateway)
		return
	}
	// Serve in-process: the origin handler routes on r.Host, which the client set to the fixture host.
	r.Host = r.URL.Host
	s.serveOrigin(w, r)
}

func (s *Site) serveConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || !isTestHost(strings.ToLower(host)) {
		http.Error(w, "testsite proxy: only *.test hosts are reachable", http.StatusForbidden)
		return
	}
	if port != "443" {
		http.Error(w, "testsite proxy: https fixtures are served on port 443 only", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "testsite proxy: hijacking unsupported", http.StatusInternalServerError)
		return
	}
	upstream, err := net.DialTimeout("tcp", s.tlsLn.Addr().String(), 5*time.Second)
	if err != nil {
		http.Error(w, "testsite proxy: origin unavailable", http.StatusBadGateway)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	go tunnel(client, buf.Reader, upstream)
}

// tunnel copies bytes both ways until either side closes.
func tunnel(client net.Conn, clientBuf *bufio.Reader, upstream net.Conn) {
	defer client.Close()
	defer upstream.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(upstream, clientBuf); done <- struct{}{} }() //nolint:errcheck
	go func() { io.Copy(client, upstream); done <- struct{}{} }()    //nolint:errcheck
	<-done
}

func hostOnly(hostport string) string {
	h := hostport
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// isTestHost reports whether h is a name under the reserved .test TLD (RFC 6761).
func isTestHost(h string) bool {
	h = strings.ToLower(h)
	if !strings.HasSuffix(h, ".test") || strings.ContainsAny(h, "/\\ ") {
		return false
	}
	return len(h) > len(".test")
}

// generateCert creates a throwaway CA and a leaf certificate for hosts.
func generateCert(hosts []string) (tls.Certificate, *x509.CertPool, string, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, "", err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "reya-browser test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, "", err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, nil, "", err
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, "", err
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "reya-browser test site"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     hosts,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, "", err
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return tls.Certificate{}, nil, "", err
	}
	if len(leaf.RawSubjectPublicKeyInfo) == 0 {
		return tls.Certificate{}, nil, "", errors.New("leaf certificate has no SPKI")
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	cert := tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey, Leaf: leaf}
	return cert, pool, base64.StdEncoding.EncodeToString(sum[:]), nil
}

// defaultFilesDir locates testdata/site at the repository root, relative to this source file.
func defaultFilesDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("cannot locate testsite source file")
	}
	dir := filepath.Join(filepath.Dir(file), "..", "..", "testdata", "site")
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("fixture directory %s not found", dir)
	}
	return dir, nil
}
