package network

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// HAR body modes.
const (
	HARBodiesNone = "none"
	HARBodiesText = "text"
	HARBodiesAll  = "all"
)

// HAROptions configure a HAR export.
type HAROptions struct {
	// Bodies is none, text (default) or all (binary bodies base64-encoded).
	Bodies string
	// Path is the file to write; empty means <ExportDir>/<session>-<time>.har.
	Path string
	// FetchMissing fetches bodies the browser still holds but that were not
	// fetched yet.
	FetchMissing bool
	// MaxBodyBytes skips larger bodies; 0 means 2 MiB.
	MaxBodyBytes int64
	// MaxTotalBodyBytes caps the body bytes of the whole export; bodies past
	// it are left out and counted. 0 means 64 MiB.
	MaxTotalBodyBytes int64
	// Version is written as the creator version.
	Version string
	// MaskJSON, if set, is applied to every JSON document the file is made of (its head, each
	// entry) just before it is written; it must return valid JSON.
	MaskJSON func([]byte) []byte
}

// HARResult describes an export.
type HARResult struct {
	Path          string `json:"path,omitempty"`
	Entries       int    `json:"entries"`
	Pages         int    `json:"pages"`
	Bytes         int64  `json:"bytes,omitempty"`
	Bodies        string `json:"bodies"`
	Redactions    int    `json:"redactions"`
	SkippedBodies int    `json:"skipped_bodies"`
	// BodyBytes is the body bytes included; OverBudget counts bodies left
	// out because the export's total body budget was spent.
	BodyBytes  int64  `json:"body_bytes"`
	OverBudget int    `json:"over_budget,omitempty"`
	Note       string `json:"note,omitempty"`
}

// HAR is a HAR 1.2 document.
type HAR struct {
	Log HARLog `json:"log"`
}

// HARLog is the log object.
type HARLog struct {
	Version string     `json:"version"`
	Creator HARCreator `json:"creator"`
	Pages   []HARPage  `json:"pages"`
	Entries []HAREntry `json:"entries"`
}

// HARCreator names the writer.
type HARCreator struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// HARPage is one main-frame navigation.
type HARPage struct {
	StartedDateTime string         `json:"startedDateTime"`
	ID              string         `json:"id"`
	Title           string         `json:"title"`
	PageTimings     HARPageTimings `json:"pageTimings"`
}

// HARPageTimings are milliseconds after the page started; -1 if unknown.
type HARPageTimings struct {
	OnContentLoad float64 `json:"onContentLoad"`
	OnLoad        float64 `json:"onLoad"`
}

// HAREntry is one request hop.
type HAREntry struct {
	PageRef         string         `json:"pageref,omitempty"`
	StartedDateTime string         `json:"startedDateTime"`
	Time            float64        `json:"time"`
	Request         HARRequest     `json:"request"`
	Response        HARResponse    `json:"response"`
	Cache           struct{}       `json:"cache"`
	Timings         HARTimings     `json:"timings"`
	ServerIPAddress string         `json:"serverIPAddress,omitempty"`
	ID              string         `json:"_id"`
	Tab             string         `json:"_tab,omitempty"`
	ResourceType    string         `json:"_resourceType"`
	Error           string         `json:"_error,omitempty"`
	Rule            string         `json:"_rule,omitempty"`
	Redactions      int            `json:"_redactions,omitempty"`
	WSMessages      []HARWSMessage `json:"_webSocketMessages,omitempty"`
}

// HARNV is a name/value pair.
type HARNV struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// HARCookie is a cookie; values are redacted at capture.
type HARCookie struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Path     string `json:"path,omitempty"`
	Domain   string `json:"domain,omitempty"`
	HTTPOnly bool   `json:"httpOnly,omitempty"`
	Secure   bool   `json:"secure,omitempty"`
}

