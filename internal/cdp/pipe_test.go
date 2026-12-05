package cdp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// pipePair returns a PipeTransport and the browser's ends of its two pipes:
// fromClient is what the browser reads (its fd 3), toClient is what it writes
// (its fd 4).
func pipePair(t *testing.T, opts PipeOptions) (tr *PipeTransport, fromClient *io.PipeReader, toClient *io.PipeWriter) {
	t.Helper()
	cr, bw := io.Pipe() // browser writes → client reads
	br, cw := io.Pipe() // client writes → browser reads
	tr = NewPipeTransport(cr, cw, opts)
	t.Cleanup(func() {
		_ = tr.Close()
		_ = br.Close()
		_ = bw.Close()
	})
	return tr, br, bw
}

func TestPipeReadFraming(t *testing.T) {
	tr, _, toClient := pipePair(t, PipeOptions{})
	big := `{"big":"` + strings.Repeat("x", 200<<10) + `"}` // larger than the read buffer
	stream := "\x00" + `{"id":1}` + "\x00 \x00" + `{"id":2,` + `"result":{}}` + "\x00" + big + "\x00" + `{"id":3}` + "\x00"
	go func() {
		// Write in awkward chunk sizes so messages straddle writes.
		for s := stream; len(s) > 0; {
			n := min(7, len(s))
			if _, err := toClient.Write([]byte(s[:n])); err != nil {
				return
			}
			s = s[n:]
		}
		_ = toClient.Close()
	}()
	want := []string{`{"id":1}`, `{"id":2,"result":{}}`, big, `{"id":3}`}
	for i, w := range want {
		got, err := tr.ReadMessage()
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if string(got) != w {
			t.Fatalf("message %d: got %.40q…, want %.40q…", i, got, w)
		}
	}
	if _, err := tr.ReadMessage(); !errors.Is(err, io.EOF) {
		t.Fatalf("after last message: got %v, want io.EOF", err)
	}
}

