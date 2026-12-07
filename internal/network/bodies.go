package network

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"strings"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Body parts.
const (
	PartRequest  = "request"
	PartResponse = "response"
)

// BodyData is a body with its description. Data is redacted and must not be
// modified.
type BodyData struct {
	Ref  BodyRef
	Data []byte
}

func mediaType(ct string) string {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	}
	return mt
}

// isTextMime reports whether a MIME type is text-like.
func isTextMime(m string) bool {
	m = mediaType(m)
	switch {
	case strings.HasPrefix(m, "text/"), isJSONType(m), strings.HasSuffix(m, "+xml"):
		return true
	}
	switch m {
	case "application/xml", "application/javascript", "application/x-javascript", "application/ecmascript",
		"application/x-www-form-urlencoded", "application/graphql", "application/x-ndjson", "image/svg+xml":
		return true
	}
	return false
}

// requestBodyLocked records the request body from requestWillBeSent, or
// fetches it from the browser when the event carries only part of it.
func (r *Recorder) requestBodyLocked(ts *targetState, e *Entry, req *cdpRequest) {
	if !req.HasPostData {
		return
	}
	note := ""
	if mediaType(e.reqCT) == "multipart/form-data" {
		note = "files omitted"
	}
	var buf []byte
	ok := true
	for _, pe := range req.PostDataEntries {
		b, err := base64.StdEncoding.DecodeString(pe.Bytes)
		if err != nil {
			ok = false
			break
		}
		buf = append(buf, b...)
		if int64(len(buf)) > r.lim.BodyMax {
			ok = false
			break
		}
	}
	if ok && len(buf) > 0 && int64(len(buf)) < r.lim.MaxPostData {
		if in, how, did := Inflate(buf, headerValue(e.ReqHeaders, "content-encoding"), r.lim.BodyMax); did {
			buf, note = in, joinNotes("decompressed ("+how+")", note)
		}
		buf, binary := textBody(buf, e.reqCT, true, false)
		ref, n := r.storeBody(ts, e.author, buf, e.reqCT, e.URL, binary)
		ref.Note = note
		e.ReqBody = &ref
		e.Redactions += n
		return
	}
	e.ReqBody = &BodyRef{State: BodyPendingS, Note: note}
	r.spawnLocked(func() { r.fetchPostData(ts, e.ID, e.CDPRequestID, note) })
}

func joinNotes(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
}

func (r *Recorder) spawnLocked(fn func()) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fn()
	}()
}

