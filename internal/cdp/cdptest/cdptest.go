// Package cdptest provides a scriptable, in-memory fake browser for tests of
// code built on package cdp. No real Chrome is needed.
//
// A Browser records every message the client sends, answers each call from a
// queue of canned replies, a per-method handler, or a default empty result,
// and lets the test emit events, reply late, send raw bytes, or drop the
// connection:
//
//	conn, fake := cdptest.Start(t, cdp.Options{})
//	fake.Handle("Page.navigate", func(r cdptest.Request) (any, error) {
//		return map[string]any{"frameId": "F1"}, nil
//	})
//	page, _ := fake.Attach(ctx, conn, "", "S1", "page")
//	err := page.Call(ctx, "Page.navigate", map[string]any{"url": "https://app.test"}, nil)
package cdptest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Request is one message the client sent.
type Request struct {
	ID        int64        `json:"id"`
	SessionID string       `json:"sessionId,omitzero"`
	Method    string       `json:"method"`
	Params    jsonv2.Value `json:"params,omitzero"`
}

// Decode decodes the request's params into v.
func (r Request) Decode(v any) error {
	if len(r.Params) == 0 {
		return nil
	}
	return jsonv2.Unmarshal(r.Params, v)
}

// Handler answers a call. It returns the result (any value that encodes as a
// JSON object, a jsonv2.Value, or nil for {}) or an error: an *Error becomes a
// protocol error reply, ErrNoReply sends nothing (the test replies later with
// Browser.Reply, or never), and any other error becomes a generic error
// reply. Handlers run one at a time on the fake browser's goroutine; a handler
// may call Emit, and events it emits reach the client before the reply.
type Handler func(r Request) (result any, err error)

// ErrNoReply, returned by a Handler, leaves the call unanswered.
var ErrNoReply = errors.New("cdptest: no reply")

// ErrClosed is returned by operations on a closed or disconnected fake.
var ErrClosed = errors.New("cdptest: closed")

// Error is a protocol error reply.
type Error struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitzero"`
}

// Error implements error.
func (e *Error) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

// Echo is a Handler that answers every call with its own params.
func Echo(r Request) (any, error) { return r.Params, nil }

// Options configures a Browser.
type Options struct {
	// QueueSize bounds the messages waiting for the client to read them;
	// Emit blocks while the queue is full, like a real pipe. Default 4096.
	QueueSize int
}

// Browser is the fake browser. All methods are safe for concurrent use.
type Browser struct {
	mu       sync.Mutex
	handlers map[string]Handler
	fallback Handler
	queued   map[string][]Handler
	requests []Request
	changed  chan struct{} // closed and replaced whenever requests grows

	in   chan []byte
	done chan struct{}

	outMu    sync.Mutex
	notEmpty *sync.Cond
	notFull  *sync.Cond
	outQ     [][]byte
	outCap   int
	eof      bool
	closed   bool

	closeOnce sync.Once
	wg        sync.WaitGroup
	tr        *Transport
}

// New starts a fake browser.
func New(opts Options) *Browser {
	if opts.QueueSize <= 0 {
		opts.QueueSize = 4096
	}
	b := &Browser{
		handlers: map[string]Handler{},
		queued:   map[string][]Handler{},
		changed:  make(chan struct{}),
		in:       make(chan []byte, 256),
		done:     make(chan struct{}),
		outCap:   opts.QueueSize,
	}
	b.notEmpty = sync.NewCond(&b.outMu)
	b.notFull = sync.NewCond(&b.outMu)
	b.tr = &Transport{b: b}
	b.wg.Add(1)
	go b.loop()
	return b
}

// Start creates a fake browser and a cdp.Conn over it, and closes both when
// the test ends.
func Start(t testing.TB, opts cdp.Options) (*cdp.Conn, *Browser) {
	t.Helper()
	b := New(Options{})
	c := cdp.NewConn(b.Transport(), opts)
	t.Cleanup(func() {
		_ = c.Close()
		b.Close()
	})
	return c, b
}

// Transport returns the client side of the fake, for cdp.NewConn.
func (b *Browser) Transport() *Transport { return b.tr }

// Handle sets the handler for method, replacing any earlier one.
func (b *Browser) Handle(method string, h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers[method] = h
}

// HandleDefault sets the handler for methods that have none. Without one, the
// fake answers {}.
func (b *Browser) HandleDefault(h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fallback = h
}

// Respond queues one reply for the next call of method. Queued replies are
// used in order, before any handler.
func (b *Browser) Respond(method string, result any) {
	b.enqueue(method, func(Request) (any, error) { return result, nil })
}

