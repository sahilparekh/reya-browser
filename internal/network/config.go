package network

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
)

// BodyPolicy decides which response bodies are fetched as soon as a request
// finishes. Bodies that are not fetched then can still be fetched on demand
// while the browser keeps them buffered.
type BodyPolicy string

// Body policies.
const (
	// BodyAuto fetches documents, xhr, fetch and other text-like responses up
	// to Limits.BodyEagerMax, and PDF documents up to Limits.PDFEagerMax.
	BodyAuto BodyPolicy = "auto"
	// BodyAll fetches every body up to Limits.BodyMax.
	BodyAll BodyPolicy = "all"
	// BodyNone fetches and keeps no response body.
	BodyNone BodyPolicy = "none"
)

// Limits bound what a Recorder keeps. Zero fields take the defaults.
type Limits struct {
	// MaxEntries caps retained requests; the oldest are evicted first.
	MaxEntries int
	// MaxMetaBytes caps the approximate bytes of retained metadata (URLs,
	// headers, initiators).
	MaxMetaBytes int64
	// BodyMemBytes caps the bytes of stored bodies; least recently used go
	// first.
	BodyMemBytes int64
	// BodyEagerMax is the largest body BodyAuto fetches eagerly.
	BodyEagerMax int64
	// PDFEagerMax is the largest PDF document BodyAuto fetches eagerly.
	PDFEagerMax int64
	// BodyMax is the largest body (request or response) ever stored.
	BodyMax int64
	// WSFrames caps the frames (and EventSource messages) kept per socket.
	WSFrames int
	// WSFrameBytes truncates each stored frame payload.
	WSFrameBytes int
	// WSTotalBytes caps the frame payload bytes kept across all sockets.
	WSTotalBytes int64
	// MaxHeaders and HeaderValueBytes clip header lists.
	MaxHeaders       int
	HeaderValueBytes int
	// URLBytes clips stored URLs.
	URLBytes int
	// ChromeTotalBuffer, ChromeResourceBuffer and MaxPostData are passed to
	// Network.enable on every target.
	ChromeTotalBuffer    int64
	ChromeResourceBuffer int64
	MaxPostData          int64
	// BodyWorkersPerTarget and BodyWorkersPerSession bound concurrent body
	// fetches; BodyQueue bounds the eager fetches waiting for a worker (past
	// it, bodies are left for on-demand fetching and counted as skipped).
	BodyWorkersPerTarget  int
	BodyWorkersPerSession int
	BodyQueue             int
	// BodyTimeout bounds one body fetch.
	BodyTimeout time.Duration
	// EnableTimeout bounds the domain enables sent on attach.
	EnableTimeout time.Duration
	// DetachGrace is how long requests still pending on a detached target
	// wait for another target to finish them before they fail.
	DetachGrace time.Duration
	// MaxWaiters caps concurrent Wait calls.
	MaxWaiters int
	// InflightCutoff is the age past which a pending request no longer
	// counts for Inflight: long polls would otherwise keep a page from ever
	// being idle.
	InflightCutoff time.Duration
}

