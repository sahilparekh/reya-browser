package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"net"
)

// dialProxy connects to an http:// or https:// upstream and, for https://,
// completes TLS to the proxy itself. The browser's own TLS runs inside the
// tunnel afterwards and is never touched.
func (u *Upstream) dialProxy(ctx context.Context, target string) (net.Conn, error) {
	c, err := u.dialRaw(ctx, u.addr, target)
	if err != nil {
		return nil, err
	}
	if u.scheme != SchemeHTTPS {
		return c, nil
	}
	cfg := u.tlsConfig
	if cfg == nil {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		cfg = cfg.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = u.host
	}
	tc := tls.Client(c, cfg)
	hctx, cancel := context.WithTimeout(ctx, u.handshakeTimeout)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		_ = c.Close()
		ue := u.handshakeError(hctx, target, err)
		if ue.Kind == ErrUnreachable {
			// A certificate or TLS version mismatch is not "unreachable".
			ue.Kind = ErrProtocol
		}
		return nil, ue
	}
	return tc, nil
}

// proxyAuthorization is the Basic credential header line, or "" without
// credentials. Never log its result.
func (u *Upstream) proxyAuthorization() string {
	if !u.hasAuth {
		return ""
	}
	return "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(u.user+":"+u.pass))
}

// connectHTTP opens a CONNECT tunnel to target through an HTTP(S) upstream.
func (u *Upstream) connectHTTP(ctx context.Context, target string) (net.Conn, error) {
	c, err := u.dialProxy(ctx, target)
	if err != nil {
		return nil, err
	}
	endHS := u.handshakeDeadline(ctx, c)
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if a := u.proxyAuthorization(); a != "" {
		req += a + "\r\n"
	}
	req += "\r\n"
	if _, err := c.Write([]byte(req)); err != nil {
		endHS()
		_ = c.Close()
		return nil, u.handshakeError(ctx, target, err)
	}
	lr := &limitedReader{r: c}
	lr.limit(maxResponseHeaderSize)
	br := bufio.NewReaderSize(lr, 4096)
	h, err := readHeaderBlock(br)
	if err != nil {
		endHS()
		_ = c.Close()
		if err == errHeaderTooLarge || err == errBadMessage {
			return nil, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: target, Err: err}
		}
		return nil, u.handshakeError(ctx, target, err)
	}
	_, code, err := parseStatusLine(h.start)
	if err != nil {
		endHS()
		_ = c.Close()
		return nil, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: target, Err: err}
	}
	if code < 200 || code > 299 {
		endHS()
		_ = c.Close()
		return nil, &UpstreamError{Kind: kindForHTTPStatus(code), Upstream: u.String(), Target: target, Code: code}
	}
	endHS()
	lr.unlimit()
	// Bytes the upstream sent right after its 200 belong to the tunnel.
	return &bufferedConn{Conn: c, r: br}, nil
}

// kindForHTTPStatus classifies an upstream's refusal of a request.
func kindForHTTPStatus(code int) error {
	switch code {
	case 407:
		return ErrAuthFailed
	case 408, 504:
		return ErrTimeout
	}
	return ErrTargetRefused
}
