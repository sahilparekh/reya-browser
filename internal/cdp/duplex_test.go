package cdp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
)

// The two directions of the pipe never wait for each other. The pipes here
// have no buffer at all (each write waits for the other side to read it),
// which is stricter than any OS pipe (Windows anonymous pipes start at a few
// KiB). The peer behaves like a browser that is busy writing: it sends a large
// event and reads nothing until that write has gone through, while the client
// is sending it a large command. Then, with a handler of that event blocked
// (a slow consumer), the peer writes another large event and answers the
// command, and more calls go back and forth: none of it may wait for the
// handler. If the reader ever waited for the writer, a handler or a lock a
// sender holds, this test would hang until its deadline.
func TestPipeFullDuplexNeverDeadlocks(t *testing.T) {
	CheckNoLeaks(t)
	tr, fromClient, toClient := pipePair(t, PipeOptions{})
	conn := NewConn(tr, Options{})
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const size = 4 << 20
	bigEvent := func(n int) string {
		return fmt.Sprintf(`{"method":"Test.big","params":{"n":%d,"data":"%s"}}`, n, strings.Repeat("e", size)) + "\x00"
	}

	release := make(chan struct{})
	handled := make(chan int, 2)
	remove := conn.Browser().OnEvent("Test.big", func(ev Event) {
		var p struct {
			N int `json:"n"`
		}
		_ = jsonv2.Unmarshal(ev.Params, &p)
		handled <- p.N
		if p.N == 1 {
			<-release // a consumer that does not keep up
		}
	})
	defer remove()

	peerErr := make(chan error, 1)
	go func() {
		// Busy writing: nothing is read until the event is through.
		if _, err := toClient.Write([]byte(bigEvent(1))); err != nil {
			peerErr <- err
			return
		}
		r := bufio.NewReaderSize(fromClient, 64<<10)
		for {
			b, err := r.ReadBytes(0)
			if err != nil {
				peerErr <- nil // the client closed: done
				return
			}
			var id int64
			if _, err := fmt.Sscanf(string(b), `{"id":%d`, &id); err != nil {
				peerErr <- fmt.Errorf("unexpected message %.60q", b)
				return
			}
			// Another large event before the reply, while the handler of
			// the first one is still blocked.
			if bytes.Contains(b, []byte(`"Test.bigCommand"`)) {
				if _, err := toClient.Write([]byte(bigEvent(2))); err != nil {
					peerErr <- err
					return
				}
			}
			if _, err := fmt.Fprintf(toClient, `{"id":%d,"result":{"len":%d}}`+"\x00", id, len(b)); err != nil {
				peerErr <- err
				return
			}
		}
	}()

	var res struct {
		Len int `json:"len"`
	}
	big := jsonv2.Value(`{"data":"` + strings.Repeat("c", size) + `"}`)
	if err := conn.Browser().Call(ctx, "Test.bigCommand", big, &res); err != nil {
		t.Fatalf("large command while the peer was writing a large event: %v", err)
	}
	if res.Len < size {
		t.Fatalf("the peer read %d bytes of the command, want at least %d", res.Len, size)
	}
	select {
	case n := <-handled:
		if n != 1 {
			t.Fatalf("first event handled: %d", n)
		}
	case <-ctx.Done():
		t.Fatal("the first event never reached its handler")
	}
	// The handler is still blocked: calls keep working.
	for range 50 {
		if err := conn.Browser().Call(ctx, "Test.ping", nil, nil); err != nil {
			t.Fatalf("call while a handler was blocked: %v", err)
		}
	}
	close(release)
	select {
	case n := <-handled:
		if n != 2 {
			t.Fatalf("second event handled: %d", n)
		}
	case <-ctx.Done():
		t.Fatal("the second event never reached its handler")
	}
	_ = conn.Close()
	if err := <-peerErr; err != nil {
		t.Fatal(err)
	}
}
