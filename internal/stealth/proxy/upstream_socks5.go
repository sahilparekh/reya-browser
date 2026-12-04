package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
)

// SOCKS5 (RFC 1928) with optional username/password auth (RFC 1929). The
// client is small enough to write by hand, which keeps every failure mapped
// to a typed error and guarantees target names go out as ATYP 0x03 (domain)
// so the SOCKS server, not this host, resolves them.

const (
	socksVersion       = 0x05
	socksAuthNone      = 0x00
	socksAuthUserPass  = 0x02
	socksAuthNoAccept  = 0xff
	socksCmdConnect    = 0x01
	socksAtypIPv4      = 0x01
	socksAtypDomain    = 0x03
	socksAtypIPv6      = 0x04
	socksUserPassVer   = 0x01
	socksReplySucceded = 0x00
)

func (u *Upstream) connectSOCKS(ctx context.Context, target string) (net.Conn, error) {
	host, portStr, _ := net.SplitHostPort(target)
	port, _ := strconv.Atoi(portStr)
	req, err := socksConnectRequest(host, port)
	if err != nil {
		return nil, &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: target, Err: err}
	}
	c, err := u.dialRaw(ctx, u.addr, target)
	if err != nil {
		return nil, err
	}
	endHS := u.handshakeDeadline(ctx, c)
	if err := u.socksHandshake(ctx, c, target, req); err != nil {
		endHS()
		_ = c.Close()
		return nil, err
	}
	endHS()
	return c, nil
}

func socksConnectRequest(host string, port int) ([]byte, error) {
	req := []byte{socksVersion, socksCmdConnect, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, socksAtypIPv4)
			req = append(req, ip4...)
		} else {
			req = append(req, socksAtypIPv6)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return nil, fmt.Errorf("target host name length %d out of range", len(host))
		}
		req = append(req, socksAtypDomain, byte(len(host)))
		req = append(req, host...)
	}
	return binary.BigEndian.AppendUint16(req, uint16(port)), nil
}

func (u *Upstream) socksHandshake(ctx context.Context, c net.Conn, target string, req []byte) error {
	ioErr := func(err error) error { return u.handshakeError(ctx, target, err) }
	protoErr := func(format string, args ...any) error {
		return &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: target, Err: fmt.Errorf(format, args...)}
	}

	greet := []byte{socksVersion, 1, socksAuthNone}
	if u.hasAuth {
		greet = []byte{socksVersion, 2, socksAuthNone, socksAuthUserPass}
	}
	if _, err := c.Write(greet); err != nil {
		return ioErr(err)
	}
	var sel [2]byte
	if _, err := io.ReadFull(c, sel[:]); err != nil {
		return ioErr(err)
	}
	if sel[0] != socksVersion {
		return protoErr("unexpected SOCKS version %d", sel[0])
	}
	switch sel[1] {
	case socksAuthNone:
	case socksAuthUserPass:
		if !u.hasAuth {
			return &UpstreamError{Kind: ErrAuthFailed, Upstream: u.String(), Target: target, Err: errors.New("server requires username/password")}
		}
		if len(u.user) < 1 || len(u.user) > 255 || len(u.pass) > 255 {
			// The length fields are one byte; never truncate or wrap.
			return &UpstreamError{Kind: ErrProtocol, Upstream: u.String(), Target: target, Err: errors.New("SOCKS5 username must be 1-255 bytes and password at most 255")}
		}
		msg := make([]byte, 0, 3+len(u.user)+len(u.pass))
		msg = append(msg, socksUserPassVer, byte(len(u.user)))
		msg = append(msg, u.user...)
		msg = append(msg, byte(len(u.pass)))
		msg = append(msg, u.pass...)
		_, err := c.Write(msg)
		clear(msg)
		if err != nil {
			return ioErr(err)
		}
		var st [2]byte
		if _, err := io.ReadFull(c, st[:]); err != nil {
			return ioErr(err)
		}
		if st[1] != 0x00 {
			return &UpstreamError{Kind: ErrAuthFailed, Upstream: u.String(), Target: target, Code: int(st[1])}
		}
	case socksAuthNoAccept:
		return &UpstreamError{Kind: ErrAuthFailed, Upstream: u.String(), Target: target, Err: errors.New("server accepted none of the offered auth methods")}
	default:
		return protoErr("server chose unoffered auth method %d", sel[1])
	}

	if _, err := c.Write(req); err != nil {
		return ioErr(err)
	}
	var hdr [4]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return ioErr(err)
	}
	if hdr[0] != socksVersion {
		return protoErr("unexpected SOCKS version %d in reply", hdr[0])
	}
	if rep := hdr[1]; rep != socksReplySucceded {
		return &UpstreamError{Kind: socksReplyKind(rep), Upstream: u.String(), Target: target, Code: int(rep), Err: errors.New(socksReplyText(rep))}
	}
	var skip int
	switch hdr[3] {
	case socksAtypIPv4:
		skip = 4
	case socksAtypIPv6:
		skip = 16
	case socksAtypDomain:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return ioErr(err)
		}
		skip = int(l[0])
	default:
		return protoErr("unknown address type %d in reply", hdr[3])
	}
	// Bound address and port: unused, but they must be consumed so the
	// tunnel starts at the right byte.
	if _, err := io.CopyN(io.Discard, c, int64(skip+2)); err != nil {
		return ioErr(err)
	}
	return nil
}

func socksReplyKind(rep byte) error {
	switch rep {
	case 0x01, 0x02, 0x03, 0x04, 0x05:
		return ErrTargetRefused
	case 0x06:
		return ErrTimeout
	}
	return ErrProtocol
}

func socksReplyText(rep byte) string {
	switch rep {
	case 0x01:
		return "general SOCKS server failure"
	case 0x02:
		return "connection not allowed by ruleset"
	case 0x03:
		return "network unreachable"
	case 0x04:
		return "host unreachable"
	case 0x05:
		return "connection refused"
	case 0x06:
		return "TTL expired"
	case 0x07:
		return "command not supported"
	case 0x08:
		return "address type not supported"
	}
	return fmt.Sprintf("unknown reply code %d", rep)
}
