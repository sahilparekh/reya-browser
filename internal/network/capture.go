package network

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Network and Page events the recorder consumes.
const (
	evRequestWillBeSent      = "Network.requestWillBeSent"
	evRequestExtraInfo       = "Network.requestWillBeSentExtraInfo"
	evResponseReceived       = "Network.responseReceived"
	evResponseExtraInfo      = "Network.responseReceivedExtraInfo"
	evDataReceived           = "Network.dataReceived"
	evLoadingFinished        = "Network.loadingFinished"
	evLoadingFailed          = "Network.loadingFailed"
	evServedFromCache        = "Network.requestServedFromCache"
	evWSCreated              = "Network.webSocketCreated"
	evWSHandshakeRequest     = "Network.webSocketWillSendHandshakeRequest"
	evWSHandshakeResponse    = "Network.webSocketHandshakeResponseReceived"
	evWSFrameSent            = "Network.webSocketFrameSent"
	evWSFrameReceived        = "Network.webSocketFrameReceived"
	evWSFrameError           = "Network.webSocketFrameError"
	evWSClosed               = "Network.webSocketClosed"
	evEventSourceMessage     = "Network.eventSourceMessageReceived"
	evPageDOMContentLoaded   = "Page.domContentEventFired"
	evPageLoadEventFired     = "Page.loadEventFired"
	mNetworkEnable           = "Network.enable"
	mConfigureDurable        = "Network.configureDurableMessages"
	mGetResponseBody         = "Network.getResponseBody"
	mGetRequestPostData      = "Network.getRequestPostData"
	mSetBlockedURLs          = "Network.setBlockedURLs"
	protocolMethodNotFound   = -32601
	browserNoResourceMessage = "No resource with given identifier found"
)

var decodeOpts = jsonv2.AllowInvalidUTF8(true)

func decode(ev cdp.Event, v any) bool {
	return jsonv2.Unmarshal(ev.Params, v, decodeOpts) == nil
}

// Attach starts capture on one target session: it registers the event
// handlers, then enables the Network domain with the buffer sizes of the
// limits (and durable messages, best effort). Call it before the target
// resumes, so its first requests are seen. tab is the tab the target's
// traffic belongs to ("t1"); service workers default to "sw".
//
// Attaching the same session twice is a no-op. The target is forgotten when
// its session ends.
func (r *Recorder) Attach(ctx context.Context, t Target, tab string) error {
	return r.AttachFrom(ctx, t, tab, nil)
}

// AttachFrom is Attach with the places the target's traffic comes from: where returns the
// address of the document (or worker) the target runs at the moment it is asked, "" when that
// is not known, and after it the other places whose doing what that document does may be (the
// documents that hold its frame), as the caller names them. Config.Guard is given them, with
// the other places an event's content comes from:
//
//   - what a request carries (its address, headers and body, a message sent over a WebSocket)
//     comes from the document that sent it; a redirected request also comes from the address
//     that redirected it, which wrote the address it goes to;
//   - the cookies a request carries are the destination's own, so they come from the address
//     the request goes to; a WebSocket's handshake, which is told with its cookies, comes from
//     both;
//   - what the log shows of those cookies (their names) comes from whoever set them, which
//     the browser does not tell: the address the request goes to and CookieSetter;
//   - what a response carries comes from the address the request went to, except the request's
//     own address, which a response repeats: that comes from where the request came from. The
//     answer to a request whose body the browser did not tell whole with it (a large one, a
//     form with files) comes from where the request came from too: it may repeat what nobody
//     read.
//
// An event whose parts come from different places is put to the guard part by part.
func (r *Recorder) AttachFrom(ctx context.Context, t Target, tab string, where func() []string) error {
	if tab == "" && t.TargetType() == "service_worker" {
		tab = "sw"
	}
	sid := t.ID()
	ts := &targetState{t: t, tab: tab, where: where, typ: t.TargetType(), sem: make(chan struct{}, r.lim.BodyWorkersPerTarget)}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return closedErr()
	}
	if _, ok := r.targets[sid]; ok {
		r.mu.Unlock()
		return nil
	}
	r.targets[sid] = ts
	r.mu.Unlock()

	// Collected locally and published under the lock: Close reads
	// ts.remove under it.
	var removes []func()
	on := func(method string, fn func(*targetState, cdp.Event)) {
		removes = append(removes, t.OnEvent(method, func(ev cdp.Event) {
			// What a page of the browser asks the browser itself about another address is
			// not traffic of the session: it is left out before anything is made of it.
			if ts.lookups.skip(method, ev.Params) || r.strayLookup(ts, method, ev.Params) {
				return
			}
			// The clock is read before the event is judged: what is made of it is stamped
			// with this count, never with a later one (Config.Known).
			st := r.cfg.Known.Now()
			ts.st.Store(st)
			if r.cfg.Guard != nil && len(ev.Params) > 0 && r.guardEvent(ts, method, ev.Params) {
				r.tellDropped(ts, method, ev)
				return
			}
			fn(ts, ev)
			r.settle(st)
		}))
	}
	on(evRequestWillBeSent, r.onRequest)
	on(evRequestExtraInfo, r.onRequestExtra)
	on(evResponseReceived, r.onResponse)
	on(evResponseExtraInfo, r.onResponseExtra)
	on(evDataReceived, r.onData)
	on(evLoadingFinished, r.onFinished)
	on(evLoadingFailed, r.onFailed)
	on(evServedFromCache, r.onServedFromCache)
	on(evWSCreated, r.onWSCreated)
	on(evWSHandshakeRequest, r.onWSHandshakeRequest)
	on(evWSHandshakeResponse, r.onWSHandshakeResponse)
	on(evWSFrameSent, func(ts *targetState, ev cdp.Event) { r.onWSFrame(ts, ev, "send") })
	on(evWSFrameReceived, func(ts *targetState, ev cdp.Event) { r.onWSFrame(ts, ev, "recv") })
	on(evWSFrameError, r.onWSFrameError)
	on(evWSClosed, r.onWSClosed)
	on(evEventSourceMessage, r.onEventSource)
	if ot, ok := t.(overflowTarget); ok {
		removes = append(removes, ot.OnOverflow(r.onOverflow))
	}
	if ts.typ == "page" {
		on(evPageDOMContentLoaded, func(ts *targetState, ev cdp.Event) { r.onPageTiming(ts, ev, false) })
		on(evPageLoadEventFired, func(ts *targetState, ev cdp.Event) { r.onPageTiming(ts, ev, true) })
	}

	r.mu.Lock()
	if r.closed { // Close ran meanwhile and did not see these handlers
		r.mu.Unlock()
		for _, rm := range removes {
			rm()
		}
		return closedErr()
	}
	ts.remove = removes
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		select {
		case <-t.Done():
			r.detached(sid)
		case <-r.ctx.Done():
		}
	}()
	return r.enable(ctx, t)
}

// enable sends the Network enables, pipelined, and waits for them.
func (r *Recorder) enable(ctx context.Context, t Target) error {
	ctx, cancel := context.WithTimeout(ctx, r.lim.EnableTimeout)
	defer cancel()
	var wg sync.WaitGroup
	var durableErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		durableErr = t.Call(ctx, mConfigureDurable, map[string]int64{
			"maxTotalBufferSize": r.lim.ChromeTotalBuffer, "maxResourceBufferSize": r.lim.ChromeResourceBuffer,
		}, nil)
	}()
	err := t.Call(ctx, mNetworkEnable, map[string]int64{
		"maxTotalBufferSize":    r.lim.ChromeTotalBuffer,
		"maxResourceBufferSize": r.lim.ChromeResourceBuffer,
		"maxPostDataSize":       r.lim.MaxPostData,
	}, nil)
	wg.Wait()
	if durableErr != nil {
		// Older browsers lack it; bodies of a previous page may then be gone
		// sooner. Never fatal.
		r.log.Debug("network: durable messages unavailable", "target", string(t.ID()), "err", durableErr)
	}
	return err
}