// HARRequest is the request half.
type HARRequest struct {
	Method      string       `json:"method"`
	URL         string       `json:"url"`
	HTTPVersion string       `json:"httpVersion"`
	Cookies     []HARCookie  `json:"cookies"`
	Headers     []HARNV      `json:"headers"`
	QueryString []HARNV      `json:"queryString"`
	PostData    *HARPostData `json:"postData,omitempty"`
	HeadersSize int          `json:"headersSize"`
	BodySize    int64        `json:"bodySize"`
}

// HARPostData is a request body.
type HARPostData struct {
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
	Comment  string `json:"comment,omitempty"`
}

// HARResponse is the response half.
type HARResponse struct {
	Status      int         `json:"status"`
	StatusText  string      `json:"statusText"`
	HTTPVersion string      `json:"httpVersion"`
	Cookies     []HARCookie `json:"cookies"`
	Headers     []HARNV     `json:"headers"`
	Content     HARContent  `json:"content"`
	RedirectURL string      `json:"redirectURL"`
	HeadersSize int         `json:"headersSize"`
	BodySize    int64       `json:"bodySize"`
}

// HARContent is a response body.
type HARContent struct {
	Size     int64  `json:"size"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	Comment  string `json:"comment,omitempty"`
}

// HARTimings are the phases in milliseconds; -1 means not applicable.
type HARTimings struct {
	Blocked float64 `json:"blocked"`
	DNS     float64 `json:"dns"`
	Connect float64 `json:"connect"`
	Send    float64 `json:"send"`
	Wait    float64 `json:"wait"`
	Receive float64 `json:"receive"`
	SSL     float64 `json:"ssl"`
}

// HARWSMessage is one WebSocket frame or EventSource message.
type HARWSMessage struct {
	Type   string  `json:"type"` // send or receive
	Time   float64 `json:"time"` // seconds since the epoch
	Opcode int     `json:"opcode"`
	Data   string  `json:"data"`
}

// harTiming maps the browser's resource timing (offsets in ms from
// requestTime, -1 when absent) to HAR phases. t0 is the monotonic time the
// request was issued, end the time it finished (0 if not yet).
func harTiming(t *cdpTiming, t0, end float64) *Timing {
	span := func(a, b float64) float64 {
		if a < 0 || b < 0 || b < a {
			return -1
		}
		return b - a
	}
	nonNeg := func(v float64) float64 {
		if v < 0 {
			return 0
		}
		return v
	}
	out := &Timing{
		DNS:     span(t.DNSStart, t.DNSEnd),
		Connect: span(t.ConnectStart, t.ConnectEnd),
		SSL:     span(t.SSLStart, t.SSLEnd),
		Send:    nonNeg(span(t.SendStart, t.SendEnd)),
		Wait:    nonNeg(span(t.SendEnd, t.ReceiveHeadersEnd)),
		Receive: 0,
	}
	first := 0.0
	for _, v := range []float64{t.DNSStart, t.ConnectStart, t.SendStart} {
		if v >= 0 {
			first = v
			break
		}
	}
	issued := 0.0
	if t0 > 0 && t.RequestTime > 0 {
		issued = nonNeg((t.RequestTime - t0) * 1000)
	}
	out.Blocked = issued + first
	if end > 0 && t.RequestTime > 0 && t.ReceiveHeadersEnd >= 0 {
		out.Receive = nonNeg((end-t.RequestTime)*1000 - t.ReceiveHeadersEnd)
	}
	return out
}

// Total returns the HAR entry time: the sum of the non-negative phases
// except ssl, which is part of connect.
func (t *Timing) Total() float64 {
	s := 0.0
	for _, v := range []float64{t.Blocked, t.DNS, t.Connect, t.Send, t.Wait, t.Receive} {
		if v > 0 {
			s += v
		}
	}
	return s
}

func harVersion(p string) string {
	switch strings.ToLower(p) {
	case "h2", "http/2", "http/2.0":
		return "HTTP/2"
	case "h3", "http/3":
		return "HTTP/3"
	case "http/1.1":
		return "HTTP/1.1"
	case "http/1.0":
		return "HTTP/1.0"
	case "":
		return ""
	}
	return p
}

func harTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func harHeaders(hs []Header) []HARNV {
	out := make([]HARNV, 0, len(hs))
	for _, h := range hs {
		// Multiple values arrive joined by newlines; HAR lists them apart.
		for _, v := range strings.Split(h.Value, "\n") {
			out = append(out, HARNV{Name: h.Name, Value: v})
		}
	}
	return out
}

// harQuery lists u's query parameters, decoded. Decoding can turn an encoding the
// masker did not know into one it does, so every decoded name and value is masked
// again.
func harQuery(m Masker, u string) []HARNV {
	out := []HARNV{}
	_, q, ok := strings.Cut(u, "?")
	if !ok {
		return out
	}
	q, _, _ = strings.Cut(q, "#")
	for _, p := range strings.Split(q, "&") {
		if p == "" {
			continue
		}
		k, v, _ := strings.Cut(p, "=")
		if dk, err := url.QueryUnescape(k); err == nil {
			k = dk
		}
		if dv, err := url.QueryUnescape(v); err == nil {
			v = dv
		}
		out = append(out, HARNV{Name: renderMask(m, k), Value: renderMask(m, v)})
	}
	return out
}

func harCookies(hs []Header) []HARCookie {
	out := []HARCookie{}
	v := headerValue(hs, "cookie")
	if v == "" {
		return out
	}
	for _, p := range strings.Split(v, ";") {
		name, val, _ := strings.Cut(strings.TrimSpace(p), "=")
		if name != "" {
			out = append(out, HARCookie{Name: name, Value: val})
		}
	}
	return out
}

func harSetCookies(hs []Header) []HARCookie {
	out := []HARCookie{}
	for _, h := range hs {
		if !strings.EqualFold(h.Name, "set-cookie") {
			continue
		}
		for _, line := range strings.Split(h.Value, "\n") {
			parts := strings.Split(line, ";")
			name, val, _ := strings.Cut(strings.TrimSpace(parts[0]), "=")
			if name == "" {
				continue
			}
			c := HARCookie{Name: name, Value: val}
			for _, a := range parts[1:] {
				k, v, _ := strings.Cut(strings.TrimSpace(a), "=")
				switch strings.ToLower(k) {
				case "path":
					c.Path = v
				case "domain":
					c.Domain = v
				case "httponly":
					c.HTTPOnly = true
				case "secure":
					c.Secure = true
				}
			}
			out = append(out, c)
		}
	}
	return out
}

// harPlan is what an export needs before any body is read: the entries'
// metadata (already bounded by the store's limits) and the pages they use.
type harPlan struct {
	opts    HAROptions
	entries []Entry
	pageRef []string
	pages   []HARPage
	creator HARCreator
}

func (r *Recorder) planHAR(f *Filter, opts HAROptions) *harPlan {
	if opts.Bodies == "" {
		opts.Bodies = HARBodiesText
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 2 << 20
	}
	if opts.MaxTotalBodyBytes <= 0 {
		opts.MaxTotalBodyBytes = 64 << 20
	}
	entries := r.Entries(f)
	r.mu.Lock()
	pages := make([]pageMark, 0, len(r.pages))
	for _, pm := range r.pages {
		if !pm.private && !r.staleAtLocked(pm.seq, pm.stamp) {
			pages = append(pages, pm)
		}
	}
	r.mu.Unlock()
	pl := &harPlan{opts: opts, entries: entries, pageRef: make([]string, len(entries)),
		creator: HARCreator{Name: "reya-browser", Version: opts.Version}, pages: []HARPage{}}
	if pl.creator.Version == "" {
		pl.creator.Version = "dev"
	}
	used := map[string]bool{}
	for i := range entries {
		e := &entries[i]
		for j := len(pages) - 1; j >= 0; j-- {
			if pages[j].tab == e.Tab && pages[j].start.Compare(e.Start) <= 0 {
				pl.pageRef[i] = "page_" + pages[j].id
				used[pages[j].id] = true
				break
			}
		}
	}
	for _, p := range pages {
		if used[p.id] {
			pl.pages = append(pl.pages, HARPage{
				StartedDateTime: harTime(p.start), ID: "page_" + p.id, Title: renderMask(r.masker, p.url),
				PageTimings: HARPageTimings{OnContentLoad: p.onContentLoad, OnLoad: p.onLoad},
			})
		}
	}
	return pl
}

// entry builds the HAR entry i, reading its bodies within the budget.
func (r *Recorder) planEntry(ctx context.Context, pl *harPlan, i int, res *HARResult) HAREntry {
	e := &pl.entries[i]
	he := r.harEntry(ctx, e, pl.opts, res)
	he.PageRef = pl.pageRef[i]
	res.Redactions += e.Redactions
	return he
}

func finishResult(res *HARResult, entries, pages int) {
	res.Entries, res.Pages = entries, pages
	if res.OverBudget > 0 {
		res.Note = fmt.Sprintf("%d bodies left out: the export's total body budget was spent; export fewer entries (a narrower filter) or bodies=none", res.OverBudget)
	}
}

// BuildHAR builds a HAR document in memory from the entries matching f.
// ExportHAR streams instead; use it for anything large.
func (r *Recorder) BuildHAR(ctx context.Context, f *Filter, opts HAROptions) (*HAR, HARResult) {
	pl := r.planHAR(f, opts)
	h := &HAR{Log: HARLog{Version: "1.2", Creator: pl.creator, Pages: pl.pages, Entries: make([]HAREntry, 0, len(pl.entries))}}
	res := HARResult{Bodies: pl.opts.Bodies}
	for i := range pl.entries {
		h.Log.Entries = append(h.Log.Entries, r.planEntry(ctx, pl, i, &res))
	}
	finishResult(&res, len(h.Log.Entries), len(h.Log.Pages))
	return h, res
}

// writeHAR streams a HAR document to w one entry at a time, so at most one
// entry's bodies are held in memory.
func (r *Recorder) writeHAR(ctx context.Context, w io.Writer, pl *harPlan, res *HARResult) error {
	mask := pl.opts.MaskJSON
	if mask == nil {
		mask = func(b []byte) []byte { return b }
	}
	head, err := json.Marshal(struct {
		Version string     `json:"version"`
		Creator HARCreator `json:"creator"`
		Pages   []HARPage  `json:"pages"`
	}{"1.2", pl.creator, pl.pages})
	if err != nil {
		return err
	}
	head = mask(head)
	// {"log":{"version":…,"creator":…,"pages":[…],"entries":[ … ]}}
	if _, err := io.WriteString(w, `{"log":`); err != nil {
		return err
	}
	if _, err := w.Write(head[:len(head)-1]); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"entries":[`); err != nil {
		return err
	}
	for i := range pl.entries {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(r.planEntry(ctx, pl, i, res)); err != nil {
			return err
		}
		if _, err := w.Write(append(mask(bytes.TrimRight(buf.Bytes(), "\n")), '\n')); err != nil {
			return err
		}
	}
	_, err = io.WriteString(w, "]}}\n")
	return err
}

