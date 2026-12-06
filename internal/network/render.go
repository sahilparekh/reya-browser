package network

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Token budgets: a token is taken as 4 bytes of output.
const (
	DefaultListTokens   = 2000
	DefaultDetailTokens = 3000
	bytesPerToken       = 4
)

// HumanBytes formats a size: 412B, 14kB, 1.8MB.
func HumanBytes(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10) + "B"
	case n < 10_000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "kB"
	case n < 1_000_000:
		return strconv.FormatInt(n/1000, 10) + "kB"
	default:
		return strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64) + "MB"
	}
}

// displayURL strips the scheme and shortens a long query: app.test/a?b=…(+38).
func displayURL(u string) string {
	if _, rest, ok := strings.Cut(u, "://"); ok {
		u = rest
	}
	base, q, ok := strings.Cut(u, "?")
	if !ok {
		return u
	}
	if len(q) > 40 {
		cut := truncateUTF8(q, 40)
		return base + "?" + cut + "…(+" + strconv.Itoa(len(q)-len(cut)) + ")"
	}
	return base + "?" + q
}

func shortError(s string) string { return strings.TrimPrefix(s, "net::") }

// ListLine renders one summary as a list line.
func ListLine(s Summary) string {
	var b strings.Builder
	b.WriteString(s.ID)
	b.WriteByte(' ')
	b.WriteString(fmt.Sprintf("%-4s ", s.Method))
	switch {
	case s.State == StateFailed && s.Status == 0:
		b.WriteString(shortError(s.Error))
		if s.Error == "" {
			b.WriteString("failed")
		}
	case s.State == StateAborted && s.Status == 0:
		b.WriteString("aborted")
	case s.Status > 0:
		b.WriteString(strconv.Itoa(s.Status))
	default:
		b.WriteString("…  ")
	}
	b.WriteByte(' ')
	b.WriteString(fmt.Sprintf("%-8s ", s.Type))
	b.WriteString(displayURL(s.URL))
	switch {
	case s.WS != nil:
		state := "open"
		if !s.WS.Open {
			state = "closed"
		}
		fmt.Fprintf(&b, " ↑%d ↓%d frames %s", s.WS.Sent, s.WS.Received, state)
	case s.State == StatePending:
		b.WriteString(" pending")
	case s.State == StateFailed && s.Status > 0:
		b.WriteString(" " + shortError(s.Error))
	case s.State == StateDownload:
		b.WriteString(" download")
	case s.State == StateAborted && s.Status > 0:
		b.WriteString(" aborted")
	default:
		if s.Size > 0 {
			b.WriteString(" " + HumanBytes(s.Size))
		}
		if s.MS >= 0 {
			b.WriteString(" " + strconv.FormatInt(s.MS, 10) + "ms")
		}
		if s.State == StateRedirected {
			b.WriteString(" redirect")
		}
	}
	if s.Rule != "" {
		b.WriteString(" rule=" + s.Rule)
	}
	return b.String()
}

