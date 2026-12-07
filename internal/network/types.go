package network

import (
	"context"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Target is what the recorder and the router need from one attached target
// session. *cdp.Session implements it; tests use sessions of the cdptest fake.
type Target interface {
	Call(ctx context.Context, method string, params, result any) error
	OnEvent(method string, fn func(cdp.Event)) (remove func())
	ID() target.SessionID
	TargetID() target.ID
	TargetType() string
	Done() <-chan struct{}
}

var _ Target = (*cdp.Session)(nil)

// Request states.
const (
	StatePending    = "pending"
	StateRedirected = "redirected"
	StateDone       = "done"
	StateFailed     = "failed"
	// StateAborted: the request was cancelled rather than failing: the page
	// navigated away or closed (a popup calling window.close), a script
	// aborted it, or the transfer stopped after a successful response.
	// Error keeps the browser's reason. Not a failure.
	StateAborted = "aborted"
	// StateDownload: a successful response that the browser turned into a
	// download (the network request ends as aborted). Not a failure.
	StateDownload = "download"
)

// Body states.
const (
	BodyStored   = "stored"    // in memory; read it with Recorder.Body
	BodyLazy     = "lazy"      // not fetched yet; fetched on demand while the browser keeps it
	BodyEvicted  = "evicted"   // gone: from the browser, or from our memory cap
	BodyEmpty    = "none"      // the request or response has no body
	BodyTooLarge = "too_large" // over Limits.BodyMax
	BodyPendingS = "pending"   // the request has not finished
	BodyError    = "error"     // fetching failed; Note says why
	BodySkipped  = "skipped"   // not retained by policy
)

// Header is one header line, already redacted.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// StackFrame is one call frame.
type StackFrame struct {
	Function string `json:"function,omitempty"`
	URL      string `json:"url"`
	Line     int    `json:"line"`
	Col      int    `json:"col"`
}

// Initiator says what started a request.
type Initiator struct {
	// Type is parser, script, preload, SignedExchange, preflight, FedCM or other.
	Type string `json:"type"`
	URL  string `json:"url,omitempty"`
	Line int    `json:"line,omitempty"`
	Col  int    `json:"col,omitempty"`
	// RequestRef is the id of the request this one was started for (preflights).
	RequestRef string `json:"request_ref,omitempty"`
	// Stack holds the top frames, when the browser supplied a stack.
	Stack []StackFrame `json:"stack,omitempty"`
}

// BodyRef describes a request or response body without its bytes.
type BodyRef struct {
	State     string `json:"state"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256,omitempty"`
	Mime      string `json:"mime,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Note      string `json:"note,omitempty"`
}

// Timing holds the phases of a request in milliseconds, with HAR meanings; -1
// means not applicable.
type Timing struct {
	Blocked float64 `json:"blocked"`
	DNS     float64 `json:"dns"`
	Connect float64 `json:"connect"`
	SSL     float64 `json:"ssl"`
	Send    float64 `json:"send"`
	Wait    float64 `json:"wait"`
	Receive float64 `json:"receive"`
}

// WSInfo summarizes a WebSocket or EventSource stream. The messages are read
// with Recorder.Messages.
type WSInfo struct {
	Sent     int    `json:"sent"`
	Received int    `json:"recv"`
	Dropped  int    `json:"dropped,omitempty"` // messages evicted from the per-socket ring
	Open     bool   `json:"open"`
	Error    string `json:"error,omitempty"`
}

// Message is one WebSocket frame or EventSource message.
type Message struct {
	Seq  uint64    `json:"seq"`
	TS   time.Time `json:"ts"`
	Dir  string    `json:"dir"`              // "send" or "recv"
	Op   int       `json:"opcode,omitempty"` // WebSocket opcode: 1 text, 2 binary, 8 close, 9 ping, 10 pong
	Data string    `json:"data"`             // text, or base64 for binary frames
	Len  int       `json:"len"`              // original payload length
	// Event and EventID are set for EventSource messages.
	Event     string `json:"event,omitempty"`
	EventID   string `json:"event_id,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Entry is one request hop. Redirects produce one entry per hop, linked by
// RedirectedFrom and RedirectedTo.
type Entry struct {
	// Private marks a request captured while a person had the session under a private pause,
	// or while a secret was being typed (Config.Typing): agents' lists, details, bodies, waits
	// and HAR exports leave it out.
	Private bool `json:"-"`

	ID     string `json:"id"`      // "r17", per session, increasing
	Seq    uint64 `json:"seq"`     // creation sequence
	UpdSeq uint64 `json:"upd_seq"` // sequence of the last change; cursors use it

	Tab    string `json:"tab,omitempty"` // "t1", or "sw" for service workers
	Target string `json:"target"`        // page, iframe, worker, shared_worker, service_worker

	FrameID      string `json:"frame_id,omitempty"`
	LoaderID     string `json:"loader_id,omitempty"`
	CDPRequestID string `json:"cdp_request_id"`

	RedirectedFrom string `json:"redirected_from,omitempty"`
	RedirectedTo   string `json:"redirected_to,omitempty"`
	Navigation     bool   `json:"navigation,omitempty"` // a main-frame document request

	Method string `json:"method"`
	URL    string `json:"url"`
	Type   string `json:"type"` // lower-case resource type

	Initiator Initiator `json:"initiator"`

	ReqHeaders  []Header `json:"req_headers,omitempty"`
	RespHeaders []Header `json:"resp_headers,omitempty"`
	ReqBody     *BodyRef `json:"req_body,omitempty"`
	RespBody    *BodyRef `json:"resp_body,omitempty"`

	Status     int    `json:"status,omitempty"`
	StatusText string `json:"status_text,omitempty"`
	Mime       string `json:"mime,omitempty"`
	Protocol   string `json:"protocol,omitempty"`
	RemoteAddr string `json:"remote_addr,omitempty"`
	Cache      string `json:"cache,omitempty"` // "", memory, disk, service-worker, prefetch, early-hints

	Start  time.Time `json:"start"`
	T0     float64   `json:"t0"`            // monotonic seconds at requestWillBeSent
	End    float64   `json:"end,omitempty"` // monotonic seconds at finish or failure
	Timing *Timing   `json:"timing,omitempty"`

	WireBytes int64 `json:"wire_bytes"` // bytes on the wire (encodedDataLength)
	BodyBytes int64 `json:"body_bytes"` // decoded body bytes

	State    string `json:"state"`
	Error    string `json:"error,omitempty"`
	Canceled bool   `json:"canceled,omitempty"`
	// Internal marks the browser's own traffic: chrome://, chrome-untrusted://,
	// chrome-extension:// and devtools:// documents and workers, and the
	// new-tab page's background fetches. Hidden unless a filter asks.
	Internal bool   `json:"internal,omitempty"`
	Blocked  string `json:"blocked,omitempty"`
	CORS     string `json:"cors,omitempty"`

	WS *WSInfo `json:"ws,omitempty"`

	Rule       string `json:"rule,omitempty"` // interception rule that handled it
	Redactions int    `json:"redactions,omitempty"`
	Clipped    bool   `json:"clipped,omitempty"` // URL or headers were clipped to the limits

	size       int64            // accounted metadata bytes
	bodyTarget target.SessionID // the target that finished the request; bodies are fetched there
	reqTarget  target.SessionID // the target that sent the request; post data is fetched there
	reqCT      string           // request Content-Type, before redaction (it carries no secrets)
	typing     bool             // Private only because a secret was being typed (Config.Typing)
	stamp      uint64           // the clock's count when the entry was captured (Config.Known)
	author     []string         // the places the request came from (requestPlaces), for Config.Guard
	dest       string           // scheme and host the request went to, unredacted, for Config.Guard
	blind      bool             // the request's body was not told whole with it (RequestSeen.BodyUnknown)
	timingRaw  *cdpTiming       // the browser's timing, kept to finish Timing at loadingFinished
}

// DurationMS returns the request's duration in milliseconds, or -1 while it
// is pending.
func (e *Entry) DurationMS() float64 {
	if e.End <= 0 || e.T0 <= 0 {
		return -1
	}
	d := (e.End - e.T0) * 1000
	if d < 0 {
		return 0
	}
	return d
}

// Failed reports whether the request failed or got an HTTP error status.
//
// A request with a 2xx status is never failed: aborted transfers and
// downloads have their own states.
func (e *Entry) Failed() bool { return e.State == StateFailed || e.Status >= 400 }

// snapshot copies e for use outside the recorder lock. Body refs and timing
// are replaced, never changed in place, so a shallow copy shares them safely;
// WSInfo counters change in place and are copied.
func (e *Entry) snapshot() Entry {
	c := *e
	if e.WS != nil {
		ws := *e.WS
		c.WS = &ws
	}
	return c
}