func (r *Recorder) fetchPostData(ts *targetState, id, cdpID, note string) {
	var res struct {
		PostData      string `json:"postData"`
		Base64Encoded bool   `json:"base64Encoded"`
	}
	err := r.callBody(ts, mGetRequestPostData, cdpID, &res)
	var ref BodyRef
	var n int
	switch {
	case err != nil:
		ref = BodyRef{State: BodyError, Note: "the browser no longer holds the request body"}
		if !isNoResource(err) {
			ref.Note = "fetching the request body failed"
		}
	default:
		data := []byte(res.PostData)
		raw := false
		if res.Base64Encoded {
			if d, derr := base64.StdEncoding.DecodeString(res.PostData); derr == nil {
				data, raw = d, true
			}
		}
		r.mu.Lock()
		ct, u, ce := "", "", ""
		var author []string
		if e := r.byID[id]; e != nil {
			ct, u, ce = e.reqCT, e.URL, headerValue(e.ReqHeaders, "content-encoding")
			author = e.author
		}
		r.mu.Unlock()
		// The request was announced without this body, so OnRequest has not seen it yet.
		if f := r.cfg.OnRequest; f != nil && u != "" && len(data) > 0 {
			f(RequestSeen{Tab: ts.tab, From: author, URL: destOf(u), Headers: []Header{{Name: "Content-Encoding", Value: ce}}, Body: data})
		}
		if raw {
			if in, how, did := Inflate(data, ce, r.lim.BodyMax); did {
				data, note = in, joinNotes("decompressed ("+how+")", note)
			}
		}
		data, binary := textBody(data, ct, raw, false)
		ref, n = r.storeBody(ts, author, data, ct, u, binary)
	}
	if note != "" {
		ref.Note = strings.TrimPrefix(ref.Note+"; "+note, "; ")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.byID[id]; e != nil && !r.closed {
		e.ReqBody = &ref
		e.Redactions += n
		r.touchLocked(e)
	}
}

// callBody runs one body call on the target, within the worker limits.
func (r *Recorder) callBody(ts *targetState, method, cdpID string, res any) error {
	ctx, cancel := context.WithTimeout(r.ctx, r.lim.BodyTimeout)
	defer cancel()
	select {
	case r.sessSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.sessSem }()
	select {
	case ts.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-ts.sem }()
	return ts.t.Call(ctx, method, map[string]string{"requestId": cdpID}, res)
}

// guarded asks Config.Guard about a body fetched for a target, with the places it comes from
// (a request's: where the request came from; a response's: where the request went).
func (r *Recorder) guarded(ts *targetState, from []string, data []byte) bool {
	g := r.cfg.Guard
	if g == nil || ts == nil || len(data) == 0 {
		return false
	}
	if len(from) == 0 {
		from = []string{""}
	}
	return g(ts.tab, func() []string { return from }, data)
}

// hiddenLocked reports whether an entry is kept from agents: captured under a private pause,
// captured before the service learned a value it hides (staleLocked), or of a tab whose
// entries are hidden (Config.Hide).
func (r *Recorder) hiddenLocked(e *Entry) bool {
	return e.Private || r.staleLocked(e) || (r.cfg.Hide != nil && r.cfg.Hide(e.Tab))
}

// missingLocked is the error for a request asked for by id that is not shown: e is the entry
// of that id, or nil. An entry that is kept back only because it was captured before the
// service learned a value is said to be so, whatever it holds; anything else is "no request".
func (r *Recorder) missingLocked(id string, e *Entry) *action.Error {
	if e != nil && !e.Private && !(r.cfg.Hide != nil && r.cfg.Hide(e.Tab)) && r.staleLocked(e) {
		return action.New(CodeRequestNotFound, "request "+id+" is no longer available",
			"It was captured before a secret was added, changed or provided; what was captured before that is not shown to agents any more.")
	}
	return notFound(id, r.oldestIDLocked())
}

// storeBody redacts and stores a body. It does not touch the recorder's
// lock.
func (r *Recorder) storeBody(ts *targetState, from []string, data []byte, ct, u string, binary bool) (BodyRef, int) {
	if len(data) == 0 {
		return BodyRef{State: BodyEmpty}, 0
	}
	ref := BodyRef{Mime: mediaType(ct), Binary: binary}
	if r.guarded(ts, from, data) {
		ref.State, ref.Note = BodyEvicted, "withheld"
		return ref, 0
	}
	if int64(len(data)) > r.lim.BodyMax {
		ref.State, ref.Size = BodyTooLarge, int64(len(data))
		ref.Note = fmt.Sprintf("%d bytes is over the %d-byte stored-body cap", len(data), r.lim.BodyMax)
		return ref, 0
	}
	red, n := r.red.Body(ct, u, data)
	sha, ok := r.bodies.put(red)
	ref.Size, ref.SHA256 = int64(len(red)), sha
	if !ok {
		ref.State = BodyTooLarge
		ref.Note = "larger than the memory set aside for bodies"
		return ref, n
	}
	ref.State = BodyStored
	return ref, n
}

// decideBodyLocked applies the body policy when a request finishes.
func (r *Recorder) decideBodyLocked(ts *targetState, e *Entry) {
	switch {
	case e.Type == "websocket" || e.Type == "eventsource":
		e.RespBody = &BodyRef{State: BodyEmpty}
		return
	case e.Status == 204 || e.Status == 304 || (e.Status >= 100 && e.Status < 200) || e.Method == "HEAD":
		e.RespBody = &BodyRef{State: BodyEmpty}
		return
	case r.cfg.BodyPolicy == BodyNone:
		e.RespBody = &BodyRef{State: BodySkipped, Note: "not retained (policy)"}
		return
	}
	size := e.BodyBytes
	if size == 0 {
		size = e.WireBytes
	}
	if size > r.lim.BodyMax {
		e.RespBody = &BodyRef{State: BodyLazy, Size: size, Mime: e.Mime,
			Note: "over the stored-body cap; save_to can still write it while the browser holds it"}
		return
	}
	eager := r.cfg.BodyPolicy == BodyAll
	if r.cfg.BodyPolicy == BodyAuto {
		switch {
		case e.Type == "document" && mediaType(e.Mime) == "application/pdf":
			eager = size <= r.lim.PDFEagerMax
		case e.Type == "document" || e.Type == "xhr" || e.Type == "fetch" || e.Type == "other" || isTextMime(e.Mime):
			eager = size <= r.lim.BodyEagerMax
		}
	}
	if !eager {
		e.RespBody = &BodyRef{State: BodyLazy, Size: size, Mime: e.Mime}
		return
	}
	if r.queued >= r.lim.BodyQueue {
		e.RespBody = &BodyRef{State: BodyLazy, Size: size, Mime: e.Mime, Note: "eager fetch skipped: too many bodies queued"}
		r.st.bodiesSkipped++
		r.drops.bodies++
		return
	}
	r.queued++
	e.RespBody = &BodyRef{State: BodyPendingS, Size: size, Mime: e.Mime, Note: "fetching"}
	id, cdpID, mimeType, u, from := e.ID, e.CDPRequestID, bodyContentType(e), e.URL, answerPlaces(e.dest, e.author, e.blind)
	r.spawnLocked(func() {
		ref, n := r.fetchResponse(ts, from, cdpID, mimeType, u)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.queued--
		if cur := r.byID[id]; cur != nil && !r.closed {
			cur.RespBody = &ref
			cur.Redactions += n
			if ref.State == BodyStored {
				r.st.bodiesStored++
			}
			r.touchLocked(cur)
		}
	})
}

// fetchResponse gets a response body from the target and stores it.
func (r *Recorder) fetchResponse(ts *targetState, from []string, cdpID, mimeType, u string) (BodyRef, int) {
	data, b64, err := r.getResponseBody(ts, cdpID)
	if err != nil {
		return r.fetchErrorRef(err, mimeType), 0
	}
	data, binary := textBody(data, mimeType, b64, b64 && !(isTextMime(mimeType) && utf8.Valid(data)))
	return r.storeBody(ts, from, data, mimeType, u, binary)
}

func (r *Recorder) fetchErrorRef(err error, mimeType string) BodyRef {
	if isNoResource(err) {
		return BodyRef{State: BodyEvicted, Mime: mediaType(mimeType), Note: "evicted by the browser"}
	}
	return BodyRef{State: BodyError, Mime: mediaType(mimeType), Note: "fetching the body failed: " + errMessage(err)}
}

func errMessage(err error) string {
	if ae, ok := errors.AsType[*action.Error](err); ok {
		return ae.Message
	}
	return err.Error()
}

func (r *Recorder) getResponseBody(ts *targetState, cdpID string) ([]byte, bool, error) {
	var res struct {
		Body          string `json:"body"`
		Base64Encoded bool   `json:"base64Encoded"`
	}
	if err := r.callBody(ts, mGetResponseBody, cdpID, &res); err != nil {
		return nil, false, err
	}
	if !res.Base64Encoded {
		return []byte(res.Body), false, nil
	}
	d, err := base64.StdEncoding.DecodeString(res.Body)
	if err != nil {
		return nil, false, fmt.Errorf("the browser sent a body that is not valid base64: %w", err)
	}
	return d, true, nil
}

// Body returns a request or response body. With fetchMissing, a response
// body that was not fetched yet is fetched now if the browser still holds
// it.
func (r *Recorder) Body(ctx context.Context, id, part string, fetchMissing bool) (BodyData, error) {
	return r.body(ctx, id, part, fetchMissing, false)
}

func (r *Recorder) body(ctx context.Context, id, part string, fetchMissing, large bool) (BodyData, error) {
	if part != PartRequest && part != PartResponse {
		return BodyData{}, action.New(CodeBadFilter, fmt.Sprintf("body part %q is not request or response", part),
			"Use body=request or body=response.")
	}
	r.mu.Lock()
	e := r.byID[id]
	if e == nil || r.hiddenLocked(e) {
		err := r.missingLocked(id, e)
		r.mu.Unlock()
		return BodyData{}, err
	}
	ref := e.RespBody
	if part == PartRequest {
		ref = e.ReqBody
	}
	ts := r.targets[e.bodyTarget]
	cdpID, mimeType, u := e.CDPRequestID, bodyContentType(e), e.URL
	from := answerPlaces(e.dest, e.author, e.blind)
	r.mu.Unlock()

	if ref == nil {
		return BodyData{}, unavailable(id, part, "has no body", "")
	}
	switch ref.State {
	case BodyStored:
		data, ok := r.bodies.get(ref.SHA256)
		if !ok {
			r.markEvicted(id, part, ref.SHA256)
			return BodyData{}, unavailable(id, part, "was evicted from memory (body cap)",
				"Repeat the step and read the body sooner, or raise network.body_memory_mb.")
		}
		return BodyData{Ref: *ref, Data: r.maskOut(data)}, nil
	case BodyLazy:
		if part != PartResponse || !fetchMissing {
			return BodyData{}, unavailable(id, part, "was not fetched yet", "Ask again with fetch_missing=true.")
		}
		if ts == nil || ts.detached {
			return BodyData{}, unavailable(id, part, "is gone: its tab or frame closed",
				"Set network.body_policy=all for this session and repeat the step.")
		}
		if err := ctx.Err(); err != nil {
			return BodyData{}, err
		}
		data, b64, err := r.getResponseBody(ts, cdpID)
		if err != nil {
			nref := r.fetchErrorRef(err, mimeType)
			r.setRef(id, part, nref, 0)
			return BodyData{}, unavailable(id, part, "is gone: "+nref.Note,
				"Set network.body_policy=all for this session and repeat the step.")
		}
		data, binary := textBody(data, mimeType, b64, b64 && !(isTextMime(mimeType) && utf8.Valid(data)))
		if large && int64(len(data)) > r.lim.BodyMax {
			if r.guarded(ts, from, data) {
				return BodyData{}, unavailable(id, part, "is withheld", "")
			}
			red, _ := r.red.Body(mimeType, u, data)
			return BodyData{Ref: BodyRef{State: BodyLazy, Size: int64(len(red)), SHA256: shaHex(red), Mime: mediaType(mimeType), Binary: binary},
				Data: r.maskOut(red)}, nil
		}
		nref, n := r.storeBody(ts, from, data, mimeType, u, binary)
		r.setRef(id, part, nref, n)
		if nref.State != BodyStored {
			return BodyData{}, bodyStateErr(id, part, &nref)
		}
		stored, ok := r.bodies.get(nref.SHA256)
		if !ok {
			return BodyData{}, unavailable(id, part, "was evicted from memory (body cap)", "Raise network.body_memory_mb.")
		}
		return BodyData{Ref: nref, Data: r.maskOut(stored)}, nil
	}
	return BodyData{}, bodyStateErr(id, part, ref)
}

func (r *Recorder) maskOut(b []byte) []byte {
	if r.masker == nil {
		return b
	}
	return r.masker.MaskBytes(b)
}

func bodyStateErr(id, part string, ref *BodyRef) error {
	switch ref.State {
	case BodyEmpty:
		return unavailable(id, part, "has no body", "")
	case BodyPendingS:
		return unavailable(id, part, "is not available yet (the request is still in flight)",
			"Wait for it with network(after=<cursor>, wait_ms=5000), then ask again.")
	case BodySkipped, BodyEvicted:
		return unavailable(id, part, "is not available: "+ref.Note,
			"Set network.body_policy=all for this session and repeat the step.")
	case BodyTooLarge:
		return action.New(CodeBodyTooLarge, fmt.Sprintf("the %s body of %s is too large to keep (%s)", part, id, ref.Note),
			"Use save_to= while the tab is still open, so it is written straight to a file.")
	case BodyError:
		return unavailable(id, part, "could not be fetched: "+ref.Note, "Retry once; if it fails again, repeat the step.")
	}
	return unavailable(id, part, "is not available ("+ref.State+")", "")
}

func unavailable(id, part, why, hint string) error {
	if hint == "" {
		hint = "Pick a request that has a body (has_body=true)."
	}
	return action.New(CodeBodyUnavailable, fmt.Sprintf("the %s body of %s %s", part, id, why), hint)
}

func (r *Recorder) setRef(id, part string, ref BodyRef, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.byID[id]
	if e == nil || r.closed {
		return
	}
	if part == PartRequest {
		e.ReqBody = &ref
	} else {
		e.RespBody = &ref
	}
	if ref.State == BodyStored {
		r.st.bodiesStored++
	}
	e.Redactions += n
	r.touchLocked(e)
}

func (r *Recorder) markEvicted(id, part, sha string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.byID[id]
	if e == nil {
		return
	}
	ref := e.RespBody
	if part == PartRequest {
		ref = e.ReqBody
	}
	if ref == nil || ref.SHA256 != sha || ref.State != BodyStored {
		return
	}
	n := *ref
	n.State, n.Note = BodyEvicted, "evicted from memory (body cap)"
	if part == PartRequest {
		e.ReqBody = &n
	} else {
		e.RespBody = &n
	}
	r.touchLocked(e)
}

func (r *Recorder) oldestIDLocked() string {
	if r.head < len(r.entries) {
		return r.entries[r.head].ID
	}
	return ""
}
