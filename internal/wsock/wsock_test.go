package wsock

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// echoServer accepts WebSockets and sends every message back.
func echoServer(t *testing.T, limit int64) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		if limit > 0 {
			c.SetReadLimit(limit)
		}
		for {
			typ, b, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteMessage(typ, b); err != nil {
				return
			}
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func wsURL(ts *httptest.Server) string { return "ws" + strings.TrimPrefix(ts.URL, "http") }

func dial(t *testing.T, ts *httptest.Server) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := Dial(ctx, wsURL(ts), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestEchoTextAndBinary(t *testing.T) {
	c := dial(t, echoServer(t, 0))
	big := bytes.Repeat([]byte{0xAB}, 70000) // a 64-bit length
	for _, m := range []struct {
		typ  int
		data []byte
	}{{Text, []byte("héllo")}, {Binary, []byte{0, 1, 2}}, {Binary, big}, {Text, bytes.Repeat([]byte("x"), 300)}, {Text, nil}} {
		if err := c.WriteMessage(m.typ, m.data); err != nil {
			t.Fatal(err)
		}
		typ, got, err := c.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if typ != m.typ || !bytes.Equal(got, m.data) {
			t.Fatalf("echo of %d bytes type %d: got %d bytes type %d", len(m.data), m.typ, len(got), typ)
		}
	}
}

func TestRefusesPlainRequestsAndBadKeys(t *testing.T) {
	ts := echoServer(t, 0)
	res, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain GET: %d", res.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "short")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad key: %d", res.StatusCode)
	}
}

// rawClient opens a WebSocket by hand, to send frames the client side never would.
func rawClient(t *testing.T, ts *httptest.Server) (net.Conn, *bufio.Reader) {
	t.Helper()
	nc, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	_, _ = nc.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"))
	br := bufio.NewReader(nc)
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %v %v", res, err)
	}
	if got := res.Header.Get("Sec-WebSocket-Accept"); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("accept key %q", got) // the example of RFC 6455
	}
	_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
	return nc, br
}

func frame(fin bool, op byte, masked bool, payload []byte) []byte {
	b := []byte{op}
	if fin {
		b[0] |= 0x80
	}
	mb := byte(0)
	if masked {
		mb = 0x80
	}
	switch n := len(payload); {
	case n <= 125:
		b = append(b, mb|byte(n))
	default:
		b = append(b, mb|126)
		b = binary.BigEndian.AppendUint16(b, uint16(n))
	}
	if masked {
		mask := []byte{1, 2, 3, 4}
		b = append(b, mask...)
		for i, c := range payload {
			b = append(b, c^mask[i&3])
		}
		return b
	}
	return append(b, payload...)
}

func readServerFrame(t *testing.T, br *bufio.Reader) (op byte, payload []byte) {
	t.Helper()
	var h [2]byte
	if _, err := br.Read(h[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := br.Read(h[1:]); err != nil {
		t.Fatal(err)
	}
	if h[1]&0x80 != 0 {
		t.Fatal("the server masked a frame")
	}
	n := int(h[1] & 0x7F)
	if n == 126 {
		var l [2]byte
		_, _ = br.Read(l[:1])
		_, _ = br.Read(l[1:])
		n = int(binary.BigEndian.Uint16(l[:]))
	}
	payload = make([]byte, n)
	for i := 0; i < n; {
		k, err := br.Read(payload[i:])
		if err != nil {
			t.Fatal(err)
		}
		i += k
	}
	return h[0] & 0x0F, payload
}

func TestFragmentsPingsAndClose(t *testing.T) {
	nc, br := rawClient(t, echoServer(t, 0))
	// A text message in two fragments with a ping between them.
	_, _ = nc.Write(frame(false, opText, true, []byte("hel")))
	_, _ = nc.Write(frame(true, opPing, true, []byte("p")))
	_, _ = nc.Write(frame(true, opContinuation, true, []byte("lo")))
	if op, p := readServerFrame(t, br); op != opPong || string(p) != "p" {
		t.Fatalf("pong: %d %q", op, p)
	}
	if op, p := readServerFrame(t, br); op != opText || string(p) != "hello" {
		t.Fatalf("message: %d %q", op, p)
	}
	_, _ = nc.Write(frame(true, opClose, true, binary.BigEndian.AppendUint16(nil, CloseNormal)))
	if op, _ := readServerFrame(t, br); op != opClose {
		t.Fatalf("close answer: %d", op)
	}
}

func TestServerRefusesUnmaskedAndOversized(t *testing.T) {
	nc, br := rawClient(t, echoServer(t, 0))
	_, _ = nc.Write(frame(true, opText, false, []byte("no mask")))
	op, p := readServerFrame(t, br)
	if op != opClose || binary.BigEndian.Uint16(p) != CloseProtocol {
		t.Fatalf("unmasked frame: %d %v", op, p)
	}

	nc, br = rawClient(t, echoServer(t, 100))
	_, _ = nc.Write(frame(true, opBinary, true, make([]byte, 200)))
	op, p = readServerFrame(t, br)
	if op != opClose || binary.BigEndian.Uint16(p) != CloseTooBig {
		t.Fatalf("oversized frame: %d %v", op, p)
	}

	nc, br = rawClient(t, echoServer(t, 0))
	_, _ = nc.Write(frame(true, opText, true, []byte{0xff, 0xfe}))
	op, p = readServerFrame(t, br)
	if op != opClose || binary.BigEndian.Uint16(p) != CloseInvalidData {
		t.Fatalf("invalid UTF-8: %d %v", op, p)
	}
}

func TestPeerCloseIsReported(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		_ = c.WriteClose(CloseGoingAway, "bye")
		_, _, _ = c.ReadMessage()
		c.Close()
	}))
	defer ts.Close()
	c := dial(t, ts)
	_, _, err := c.ReadMessage()
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != CloseGoingAway || ce.Reason != "bye" {
		t.Fatalf("err = %v", err)
	}
	if err := c.WriteMessage(Text, []byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after close: %v", err)
	}
}

func TestDialSeesRefusal(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer ts.Close()
	_, res, err := Dial(context.Background(), wsURL(ts), http.Header{"Origin": {"http://x"}})
	if err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("res %v err %v", res, err)
	}
}