// RespondError queues one error reply for the next call of method.
func (b *Browser) RespondError(method string, code int64, message string) {
	b.enqueue(method, func(Request) (any, error) { return nil, &Error{Code: code, Message: message} })
}

func (b *Browser) enqueue(method string, h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queued[method] = append(b.queued[method], h)
}

// Emit sends an event on sessionID ("" is the browser session).
func (b *Browser) Emit(sessionID target.SessionID, method string, params any) error {
	raw, err := encode(params)
	if err != nil {
		return err
	}
	msg, err := jsonv2.Marshal(struct {
		Method    string       `json:"method"`
		SessionID string       `json:"sessionId,omitzero"`
		Params    jsonv2.Value `json:"params"`
	}{method, string(sessionID), raw})
	if err != nil {
		return err
	}
	return b.push(msg)
}

// Reply answers the call with id, for a handler that returned ErrNoReply.
func (b *Browser) Reply(id int64, sessionID string, result any) error {
	raw, err := encode(result)
	if err != nil {
		return err
	}
	return b.send(id, sessionID, raw, nil)
}

// ReplyError answers the call with id with a protocol error.
func (b *Browser) ReplyError(id int64, sessionID string, code int64, message string) error {
	return b.send(id, sessionID, nil, &Error{Code: code, Message: message})
}

// SendRaw sends msg to the client as one message, unchanged.
func (b *Browser) SendRaw(msg []byte) error { return b.push(slices.Clone(msg)) }

// Attach makes the fake report a new target session sessionID of targetType,
// attached through parent ("" for the browser session), waits until conn has
// registered it, and returns it.
func (b *Browser) Attach(ctx context.Context, conn *cdp.Conn, parent, sessionID target.SessionID, targetType string) (*cdp.Session, error) {
	ps := conn.Session(parent)
	if ps == nil {
		return nil, fmt.Errorf("cdptest: no parent session %q", parent)
	}
	seen := make(chan struct{})
	var once sync.Once
	remove := ps.OnEvent(target.AttachedToTarget.Method, func(ev cdp.Event) {
		var p struct {
			SessionID target.SessionID `json:"sessionId"`
		}
		if jsonv2.Unmarshal(ev.Params, &p) == nil && p.SessionID == sessionID {
			once.Do(func() { close(seen) })
		}
	})
	defer remove()
	err := b.Emit(parent, target.AttachedToTarget.Method, map[string]any{
		"sessionId":          sessionID,
		"targetInfo":         map[string]any{"targetId": "T-" + string(sessionID), "type": targetType, "title": "", "url": "about:blank", "attached": true, "canAccessOpener": false},
		"waitingForDebugger": false,
	})
	if err != nil {
		return nil, err
	}
	select {
	case <-seen:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s := conn.Session(sessionID)
	if s == nil {
		return nil, fmt.Errorf("cdptest: session %q was not registered", sessionID)
	}
	return s, nil
}

// Detach makes the fake report that sessionID detached, reported on parent.
func (b *Browser) Detach(parent, sessionID target.SessionID) error {
	return b.Emit(parent, target.DetachedFromTarget.Method, map[string]any{"sessionId": sessionID})
}

// Requests returns every message received so far, in order.
func (b *Browser) Requests() []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.requests)
}

// Methods returns the method of every message received so far, in order.
func (b *Browser) Methods() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.requests))
	for i, r := range b.requests {
		out[i] = r.Method
	}
	return out
}

// Count returns how many messages with method were received.
func (b *Browser) Count(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, r := range b.requests {
		if r.Method == method {
			n++
		}
	}
	return n
}

// WaitRequest waits for the first received message, from the start, that
// satisfies match.
func (b *Browser) WaitRequest(ctx context.Context, match func(Request) bool) (Request, error) {
	seen := 0
	for {
		b.mu.Lock()
		for ; seen < len(b.requests); seen++ {
			if match(b.requests[seen]) {
				r := b.requests[seen]
				b.mu.Unlock()
				return r, nil
			}
		}
		ch := b.changed
		b.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return Request{}, ctx.Err()
		}
	}
}

// WaitFor waits for the first received call of method.
func (b *Browser) WaitFor(ctx context.Context, method string) (Request, error) {
	return b.WaitRequest(ctx, func(r Request) bool { return r.Method == method })
}

// WaitCount waits until at least n calls of method were received.
func (b *Browser) WaitCount(ctx context.Context, method string, n int) error {
	got := 0
	_, err := b.WaitRequest(ctx, func(r Request) bool {
		if r.Method == method {
			got++
		}
		return got >= n
	})
	return err
}

// Disconnect makes the client read end-of-file after the messages already
// queued, as if the browser exited.
func (b *Browser) Disconnect() {
	b.outMu.Lock()
	b.eof = true
	b.notEmpty.Broadcast()
	b.notFull.Broadcast()
	b.outMu.Unlock()
}

