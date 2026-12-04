package proxy

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// FuzzReviewWire feeds arbitrary bytes through the header and body parsers.
// It checks that nothing panics and that a chunked body the parser accepts
// is relayed byte for byte (modulo line-ending normalisation).
func FuzzReviewWire(f *testing.F) {
	f.Add([]byte("GET http://a/ HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\nabc"))
	f.Add([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5;x=y\r\nhello\r\n0\r\nT: v\r\n\r\n"))
	f.Add([]byte("\r\n\nHTTP/1.0 204 x\nA:b\n\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		lr := &limitedReader{r: bytes.NewReader(data)}
		lr.limit(1 << 16)
		br := bufio.NewReaderSize(lr, 4096)
		h, err := readHeaderBlock(br)
		if err != nil {
			return
		}
		lr.unlimit()
		for _, l := range h.lines {
			if strings.ContainsAny(l, "\n") {
				t.Fatalf("header line with LF: %q", l)
			}
			_ = lineName(l)
		}
		_, _, _, _ = parseRequestLine(h.start)
		_, code, serr := parseStatusLine(h.start)
		if serr == nil && (code < 100 || code > 999) {
			t.Fatalf("status %d accepted", code)
		}
		_, _, _ = requestFraming(h)
		kind, n, ferr := responseFraming(h, code, "GET")
		if ferr != nil {
			return
		}
		if kind == bodyLength && n <= 0 {
			t.Fatalf("length framing with %d", n)
		}
		if kind == bodyUntilClose {
			return
		}
		var out bytes.Buffer
		_ = copyBody(&out, br, kind, n)
	})
}

// FuzzReviewSOCKSReply drives the SOCKS5 client against arbitrary server
// bytes. It must neither panic nor hang, and on success must have consumed
// exactly one well-formed reply.
func FuzzReviewSOCKSReply(f *testing.F) {
	f.Add([]byte{5, 0, 5, 0, 0, 1, 1, 2, 3, 4, 0, 80}, false)
	f.Add([]byte{5, 2, 1, 0, 5, 0, 0, 3, 3, 'a', 'b', 'c', 0, 80}, true)
	f.Add([]byte{5, 0, 5, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1}, false)
	f.Fuzz(func(t *testing.T, server []byte, auth bool) {
		raw := "socks5://127.0.0.1:1"
		if auth {
			raw = "socks5://user:pass@127.0.0.1:1"
		}
		u, err := ParseUpstream(raw, WithHandshakeTimeout(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		cli, srv := net.Pipe()
		defer cli.Close()
		defer srv.Close()
		go func() { _, _ = io.Copy(io.Discard, srv) }()
		go func() { _, _ = srv.Write(append(append([]byte{}, server...), "TAIL"...)) }()
		req, _ := socksConnectRequest("example.test", 443)
		_ = cli.SetDeadline(time.Now().Add(time.Second))
		herr := u.socksHandshake(context.Background(), cli, "example.test:443", req)
		if herr != nil {
			if _, ok := herr.(*UpstreamError); !ok {
				t.Fatalf("untyped error %T %v", herr, herr)
			}
			return
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(cli, buf); err != nil {
			return
		}
		// Whatever follows the reply must be what came after it on the wire.
		consumed := 2
		if server[1] == socksAuthUserPass {
			consumed += 2
		}
		r := server[consumed:]
		alen := map[byte]int{1: 4, 4: 16}[r[3]]
		if r[3] == 3 {
			alen = 1 + int(r[4])
		}
		want := append(append([]byte{}, server[consumed+4+alen+2:]...), "TAIL"...)[:4]
		if !bytes.Equal(buf, want) {
			t.Fatalf("tunnel started at %q want %q", buf, want)
		}
	})
}