// detached handles the end of a target session. Requests still pending that
// only this target knew fail after DetachGrace unless another target
// finishes them.
func (r *Recorder) detached(sid target.SessionID) {
	r.mu.Lock()
	ts := r.targets[sid]
	if ts == nil || r.closed {
		r.mu.Unlock()
		return
	}
	ts.detached = true
	ts.remove = nil // the session dropped its handlers
	r.mu.Unlock()

	timer := time.NewTimer(r.lim.DetachGrace)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.ctx.Done():
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	ids := make([]string, 0)
	for id, fl := range r.flights {
		if fl.onlyOn(sid, r.targets) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		fl := r.flights[id]
		e := fl.last()
		if e.State != StatePending {
			continue
		}
		// The page or frame went away (a popup closing itself, a tab
		// closed): its requests were cut off, not failed.
		e.State, e.Error = StateAborted, "target closed"
		e.RespBody = &BodyRef{State: BodyEvicted, Note: "the target closed before the response finished"}
		r.st.aborted++
		r.touchLocked(e)
		r.publishLocked("network.aborted", ts, e.Tab, map[string]any{"id": e.ID, "error": e.Error})
		r.finishFlightLocked(fl)
	}
	delete(r.targets, sid)
}

// flight is the state of one CDP requestId while it is active: its hops and
// the ExtraInfo events waiting to be paired with them.
type flight struct {
	id       string
	hops     []*Entry
	reqQ     []extraReq  // request ExtraInfo not yet paired
	reqWait  []*Entry    // hops still waiting for their request ExtraInfo
	respQ    []extraResp // response ExtraInfo not yet paired
	respWait []*Entry    // hops whose response promised an ExtraInfo
	targets  map[target.SessionID]bool
	done     bool
	// dest is the scheme and host the newest hop goes to, unredacted, for OnRequest and the
	// guard alone: it is never shown. author is where that hop came from (requestPlaces).
	// blind is set when that hop's body was not told whole with it (RequestSeen.BodyUnknown).
	dest   string
	author []string
	blind  bool
}

type extraReq struct {
	headers []Header
	n       int
}

type extraResp struct {
	headers []Header
	n       int
	status  int
}

// orphan holds ExtraInfo events that arrived before their request.
type orphan struct {
	req  []extraReq
	resp []extraResp
	// seen are request ExtraInfo headers as sent (unredacted), for OnRequest once the request
	// is known. Only set when OnRequest is.
	seen [][]Header
	// stamp is the smallest clock count any of the events was handled at (targetState.st).
	stamp uint64
}

// size estimates the bytes an orphan holds.
func (o *orphan) size() int64 {
	n := int64(64)
	for _, x := range o.req {
		n += headersSize(x.headers)
	}
	for _, x := range o.resp {
		n += headersSize(x.headers)
	}
	for _, hs := range o.seen {
		n += headersSize(hs)
	}
	return n
}

func headersSize(hs []Header) int64 {
	n := int64(0)
	for _, h := range hs {
		n += int64(len(h.Name) + len(h.Value) + 32)
	}
	return n
}

func (fl *flight) last() *Entry { return fl.hops[len(fl.hops)-1] }

func (fl *flight) onlyOn(sid target.SessionID, targets map[target.SessionID]*targetState) bool {
	if !fl.targets[sid] {
		return false
	}
	for other := range fl.targets {
		if other != sid {
			if ts := targets[other]; ts != nil && !ts.detached {
				return false
			}
		}
	}
	return true
}

// sender returns where what the request carries comes from: the places told with its newest
// hop, or here when none were.
func (fl *flight) sender(here []string) []string {
	if len(fl.author) > 0 {
		return slices.Clone(fl.author)
	}
	return here
}

func (r *Recorder) flightLocked(id string) *flight {
	if fl := r.flights[id]; fl != nil {
		return fl
	}
	if fl, ok := r.recent.get(id); ok {
		return fl
	}
	return nil
}

func (r *Recorder) finishFlightLocked(fl *flight) {
	if fl.done {
		return
	}
	fl.done = true
	delete(r.flights, fl.id)
	if len(fl.reqWait) > 0 || len(fl.respWait) > 0 {
		r.recent.put(fl.id, fl)
	}
}

// pairLocked applies queued ExtraInfo events to the hops waiting for them,
// in order.
func (r *Recorder) pairLocked(fl *flight) {
	for len(fl.reqQ) > 0 && len(fl.reqWait) > 0 {
		x, e := fl.reqQ[0], fl.reqWait[0]
		fl.reqQ, fl.reqWait = fl.reqQ[1:], fl.reqWait[1:]
		if e.Seq == 0 || r.byID[e.ID] != e {
			continue // evicted meanwhile
		}
		e.ReqHeaders = x.headers
		e.Redactions += x.n
		r.touchLocked(e)
	}
	for len(fl.respQ) > 0 && len(fl.respWait) > 0 {
		x, e := fl.respQ[0], fl.respWait[0]
		fl.respQ, fl.respWait = fl.respQ[1:], fl.respWait[1:]
		if r.byID[e.ID] != e {
			continue
		}
		e.RespHeaders = x.headers
		e.Redactions += x.n
		if x.status > 0 && (e.Status == 0 || x.status == 304) {
			e.Status = x.status
		}
		r.touchLocked(e)
	}
	if fl.done && len(fl.reqWait) == 0 && len(fl.respWait) == 0 {
		r.recent.delete(fl.id)
	}
}

// ---- event payloads (only the fields used) ----

type cdpInitiator struct {
	Type         string    `json:"type"`
	URL          string    `json:"url"`
	LineNumber   float64   `json:"lineNumber"`
	ColumnNumber float64   `json:"columnNumber"`
	RequestID    string    `json:"requestId"`
	Stack        *cdpStack `json:"stack"`
}

type cdpStack struct {
	CallFrames []struct {
		FunctionName string  `json:"functionName"`
		URL          string  `json:"url"`
		LineNumber   float64 `json:"lineNumber"`
		ColumnNumber float64 `json:"columnNumber"`
	} `json:"callFrames"`
	Parent *cdpStack `json:"parent"`
}

type cdpTiming struct {
	RequestTime       float64 `json:"requestTime"`
	DNSStart          float64 `json:"dnsStart"`
	DNSEnd            float64 `json:"dnsEnd"`
	ConnectStart      float64 `json:"connectStart"`
	ConnectEnd        float64 `json:"connectEnd"`
	SSLStart          float64 `json:"sslStart"`
	SSLEnd            float64 `json:"sslEnd"`
	SendStart         float64 `json:"sendStart"`
	SendEnd           float64 `json:"sendEnd"`
	ReceiveHeadersEnd float64 `json:"receiveHeadersEnd"`
}

type cdpResponse struct {
	URL               string       `json:"url"`
	Status            float64      `json:"status"`
	StatusText        string       `json:"statusText"`
	Headers           jsonv2.Value `json:"headers"`
	MimeType          string       `json:"mimeType"`
	RemoteIPAddress   string       `json:"remoteIPAddress"`
	RemotePort        float64      `json:"remotePort"`
	FromDiskCache     bool         `json:"fromDiskCache"`
	FromServiceWorker bool         `json:"fromServiceWorker"`
	FromPrefetchCache bool         `json:"fromPrefetchCache"`
	FromEarlyHints    bool         `json:"fromEarlyHints"`
	EncodedDataLength float64      `json:"encodedDataLength"`
	Timing            *cdpTiming   `json:"timing"`
	Protocol          string       `json:"protocol"`
}