func (r *Recorder) harEntry(ctx context.Context, e *Entry, opts HAROptions, res *HARResult) HAREntry {
	he := HAREntry{
		StartedDateTime: harTime(e.Start),
		ID:              e.ID, Tab: e.Tab, ResourceType: e.Type, Error: e.Error, Rule: e.Rule, Redactions: e.Redactions,
		Request: HARRequest{
			Method: e.Method, URL: e.URL, HTTPVersion: harVersion(e.Protocol),
			Cookies: harCookies(e.ReqHeaders), Headers: harHeaders(e.ReqHeaders), QueryString: harQuery(r.masker, e.URL),
			HeadersSize: -1, BodySize: 0,
		},
		Response: HARResponse{
			Status: e.Status, StatusText: e.StatusText, HTTPVersion: harVersion(e.Protocol),
			Cookies: harSetCookies(e.RespHeaders), Headers: harHeaders(e.RespHeaders),
			RedirectURL: headerValue(e.RespHeaders, "location"), HeadersSize: -1, BodySize: e.WireBytes,
			Content: HARContent{Size: e.BodyBytes, MimeType: e.Mime},
		},
		ServerIPAddress: hostOnly(e.RemoteAddr),
	}
	if he.Response.Content.MimeType == "" {
		he.Response.Content.MimeType = "x-unknown"
	}
	if e.Timing != nil {
		t := *e.Timing
		he.Timings = HARTimings{Blocked: t.Blocked, DNS: t.DNS, Connect: t.Connect, Send: t.Send, Wait: t.Wait, Receive: t.Receive, SSL: t.SSL}
		he.Time = t.Total()
	} else {
		d := e.DurationMS()
		if d < 0 {
			d = 0
		}
		he.Timings = HARTimings{Blocked: -1, DNS: -1, Connect: -1, Send: 0, Wait: d, Receive: 0, SSL: -1}
		he.Time = d
	}
	if e.ReqBody != nil {
		he.Request.BodySize = e.ReqBody.Size
		if opts.Bodies != HARBodiesNone {
			pd := &HARPostData{MimeType: mediaType(e.reqCT)}
			if b, err := r.Body(ctx, e.ID, PartRequest, false); err == nil && utf8.Valid(b.Data) && int64(len(b.Data)) <= opts.MaxBodyBytes {
				if spend(res, opts, int64(len(b.Data))) {
					pd.Text = string(b.Data)
				} else {
					pd.Comment = "body not included: the export's total body budget was spent"
				}
			} else {
				pd.Comment = "body not included"
				res.SkippedBodies++
			}
			if e.ReqBody.Note != "" {
				pd.Comment = strings.TrimPrefix(pd.Comment+"; "+e.ReqBody.Note, "; ")
			}
			he.Request.PostData = pd
		}
	}
	if opts.Bodies != HARBodiesNone && e.RespBody != nil && (e.RespBody.State == BodyStored || e.RespBody.State == BodyLazy) {
		r.harContent(ctx, e, opts, &he.Response.Content, res)
	}
	if e.WS != nil {
		msgs, _, _, _ := r.Messages(e.ID, 0, r.lim.WSFrames)
		for _, m := range msgs {
			typ := "receive"
			if m.Dir == "send" {
				typ = "send"
			}
			he.WSMessages = append(he.WSMessages, HARWSMessage{
				Type: typ, Time: float64(m.TS.UnixNano()) / 1e9, Opcode: max(m.Op, 1), Data: m.Data,
			})
		}
	}
	return he
}

