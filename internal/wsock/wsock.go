// Package wsock is a small WebSocket implementation (RFC 6455) for the dashboard's live view:
// a server side that takes over an HTTP request, and a client side for tests and tools. It
// supports text and binary messages, fragmentation, ping, pong and close, and nothing else (no
// extensions, no subprotocols).
package wsock

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Message types.
const (
	Text   = 1
	Binary = 2
)

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// Close codes.
const (
	CloseNormal      = 1000
	CloseGoingAway   = 1001
	CloseProtocol    = 1002
	CloseInvalidData = 1007
	ClosePolicy      = 1008
	CloseTooBig      = 1009
)

// DefaultReadLimit bounds one incoming message.
const DefaultReadLimit = 2 << 20

// acceptGUID is the fixed string of the opening handshake.
const acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// ErrClosed is returned once the connection is closed, by either side.
var ErrClosed = errors.New("wsock: connection closed")

// CloseError is the close frame the peer sent.
type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	return fmt.Sprintf("wsock: closed by peer (%d %s)", e.Code, e.Reason)
}

// Conn is one WebSocket connection. ReadMessage is for one goroutine; WriteMessage, WriteClose
// and Close may be called from any goroutine.
type Conn struct {
	nc     net.Conn
	br     *bufio.Reader
	server bool // server side: incoming frames must be masked, outgoing ones are not

	readLimit int64
	idle      time.Duration

	wmu    sync.Mutex
	closed atomic.Bool
	wbuf   []byte

	closeOnce sync.Once
}

func newConn(nc net.Conn, br *bufio.Reader, server bool) *Conn {
	if br == nil {
		br = bufio.NewReaderSize(nc, 4096)
	}
	return &Conn{nc: nc, br: br, server: server, readLimit: DefaultReadLimit}
}

// SetReadLimit bounds one incoming message; a larger one closes the connection.
func (c *Conn) SetReadLimit(n int64) { c.readLimit = n }

// SetIdleTimeout makes ReadMessage fail when nothing at all (not even a pong) arrives for d. Set
// it before reading; 0 turns it off.
func (c *Conn) SetIdleTimeout(d time.Duration) { c.idle = d }

// WritePing sends a ping; the peer answers with a pong, which keeps an idle timeout from firing.
func (c *Conn) WritePing(data []byte) error { return c.writeFrame(opPing, data) }

// SetReadDeadline sets the deadline of reads.
func (c *Conn) SetReadDeadline(t time.Time) error { return c.nc.SetReadDeadline(t) }

// RemoteAddr returns the peer's address.
func (c *Conn) RemoteAddr() net.Addr { return c.nc.RemoteAddr() }

func headerHas(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, p := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(p), token) {
				return true
			}
		}
	}
	return false
}

func acceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key + acceptGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// IsUpgrade reports whether r asks for a WebSocket.
func IsUpgrade(r *http.Request) bool {
	return headerHas(r.Header, "Connection", "upgrade") && headerHas(r.Header, "Upgrade", "websocket")
}

// Accept completes the opening handshake of r and takes the connection over. Every check of
// who may connect (authentication, Origin) is the caller's, before Accept. On a malformed
// request it writes 400 and returns an error.
func Accept(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	switch {
	case r.Method != http.MethodGet:
		http.Error(w, "a WebSocket opens with GET", http.StatusMethodNotAllowed)
		return nil, errors.New("wsock: not GET")
	case !IsUpgrade(r):
		http.Error(w, "this address takes a WebSocket", http.StatusBadRequest)
		return nil, errors.New("wsock: not an upgrade request")
	case r.Header.Get("Sec-WebSocket-Version") != "13":
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported WebSocket version", http.StatusUpgradeRequired)
		return nil, errors.New("wsock: unsupported version")
	}
	if b, err := base64.StdEncoding.DecodeString(key); err != nil || len(b) != 16 {
		http.Error(w, "bad Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("wsock: bad key")
	}
	nc, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "the connection cannot be taken over", http.StatusInternalServerError)
		return nil, fmt.Errorf("wsock: hijack: %w", err)
	}
	_ = nc.SetDeadline(time.Time{})
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptKey(key) + "\r\n\r\n"
	_ = nc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := nc.Write([]byte(resp)); err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("wsock: handshake: %w", err)
	}
	_ = nc.SetWriteDeadline(time.Time{})
	var br *bufio.Reader
	if brw != nil && brw.Reader.Buffered() > 0 {
		br = brw.Reader
	}
	return newConn(nc, br, true), nil
}

// Dial opens a client connection to a ws:// address with the given extra request headers
// (Origin, Cookie). It returns the server's answer when the handshake is refused.
func Dial(ctx context.Context, rawURL string, h http.Header) (*Conn, *http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, err
	}
	if u.Scheme != "ws" {
		return nil, nil, fmt.Errorf("wsock: only ws:// is supported, not %q", u.Scheme)
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "80")
	}
	var d net.Dialer
	nc, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	}
	var kb [16]byte
	_, _ = rand.Read(kb[:])
	key := base64.StdEncoding.EncodeToString(kb[:])
	req := &http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: http.Header{}, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")
	if err := req.Write(nc); err != nil {
		_ = nc.Close()
		return nil, nil, err
	}
	br := bufio.NewReader(nc)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = nc.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body = io.NopCloser(strings.NewReader(string(body)))
		_ = nc.Close()
		return nil, resp, fmt.Errorf("wsock: handshake refused: %s", resp.Status)
	}
	_ = nc.SetDeadline(time.Time{})
	return newConn(nc, br, false), resp, nil
}