type cdpRequest struct {
	URL             string       `json:"url"`
	URLFragment     string       `json:"urlFragment"`
	Method          string       `json:"method"`
	Headers         jsonv2.Value `json:"headers"`
	HasPostData     bool         `json:"hasPostData"`
	PostDataEntries []struct {
		Bytes string `json:"bytes"`
	} `json:"postDataEntries"`
}

type requestWillBeSent struct {
	RequestID            string       `json:"requestId"`
	LoaderID             string       `json:"loaderId"`
	Request              cdpRequest   `json:"request"`
	Timestamp            float64      `json:"timestamp"`
	WallTime             float64      `json:"wallTime"`
	Initiator            cdpInitiator `json:"initiator"`
	RedirectHasExtraInfo bool         `json:"redirectHasExtraInfo"`
	RedirectResponse     *cdpResponse `json:"redirectResponse"`
	Type                 string       `json:"type"`
	FrameID              string       `json:"frameId"`
	DocumentURL          string       `json:"documentURL"`
}

// here returns the places what the target does comes from (see AttachFrom): the address of
// the document it runs first, "" when that is not known.
func (ts *targetState) here() []string {
	if ts == nil || ts.where == nil {
		return []string{""}
	}
	if at := ts.where(); len(at) > 0 {
		return at
	}
	return []string{""}
}

// requestPlaces returns the places what a request carries comes from: those of the target
// (here), the document the request was sent for when that is another one with an address of
// its own (a request that loads a document names the document it loads there, which says
// nothing of who sent it), and the address that redirected it.
func requestPlaces(here []string, document, typ, redirectedBy string) []string {
	out := slices.Clone(here)
	if len(out) == 0 {
		out = []string{""}
	}
	if !strings.EqualFold(typ, "document") && document != out[0] && hasOwnAddress(document) {
		out = append(out, document)
	}
	if redirectedBy != "" {
		out = append(out, redirectedBy)
	}
	return out
}

// hasOwnAddress reports whether a document's address names where it comes from: an http(s)
// or blob address. An empty or inline document (about:blank, about:srcdoc, data:) is written
// by the documents around it.
func hasOwnAddress(u string) bool {
	for _, p := range []string{"http://", "https://", "blob:"} {
		if len(u) > len(p) && strings.EqualFold(u[:len(p)], p) {
			return true
		}
	}
	return false
}

// headerDest returns the scheme and host a request's raw headers name (":scheme" and
// ":authority", or Host), "" when they name none. A request told without its scheme takes
// the scheme of known, the address it was last known to go to, when the host is the same,
// and https otherwise.
func headerDest(hs []Header, known string) string {
	scheme, host := "", ""
	for _, h := range hs {
		switch strings.ToLower(h.Name) {
		case ":scheme":
			scheme = strings.ToLower(strings.TrimSpace(h.Value))
		case ":authority":
			host = strings.TrimSpace(h.Value)
		case "host":
			if host == "" {
				host = strings.TrimSpace(h.Value)
			}
		}
	}
	if host == "" {
		return known
	}
	if scheme == "" {
		scheme = "https"
		if u, err := url.Parse(known); err == nil && strings.EqualFold(u.Host, host) && u.Scheme != "" {
			scheme = u.Scheme
		}
	}
	return scheme + "://" + host
}

// splitCookies returns the values of the Cookie headers among hs, and the other headers.
func splitCookies(hs []Header) (cookies []string, rest []Header) {
	for _, h := range hs {
		if strings.EqualFold(h.Name, "cookie") {
			cookies = append(cookies, h.Value)
			continue
		}
		rest = append(rest, h)
	}
	return cookies, rest
}

// guardEvent puts a raw event to Config.Guard, part by part when its parts come from
// different places (see AttachFrom). It reports whether the event is dropped.
func (r *Recorder) guardEvent(ts *targetState, method string, params []byte) bool {
	g := r.cfg.Guard
	if h := r.cfg.Holds; h != nil && !h(params) {
		return false
	}
	whole := func() bool {
		return g(ts.tab, func() []string { return r.eventPlaces(ts, method, params) }, params)
	}
	at := func(places []string) func() []string { return func() []string { return places } }
	switch method {
	case evRequestExtraInfo:
		return r.guardExtra(ts, params)
	case evWSHandshakeRequest:
		drop := r.guardSentCookies(ts, params)
		return whole() || drop
	case evRequestWillBeSent:
		drop := r.guardSentCookies(ts, params)
		// A redirected request repeats the answer that redirected it: the address that
		// answer came from is the earlier request's own, the rest is the redirector's.
		outer, addr, sent, server, ok := eventParts(params, "redirectResponse")
		if !ok || server == nil {
			return whole() || drop
		}
		author := r.eventPlaces(ts, method, params)
		earlier, _ := r.flightPlaces(requestID(params), ts.here())
		by := author[len(author)-1:]
		drop = g(ts.tab, at(author), outer) || drop
		drop = g(ts.tab, at(earlier), addr) || drop
		drop = g(ts.tab, at(append(slices.Clone(earlier), by...)), sent) || drop
		return g(ts.tab, at(by), server) || drop
	case evResponseReceived, evWSHandshakeResponse:
		outer, addr, sent, server, ok := eventParts(params, "response")
		if !ok || server == nil {
			return whole()
		}
		author, dest := r.flightPlaces(requestID(params), ts.here())
		drop := g(ts.tab, at(dest), outer)
		drop = g(ts.tab, at(author), addr) || drop
		drop = g(ts.tab, at(append(slices.Clone(author), dest...)), sent) || drop
		return g(ts.tab, at(dest), server) || drop
	}
	return whole()
}

// requestID returns the request a raw event is about.
func requestID(params []byte) string {
	var p struct {
		RequestID string `json:"requestId"`
	}
	_ = jsonv2.Unmarshal(params, &p, decodeOpts)
	return p.RequestID
}

// flightPlaces returns where the newest hop of a request came from and where it went, as they
// were told with the request: what is told of it later (its raw headers, its answer) is judged
// by them however late it comes, and wherever the target has gone since. A request that has
// ended is still known while a part of it is awaited. One that is not known came from, and
// went to, the places of the target (here).
func (r *Recorder) flightPlaces(id string, here []string) (author, dest []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	author, dest = slices.Clone(here), slices.Clone(here)
	if fl := r.flightLocked(id); fl != nil {
		if len(fl.author) > 0 {
			author = slices.Clone(fl.author)
		}
		if fl.dest != "" {
			dest = answerPlaces(fl.dest, fl.author, fl.blind)
		}
	}
	return author, dest
}

