package detect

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
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

// fixtureServer serves the probe pages over HTTPS on the fixture hosts,
// reached through a forward proxy of its own, entirely offline. Chrome is
// routed to it with ChromeFlags and trusts its throwaway certificate only by
// the certificate's key pin. It stands in for the test-only fixture site
// so that product code running the probes imports no test helpers.
type fixtureServer struct {
	hosts   []string
	tlsLn   net.Listener
	proxyLn net.Listener
	servers []*http.Server
	spki    string
}

// newFixtureServer starts the server for hosts, serving h.
func newFixtureServer(hosts []string, h http.Handler) (*fixtureServer, error) {
	cert, spki, err := fixtureCert(hosts)
	if err != nil {
		return nil, err
	}
	s := &fixtureServer{hosts: hosts, spki: spki}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s.tlsLn = tls.NewListener(raw, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"},
		MinVersion: tls.VersionTLS12})
	if s.proxyLn, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		s.Close()
		return nil, err
	}
	quiet := log.New(io.Discard, "", 0)
	origin := &http.Server{Handler: s.onlyHosts(h), ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet}
	proxy := &http.Server{Handler: http.HandlerFunc(s.serveProxy), ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet}
	s.servers = []*http.Server{origin, proxy}
	go origin.Serve(s.tlsLn)  //nolint:errcheck // ErrServerClosed on Close
	go proxy.Serve(s.proxyLn) //nolint:errcheck
	return s, nil
}

// Close stops the listeners and drops open connections.
func (s *fixtureServer) Close() {
	for _, srv := range s.servers {
		_ = srv.Close()
	}
	for _, ln := range []net.Listener{s.tlsLn, s.proxyLn} {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

// ChromeFlags route a browser to the server and make it trust the
// certificate. Chrome honours the key pin only with a custom profile
// directory, which the harness always uses.
func (s *fixtureServer) ChromeFlags() []string {
	return []string{
		"--proxy-server=http://" + s.proxyLn.Addr().String(),
		"--proxy-bypass-list=<-loopback>",
		"--ignore-certificate-errors-spki-list=" + s.spki,
	}
}

func hostOf(hostport string) string {
	h := hostport
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func (s *fixtureServer) onlyHosts(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(s.hosts, hostOf(r.Host)) {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// serveProxy tunnels CONNECT requests for the fixture hosts on port 443 to
// the HTTPS listener and refuses everything else, so a page can never
// reach the network through it.
func (s *fixtureServer) serveProxy(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if r.Method != http.MethodConnect || err != nil || port != "443" || !slices.Contains(s.hosts, strings.ToLower(host)) {
		http.Error(w, "only the fixture hosts are reachable", http.StatusForbidden)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijacking", http.StatusInternalServerError)
		return
	}
	up, err := net.DialTimeout("tcp", s.tlsLn.Addr().String(), 5*time.Second)
	if err != nil {
		http.Error(w, "origin unavailable", http.StatusBadGateway)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = up.Close()
		return
	}
	go tunnel(client, buf.Reader, up)
}

func tunnel(client net.Conn, clientBuf *bufio.Reader, up net.Conn) {
	defer client.Close()
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, clientBuf); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
	<-done
}

// fixtureCert makes a throwaway CA and a leaf for hosts, and returns the
// leaf's key pin (base64 SHA-256 of its public key info).
func fixtureCert(hosts []string) (tls.Certificate, string, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "probe fixture CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "probe fixture"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: hosts}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if len(leaf.RawSubjectPublicKeyInfo) == 0 {
		return tls.Certificate{}, "", errors.New("fixture certificate has no public key info")
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return tls.Certificate{Certificate: [][]byte{der, caDER}, PrivateKey: key, Leaf: leaf}, base64.StdEncoding.EncodeToString(sum[:]), nil
}