func TestPipeReadUnexpectedEOF(t *testing.T) {
	tr, _, toClient := pipePair(t, PipeOptions{})
	go func() {
		_, _ = toClient.Write([]byte(`{"id":1`))
		_ = toClient.Close()
	}()
	if _, err := tr.ReadMessage(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestPipeMessagesAreOwnedByCaller(t *testing.T) {
	tr, _, toClient := pipePair(t, PipeOptions{})
	go func() { _, _ = toClient.Write([]byte("{\"a\":1}\x00{\"b\":2}\x00")) }()
	m1, err := tr.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	if string(m1) != `{"a":1}` {
		t.Fatalf("first message changed after the second read: %q", m1)
	}
}

func TestPipeWriteFramingConcurrent(t *testing.T) {
	tr, fromClient, _ := pipePair(t, PipeOptions{})
	const writers, each = 8, 200
	got := make(chan []string, 1)
	go func() {
		var msgs []string
		r := bufio.NewReader(fromClient)
		for len(msgs) < writers*each {
			b, err := r.ReadBytes(0)
			if err != nil {
				break
			}
			msgs = append(msgs, string(b[:len(b)-1]))
		}
		got <- msgs
	}()
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				// Messages of varying size, some larger than a pipe buffer.
				pad := strings.Repeat("p", (i*997)%70000)
				if err := tr.WriteMessage(fmt.Appendf(nil, `{"w":%d,"i":%d,"pad":"%s"}`, w, i, pad)); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	msgs := <-got
	if len(msgs) != writers*each {
		t.Fatalf("got %d messages, want %d", len(msgs), writers*each)
	}
	seen := map[string]bool{}
	for _, m := range msgs {
		var w, i int
		if _, err := fmt.Sscanf(m, `{"w":%d,"i":%d,`, &w, &i); err != nil || !strings.HasSuffix(m, `"}`) {
			t.Fatalf("interleaved or corrupt message: %.60q", m)
		}
		seen[fmt.Sprint(w, i)] = true
	}
	if len(seen) != writers*each {
		t.Fatalf("got %d distinct messages, want %d", len(seen), writers*each)
	}
}

func TestPipeWriteRejectsNUL(t *testing.T) {
	tr, _, _ := pipePair(t, PipeOptions{})
	if err := tr.WriteMessage([]byte("{\"a\":\"\x00\"}")); err == nil {
		t.Fatal("a message containing NUL was accepted")
	}
}

func TestPipeCloseUnblocksReadAndIsIdempotent(t *testing.T) {
	tr, _, _ := pipePair(t, PipeOptions{})
	errc := make(chan error, 1)
	go func() {
		_, err := tr.ReadMessage()
		errc <- err
	}()
	first := tr.Close()
	if err := <-errc; err == nil {
		t.Fatal("ReadMessage returned no error after Close")
	}
	if second := tr.Close(); !errors.Is(second, first) && second != first {
		t.Fatalf("second Close returned %v, first %v", second, first)
	}
}

// Test 01-CDP-05: a peer that sends a message larger than the maximum size
// closes the connection with CDP_PROTOCOL_ERROR, fails pending calls, and
// stops every goroutine. The limit is scaled down (1 MiB limit, 3 MiB message)
// so the test stays fast under -race; TestPipeOversizeFullScale runs the
// literal 300 MiB case against the default 256 MiB limit on request.
func TestPipeOversizeMessageClosesConn(t *testing.T) {
	CheckNoLeaks(t)
	tr, fromClient, toClient := pipePair(t, PipeOptions{MaxMessage: 1 << 20})
	conn := NewConn(tr, Options{})
	t.Cleanup(func() { _ = conn.Close() })

	// The peer waits for one call, then answers with an oversized message.
	go func() {
		if _, err := bufio.NewReader(fromClient).ReadBytes(0); err != nil {
			return
		}
		huge := append([]byte(`{"method":"Test.huge","params":{"x":"`), bytes.Repeat([]byte("y"), 3<<20)...)
		huge = append(huge, `"}}`+"\x00"...)
		_, _ = toClient.Write(huge) // fails with ErrClosedPipe once the client gives up
	}()

	err := conn.Browser().Call(context.Background(), "Browser.getVersion", nil, nil)
	if !errors.Is(err, ErrDisconnected) || action.CodeOf(err) != CodeDisconnected {
		t.Fatalf("pending call: got %v, want CDP_DISCONNECTED", err)
	}
	if !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("pending call error does not carry the cause: %v", err)
	}
	select {
	case <-conn.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("connection did not close")
	}
	cerr := conn.Err()
	if action.CodeOf(cerr) != CodeProtocolError || !errors.Is(cerr, ErrMessageTooLarge) {
		t.Fatalf("conn.Err() = %v, want CDP_PROTOCOL_ERROR wrapping ErrMessageTooLarge", cerr)
	}
}

// Test 01-CDP-05 at full scale: a 300 MiB message against the default 256 MiB
// limit. It buffers up to the limit, so it only runs when
// REYA_CDP_FULLSCALE=1.
func TestPipeOversizeFullScale(t *testing.T) {
	if os.Getenv("REYA_CDP_FULLSCALE") != "1" {
		t.Skip("set REYA_CDP_FULLSCALE=1 to send a real 300 MiB message")
	}
	tr, _, toClient := pipePair(t, PipeOptions{})
	go func() {
		chunk := bytes.Repeat([]byte("z"), 1<<20)
		_, _ = toClient.Write([]byte(`{"method":"Test.huge","params":{"x":"`))
		for range 300 {
			if _, err := toClient.Write(chunk); err != nil {
				return
			}
		}
	}()
	if _, err := tr.ReadMessage(); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("got %v, want ErrMessageTooLarge", err)
	}
}

// The pipe transport carries a full call/reply round trip through a Conn.
func TestPipeConnRoundTrip(t *testing.T) {
	CheckNoLeaks(t)
	tr, fromClient, toClient := pipePair(t, PipeOptions{})
	conn := NewConn(tr, Options{})
	t.Cleanup(func() { _ = conn.Close() })
	go func() { // a tiny peer: answer each call with its own id
		r := bufio.NewReader(fromClient)
		for {
			b, err := r.ReadBytes(0)
			if err != nil {
				return
			}
			var id int64
			if _, err := fmt.Sscanf(string(b), `{"id":%d`, &id); err != nil {
				return
			}
			if _, err := fmt.Fprintf(toClient, `{"id":%d,"result":{"echo":%d}}`+"\x00", id, id); err != nil {
				return
			}
		}
	}()
	for range 20 {
		var res struct {
			Echo int64 `json:"echo"`
		}
		if err := conn.Browser().Call(context.Background(), "Browser.getVersion", nil, &res); err != nil {
			t.Fatal(err)
		}
		if res.Echo == 0 {
			t.Fatal("empty reply")
		}
	}
}

// A message larger than the reusable buffer is handed over without a copy,
// and the transport keeps working for the messages after it.
func TestPipeLargeMessageThenSmall(t *testing.T) {
	tr, _, toClient := pipePair(t, PipeOptions{})
	big := `{"x":"` + strings.Repeat("b", 3<<20) + `"}`
	go func() {
		_, _ = toClient.Write([]byte(big + "\x00" + `{"id":1}` + "\x00" + big + "\x00"))
	}()
	for i, want := range []string{big, `{"id":1}`, big} {
		got, err := tr.ReadMessage()
		if err != nil || string(got) != want {
			t.Fatalf("message %d: len %d, err %v", i, len(got), err)
		}
	}
}
