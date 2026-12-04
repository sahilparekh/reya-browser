package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Plain HTTP is relayed at the wire level instead of through net/http: the
// standard library canonicalises header names, reorders them and adds a
// default User-Agent, each of which would make proxied requests look
// different from the browser's own.

var (
	errHeaderTooLarge = errors.New("header block too large")
	errBadMessage     = errors.New("malformed HTTP message")
)

const (
	maxHeaderLines        = 500
	maxResponseHeaderSize = 1 << 20
	maxChunkLineSize      = 4096
)

// limitedReader stops with errHeaderTooLarge after n bytes until unlimited.
// It bounds how much a peer can make us buffer while reading a header block.
type limitedReader struct {
	r         io.Reader
	n         int64
	unlimited bool
}

func (l *limitedReader) limit(n int) { l.n, l.unlimited = int64(n), false }

func (l *limitedReader) unlimit() { l.unlimited = true }

func (l *limitedReader) Read(p []byte) (int, error) {
	if !l.unlimited {
		if l.n <= 0 {
			return 0, errHeaderTooLarge
		}
		if int64(len(p)) > l.n {
			p = p[:l.n]
		}
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

// headerBlock is a start line plus header lines kept verbatim (no CRLF).
type headerBlock struct {
	start string
	lines []string
}

func readLine(br *bufio.Reader) (string, error) {
	s, err := br.ReadString('\n')
	if err != nil {
		if err == io.EOF && s != "" {
			err = io.ErrUnexpectedEOF
		}
		return "", err
	}
	s = strings.TrimSuffix(s[:len(s)-1], "\r")
	if hasCtl(s) {
		return "", errBadMessage
	}
	return s, nil
}

// hasCtl reports control bytes other than HT. A bare CR in particular is a
// line end to some servers, so relaying it would let them see a header we
// did not.
func hasCtl(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < ' ' && c != '\t') || c == 0x7f {
			return true
		}
	}
	return false
}

// readHeaderBlock reads a start line and headers up to the empty line. It
// rejects folded lines and names with whitespace, both classic request
// smuggling vectors.
func readHeaderBlock(br *bufio.Reader) (*headerBlock, error) {
	h := &headerBlock{}
	for i := 0; ; i++ {
		s, err := readLine(br)
		if err != nil {
			return nil, err
		}
		if s != "" {
			h.start = s
			break
		}
		if i >= 4 {
			return nil, errBadMessage
		}
	}
	for {
		s, err := readLine(br)
		if err != nil {
			return nil, err
		}
		if s == "" {
			return h, nil
		}
		if s[0] == ' ' || s[0] == '\t' {
			return nil, errBadMessage
		}
		i := strings.IndexByte(s, ':')
		if i <= 0 || !isToken(s[:i]) {
			return nil, errBadMessage
		}
		if len(h.lines) >= maxHeaderLines {
			return nil, errHeaderTooLarge
		}
		h.lines = append(h.lines, s)
	}
}

func isToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte("()<>@,;:\\\"/[]?={}", c) >= 0 {
			return false
		}
	}
	return s != ""
}

func lineName(line string) string { return line[:strings.IndexByte(line, ':')] }

func lineValue(line string) string {
	return strings.TrimSpace(line[strings.IndexByte(line, ':')+1:])
}

// values returns every value of the named header, case-insensitively.
func (h *headerBlock) values(name string) []string {
	var out []string
	for _, l := range h.lines {
		if strings.EqualFold(lineName(l), name) {
			out = append(out, lineValue(l))
		}
	}
	return out
}

func (h *headerBlock) has(name string) bool { return len(h.values(name)) > 0 }

// tokens splits comma-separated values of the named headers, lower-cased.
func (h *headerBlock) tokens(names ...string) []string {
	var out []string
	for _, n := range names {
		for _, v := range h.values(n) {
			for _, t := range strings.Split(v, ",") {
				if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
					out = append(out, t)
				}
			}
		}
	}
	return out
}

func hasToken(toks []string, t string) bool {
	for _, x := range toks {
		if x == t {
			return true
		}
	}
	return false
}

func (h *headerBlock) bytes() []byte {
	n := len(h.start) + 4
	for _, l := range h.lines {
		n += len(l) + 2
	}
	b := make([]byte, 0, n)
	b = append(b, h.start...)
	b = append(b, "\r\n"...)
	for _, l := range h.lines {
		b = append(b, l...)
		b = append(b, "\r\n"...)
	}
	return append(b, "\r\n"...)
}

type bodyKind int

const (
	bodyNone bodyKind = iota
	bodyLength
	bodyChunked
	bodyUntilClose
)

// contentLength returns the single agreed Content-Length, or -1 if absent.
func (h *headerBlock) contentLength() (int64, error) {
	vals := h.values("Content-Length")
	if len(vals) == 0 {
		return -1, nil
	}
	var n int64 = -1
	for _, v := range vals {
		for _, p := range strings.Split(v, ",") {
			p = strings.TrimSpace(p)
			if p == "" || strings.TrimLeft(p, "0123456789") != "" {
				return 0, errBadMessage
			}
			x, err := strconv.ParseInt(p, 10, 64)
			if err != nil || (n >= 0 && x != n) {
				return 0, errBadMessage
			}
			n = x
		}
	}
	return n, nil
}