func (r *Recorder) harContent(ctx context.Context, e *Entry, opts HAROptions, c *HARContent, res *HARResult) {
	if e.RespBody.Size > opts.MaxBodyBytes {
		c.Comment = fmt.Sprintf("body of %d bytes not included (over %d)", e.RespBody.Size, opts.MaxBodyBytes)
		res.SkippedBodies++
		return
	}
	if res.BodyBytes+e.RespBody.Size > opts.MaxTotalBodyBytes {
		c.Comment = "body not included: the export's total body budget was spent"
		res.OverBudget++
		return
	}
	b, err := r.Body(ctx, e.ID, PartResponse, opts.FetchMissing)
	if err != nil {
		c.Comment = "body not included: " + string(action.CodeOf(err))
		res.SkippedBodies++
		return
	}
	if int64(len(b.Data)) > opts.MaxBodyBytes {
		c.Comment = fmt.Sprintf("body of %d bytes not included (over %d)", len(b.Data), opts.MaxBodyBytes)
		res.SkippedBodies++
		return
	}
	c.Size = int64(len(b.Data))
	text := !b.Ref.Binary && utf8.Valid(b.Data)
	if (text || opts.Bodies == HARBodiesAll) && !spend(res, opts, int64(len(b.Data))) {
		c.Comment = "body not included: the export's total body budget was spent"
		return
	}
	switch {
	case text:
		c.Text = string(b.Data)
	case opts.Bodies == HARBodiesAll:
		c.Text, c.Encoding = base64.StdEncoding.EncodeToString(b.Data), "base64"
	default:
		c.Comment = "binary body not included (bodies=all includes it)"
		res.SkippedBodies++
	}
}