// Close stops the fake and waits for its goroutine. Calling it again is
// harmless.
func (b *Browser) Close() {
	b.shutdown()
	b.wg.Wait()
}

func (b *Browser) shutdown() {
	b.closeOnce.Do(func() {
		close(b.done)
		b.outMu.Lock()
		b.closed = true
		b.notEmpty.Broadcast()
		b.notFull.Broadcast()
		b.outMu.Unlock()
	})
}

func (b *Browser) loop() {
	defer b.wg.Done()
	for {
		select {
		case msg := <-b.in:
			b.handle(msg)
		case <-b.done:
			return
		}
	}
}

func (b *Browser) handle(msg []byte) {
	var r Request
	if err := jsonv2.Unmarshal(msg, &r, jsonv2.AllowInvalidUTF8(true)); err != nil {
		r = Request{Method: "", Params: nil}
	}
	b.mu.Lock()
	b.requests = append(b.requests, r)
	close(b.changed)
	b.changed = make(chan struct{})
	var h Handler
	if q := b.queued[r.Method]; len(q) > 0 {
		h = q[0]
		b.queued[r.Method] = q[1:]
	} else if h = b.handlers[r.Method]; h == nil {
		h = b.fallback
	}
	b.mu.Unlock()
	if r.ID == 0 {
		return
	}
	var (
		res any
		err error
	)
	if h != nil {
		res, err = h(r)
	}
	switch {
	case errors.Is(err, ErrNoReply):
		return
	case err != nil:
		var pe *Error
		if !errors.As(err, &pe) {
			pe = &Error{Code: -32000, Message: err.Error()}
		}
		_ = b.send(r.ID, r.SessionID, nil, pe)
	default:
		raw, eerr := encode(res)
		if eerr != nil {
			_ = b.send(r.ID, r.SessionID, nil, &Error{Code: -32603, Message: eerr.Error()})
			return
		}
		_ = b.send(r.ID, r.SessionID, raw, nil)
	}
}

func (b *Browser) send(id int64, sessionID string, result jsonv2.Value, perr *Error) error {
	if perr == nil && len(result) == 0 {
		result = jsonv2.Value(`{}`)
	}
	msg, err := jsonv2.Marshal(struct {
		ID        int64        `json:"id"`
		SessionID string       `json:"sessionId,omitzero"`
		Result    jsonv2.Value `json:"result,omitzero"`
		Error     *Error       `json:"error,omitzero"`
	}{id, sessionID, result, perr})
	if err != nil {
		return err
	}
	return b.push(msg)
}

func encode(v any) (jsonv2.Value, error) {
	switch x := v.(type) {
	case nil:
		return jsonv2.Value(`{}`), nil
	case jsonv2.Value:
		if len(x) == 0 {
			return jsonv2.Value(`{}`), nil
		}
		return x, nil
	default:
		return jsonv2.Marshal(v)
	}
}

// push queues msg for the client, blocking while the queue is full.
func (b *Browser) push(msg []byte) error {
	b.outMu.Lock()
	defer b.outMu.Unlock()
	for len(b.outQ) >= b.outCap && !b.closed && !b.eof {
		b.notFull.Wait()
	}
	if b.closed || b.eof {
		return ErrClosed
	}
	b.outQ = append(b.outQ, msg)
	b.notEmpty.Signal()
	return nil
}

// Transport is the client side of a fake Browser. It implements
// cdp.Transport.
type Transport struct{ b *Browser }

var _ cdp.Transport = (*Transport)(nil)

// ReadMessage implements cdp.Transport.
func (t *Transport) ReadMessage() ([]byte, error) {
	b := t.b
	b.outMu.Lock()
	defer b.outMu.Unlock()
	for len(b.outQ) == 0 && !b.eof && !b.closed {
		b.notEmpty.Wait()
	}
	if b.closed {
		return nil, ErrClosed
	}
	if len(b.outQ) == 0 { // eof, drained
		return nil, io.EOF
	}
	msg := b.outQ[0]
	b.outQ[0] = nil
	b.outQ = b.outQ[1:]
	if len(b.outQ) == 0 {
		b.outQ = nil // let the backing array go
	}
	b.notFull.Signal()
	return msg, nil
}

// WriteMessage implements cdp.Transport.
func (t *Transport) WriteMessage(msg []byte) error {
	select {
	case t.b.in <- slices.Clone(msg):
		return nil
	case <-t.b.done:
		return ErrClosed
	}
}

// Close implements cdp.Transport. It stops the fake without waiting for its
// goroutine (Browser.Close waits).
func (t *Transport) Close() error {
	t.b.shutdown()
	return nil
}
