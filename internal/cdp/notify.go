package cdp

import (
	"bytes"
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"sync"
)

// maxQueuedNotices bounds the notices waiting for delivery. Notices past it
// are dropped and logged; an owner that stops reading must not grow memory.
const maxQueuedNotices = 10_000

// notifier delivers notices in order from its own goroutine, started on
// demand and gone once the queue is empty. Close never waits for it, so the
// owner's callback may call Conn.Close.
type notifier struct {
	fn  func(Notice)
	log *slog.Logger

	mu      sync.Mutex
	q       []Notice
	running bool
	dropped int
}

func (n *notifier) notify(x Notice) {
	if n.fn == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.q) >= maxQueuedNotices {
		n.dropped++
		return
	}
	n.q = append(n.q, x)
	if !n.running {
		n.running = true
		go n.run()
	}
}

func (n *notifier) run() {
	for {
		n.mu.Lock()
		if len(n.q) == 0 {
			n.running = false
			n.q = nil
			dropped := n.dropped
			n.dropped = 0
			n.mu.Unlock()
			if dropped > 0 {
				n.log.Warn("cdp notices dropped; the owner's callback did not keep up", "dropped", dropped)
			}
			return
		}
		x := n.q[0]
		n.q[0] = Notice{}
		n.q = n.q[1:]
		n.mu.Unlock()
		n.deliver(x)
	}
}

func (n *notifier) deliver(x Notice) {
	defer func() {
		if r := recover(); r != nil {
			n.log.Error("cdp notice callback panicked", "type", x.Type, "panic", fmt.Sprint(r))
		}
	}()
	n.fn(x)
}

// goid returns the id of the calling goroutine. It is used only to detect
// re-entry (Close or a handler's remove func called from the connection's own
// goroutines), never for control flow that matters to performance.
func goid() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	b = bytes.TrimPrefix(b, []byte("goroutine "))
	if i := bytes.IndexByte(b, ' '); i > 0 {
		b = b[:i]
	}
	id, _ := strconv.ParseUint(string(b), 10, 64)
	return id
}