// spend takes n bytes from the export's body budget, or counts the body as
// left out when the budget cannot cover it.
func spend(res *HARResult, opts HAROptions, n int64) bool {
	if res.BodyBytes+n > opts.MaxTotalBodyBytes {
		res.OverBudget++
		return false
	}
	res.BodyBytes += n
	return true
}

func hostOnly(addr string) string {
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "[") {
		if i := strings.Index(addr, "]"); i > 0 {
			return addr[1:i]
		}
	}
	if i := strings.LastIndexByte(addr, ':'); i > 0 && strings.Count(addr, ":") == 1 {
		return addr[:i]
	}
	return addr
}

// ExportHAR writes a HAR of the entries matching f to a file inside an
// allowed directory and returns what it wrote.
func (r *Recorder) ExportHAR(ctx context.Context, f *Filter, opts HAROptions) (HARResult, error) {
	allowed := r.allowedDirs()
	p := opts.Path
	if p == "" {
		if r.cfg.ExportDir == "" {
			return HARResult{}, action.New(CodePathNotAllowed, "no export directory is configured for this session",
				"Pass path= inside one of: "+strings.Join(allowed, ", "))
		}
		name := r.cfg.Session
		if name == "" {
			name = "session"
		}
		p = filepath.Join(expandHome(r.cfg.ExportDir), fmt.Sprintf("%s-%s.har", safeName(name), r.now().UTC().Format("20060102T150405")))
	}
	switch opts.Bodies {
	case "", HARBodiesNone, HARBodiesText, HARBodiesAll:
	default:
		return HARResult{}, badFilter("bodies %q is not none, text or all", opts.Bodies)
	}
	if err := r.ensureExportDirFor(p); err != nil {
		return HARResult{}, err
	}
	final, err := resolveOutPath(p, allowed)
	if err != nil {
		return HARResult{}, err
	}
	pl := r.planHAR(f, opts)
	res := HARResult{Bodies: pl.opts.Bodies}
	n, _, err := writeAtomic(final, func(w io.Writer) error {
		bw := bufio.NewWriterSize(w, 64<<10)
		if err := r.writeHAR(ctx, bw, pl, &res); err != nil {
			return err
		}
		return bw.Flush()
	})
	if err != nil {
		return HARResult{}, exportErr(err, final)
	}
	finishResult(&res, len(pl.entries), len(pl.pages))
	res.Path, res.Bytes = final, n
	return res, nil
}

// WriteHAR streams a HAR of the entries matching f to w (opts.Path is ignored), with the same
// masking, redaction and body budget as ExportHAR. Use it to put a HAR inside another file,
// such as a trace archive.
func (r *Recorder) WriteHAR(ctx context.Context, w io.Writer, f *Filter, opts HAROptions) (HARResult, error) {
	switch opts.Bodies {
	case "", HARBodiesNone, HARBodiesText, HARBodiesAll:
	default:
		return HARResult{}, badFilter("bodies %q is not none, text or all", opts.Bodies)
	}
	pl := r.planHAR(f, opts)
	res := HARResult{Bodies: pl.opts.Bodies}
	if err := r.writeHAR(ctx, w, pl, &res); err != nil {
		return HARResult{}, err
	}
	finishResult(&res, len(pl.entries), len(pl.pages))
	return res, nil
}

func safeName(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			b[i] = '_'
		}
	}
	return string(b)
}
