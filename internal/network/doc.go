// Package network records each session's network traffic over CDP and
// answers queries about it.
//
// A Recorder belongs to one browser session. The code that attaches targets
// (pages, out-of-process iframes, workers) calls Recorder.Attach for each new
// target session before the target resumes, so the first requests are seen.
// The recorder enables the Network domain on that target and turns its events
// into Entries:
//
//   - requestWillBeSent / responseReceived / dataReceived / loadingFinished /
//     loadingFailed are stitched by the browser-wide requestId, so a request
//     whose events arrive on two targets (an iframe document requested by the
//     parent, answered on the child) becomes one entry;
//   - each redirect hop is its own entry, linked both ways;
//   - the raw headers of the ExtraInfo events replace the main-event headers,
//     in hop order, whether they arrive before or after the main events;
//   - WebSocket frames and EventSource messages are kept in bounded rings;
//   - response bodies are fetched eagerly or on demand within size caps.
//
// Everything is redacted on the way in (a Redactor: header, query, form and
// JSON-key rules plus a secret Masker), so nothing raw is stored. A Masker is
// applied again when results are built, so secrets added later are hidden too.
//
// Memory is bounded: an entry count and metadata byte cap, a body byte cap
// with LRU eviction, per-socket frame caps, and caps on pending work. Every
// drop is counted in Stats and reported, on the event bus and as a gap to
// readers whose cursor it affects.
//
// Router is the single owner of the Fetch domain on every target of a
// session: request blocking, mocking, modification and delays, plus handlers
// other packages register (HTTP authentication, scratch responses).
//
// All CDP calls go through package cdp, so the stealth policy and audit log
// see them. Only stealth-safe domains are used here; the console package next
// to this one handles the opt-in debug mode.
package network
