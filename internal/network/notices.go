package network

import (
	"fmt"
	"strings"
)

// Notice modes.
const (
	NoticesErrors = "errors" // only failures (default)
	NoticesAll    = "all"    // a count of every request, plus failures
	NoticesOff    = "off"
)

// staticTypes are counted but not listed in notices.
var staticTypes = map[string]bool{"image": true, "font": true, "stylesheet": true, "script": true, "media": true}

// Notice returns the one-line network notice for an action result: requests
// that failed (or got an HTTP error) and changed after cursor after. It also
// returns the cursor to pass next time. The line is empty when there is
// nothing to say.
//
//	net: 2 failed — r41 POST /api/login 401; r44 GET /api/me 500 (+1 more)
func (r *Recorder) Notice(after uint64, mode string) (string, uint64) {
	if mode == "" {
		mode = NoticesErrors
	}
	r.mu.Lock()
	head := r.seq
	if mode == NoticesOff {
		r.mu.Unlock()
		return "", head
	}
	var failed []Entry
	total, staticFailed := 0, 0
	for _, e := range r.entries[r.head:] {
		if e.UpdSeq <= after {
			continue
		}
		if e.Internal {
			continue // the browser's own traffic
		}
		if r.staleLocked(e) {
			continue // captured before the service learned a value: no longer shown
		}
		if e.Seq > after {
			total++
		}
		if e.State == StatePending || !e.Failed() {
			continue
		}
		if staticTypes[e.Type] {
			staticFailed++
			continue
		}
		failed = append(failed, *e)
	}
	r.mu.Unlock()

	nFailed := len(failed) + staticFailed
	if nFailed == 0 && (mode != NoticesAll || total == 0) {
		return "", head
	}
	var b strings.Builder
	b.WriteString("net: ")
	if mode == NoticesAll {
		fmt.Fprintf(&b, "%d requests, ", total)
	}
	fmt.Fprintf(&b, "%d failed", nFailed)
	const show = 3
	for i, e := range failed {
		if i == show {
			break
		}
		if i == 0 {
			b.WriteString(" — ")
		} else {
			b.WriteString("; ")
		}
		what := shortError(renderMask(r.masker, e.Error))
		if e.Status > 0 {
			what = fmt.Sprint(e.Status)
		}
		fmt.Fprintf(&b, "%s %s %s %s", e.ID, e.Method, pathOf(renderMask(r.masker, e.URL)), what)
		if loc := headerValue(e.RespHeaders, "location"); loc != "" && e.Status >= 300 && e.Status < 400 {
			// Location was redacted at ingest; mask it again for late secrets.
			b.WriteString(" → " + pathOf(renderMask(r.masker, loc)))
		}
	}
	if more := len(failed) - show; more > 0 {
		fmt.Fprintf(&b, " (+%d more)", more)
	}
	if staticFailed > 0 {
		fmt.Fprintf(&b, " (%d static)", staticFailed)
	}
	return b.String(), head
}

// pathOf returns the path and a short query of a URL.
func pathOf(u string) string {
	if _, rest, ok := strings.Cut(u, "://"); ok {
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			u = rest[i:]
		} else {
			u = "/"
		}
	}
	return displayURL(u)
}