// RenderList renders a list as text within maxTokens (0 means the default).
// When lines must be dropped to fit, the oldest go and a note says how to
// page.
func RenderList(res ListResult, maxTokens int) string {
	if maxTokens <= 0 {
		maxTokens = DefaultListTokens
	}
	budget := maxTokens * bytesPerToken
	lines := make([]string, len(res.Entries))
	for i, s := range res.Entries {
		lines[i] = ListLine(s)
	}
	header := func(shown int, older string) string {
		h := fmt.Sprintf("# %d of %d", shown, res.Total)
		if res.Filter != "" {
			h += " · " + res.Filter
		}
		h += " · cursor " + res.Cursor
		if older != "" {
			h += " · older: before=" + older
		}
		if res.More {
			h += " · more: after=" + res.Cursor
		}
		return h
	}
	notes := ""
	for _, n := range res.Notes {
		notes += "# " + n + "\n"
	}
	older := res.Older
	start := 0
	size := func() int {
		n := len(header(len(lines)-start, older)) + 1 + len(notes)
		for _, l := range lines[start:] {
			n += len(l) + 1
		}
		return n
	}
	for start < len(lines) && size() > budget {
		start++
		older = res.Entries[start].Cursor
	}
	var b strings.Builder
	b.WriteString(header(len(lines)-start, older))
	b.WriteByte('\n')
	b.WriteString(notes)
	for _, l := range lines[start:] {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	out := b.String()
	if len(out) > budget {
		out = truncateUTF8(out, budget)
	}
	return out
}

// DetailOptions shape a single-request detail.
type DetailOptions struct {
	Body         string // none, request, response (default), both
	Headers      string // key (default), all, none
	Grep         string // only body lines matching (±1 line), at most 40 matches; /re/ for a regex
	Range        string // "start-end": a byte range of the body
	MaxTokens    int    // 0 means DefaultDetailTokens
	FetchMissing bool
}

// keyHeaders are shown by headers=key.
var keyHeaders = map[string]bool{
	"content-type": true, "content-length": true, "location": true, "cache-control": true, "set-cookie": true,
	"authorization": true, "cookie": true, "origin": true, "referer": true, "x-request-id": true,
}

func renderHeaders(hs []Header, mode string) string {
	var parts []string
	for _, h := range hs {
		name := strings.ToLower(h.Name)
		if strings.HasPrefix(name, ":") {
			continue // HTTP/2 pseudo-headers
		}
		if mode != "all" && !keyHeaders[name] {
			continue
		}
		v := h.Value
		if mode != "all" {
			switch name {
			case "cookie":
				v = cookieNames(v)
			case "set-cookie":
				v = setCookieSummary(v)
			}
		}
		parts = append(parts, name+": "+strings.ReplaceAll(v, "\n", " | "))
	}
	if mode != "all" {
		return strings.Join(parts, " · ")
	}
	return strings.Join(parts, "\n     ")
}

func cookieNames(v string) string {
	var names []string
	for _, p := range strings.Split(v, ";") {
		n, _, _ := strings.Cut(strings.TrimSpace(p), "=")
		if n != "" {
			names = append(names, n)
		}
	}
	return strings.Join(names, ", ")
}

func setCookieSummary(v string) string {
	var out []string
	for _, line := range strings.Split(v, "\n") {
		parts := strings.Split(line, ";")
		name, _, _ := strings.Cut(strings.TrimSpace(parts[0]), "=")
		var flags []string
		for _, a := range parts[1:] {
			k, _, _ := strings.Cut(strings.TrimSpace(a), "=")
			switch strings.ToLower(k) {
			case "httponly":
				flags = append(flags, "HttpOnly")
			case "secure":
				flags = append(flags, "Secure")
			case "samesite":
				flags = append(flags, strings.TrimSpace(a))
			}
		}
		s := name
		if len(flags) > 0 {
			s += " (" + strings.Join(flags, "; ") + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func fmtMS(v float64) string {
	if v < 0 {
		return "-"
	}
	return strconv.FormatInt(int64(v+0.5), 10)
}

// Detail renders one request as text: summary line, target and initiator,
// headers, bodies, timing and links.
func (r *Recorder) Detail(ctx context.Context, id string, o DetailOptions) (string, error) {
	e, err := r.Get(id)
	if err != nil {
		return "", err
	}
	if o.MaxTokens <= 0 {
		o.MaxTokens = DefaultDetailTokens
	}
	switch o.Body {
	case "":
		o.Body = PartResponse
	case "none", PartRequest, PartResponse, "both":
	default:
		return "", badFilter("body %q is not none, request, response or both", o.Body)
	}
	switch o.Headers {
	case "":
		o.Headers = "key"
	case "key", "all", "none":
	default:
		return "", badFilter("headers %q is not key, all or none", o.Headers)
	}
	var rng *[2]int
	if o.Range != "" {
		a, b, ok := strings.Cut(o.Range, "-")
		lo, err1 := strconv.Atoi(strings.TrimSpace(a))
		hi, err2 := strconv.Atoi(strings.TrimSpace(b))
		if !ok || err1 != nil || err2 != nil || lo < 0 || hi < lo {
			return "", badFilter("range %q is not start-end in bytes, such as 0-4000", o.Range)
		}
		rng = &[2]int{lo, hi}
	}
	var grep func(string) bool
	if o.Grep != "" {
		if len(o.Grep) >= 2 && strings.HasPrefix(o.Grep, "/") && strings.HasSuffix(o.Grep, "/") {
			re, err := regexp.Compile("(?i)" + o.Grep[1:len(o.Grep)-1])
			if err != nil {
				return "", badFilter("grep regex %s does not compile: %v", o.Grep, err)
			}
			grep = re.MatchString
		} else {
			q := strings.ToLower(o.Grep)
			grep = func(s string) bool { return strings.Contains(strings.ToLower(s), q) }
		}
	}

	var b strings.Builder
	status := "…"
	switch {
	case e.Status > 0:
		status = strings.TrimSpace(strconv.Itoa(e.Status) + " " + e.StatusText)
	case e.State == StateFailed:
		status = shortError(e.Error)
	case e.State == StateAborted:
		status = "aborted"
	}
	meta := []string{e.Type}
	if e.Protocol != "" {
		meta = append(meta, e.Protocol)
	}
	if d := e.DurationMS(); d >= 0 {
		meta = append(meta, fmtMS(d)+"ms")
	} else {
		meta = append(meta, e.State)
	}
	if e.BodyBytes > 0 || e.WireBytes > 0 {
		meta = append(meta, fmt.Sprintf("%s, %s on wire", HumanBytes(e.BodyBytes), HumanBytes(e.WireBytes)))
	}
	fmt.Fprintf(&b, "%s %s %s → %s (%s)\n", e.ID, e.Method, e.URL, status, strings.Join(meta, " · "))
	frame := "main"
	if !e.Navigation && e.Target != "page" {
		frame = e.Target
	}
	init := e.Initiator.Type
	if e.Initiator.URL != "" {
		init += fmt.Sprintf(" %s:%d:%d", e.Initiator.URL, e.Initiator.Line, e.Initiator.Col)
	}
	if e.Initiator.RequestRef != "" {
		init += " for " + e.Initiator.RequestRef
	}
	if e.Initiator.Type == "script" && len(e.Initiator.Stack) == 0 {
		init += " (stack needs debug mode)"
	}
	fmt.Fprintf(&b, "target: %s %s · frame %s · initiator: %s\n", e.Target, e.Tab, frame, init)
	switch e.State {
	case StateAborted:
		b.WriteString("aborted (not a failure): " + e.Error + "\n")
	case StateDownload:
		b.WriteString("download: the browser saved the response instead of rendering it\n")
	}
	if e.State == StateFailed {
		fail := "error: " + e.Error
		if e.Canceled {
			fail += " · canceled"
		}
		if e.Blocked != "" {
			fail += " · blocked: " + e.Blocked
		}
		if e.CORS != "" {
			fail += " · cors: " + e.CORS
		}
		b.WriteString(fail + "\n")
	}
	if o.Headers != "none" {
		if h := renderHeaders(e.ReqHeaders, o.Headers); h != "" {
			b.WriteString("req  " + h + "\n")
		}
	}
	tail := &strings.Builder{}
	if o.Headers != "none" {
		if h := renderHeaders(e.RespHeaders, o.Headers); h != "" {
			tail.WriteString("resp " + h + "\n")
		}
	}
	if t := e.Timing; t != nil {
		fmt.Fprintf(tail, "timing ms: queue %s · dns %s · connect %s · tls %s · send %s · wait %s · receive %s\n",
			fmtMS(t.Blocked), fmtMS(t.DNS), fmtMS(t.Connect), fmtMS(t.SSL), fmtMS(t.Send), fmtMS(t.Wait), fmtMS(t.Receive))
	}
	redirects := "none"
	switch {
	case e.RedirectedFrom != "" && e.RedirectedTo != "":
		redirects = "from " + e.RedirectedFrom + " · to " + e.RedirectedTo
	case e.RedirectedFrom != "":
		redirects = "from " + e.RedirectedFrom
	case e.RedirectedTo != "":
		redirects = "to " + e.RedirectedTo
	}
	cache := e.Cache
	if cache == "" {
		cache = "network"
	}
	fmt.Fprintf(tail, "redirects: %s · cache: %s", redirects, cache)
	if e.RemoteAddr != "" {
		fmt.Fprintf(tail, " · remote %s", e.RemoteAddr)
	}
	if e.Rule != "" {
		fmt.Fprintf(tail, " · rule %s", e.Rule)
	}
	if e.Redactions > 0 {
		fmt.Fprintf(tail, " · %d values redacted", e.Redactions)
	}
	tail.WriteByte('\n')
	if e.WS != nil {
		state := "open"
		if !e.WS.Open {
			state = "closed"
		}
		fmt.Fprintf(tail, "messages: ↑%d ↓%d · %s", e.WS.Sent, e.WS.Received, state)
		if e.WS.Dropped > 0 {
			fmt.Fprintf(tail, " · %d dropped (oldest)", e.WS.Dropped)
		}
		if e.WS.Error != "" {
			fmt.Fprintf(tail, " · error: %s", e.WS.Error)
		}
		tail.WriteByte('\n')
	}

	budget := o.MaxTokens*bytesPerToken - b.Len() - tail.Len()
	parts := []string{}
	switch o.Body {
	case PartRequest, PartResponse:
		parts = []string{o.Body}
	case "both":
		parts = []string{PartRequest, PartResponse}
	}
	for i, part := range parts {
		share := budget / (len(parts) - i)
		before := b.Len()
		r.renderBody(ctx, &b, &e, part, o, rng, grep, max(share, 200))
		budget -= b.Len() - before
	}
	b.WriteString(tail.String())
	out := b.String()
	if lim := o.MaxTokens * bytesPerToken; len(out) > lim {
		out = truncateUTF8(out, lim)
	}
	return out, nil
}

func bodyKind(mime string, binary bool) string {
	mt := mediaType(mime)
	switch {
	case binary:
		return "binary " + mt
	case isJSONType(mt):
		return "json"
	case mt == "":
		return "text"
	case strings.HasPrefix(mt, "text/"):
		return strings.TrimPrefix(mt, "text/")
	}
	return mt
}

func (r *Recorder) renderBody(ctx context.Context, b *strings.Builder, e *Entry, part string, o DetailOptions,
	rng *[2]int, grep func(string) bool, budget int) {
	label := "resp body"
	ref := e.RespBody
	if part == PartRequest {
		label, ref = "req body", e.ReqBody
	}
	if ref == nil || ref.State == BodyEmpty {
		if part == PartResponse || e.ReqBody != nil {
			b.WriteString(label + ": none\n")
		}
		return
	}
	data, err := r.Body(ctx, e.ID, part, o.FetchMissing)
	if err != nil {
		reason := err.Error()
		if ae, ok := errors.AsType[*action.Error](err); ok {
			reason = ae.Message
			if ae.Hint != "" {
				reason += "; " + ae.Hint
			}
		}
		b.WriteString(label + ": <" + reason + ">\n")
		return
	}
	kind := bodyKind(data.Ref.Mime, data.Ref.Binary)
	if data.Ref.Mime == "" {
		kind = bodyKind(e.Mime, data.Ref.Binary)
	}
	if data.Ref.Binary {
		// Described by type and size alone: a digest would be computed from bytes no masking
		// could read, and would let a guess of what they hold be tested.
		fmt.Fprintf(b, "%s: <%s %s; use save_to>\n", label, kind, HumanBytes(int64(len(data.Data))))
		return
	}
	text := data.Data
	if rng != nil {
		lo, hi := min(rng[0], len(text)), min(rng[1], len(text))
		text = text[lo:hi]
		label += fmt.Sprintf(" [%d-%d of %d]", lo, hi, len(data.Data))
	} else if kind == "json" && grep == nil {
		var cb bytes.Buffer
		if json.Compact(&cb, text) == nil {
			text = cb.Bytes()
		}
	}
	note := ""
	if data.Ref.Note != "" {
		note = " · " + data.Ref.Note
	}
	head := fmt.Sprintf("%s (%s %s%s): ", label, kind, HumanBytes(int64(len(data.Data))), note)
	if grep != nil {
		b.WriteString(head + "grep\n")
		b.WriteString(grepLines(string(text), grep, max(budget-len(head), 100)))
		return
	}
	s := string(text)
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	room := budget - len(head) - 80
	if room < 40 {
		room = 40
	}
	if len(s) > room {
		cut := truncateUTF8(s, room)
		fmt.Fprintf(b, "%s%s… <truncated at %s of %s chars; use range= or save_to=>\n", head, cut,
			commaInt(utf8.RuneCountInString(cut)), commaInt(utf8.RuneCountInString(s)))
		return
	}
	b.WriteString(head + s + "\n")
}

// grepLines returns the lines matching, with one line of context around
// each, at most 40 matches, within budget bytes.
func grepLines(s string, match func(string) bool, budget int) string {
	lines := strings.Split(s, "\n")
	keep := make([]bool, len(lines))
	matches := 0
	for i, l := range lines {
		if matches == 40 {
			break
		}
		if match(l) {
			matches++
			for j := max(0, i-1); j <= min(len(lines)-1, i+1); j++ {
				keep[j] = true
			}
		}
	}
	var b strings.Builder
	last := -2
	for i, l := range lines {
		if !keep[i] {
			continue
		}
		if last >= 0 && i != last+1 {
			b.WriteString("  --\n")
		}
		if len(l) > 400 {
			l = truncateUTF8(l, 400) + "…"
		}
		line := fmt.Sprintf("  %d: %s\n", i+1, l)
		if b.Len()+len(line) > budget {
			b.WriteString("  … <more matches; narrow grep= or use range=>\n")
			break
		}
		b.WriteString(line)
		last = i
	}
	if matches == 0 {
		return "  (no lines match)\n"
	}
	return b.String()
}

func commaInt(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
