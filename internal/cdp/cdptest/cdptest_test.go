package cdptest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

func TestFakeRepliesInPriorityOrder(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fake.Handle("X.get", func(r cdptest.Request) (any, error) { return map[string]string{"from": "handler"}, nil })
	fake.Respond("X.get", map[string]string{"from": "queue1"})
	fake.Respond("X.get", map[string]string{"from": "queue2"})
	fake.RespondError("X.get", -32601, "nope")

	var got struct {
		From string `json:"from"`
	}
	for _, want := range []string{"queue1", "queue2"} {
		if err := conn.Browser().Call(ctx, "X.get", nil, &got); err != nil || got.From != want {
			t.Fatalf("got %q, %v; want %q", got.From, err, want)
		}
	}
	if err := conn.Browser().Call(ctx, "X.get", nil, &got); action.CodeOf(err) != cdp.CodeProtocolError {
		t.Fatalf("queued error: %v", err)
	}
	if err := conn.Browser().Call(ctx, "X.get", nil, &got); err != nil || got.From != "handler" {
		t.Fatalf("handler: %q %v", got.From, err)
	}
	if err := conn.Browser().Call(ctx, "X.other", nil, nil); err != nil {
		t.Fatalf("default reply: %v", err)
	}
	if fake.Count("X.get") != 4 || len(fake.Methods()) != 5 {
		t.Fatalf("recorded %v", fake.Methods())
	}
	if r, err := fake.WaitFor(ctx, "X.other"); err != nil || r.ID == 0 {
		t.Fatalf("WaitFor an already recorded call: %+v %v", r, err)
	}
}

// Disconnect delivers what is already queued, then end-of-file.
func TestFakeDisconnectDeliversQueuedFirst(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	got := make(chan struct{})
	conn.Browser().OnEvent("X.last", func(cdp.Event) { close(got) })
	if err := fake.Emit("", "X.last", nil); err != nil {
		t.Fatal(err)
	}
	fake.Disconnect()
	<-got
	<-conn.Done()
	if !errors.Is(conn.Err(), cdp.ErrDisconnected) {
		t.Fatalf("conn.Err() = %v", conn.Err())
	}
	if err := fake.Emit("", "X.after", nil); !errors.Is(err, cdptest.ErrClosed) {
		t.Fatalf("Emit after Disconnect: %v", err)
	}
}