// requestFraming decides how a request body ends. A request carrying both
// Transfer-Encoding and Content-Length is refused rather than guessed at.
func requestFraming(h *headerBlock) (bodyKind, int64, error) {
	te := h.tokens("Transfer-Encoding")
	cl, err := h.contentLength()
	if err != nil {
		return 0, 0, err
	}
	if len(te) > 0 {
		if cl >= 0 || te[len(te)-1] != "chunked" {
			return 0, 0, errBadMessage
		}
		return bodyChunked, 0, nil
	}
	if cl > 0 {
		return bodyLength, cl, nil
	}
	return bodyNone, 0, nil
}

// responseFraming decides how a response body ends (RFC 9112 section 6.3).
func responseFraming(h *headerBlock, status int, method string) (bodyKind, int64, error) {
	if method == "HEAD" || (status >= 100 && status < 200) || status == 204 || status == 304 {
		return bodyNone, 0, nil
	}
	if te := h.tokens("Transfer-Encoding"); len(te) > 0 {
		if te[len(te)-1] == "chunked" {
			return bodyChunked, 0, nil
		}
		return bodyUntilClose, 0, nil
	}
	cl, err := h.contentLength()
	if err != nil {
		return 0, 0, err
	}
	switch {
	case cl == 0:
		return bodyNone, 0, nil
	case cl > 0:
		return bodyLength, cl, nil
	}
	return bodyUntilClose, 0, nil
}

// copyBody relays one message body from src to dst according to its framing.
func copyBody(dst io.Writer, src *bufio.Reader, kind bodyKind, n int64) error {
	switch kind {
	case bodyLength:
		_, err := io.CopyN(dst, src, n)
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return err
	case bodyChunked:
		return copyChunked(dst, src)
	case bodyUntilClose:
		_, err := io.Copy(dst, src)
		return err
	}
	return nil
}

// copyChunked relays a chunked body byte for byte, so chunk boundaries and
// trailers reach the other side unchanged.
func copyChunked(dst io.Writer, src *bufio.Reader) error {
	for {
		line, err := readChunkLine(src)
		if err != nil {
			return err
		}
		sz := line
		if i := strings.IndexByte(sz, ';'); i >= 0 {
			sz = sz[:i]
		}
		sz = strings.TrimSpace(sz)
		if sz == "" || len(sz) > 15 || strings.Trim(sz, "0123456789abcdefABCDEF") != "" {
			return errBadMessage
		}
		size, err := strconv.ParseInt(sz, 16, 64)
		if err != nil {
			return errBadMessage
		}
		if _, err := io.WriteString(dst, line+"\r\n"); err != nil {
			return err
		}
		if size == 0 {
			for i := 0; ; i++ {
				t, err := readChunkLine(src)
				if err != nil {
					return err
				}
				if _, err := io.WriteString(dst, t+"\r\n"); err != nil {
					return err
				}
				if t == "" {
					return nil
				}
				if i >= maxHeaderLines {
					return errHeaderTooLarge
				}
			}
		}
		if _, err := io.CopyN(dst, src, size); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
		crlf, err := readChunkLine(src)
		if err != nil {
			return err
		}
		if crlf != "" {
			return errBadMessage
		}
		if _, err := io.WriteString(dst, "\r\n"); err != nil {
			return err
		}
	}
}

// readChunkLine reads one short line; chunk-size and trailer lines are tiny,
// so a long one is treated as an attack.
func readChunkLine(br *bufio.Reader) (string, error) {
	b, err := br.ReadSlice('\n')
	if err == bufio.ErrBufferFull || len(b) > maxChunkLineSize {
		return "", errHeaderTooLarge
	}
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return "", err
	}
	s := strings.TrimSuffix(string(b[:len(b)-1]), "\r")
	if hasCtl(s) {
		return "", errBadMessage
	}
	return s, nil
}

// parseRequestLine splits "METHOD target HTTP/x.y".
func parseRequestLine(s string) (method, target, proto string, err error) {
	parts := strings.Split(s, " ")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || !isToken(parts[0]) {
		return "", "", "", errBadMessage
	}
	if parts[2] != "HTTP/1.1" && parts[2] != "HTTP/1.0" {
		return "", "", "", errBadMessage
	}
	return parts[0], parts[1], parts[2], nil
}

// parseStatusLine splits "HTTP/x.y code reason".
func parseStatusLine(s string) (proto string, code int, err error) {
	proto, rest, ok := strings.Cut(s, " ")
	if !ok || !strings.HasPrefix(proto, "HTTP/1.") {
		return "", 0, errBadMessage
	}
	cs, _, _ := strings.Cut(rest, " ")
	code, err = strconv.Atoi(cs)
	if err != nil || len(cs) != 3 || code < 100 {
		return "", 0, errBadMessage
	}
	return proto, code, nil
}

// simpleResponse builds a short response the forwarder itself sends.
func simpleResponse(code int, reason, body string) []byte {
	return fmt.Appendf(nil, "HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		code, reason, len(body), body)
}