// answerPlaces returns the places what answered a request comes from: the address it went to
// and, for a request whose body was not told whole with it (blind), the places it came from.
func answerPlaces(dest string, author []string, blind bool) []string {
	out := []string{dest}
	if blind {
		for _, a := range author {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// eventParts takes a raw event apart by who wrote what: the event without the response object
// it carries under key (outer); of that object, the address it repeats (addr) and the request
// headers it repeats (sent), which are the request's; and everything else of it, which is the
// answering server's (server). server is nil when the event carries no such object.
func eventParts(params []byte, key string) (outer, addr, sent, server []byte, ok bool) {
	var top map[string]jsonv2.Value
	if jsonv2.Unmarshal(params, &top, decodeOpts) != nil {
		return nil, nil, nil, nil, false
	}
	resp, has := top[key]
	if !has || len(resp) == 0 || string(resp) == "null" {
		return params, nil, nil, nil, true
	}
	var rm map[string]jsonv2.Value
	if jsonv2.Unmarshal(resp, &rm, decodeOpts) != nil {
		return nil, nil, nil, nil, false
	}
	delete(top, key)
	take := func(keys ...string) []byte {
		m := map[string]jsonv2.Value{}
		for _, k := range keys {
			if v, ok := rm[k]; ok {
				m[k] = v
				delete(rm, k)
			}
		}
		out, err := jsonv2.Marshal(m)
		if err != nil {
			ok = false
		}
		return out
	}
	ok = true
	addr = take("url")
	sent = take("requestHeaders", "requestHeadersText")
	var err1, err2 error
	server, err1 = jsonv2.Marshal(rm)
	outer, err2 = jsonv2.Marshal(top)
	if err1 != nil || err2 != nil || !ok {
		return nil, nil, nil, nil, false
	}
	return outer, addr, sent, server, true
}

// guardExtra is Config.Guard for a request's raw headers. They come from two places: the
// cookies are the destination's own, everything else is the sender's. It reports whether the
// event is dropped.
func (r *Recorder) guardExtra(ts *targetState, params []byte) bool {
	g := r.cfg.Guard
	var p extraInfoEvent
	_ = jsonv2.Unmarshal(params, &p, decodeOpts)
	sender := func() []string {
		author, _ := r.flightPlaces(p.RequestID, ts.here())
		return author
	}
	hs := parseHeaders(p.Headers)
	cookies, rest := splitCookies(hs)
	if len(cookies) == 0 {
		return g(ts.tab, sender, params)
	}
	drop := false
	if raw, err := jsonv2.Marshal(rest); err == nil {
		drop = g(ts.tab, sender, raw)
	} else {
		drop = g(ts.tab, func() []string { return []string{""} }, params)
	}
	dest := func() []string {
		_, known := r.flightPlaces(p.RequestID, []string{""})
		return []string{headerDest(hs, known[0])}
	}
	if raw, err := jsonv2.Marshal(cookies); err == nil && g(ts.tab, dest, raw) {
		drop = true
	}
	return r.guardShownCookies(ts, cookies, func() string { return dest()[0] }) || drop
}

// CookieSetter is the place, beside the address a request goes to, that Config.Guard is given
// for what the log shows of the request's cookies. A cookie is sent to the site it belongs
// to, but its text is that of whoever set it: a response of the site, a script of one of its
// pages, or a script an agent ran there while it could. The browser does not tell which, so
// this place is nobody's own.
const CookieSetter = "cookie:"

// guardShownCookies puts to Config.Guard what the log shows of the Cookie headers a request
// carries: under the default rules their names (see Redactor.Header). The values are judged
// with the rest of the cookies, by where they go, and are not shown. dest tells the address
// the request goes to. It reports whether the event is dropped.
func (r *Recorder) guardShownCookies(ts *targetState, cookies []string, dest func() string) bool {
	if len(cookies) == 0 {
		return false
	}
	shown := make([]string, len(cookies))
	for i, c := range cookies {
		shown[i] = shownCookie(r.red, c)
	}
	raw, err := jsonv2.Marshal(shown)
	if err != nil {
		return false
	}
	return r.cfg.Guard(ts.tab, func() []string { return []string{dest(), CookieSetter} }, raw)
}

// guardSentCookies is guardShownCookies for an event that tells a request with its headers
// (a request as it is announced, a WebSocket's handshake). The browser tells the cookies of
// most requests apart from them (guardExtra).
func (r *Recorder) guardSentCookies(ts *targetState, params []byte) bool {
	var p struct {
		RequestID string `json:"requestId"`
		Request   struct {
			URL     string       `json:"url"`
			Headers jsonv2.Value `json:"headers"`
		} `json:"request"`
	}
	if jsonv2.Unmarshal(params, &p, decodeOpts) != nil {
		return false
	}
	hs := parseHeaders(p.Request.Headers)
	cookies, _ := splitCookies(hs)
	return r.guardShownCookies(ts, cookies, func() string {
		if d := destOf(p.Request.URL); d != "" {
			return d
		}
		_, known := r.flightPlaces(p.RequestID, []string{""})
		return headerDest(hs, known[0])
	})
}

// eventPlaces returns the places the content of a raw network event comes from, for
// Config.Guard (see AttachFrom).
func (r *Recorder) eventPlaces(ts *targetState, method string, params []byte) []string {
	here := ts.here()
	switch method {
	case evRequestWillBeSent:
		var p struct {
			DocumentURL      string `json:"documentURL"`
			Type             string `json:"type"`
			RedirectResponse *struct {
				URL string `json:"url"`
			} `json:"redirectResponse"`
		}
		if jsonv2.Unmarshal(params, &p, decodeOpts) != nil {
			return []string{""}
		}
		by := ""
		if p.RedirectResponse != nil {
			if by = p.RedirectResponse.URL; by == "" {
				return []string{""}
			}
		}
		return requestPlaces(here, p.DocumentURL, p.Type, by)
	case evWSCreated:
		return here
	}
	var p struct {
		RequestID string `json:"requestId"`
	}
	dest := ""
	var answer []string
	if jsonv2.Unmarshal(params, &p, decodeOpts) == nil && p.RequestID != "" {
		r.mu.Lock()
		if fl := r.flightLocked(p.RequestID); fl != nil {
			dest = fl.dest
			answer = answerPlaces(fl.dest, fl.author, fl.blind)
			// What is sent over a WebSocket is sent by the document that opened it.
			if len(fl.author) > 0 && (method == evWSFrameSent || method == evWSHandshakeRequest) {
				here = slices.Clone(fl.author)
			}
		}
		r.mu.Unlock()
	}
	switch method {
	case evWSFrameSent:
		return here
	case evWSHandshakeRequest:
		return append(slices.Clone(here), dest)
	}
	// What a server sent comes from where the request went; when that is not known, from
	// the document it was sent to.
	if dest == "" {
		return here
	}
	return answer
}

// ---- handlers ----

// toldRequest is a request as OnRequest is told it: what it carries, and where that comes
// from (requestPlaces) at the moment the browser announces it.
func toldRequest(ts *targetState, p *requestWillBeSent, stamp uint64) RequestSeen {
	by := ""
	if p.RedirectResponse != nil {
		by = p.RedirectResponse.URL
	}
	author := requestPlaces(ts.here(), p.DocumentURL, p.Type, by)
	if p.RedirectResponse != nil && by == "" {
		author = []string{""}
	}
	told := requestSeen(p.Request)
	told.Tab, told.From, told.Document = ts.tab, author, strings.EqualFold(p.Type, "document")
	if told.Document {
		told.Frame, told.Loader = p.FrameID, p.LoaderID
	}
	told.Stamp = stamp
	return told
}

// tellDropped tells OnRequest what an event the guard dropped says a target sent. Nothing of
// the event is stored, and the guard has judged what it holds; but the request left all the
// same, and where a value went is noted wherever the request was sent from.
func (r *Recorder) tellDropped(ts *targetState, method string, ev cdp.Event) {
	f := r.cfg.OnRequest
	if f == nil {
		return
	}
	switch method {
	case evRequestWillBeSent:
		var p requestWillBeSent
		if !decode(ev, &p) || p.RequestID == "" {
			return
		}
		told := toldRequest(ts, &p, ts.st.Load())
		told.Dropped = true
		f(told)
	case evRequestExtraInfo:
		var p extraInfoEvent
		if !decode(ev, &p) || p.RequestID == "" {
			return
		}
		hs := parseHeaders(p.Headers)
		from, dest := ts.here(), ""
		r.mu.Lock()
		if fl := r.flightLocked(p.RequestID); fl != nil {
			from, dest = fl.sender(from), fl.dest
		}
		r.mu.Unlock()
		f(RequestSeen{Tab: ts.tab, From: from, URL: headerDest(hs, dest), Headers: hs, Dropped: true})
	case evWSCreated:
		var p wsCreated
		if decode(ev, &p) && p.RequestID != "" {
			f(RequestSeen{Tab: ts.tab, From: ts.here(), URL: p.URL, Dropped: true})
		}
	case evWSHandshakeRequest, evWSFrameSent:
		var p struct {
			RequestID string `json:"requestId"`
			Request   struct {
				Headers jsonv2.Value `json:"headers"`
			} `json:"request"`
			Response struct {
				Opcode      float64 `json:"opcode"`
				PayloadData string  `json:"payloadData"`
			} `json:"response"`
		}
		if !decode(ev, &p) || p.RequestID == "" {
			return
		}
		from, dest := ts.here(), ""
		r.mu.Lock()
		if fl := r.flightLocked(p.RequestID); fl != nil {
			from, dest = fl.sender(from), fl.dest
		}
		r.mu.Unlock()
		told := RequestSeen{Tab: ts.tab, From: from, URL: dest, Dropped: true}
		if method == evWSHandshakeRequest {
			told.Headers = parseHeaders(p.Request.Headers)
		} else {
			told.Body = []byte(p.Response.PayloadData)
			if int(p.Response.Opcode) == 2 {
				if raw, err := base64.StdEncoding.DecodeString(p.Response.PayloadData); err == nil {
					told.Body = raw
				}
			}
		}
		f(told)
	}
}

func (r *Recorder) onRequest(ts *targetState, ev cdp.Event) {
	var p requestWillBeSent
	if !decode(ev, &p) || p.RequestID == "" {
		return
	}
	sid := ts.t.ID()
	stamp := ts.st.Load()
	var seen []RequestSeen
	told := toldRequest(ts, &p, stamp)
	author := told.From
	if f := r.cfg.OnRequest; f != nil {
		seen = append(seen, told)
		defer func() { // runs after the unlock below
			for _, rs := range seen {
				f(rs)
			}
		}()
	}
	var doc *DocumentResponse
	defer func() { r.reportDocument(doc) }() // runs after the unlock below
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	fl := r.flights[p.RequestID]
	if fl != nil && p.RedirectResponse == nil {
		// The same request reported by a second target (an iframe document
		// is announced by its parent and again by the child).
		if cur := fl.last(); cur.State == StatePending {
			fl.targets[sid] = true
			if cur.Target == "" || ts.typ != "page" {
				cur.Target = ts.typ
			}
			return
		}
		r.finishFlightLocked(fl)
		fl = nil
	}
	if fl != nil && p.RedirectResponse != nil {
		// The same redirect hop reported by a second target: the pending hop
		// already has this URL and timestamp.
		if cur := fl.last(); cur.State == StatePending && cur.T0 == p.Timestamp {
			if u, _ := r.redURL(p.Request.URL, new(bool)); u == cur.URL {
				fl.targets[sid] = true
				if ts.typ != "page" {
					cur.Target = ts.typ
				}
				return
			}
		}
		prev := fl.last()
		r.applyResponseLocked(prev, p.RedirectResponse, p.RedirectHasExtraInfo, fl)
		prev.State = StateRedirected
		prev.End = p.Timestamp
		prev.RespBody = &BodyRef{State: BodyEmpty}
		r.touchLocked(prev)
		r.publishLocked("network.response", ts, prev.Tab, map[string]any{"id": prev.ID, "status": prev.Status, "mime": prev.Mime})
		doc = r.documentLocked(ts, prev)
	}
	if fl == nil {
		fl = &flight{id: p.RequestID, targets: map[target.SessionID]bool{}}
		r.flights[p.RequestID] = fl
		if o, ok := r.orphans.get(p.RequestID); ok {
			fl.reqQ, fl.respQ = o.req, o.resp
			stamp = min(stamp, o.stamp) // judged before this request was announced
			for _, hs := range o.seen {
				seen = append(seen, RequestSeen{Tab: ts.tab, From: author, URL: p.Request.URL, Headers: hs})
			}
			r.orphans.delete(p.RequestID)
		}
	}
	fl.targets[sid] = true
	fl.dest, fl.author, fl.blind = destOf(p.Request.URL), author, told.BodyUnknown

	e := r.newEntryLocked(stamp)
	e.CDPRequestID = p.RequestID
	e.author, e.dest, e.blind = author, fl.dest, fl.blind
	e.Tab, e.Target = ts.tab, ts.typ
	e.FrameID, e.LoaderID = p.FrameID, p.LoaderID
	e.Method = p.Request.Method
	e.Type = strings.ToLower(p.Type)
	if e.Type == "" {
		e.Type = "other"
	}
	e.T0 = p.Timestamp
	e.Start = wallTime(p.WallTime, r.now())
	e.reqTarget = sid
	var n int
	e.URL, n = r.redURL(p.Request.URL, &e.Clipped)
	e.Redactions += n
	raw := parseHeaders(p.Request.Headers)
	e.reqCT = headerValue(raw, "content-type")
	e.ReqHeaders, n = r.redactHeaders(raw, &e.Clipped)
	e.Redactions += n
	e.Initiator = r.initiatorLocked(p.Initiator)
	e.Internal = isInternalURL(p.Request.URL) || isInternalURL(p.DocumentURL) || isInternalURL(p.Initiator.URL)
	e.RespBody = &BodyRef{State: BodyPendingS}
	if len(fl.hops) > 0 {
		prev := fl.last()
		prev.RedirectedTo = e.ID
		e.RedirectedFrom = prev.ID
	}
	fl.hops = append(fl.hops, e)
	fl.reqWait = append(fl.reqWait, e)
	if e.Type == "document" && ts.typ == "page" && p.FrameID == string(ts.t.TargetID()) {
		e.Navigation = true
		if e.typing {
			// The loading of a tab's own page is listed (Config.Typing).
			e.Private, e.typing = false, false
		}
		if p.RedirectResponse == nil {
			r.navs[e.Tab] = navMark{seq: e.Seq, start: e.Start, id: e.ID}
			r.pages = append(r.pages, pageMark{id: e.ID, tab: e.Tab, start: e.Start, t0: e.T0, url: e.URL, onContentLoad: -1, onLoad: -1, private: e.Private, seq: e.Seq, stamp: e.stamp})
			if len(r.pages) > 1024 {
				r.pages = slices.Clone(r.pages[len(r.pages)-1024:])
			}
		}
	}
	if tag, ok := r.ruleTags.get(p.RequestID); ok {
		e.Rule = tag.rule
		r.ruleTags.delete(p.RequestID)
	}
	r.requestBodyLocked(ts, e, &p.Request)
	r.touchLocked(e)
	r.pairLocked(fl)
	r.st.byType[e.Type]++
	r.publishLocked("network.request", ts, e.Tab, map[string]any{"id": e.ID, "method": e.Method, "url": e.URL, "type": e.Type, "tab": e.Tab})
}

func wallTime(w float64, now time.Time) time.Time {
	if w <= 0 {
		return now
	}
	sec := int64(w)
	return time.Unix(sec, int64((w-float64(sec))*1e9))
}

// clip cuts s to at most n bytes without splitting a rune. Callers redact
// first, so a cut never leaves a prefix of a secret.
func clip(s string, n int, clipped *bool) string {
	if len(s) <= n {
		return s
	}
	*clipped = true
	return truncateUTF8(s, n)
}

// redURL redacts a URL, then clips it.
func (r *Recorder) redURL(u string, clipped *bool) (string, int) {
	v, n := r.red.URL(u)
	return clip(v, r.lim.URLBytes, clipped), n
}

func (r *Recorder) initiatorLocked(in cdpInitiator) Initiator {
	out := Initiator{Type: in.Type, URL: in.URL, Line: int(in.LineNumber), Col: int(in.ColumnNumber)}
	out.URL, _ = r.redURL(out.URL, new(bool))
	if in.RequestID != "" {
		if fl := r.flightLocked(in.RequestID); fl != nil {
			out.RequestRef = fl.last().ID
		}
	}
	for s := in.Stack; s != nil && len(out.Stack) < 8; s = s.Parent {
		for _, f := range s.CallFrames {
			if len(out.Stack) == 8 {
				break
			}
			u, _ := r.redURL(f.URL, new(bool))
			out.Stack = append(out.Stack, StackFrame{Function: f.FunctionName, URL: u, Line: int(f.LineNumber), Col: int(f.ColumnNumber)})
		}
	}
	if out.Type == "script" && len(out.Stack) > 0 && out.URL == "" {
		out.URL, out.Line, out.Col = out.Stack[0].URL, out.Stack[0].Line, out.Stack[0].Col
	}
	return out
}

// parseHeaders reads a CDP Headers object, keeping the order the browser
// sent. Multiple values of one header arrive joined by newlines.
func parseHeaders(raw jsonv2.Value) []Header {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var out []Header
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return out
		}
		k, _ := kt.(string)
		var v any
		if err := dec.Decode(&v); err != nil {
			return out
		}
		s, ok := v.(string)
		if !ok {
			s = fmt.Sprint(v)
		}
		out = append(out, Header{Name: k, Value: s})
	}
	return out
}

func headerValue(hs []Header, name string) string {
	for _, h := range hs {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// redactHeaders redacts, then clips, a header list.
func (r *Recorder) redactHeaders(hs []Header, clipped *bool) ([]Header, int) {
	if len(hs) > r.lim.MaxHeaders {
		hs, *clipped = hs[:r.lim.MaxHeaders], true
	}
	out := make([]Header, len(hs))
	total := 0
	for i, h := range hs {
		v, n := r.red.Header(h.Name, h.Value)
		total += n
		out[i] = Header{Name: clip(h.Name, 256, clipped), Value: clip(v, r.lim.HeaderValueBytes, clipped)}
	}
	return out, total
}

type extraInfoEvent struct {
	RequestID  string       `json:"requestId"`
	Headers    jsonv2.Value `json:"headers"`
	StatusCode float64      `json:"statusCode"`
}

func (r *Recorder) onRequestExtra(ts *targetState, ev cdp.Event) {
	var p extraInfoEvent
	if !decode(ev, &p) || p.RequestID == "" {
		return
	}
	var clipped bool
	rawHs := parseHeaders(p.Headers)
	hs, n := r.redactHeaders(rawHs, &clipped)
	x := extraReq{headers: hs, n: n}
	f := r.cfg.OnRequest
	var seen *RequestSeen
	var here []string
	if f != nil {
		here = ts.here() // asked before the lock is taken
		defer func() {   // runs after the unlock below
			if seen != nil {
				f(*seen)
			}
		}()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if fl := r.flightLocked(p.RequestID); fl != nil {
		if f != nil {
			// The headers are the words of whoever sent the request, as told when the request
			// was: the browser tells them from another process, and for a request that loads
			// a page that can be after the page is there. The place the target runs by then
			// is the page the request led to, which sent nothing of it.
			seen = &RequestSeen{Tab: ts.tab, From: fl.sender(here), URL: headerDest(rawHs, fl.dest), Headers: rawHs}
		}
		fl.reqQ = append(fl.reqQ, x)
		r.pairLocked(fl)
		return
	}
	o, _ := r.orphans.get(p.RequestID)
	if o == nil {
		o = &orphan{stamp: ts.st.Load()}
	}
	o.stamp = min(o.stamp, ts.st.Load())
	if len(o.req) < 32 {
		o.req = append(o.req, x)
		if f != nil {
			o.seen = append(o.seen, rawHs)
		}
	}
	r.orphans.putSized(p.RequestID, o, o.size())
}

func (r *Recorder) onResponseExtra(ts *targetState, ev cdp.Event) {
	var p extraInfoEvent
	if !decode(ev, &p) || p.RequestID == "" {
		return
	}
	var clipped bool
	hs, n := r.redactHeaders(parseHeaders(p.Headers), &clipped)
	x := extraResp{headers: hs, n: n, status: int(p.StatusCode)}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if fl := r.flightLocked(p.RequestID); fl != nil {
		fl.respQ = append(fl.respQ, x)
		r.pairLocked(fl)
		return
	}
	o, _ := r.orphans.get(p.RequestID)
	if o == nil {
		o = &orphan{stamp: ts.st.Load()}
	}
	o.stamp = min(o.stamp, ts.st.Load())
	if len(o.resp) < 32 {
		o.resp = append(o.resp, x)
	}
	r.orphans.putSized(p.RequestID, o, o.size())
}

// applyResponseLocked copies a response into e. Headers from a paired
// ExtraInfo win over these.
func (r *Recorder) applyResponseLocked(e *Entry, resp *cdpResponse, hasExtra bool, fl *flight) {
	e.Status = int(resp.Status)
	e.StatusText = r.redText(resp.StatusText, 256)
	e.Mime = resp.MimeType
	e.Protocol = resp.Protocol
	if resp.RemoteIPAddress != "" {
		e.RemoteAddr = resp.RemoteIPAddress
		if resp.RemotePort > 0 {
			e.RemoteAddr = fmt.Sprintf("%s:%d", resp.RemoteIPAddress, int(resp.RemotePort))
		}
	}
	switch {
	case resp.FromDiskCache:
		e.Cache = "disk"
	case resp.FromServiceWorker:
		e.Cache = "service-worker"
	case resp.FromPrefetchCache:
		e.Cache = "prefetch"
	case resp.FromEarlyHints:
		e.Cache = "early-hints"
	}
	if !hasExtra || len(e.RespHeaders) == 0 {
		hs, n := r.redactHeaders(parseHeaders(resp.Headers), &e.Clipped)
		e.RespHeaders = hs
		e.Redactions += n
	}
	if resp.Timing != nil {
		e.Timing = harTiming(resp.Timing, e.T0, 0)
		e.timingRaw = resp.Timing
	}
	if hasExtra {
		fl.respWait = append(fl.respWait, e)
		r.pairLocked(fl)
	}
}

type responseReceived struct {
	RequestID    string      `json:"requestId"`
	Type         string      `json:"type"`
	Response     cdpResponse `json:"response"`
	HasExtraInfo bool        `json:"hasExtraInfo"`
}

func (r *Recorder) onResponse(ts *targetState, ev cdp.Event) {
	var p responseReceived
	if !decode(ev, &p) || p.RequestID == "" {
		return
	}
	r.mu.Lock()
	fl := r.flights[p.RequestID]
	if r.closed || fl == nil {
		r.mu.Unlock()
		return
	}
	fl.targets[ts.t.ID()] = true
	e := fl.last()
	if e.Type == "other" && p.Type != "" {
		e.Type = strings.ToLower(p.Type)
	}
	r.applyResponseLocked(e, &p.Response, p.HasExtraInfo, fl)
	r.touchLocked(e)
	r.publishLocked("network.response", ts, e.Tab, map[string]any{"id": e.ID, "status": e.Status, "mime": e.Mime})
	doc := r.documentLocked(ts, e)
	r.mu.Unlock()
	r.reportDocument(doc)
}

// requestSeen is what OnRequest is told of a request: its address with the fragment, its headers
// as the page set them, and the body as far as the browser reported it. A form with files is
// never reported whole: the browser tells the fields and leaves the files' contents out.
func requestSeen(q cdpRequest) RequestSeen {
	rs := RequestSeen{URL: q.URL + q.URLFragment, Headers: parseHeaders(q.Headers),
		BodyUnknown: q.HasPostData && len(q.PostDataEntries) == 0}
	var body []byte
	for _, e := range q.PostDataEntries {
		b, err := base64.StdEncoding.DecodeString(e.Bytes)
		if err != nil || len(b) == 0 {
			rs.BodyUnknown = true
			continue
		}
		body = append(body, b...)
	}
	rs.Body = body
	if q.HasPostData && mediaType(headerValue(rs.Headers, "content-type")) == "multipart/form-data" {
		rs.BodyUnknown = true
	}
	return rs
}

// destOf returns the scheme and host of an address ("" when it has none).
func destOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// documentLocked returns e as a main-frame document response of a tab, or nil.
func (r *Recorder) documentLocked(ts *targetState, e *Entry) *DocumentResponse {
	if r.cfg.OnDocument == nil || ts == nil || ts.typ != "page" || e.Type != "document" || e.Status == 0 ||
		e.FrameID == "" || e.FrameID != string(ts.t.TargetID()) {
		return nil
	}
	h := http.Header{}
	for _, x := range e.RespHeaders {
		h.Add(x.Name, x.Value)
	}
	return &DocumentResponse{Tab: e.Tab, URL: e.URL, Status: e.Status, Header: h}
}

func (r *Recorder) reportDocument(d *DocumentResponse) {
	if d != nil {
		r.cfg.OnDocument(*d)
	}
}

type dataReceived struct {
	RequestID         string  `json:"requestId"`
	DataLength        float64 `json:"dataLength"`
	EncodedDataLength float64 `json:"encodedDataLength"`
}

func (r *Recorder) onData(ts *targetState, ev cdp.Event) {
	var p dataReceived
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fl := r.flights[p.RequestID]
	if r.closed || fl == nil {
		return
	}
	e := fl.last()
	e.BodyBytes += int64(p.DataLength)
	e.WireBytes += int64(p.EncodedDataLength)
	// Progress does not bump the cursor: followers wake on state changes.
}

type loadingFinished struct {
	RequestID         string  `json:"requestId"`
	Timestamp         float64 `json:"timestamp"`
	EncodedDataLength float64 `json:"encodedDataLength"`
}

func (r *Recorder) onFinished(ts *targetState, ev cdp.Event) {
	var p loadingFinished
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fl := r.flights[p.RequestID]
	if r.closed || fl == nil {
		return
	}
	fl.targets[ts.t.ID()] = true
	e := fl.last()
	if e.State != StatePending {
		return
	}
	e.State = StateDone
	e.End = p.Timestamp
	if p.EncodedDataLength > 0 {
		e.WireBytes = int64(p.EncodedDataLength)
	}
	e.bodyTarget = ts.t.ID()
	if e.Timing != nil && e.timingRaw != nil {
		e.Timing = harTiming(e.timingRaw, e.T0, e.End)
	}
	r.st.finished++
	r.st.wireBytes += e.WireBytes
	r.st.bodyBytes += e.BodyBytes
	r.st.durations.add(e.DurationMS())
	r.decideBodyLocked(ts, e)
	r.touchLocked(e)
	r.finishFlightLocked(fl)
	r.publishLocked("network.finished", ts, e.Tab, map[string]any{"id": e.ID, "size": e.BodyBytes, "ms": int64(e.DurationMS())})
}

type loadingFailed struct {
	RequestID       string  `json:"requestId"`
	Timestamp       float64 `json:"timestamp"`
	Type            string  `json:"type"`
	ErrorText       string  `json:"errorText"`
	Canceled        bool    `json:"canceled"`
	BlockedReason   string  `json:"blockedReason"`
	CORSErrorStatus *struct {
		CORSError       string `json:"corsError"`
		FailedParameter string `json:"failedParameter"`
	} `json:"corsErrorStatus"`
}

func (r *Recorder) onFailed(ts *targetState, ev cdp.Event) {
	var p loadingFailed
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fl := r.flights[p.RequestID]
	if r.closed || fl == nil {
		return
	}
	fl.targets[ts.t.ID()] = true
	e := fl.last()
	if e.State != StatePending {
		return
	}
	e.State = classifyFailure(e, p.ErrorText, p.Canceled, p.BlockedReason)
	e.End = p.Timestamp
	e.Error, _ = r.red.Text(p.ErrorText)
	e.Canceled = p.Canceled
	e.Blocked = p.BlockedReason
	if p.CORSErrorStatus != nil {
		e.CORS = p.CORSErrorStatus.CORSError
	}
	if e.Type == "other" && p.Type != "" {
		e.Type = strings.ToLower(p.Type)
	}
	switch e.State {
	case StateDownload:
		e.RespBody = &BodyRef{State: BodyEmpty, Note: "the response became a download"}
		r.st.downloads++
	case StateAborted:
		e.RespBody = &BodyRef{State: BodyEmpty, Note: "the request was aborted"}
		r.st.aborted++
	default:
		e.RespBody = &BodyRef{State: BodyEmpty, Note: "the request failed"}
		r.st.failed++
	}
	r.touchLocked(e)
	r.finishFlightLocked(fl)
	r.publishLocked("network."+e.State, ts, e.Tab, map[string]any{"id": e.ID, "error": e.Error, "blocked": e.Blocked != ""})
}

// classifyFailure decides what a loadingFailed means for e. A request that
// already has a 2xx response never fails: it became a download or its
// transfer was cut short. A cancelled request (navigation away, a closing
// popup, an aborted fetch) is aborted, unless something blocked it.
func classifyFailure(e *Entry, errText string, canceled bool, blocked string) string {
	if e.Status >= 200 && e.Status < 300 {
		if isDownload(e) {
			return StateDownload
		}
		return StateAborted
	}
	if blocked != "" {
		return StateFailed
	}
	if e.Status > 0 {
		// A response arrived; a 4xx or 5xx still counts as failed through
		// its status.
		return StateAborted
	}
	if canceled || errText == "net::ERR_ABORTED" {
		return StateAborted
	}
	return StateFailed
}

// isDownload reports whether a successful response is one the browser
// downloads instead of rendering.
func isDownload(e *Entry) bool {
	if cd := strings.ToLower(strings.TrimSpace(headerValue(e.RespHeaders, "content-disposition"))); strings.HasPrefix(cd, "attachment") {
		return true
	}
	if e.Type != "document" && e.Type != "other" {
		return false
	}
	mt := strings.ToLower(e.Mime)
	switch {
	case mt == "", strings.HasPrefix(mt, "text/"), strings.HasPrefix(mt, "image/"), strings.HasPrefix(mt, "video/"),
		strings.HasPrefix(mt, "audio/"), strings.Contains(mt, "html"), strings.Contains(mt, "xml"),
		strings.Contains(mt, "json"), mt == "application/pdf", strings.Contains(mt, "javascript"):
		return false
	}
	return true
}

// browserSchemes begin the addresses of the browser's own pages (its new-tab page, its history
// page, its settings) and of what the browser itself serves them.
var browserSchemes = []string{"chrome://", "chrome-untrusted://", "chrome-search://", "devtools://", "chrome-native://"}

// browserOwn reports whether u is an address of the browser itself.
func browserOwn(u string) bool {
	l := strings.ToLower(u)
	for _, p := range browserSchemes {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

// isInternalURL reports whether u belongs to the browser itself rather than
// to a page: internal schemes, and the new-tab page served from the web.
func isInternalURL(u string) bool {
	if u == "" {
		return false
	}
	l := strings.ToLower(u)
	if browserOwn(l) || strings.HasPrefix(l, "chrome-extension://") {
		return true
	}
	return strings.Contains(l, "/_/chrome/newtab")
}

// The browser's own address lookups.
//
// The browser's own pages show the pages a session visited: the shortcuts of the new-tab
// page, the list of the history page. For each they ask the browser itself for an icon or a
// picture, by the address of the page (chrome://favicon2/?pageUrl=..., chrome://image/?...).
// Such a request goes nowhere: a page of the browser asks the browser. But it repeats an
// address a tab of the session had, whenever the browser chooses to draw its shortcuts again,
// and the tab it stands in is none the agent works in. Captured, it was a second place the
// address stood in: an address already judged where its own tab showed it was judged again
// in the tab of the new-tab page, each time the browser asked.
//
// These requests are not captured: nothing is stored, listed, published or put to
// Config.Guard and Config.OnRequest, from the request's announcement to its end, nor is the
// answer to one that was under way when the capture began (strayLookup). The rule
// looks at who asks whom and at the shape of the address, never at what the address holds.
// What a browser page asks of a site, and what it loads of its own that names no other
// address, is captured as before (Entry.Internal). What the browser's pages show of the
// session's history is judged where it is read, like the text of any page.

// addressLookup reports whether a request is one by which a page of the browser asks the
// browser itself about another address: u is the address asked for, doc the address of the
// document that asks, typ the kind of the request. The load of a document is none.
func addressLookup(u, doc, typ string) bool {
	if strings.EqualFold(typ, "document") || !browserOwn(doc) || !browserOwn(u) {
		return false
	}
	_, rest, _ := strings.Cut(u, "://")
	if strings.Contains(rest, "://") {
		return true
	}
	// The address of the page is written as a parameter: percent-encoded.
	rest = strings.NewReplacer("%3a", ":", "%2f", "/").Replace(strings.ToLower(rest))
	return strings.Contains(rest, "://")
}

// maxLookups bounds the lookups of one target remembered while they are under way.
const maxLookups = 1024

// lookupSet are the requests of one target that are left out (addressLookup), from their
// announcement to their end.
type lookupSet struct {
	n  atomic.Int32 // how many are remembered, read without the lock
	mu sync.Mutex
	m  map[string]struct{}
}

// skip reports whether an event of the target is left out: the announcement of a lookup, or
// anything told later of one.
func (l *lookupSet) skip(method string, params []byte) bool {
	if method == evRequestWillBeSent {
		var p struct {
			RequestID   string `json:"requestId"`
			DocumentURL string `json:"documentURL"`
			Type        string `json:"type"`
			Request     struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if !namesBrowser(params) && l.n.Load() == 0 {
			return false // the common case: a page of a site, and no lookup under way
		}
		if jsonv2.Unmarshal(params, &p, decodeOpts) != nil || p.RequestID == "" {
			return false
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if !addressLookup(p.Request.URL, p.DocumentURL, p.Type) {
			delete(l.m, p.RequestID) // the number is used again, for another request
			l.n.Store(int32(len(l.m)))
			return false
		}
		if l.m == nil || len(l.m) >= maxLookups {
			l.m = map[string]struct{}{}
		}
		l.m[p.RequestID] = struct{}{}
		l.n.Store(int32(len(l.m)))
		return true
	}
	if l.n.Load() == 0 {
		return false
	}
	id := requestID(params)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.m[id]; !ok {
		return false
	}
	if method == evLoadingFinished || method == evLoadingFailed {
		delete(l.m, id)
		l.n.Store(int32(len(l.m)))
	}
	return true
}

// namesBrowser reports whether an event names an address of the browser itself anywhere.
func namesBrowser(params []byte) bool {
	for _, s := range browserSchemes {
		if bytes.Contains(params, []byte(s)) {
			return true
		}
	}
	return false
}

// strayLookup reports whether an event is the answer to a lookup whose announcement was never
// told: the capture began while the request was under way (a tab that was open before the
// service attached to it). No request is known for it, so it is the document of the target
// that says who asked. It is left out like the rest of a lookup.
func (r *Recorder) strayLookup(ts *targetState, method string, params []byte) bool {
	if method != evResponseReceived || !namesBrowser(params) {
		return false
	}
	var p struct {
		RequestID string `json:"requestId"`
		Type      string `json:"type"`
		Response  struct {
			URL string `json:"url"`
		} `json:"response"`
	}
	if jsonv2.Unmarshal(params, &p, decodeOpts) != nil || !addressLookup(p.Response.URL, ts.here()[0], p.Type) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flightLocked(p.RequestID) == nil
}

func (r *Recorder) onServedFromCache(ts *targetState, ev cdp.Event) {
	var p struct {
		RequestID string `json:"requestId"`
	}
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if fl := r.flights[p.RequestID]; fl != nil && !r.closed {
		e := fl.last()
		e.Cache = "memory"
		r.touchLocked(e)
	}
}

func (r *Recorder) onPageTiming(ts *targetState, ev cdp.Event, load bool) {
	var p struct {
		Timestamp float64 `json:"timestamp"`
	}
	if !decode(ev, &p) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.pages) - 1; i >= 0; i-- {
		pg := &r.pages[i]
		if pg.tab != ts.tab {
			continue
		}
		ms := (p.Timestamp - pg.t0) * 1000
		if ms < 0 {
			return
		}
		if load {
			pg.onLoad = ms
		} else {
			pg.onContentLoad = ms
		}
		return
	}
}

// NoteIntercept records that an interception rule handled a request; the
// router calls it with the request's network id.
func (r *Recorder) NoteIntercept(cdpRequestID, rule, do string) {
	if cdpRequestID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.st.intercepted[do]++
	fl := r.flightLocked(cdpRequestID)
	if fl == nil {
		r.ruleTags.put(cdpRequestID, ruleTag{rule: rule, do: do})
		r.publishLocked("network.intercepted", nil, "", map[string]any{"rule": rule, "do": do})
		return
	}
	e := fl.last()
	e.Rule = rule
	r.touchLocked(e)
	r.publishLocked("network.intercepted", nil, e.Tab, map[string]any{"id": e.ID, "rule": rule, "do": do})
}

// isNoResource reports whether a body call failed because the browser no
// longer holds the data.
func isNoResource(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, browserNoResourceMessage) || strings.Contains(msg, "No data found")
}

// overflowTarget is implemented by *cdp.Session: it reports events its
// mailbox shed.
type overflowTarget interface {
	OnOverflow(fn func(dropped int)) (remove func())
}

var _ overflowTarget = (*cdp.Session)(nil)

// Inflight reports the requests of the page target id, and of frames in the
// same tab, that have started and not yet finished, failed or been aborted.
// Long-lived streams (WebSocket, EventSource), beacons, browser-internal
// traffic, worker requests and requests pending longer than
// Limits.InflightCutoff are not counted. It satisfies the page engine's
// network tracker, for network-idle waits.
func (r *Recorder) Inflight(id target.ID) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var page *targetState
	for _, ts := range r.targets {
		if ts.typ == "page" && !ts.detached && ts.t.TargetID() == id {
			page = ts
			break
		}
	}
	if page == nil {
		return 0
	}
	sessions := map[target.SessionID]bool{page.t.ID(): true}
	if page.tab != "" {
		for sid, ts := range r.targets {
			if ts.typ == "iframe" && ts.tab == page.tab {
				sessions[sid] = true
			}
		}
	}
	now := r.now()
	n := 0
	for _, fl := range r.flights {
		e := fl.last()
		if e.State != StatePending || !sessions[e.reqTarget] || e.WS != nil || e.Internal {
			continue
		}
		switch e.Type {
		case "websocket", "eventsource", "ping", "cspviolationreport":
			continue
		}
		if !e.Start.IsZero() && now.Sub(e.Start) > r.lim.InflightCutoff {
			continue
		}
		n++
	}
	return n
}

// redText redacts free text, then cuts it to max bytes.
func (r *Recorder) redText(s string, max int) string {
	v, _ := r.red.Text(s)
	return truncateUTF8(v, max)
}
