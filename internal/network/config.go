package network

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/sahilparekh/reya-browser/internal/epoch"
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
	// must not keep or pass on what it is given. It is told what Guard dropped too
	// (RequestSeen.Dropped): nothing of that is kept, but it went where it went.
	OnRequest func(RequestSeen)
	// Private, if set, reports whether what is captured now is private to a person (a private
	// pause): such entries are marked and hidden from agents.
	Private func() bool
	// Typing, if set, reports whether a secret is being typed into a page of the session now.
	// What is captured then is hidden from agents in the same way, with one exception: the
	// request that loads a tab's own page (a form sent, a link followed). A page sends what a
	// field holds on every key with requests of its own, not by loading itself again.
	Typing func() bool
	// Guard, if set, is asked about everything captured before it is stored: the raw event of a
	// target (or a body fetched for one), with the tab its traffic belongs to and the places
	// its content comes from (see Recorder.AttachFrom): addresses, some of which may be empty
	// when a place is not known, and CookieSetter for what is shown of a request's cookies.
	// from is only called when the guard needs it. A true answer
	// drops the event or the body: nothing of it is stored, shown or published. It is called
	// outside the recorder's lock and must not block.
	Guard func(tab string, from func() []string, raw []byte) bool
	// Holds, if set, reports whether Guard would find anything to judge in raw. Guard is not
	// asked about an event Holds says no to; an event whose parts come from different places
	// (a response that repeats the request's address, a request's cookies) is taken apart
	// only when it says yes. It must change nothing.
	Holds func(raw []byte) bool
	// Hide, if set, reports whether the entries of a tab are kept from agents from now on,
	// whatever they hold. It is called with the recorder's lock held and must take no lock
	// that is held while the recorder is called.
	Hide func(tab string) bool
	// Known, if set, counts the changes to the set of values the service hides (package
	// epoch). Every entry is stamped with the count read before the event that made it was
	// put to Guard, and an entry whose stamp is no longer fresh is kept from agents, whatever
	// it holds: it was judged without a value that masking would now label in it. Nil keeps
	// nothing back.
	Known *epoch.Clock
}

// RequestSeen is a request as the browser announced it, before any redaction or masking: a
// request (redirect hops included), the headers the network stack added to one (cookies and the
// like, told separately, with URL its scheme and host alone), a WebSocket's address and handshake
// headers, or a message sent over a WebSocket (in Body).
type RequestSeen struct {
	// Tab is the tab the sending target's traffic belongs to ("sw" for a service or shared
	// worker, "" when it is not known).
	Tab string
	// From are the places the request comes from, as Config.Guard is given them for a request.
	From []string
	// URL is the full address, fragment included.
	URL string
	// Headers are the request headers as sent, unredacted.
	Headers []Header
	// Body is the request body as far as the browser reported it.
	Body []byte
	// BodyUnknown is set when the request has a body the browser did not report whole with the
	// request: one it left out (too large, a stream), one it reported in a form that could not
	// be decoded, or a form with files, whose contents it does not tell.
	BodyUnknown bool
	// Document is set for a request that loads a document: a navigation of a page or a frame.
	Document bool
	// Frame and Loader name, for a request that loads a document, the frame it loads into and
	// the document it loads, as the browser names them.
	Frame, Loader string
	// Stamp is the count of Config.Known read when the request was seen, before it was judged.
	Stamp uint64
	// Dropped is set when Config.Guard dropped the event that told this: the guard judged
	// what it holds, and nothing of it is stored.
	Dropped bool
}

// DocumentResponse is a server's answer to a tab's main-frame document
// request, as recorded (the URL and header values already redacted).
type DocumentResponse struct {
	Tab    string
	URL    string
	Status int
	Header http.Header
}