// DefaultLimits are the limits used for zero fields.
var DefaultLimits = Limits{
	MaxEntries:            5000,
	MaxMetaBytes:          32 << 20,
	BodyMemBytes:          64 << 20,
	BodyEagerMax:          1 << 20,
	PDFEagerMax:           50 << 20,
	BodyMax:               10 << 20,
	WSFrames:              2000,
	WSFrameBytes:          64 << 10,
	WSTotalBytes:          16 << 20,
	MaxHeaders:            256,
	HeaderValueBytes:      8 << 10,
	URLBytes:              16 << 10,
	ChromeTotalBuffer:     100_000_000,
	ChromeResourceBuffer:  10_000_000,
	MaxPostData:           65_536,
	BodyWorkersPerTarget:  4,
	BodyWorkersPerSession: 16,
	BodyQueue:             512,
	BodyTimeout:           5 * time.Second,
	EnableTimeout:         5 * time.Second,
	DetachGrace:           2 * time.Second,
	MaxWaiters:            64,
	InflightCutoff:        10 * time.Second,
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits
	set := func(v *int, def int) {
		if *v <= 0 {
			*v = def
		}
	}
	set64 := func(v *int64, def int64) {
		if *v <= 0 {
			*v = def
		}
	}
	setD := func(v *time.Duration, def time.Duration) {
		if *v <= 0 {
			*v = def
		}
	}
	set(&l.MaxEntries, d.MaxEntries)
	set64(&l.MaxMetaBytes, d.MaxMetaBytes)
	set64(&l.BodyMemBytes, d.BodyMemBytes)
	set64(&l.BodyEagerMax, d.BodyEagerMax)
	set64(&l.PDFEagerMax, d.PDFEagerMax)
	set64(&l.BodyMax, d.BodyMax)
	set(&l.WSFrames, d.WSFrames)
	set(&l.WSFrameBytes, d.WSFrameBytes)
	set64(&l.WSTotalBytes, d.WSTotalBytes)
	set(&l.MaxHeaders, d.MaxHeaders)
	set(&l.HeaderValueBytes, d.HeaderValueBytes)
	set(&l.URLBytes, d.URLBytes)
	set64(&l.ChromeTotalBuffer, d.ChromeTotalBuffer)
	set64(&l.ChromeResourceBuffer, d.ChromeResourceBuffer)
	set64(&l.MaxPostData, d.MaxPostData)
	set(&l.BodyWorkersPerTarget, d.BodyWorkersPerTarget)
	set(&l.BodyWorkersPerSession, d.BodyWorkersPerSession)
	set(&l.BodyQueue, d.BodyQueue)
	setD(&l.BodyTimeout, d.BodyTimeout)
	setD(&l.EnableTimeout, d.EnableTimeout)
	setD(&l.DetachGrace, d.DetachGrace)
	set(&l.MaxWaiters, d.MaxWaiters)
	setD(&l.InflightCutoff, d.InflightCutoff)
	return l
}

// Config configures a Recorder.
type Config struct {
	// Session is the session id used on published events.
	Session string
	// Bus receives the recorder's events (network.request, network.response,
	// network.finished, network.failed, network.ws, network.sse,
	// network.intercepted, network.dropped). Nil publishes nothing.
	Bus events.Bus
	// BodyPolicy; empty means BodyAuto.
	BodyPolicy BodyPolicy
	// Limits; zero fields take DefaultLimits.
	Limits Limits
	// Redactor rewrites everything before it is stored. Nil means
	// NewRedactor(RedactRules{}, Masker).
	Redactor Redactor
	// Masker hides secret values. It is used by the default Redactor at
	// ingest and applied again to every result, so values added to the vault
	// later are hidden too. Nil masks nothing.
	Masker Masker
	// ExportDir is where HAR exports go when no path is given (the session's
	// exports directory). It is always an allowed export directory.
	ExportDir string
	// AllowedDirs are the other directories that saved bodies and exports
	// may be written to ("~" means the home directory).
	AllowedDirs []string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Logger receives diagnostics. Header and body values are never logged.
	// Nil discards.
	Logger *slog.Logger
	// OnDocument, if set, is called with every response to a tab's main-frame
	// document request (redirect hops included), after the recorder stored it
	// and outside its lock. It must not block.
	OnDocument func(DocumentResponse)
	// OnRequest, if set, is called with everything a target of the session is seen to send (see
	// RequestSeen), unredacted and unmasked, outside the recorder's lock. It must not block, and
	// must not keep or pass on what it is given.
	OnRequest func(RequestSeen)
	// Private, if set, reports whether what is captured now is private to a person (a private
	// pause): such entries are marked and hidden from agents.
	Private func() bool
}

// RequestSeen is a request as the browser announced it, before any redaction or masking: a
// request (redirect hops included), the headers the network stack added to one (cookies and the
// like, told separately, with URL its scheme and host alone), a WebSocket's address and handshake
// headers, or a message sent over a WebSocket (in Body).
type RequestSeen struct {
	// URL is the full address, fragment included.
	URL string
	// Headers are the request headers as sent, unredacted.
	Headers []Header
	// Body is the request body as far as the browser reported it.
	Body []byte
	// BodyUnknown is set when the request has a body the browser did not report (or reported in
	// a form that could not be decoded).
	BodyUnknown bool
}

// DocumentResponse is a server's answer to a tab's main-frame document
// request, as recorded (the URL and header values already redacted).
type DocumentResponse struct {
	Tab    string
	URL    string
	Status int
	Header http.Header
}
