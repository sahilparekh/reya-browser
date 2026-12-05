package httpapi

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// tlsRecheck is how often a served certificate's files are looked at for a change.
const tlsRecheck = 10 * time.Second

// TLSConfig returns the server side of TLS for the API's TCP listener: TLS 1.2 or later, Go's
// default cipher suites and curves, HTTP/1.1. The certificate and key are read from their PEM
// files now (an error is returned when they do not load or do not match) and read again when
// either file changes, so a renewed certificate is served without a restart. A renewal that does
// not load keeps the previous certificate.
func TLSConfig(certFile, keyFile string) (*tls.Config, error) {
	r := &certReloader{cert: certFile, key: keyFile}
	if err := r.load(); err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		NextProtos:     []string{"http/1.1"},
		GetCertificate: r.get,
	}, nil
}

// CertExpiry returns when the certificate in certFile stops being valid (for doctor).
func CertExpiry(certFile, keyFile string) (time.Time, error) {
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return time.Time{}, fmt.Errorf("httpapi: TLS certificate: %w", err)
	}
	leaf := c.Leaf
	if leaf == nil && len(c.Certificate) > 0 {
		if leaf, err = x509.ParseCertificate(c.Certificate[0]); err != nil {
			return time.Time{}, fmt.Errorf("httpapi: TLS certificate: %w", err)
		}
	}
	if leaf == nil {
		return time.Time{}, errors.New("httpapi: TLS certificate: the file holds no certificate")
	}
	return leaf.NotAfter, nil
}

type certReloader struct {
	cert, key string

	mu      sync.Mutex
	current *tls.Certificate
	stamp   [2]time.Time // modification times of the files loaded
	checked time.Time
}

func modTime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func (r *certReloader) load() error {
	stamp := [2]time.Time{modTime(r.cert), modTime(r.key)}
	c, err := tls.LoadX509KeyPair(r.cert, r.key)
	if err != nil {
		return fmt.Errorf("httpapi: TLS certificate: %w", err)
	}
	r.mu.Lock()
	r.current, r.stamp, r.checked = &c, stamp, time.Now()
	r.mu.Unlock()
	return nil
}

func (r *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	cur, stale := r.current, time.Since(r.checked) > tlsRecheck
	if stale {
		r.checked = time.Now()
	}
	changed := stale && [2]time.Time{modTime(r.cert), modTime(r.key)} != r.stamp
	r.mu.Unlock()
	if changed {
		// A file half-written by a renewal fails to load: the previous certificate stays.
		_ = r.load()
		r.mu.Lock()
		cur = r.current
		r.mu.Unlock()
	}
	return cur, nil
}
