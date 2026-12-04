package cdp

import (
	"slices"
	"sync"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
)

// Frame is one outgoing message as a RecordingTransport saw it on the wire.
type Frame struct {
	Time      time.Time    `json:"ts"`
	ID        int64        `json:"id"`
	SessionID string       `json:"session_id,omitempty"`
	Method    string       `json:"method"`
	Params    jsonv2.Value `json:"params,omitempty"`
	// Truncated is true when Params was longer than the recorder's limit
	// and was left out.
	Truncated bool `json:"truncated,omitempty"`
}

// RecordingOptions configures a RecordingTransport.
type RecordingOptions struct {
	// MaxFrames is how many recent frames to keep (default 10 000).
	MaxFrames int
	// MaxParamBytes is the largest params value kept per frame (default
	// 64 KiB); larger params are dropped and the frame marked Truncated.
	MaxParamBytes int
}

// RecordingTransport wraps a Transport and records every message written
// through it. Unlike the AuditLog, which records the policy's verdicts, it
// shows exactly what reached the wire, with parameters, so a test or the
// doctor command can check a whole run (for example that every
// Runtime.evaluate carried a contextId). Memory is bounded by MaxFrames and
// MaxParamBytes.
type RecordingTransport struct {
	Transport

	maxFrames, maxParams int

	mu     sync.Mutex
	frames []Frame
	start  int // index of the oldest frame once the ring is full
	counts map[string]uint64
}

// NewRecordingTransport wraps t.
func NewRecordingTransport(t Transport, opts RecordingOptions) *RecordingTransport {
	if opts.MaxFrames <= 0 {
		opts.MaxFrames = 10_000
	}
	if opts.MaxParamBytes <= 0 {
		opts.MaxParamBytes = 64 << 10
	}
	return &RecordingTransport{Transport: t, maxFrames: opts.MaxFrames, maxParams: opts.MaxParamBytes, counts: map[string]uint64{}}
}

type wireCall struct {
	ID        int64        `json:"id"`
	SessionID string       `json:"sessionId"`
	Method    string       `json:"method"`
	Params    jsonv2.Value `json:"params"`
}

// WriteMessage records msg, then writes it through the wrapped transport.
// A message that cannot be decoded is recorded with an empty method.
func (r *RecordingTransport) WriteMessage(msg []byte) error {
	var w wireCall
	_ = jsonv2.Unmarshal(msg, &w, jsonv2.AllowInvalidUTF8(true))
	f := Frame{Time: time.Now(), ID: w.ID, SessionID: w.SessionID, Method: w.Method, Params: w.Params}
	if len(f.Params) > r.maxParams {
		f.Params, f.Truncated = nil, true
	}
	r.mu.Lock()
	if len(r.frames) < r.maxFrames {
		r.frames = append(r.frames, f)
	} else {
		r.frames[r.start] = f
		r.start = (r.start + 1) % r.maxFrames
	}
	r.counts[f.Method]++
	r.mu.Unlock()
	return r.Transport.WriteMessage(msg)
}

// Frames returns the retained frames, oldest first.
func (r *RecordingTransport) Frames() []Frame {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append(slices.Clone(r.frames[r.start:]), r.frames[:r.start]...)
}

// Count returns how many messages with method were written since the
// recorder was created (not limited by MaxFrames).
func (r *RecordingTransport) Count(method string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[method]
}

// Methods returns the number of messages written per method since the
// recorder was created.
func (r *RecordingTransport) Methods() map[string]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]uint64, len(r.counts))
	for k, v := range r.counts {
		out[k] = v
	}
	return out
}