// ReadMessage returns the next text or binary message. It answers pings itself. It returns a
// *CloseError when the peer closed the connection, and another error when it broke.
func (c *Conn) ReadMessage() (int, []byte, error) {
	var (
		msgType int
		buf     []byte
	)
	for {
		if c.idle > 0 {
			_ = c.nc.SetReadDeadline(time.Now().Add(c.idle))
		}
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case opPing:
			if err := c.writeFrame(opPong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			ce := &CloseError{Code: 1005}
			if len(payload) >= 2 {
				ce.Code = int(binary.BigEndian.Uint16(payload))
				ce.Reason = string(payload[2:])
			}
			_ = c.WriteClose(CloseNormal, "")
			c.Close()
			return 0, nil, ce
		case opText, opBinary:
			if msgType != 0 {
				c.fail(CloseProtocol, "a new message started before the last one ended")
				return 0, nil, errors.New("wsock: interleaved message")
			}
			msgType = int(op)
			buf = payload
		case opContinuation:
			if msgType == 0 {
				c.fail(CloseProtocol, "continuation without a message")
				return 0, nil, errors.New("wsock: stray continuation")
			}
			if int64(len(buf)+len(payload)) > c.readLimit {
				c.fail(CloseTooBig, "message too big")
				return 0, nil, errors.New("wsock: message too big")
			}
			buf = append(buf, payload...)
		default:
			c.fail(CloseProtocol, "unknown opcode")
			return 0, nil, fmt.Errorf("wsock: unknown opcode %d", op)
		}
		if fin {
			if msgType == Text && !utf8.Valid(buf) {
				c.fail(CloseInvalidData, "text is not UTF-8")
				return 0, nil, errors.New("wsock: invalid UTF-8 in a text message")
			}
			return msgType, buf, nil
		}
	}
}

func (c *Conn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(c.br, h[:]); err != nil {
		return
	}
	fin = h[0]&0x80 != 0
	if h[0]&0x70 != 0 {
		c.fail(CloseProtocol, "reserved bits set")
		return false, 0, nil, errors.New("wsock: reserved bits set")
	}
	op = h[0] & 0x0F
	masked := h[1]&0x80 != 0
	if masked != c.server {
		c.fail(CloseProtocol, "wrong masking")
		return false, 0, nil, errors.New("wsock: frame masking does not match the side")
	}
	n := int64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		n = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		u := binary.BigEndian.Uint64(b[:])
		if u > 1<<62 {
			c.fail(CloseTooBig, "frame too big")
			return false, 0, nil, errors.New("wsock: frame too big")
		}
		n = int64(u)
	}
	if op >= opClose && (n > 125 || !fin) {
		c.fail(CloseProtocol, "bad control frame")
		return false, 0, nil, errors.New("wsock: bad control frame")
	}
	if n > c.readLimit {
		c.fail(CloseTooBig, "message too big")
		return false, 0, nil, errors.New("wsock: message too big")
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return fin, op, payload, nil
}

// writeTimeout bounds one write; a peer that does not read in that time is dropped.
const writeTimeout = 10 * time.Second

// WriteMessage sends one text or binary message.
func (c *Conn) WriteMessage(typ int, data []byte) error {
	if typ != Text && typ != Binary {
		return errors.New("wsock: unknown message type")
	}
	return c.writeFrame(byte(typ), data)
}

func (c *Conn) writeFrame(op byte, data []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed.Load() {
		return ErrClosed
	}
	b := c.wbuf[:0]
	b = append(b, 0x80|op)
	maskBit := byte(0)
	if !c.server {
		maskBit = 0x80
	}
	switch n := len(data); {
	case n <= 125:
		b = append(b, maskBit|byte(n))
	case n <= 0xFFFF:
		b = append(b, maskBit|126, byte(n>>8), byte(n))
	default:
		b = append(b, maskBit|127)
		b = binary.BigEndian.AppendUint64(b, uint64(n))
	}
	if c.server {
		b = append(b, data...)
	} else {
		var mask [4]byte
		_, _ = rand.Read(mask[:])
		b = append(b, mask[:]...)
		start := len(b)
		b = append(b, data...)
		for i := range data {
			b[start+i] ^= mask[i&3]
		}
	}
	_ = c.nc.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.nc.Write(b)
	if cap(b) <= 256<<10 {
		c.wbuf = b[:0]
	} else {
		c.wbuf = nil
	}
	if err != nil {
		c.Close()
	}
	return err
}

// WriteClose sends a close frame; the connection stays open until Close or the peer's answer.
func (c *Conn) WriteClose(code int, reason string) error {
	if len(reason) > 120 {
		reason = reason[:120]
	}
	p := binary.BigEndian.AppendUint16(nil, uint16(code))
	return c.writeFrame(opClose, append(p, reason...))
}

// fail sends a close frame with code and closes the connection.
func (c *Conn) fail(code int, reason string) {
	_ = c.WriteClose(code, reason)
	c.Close()
}

// Close closes the connection at once; a write that blocks returns.
func (c *Conn) Close() {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		_ = c.nc.Close()
	})
}
