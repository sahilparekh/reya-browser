package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Result is the envelope every tool returns. REST and `--json` output are exactly its JSON form;
// MCP and the CLI show its text rendering (see [Render]).
type Result struct {
	OK      bool   `json:"ok"`
	Session string `json:"session,omitempty"`
	Tab     string `json:"tab,omitempty"`
	URL     string `json:"url,omitempty"`
	Title   string `json:"title,omitempty"`
	// Changed reports whether the action changed the page.
	Changed bool `json:"changed"`
	// Cursor is the event sequence number the caller has now seen; pass it to `events` as since.
	Cursor uint64 `json:"cursor,omitempty"`
	// Notices are events since the caller's previous call, in order.
	Notices []Notice `json:"notices,omitempty"`
	// Snapshot is the page observation returned with the result, if any.
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Data is tool-specific structured output.
	Data any `json:"data,omitempty"`
	// Text, when set, replaces Data in the text rendering with a compact pre-rendered form
	// (for example one line per network request). Some tools (read, network, console, events)
	// return their content only here, so the JSON envelope carries it too.
	Text string `json:"text,omitempty"`
	// Artifacts are files the call produced (downloads, HAR, screenshots, exports).
	Artifacts []Artifact `json:"artifacts,omitempty"`
	// Image is inline image content: an MCP image content block, and in the HTTP API's JSON an
	// "image" member ({"mime", "data" in base64}) added by [AppendImageJSON] after the masking
	// pass (pixels are made safe by the tool that took them; base64 text must not be rewritten).
	Image *Image `json:"-"`
	// Error is set when OK is false.
	Error *action.Error `json:"error,omitempty"`
	// Stamp is set by the layer that made the result, for the layer that renders it: the count
	// of the service's clock of known values when the call began (zero when none was read). A
	// result is rendered only while that count still stands.
	Stamp uint64 `json:"-"`
}

// IsError reports whether the result is a failure (MCP isError).
func (r *Result) IsError() bool { return r == nil || !r.OK || r.Error != nil }

// Notice is a one-line event report riding on a result.
type Notice struct {
	// Seq is the event's sequence number in the session's event log.
	Seq  uint64 `json:"seq,omitempty"`
	Type string `json:"type"`
	Tab  string `json:"tab,omitempty"`
	Text string `json:"text"`
}

// Snapshot is a page observation.
type Snapshot struct {
	// Kind is "interactive" or "full" from the snapshot tool, and "full" or "diff" in the
	// observation after an action.
	Kind      string `json:"kind"`
	Refs      int    `json:"refs"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

// Artifact is a file produced by a call, at Path on the service's machine. URI is reserved for an
// MCP resource link; no call sets it yet.
type Artifact struct {
	Kind  string `json:"kind"`
	ID    string `json:"id,omitempty"`
	Path  string `json:"path,omitempty"`
	URI   string `json:"uri,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	MIME  string `json:"mime,omitempty"`
}

// Image is inline image content.
type Image struct {
	MIME string `json:"mime"`
	Data []byte `json:"data"`
}

// AppendImageJSON adds img to a rendered JSON envelope (body, a JSON object) as its "image"
// member. A body that is not an object, or a nil or empty image, is returned unchanged.
func AppendImageJSON(body string, img *Image) string {
	if img == nil || len(img.Data) == 0 {
		return body
	}
	t := strings.TrimRight(body, " \t\r\n")
	if !strings.HasPrefix(t, "{") || !strings.HasSuffix(t, "}") {
		return body
	}
	b, err := json.Marshal(img)
	if err != nil {
		return body
	}
	head := strings.TrimRight(t[:len(t)-1], " \t\r\n")
	sep := ","
	if strings.HasSuffix(head, "{") {
		sep = ""
	}
	return head + sep + `"image":` + string(b) + "}"
}

// Mode selects a rendering.
type Mode int

const (
	// ModeText is the compact text agents read.
	ModeText Mode = iota
	// ModeJSON is the JSON envelope.
	ModeJSON
)

// MaxNotices is the number of notices rendered in text mode; the rest collapse into one line that
// says how to read them with `events`.
const MaxNotices = 8

// urgentNotices are kept in view when notices must be collapsed, because the agent has to react
// to them.
var urgentNotices = map[string]bool{
	"hitl.paused": true, "hitl.takeover": true, "session.paused": true, "session.resumed": true, "secret.provided": true, "captcha.suspected": true,
	"stealth.bot_wall": true, "stealth.login_wall": true,
	"dialog.opened": true, "fedcm.shown": true, "filechooser.opened": true,
	"auth.challenge": true, "secret.refused": true, "secret.requested": true,
	"session.crashed": true, "session.created": true, "download.failed": true,
	"events.dropped": true, "service.outdated": true, "truncated": true,
}

// Render renders a result. Text mode is the compact form agents read; JSON mode is the envelope.
func Render(r *Result, mode Mode) string {
	if r == nil {
		r = ErrorResult(action.New(CodeInternal, "no result", ""))
	}
	if mode == ModeJSON {
		b, err := json.Marshal(r)
		if err != nil {
			b, _ = json.Marshal(ErrorResult(action.Wrap(err, CodeInternal, "result could not be encoded", "")))
		}
		return string(b)
	}
	return renderText(r)
}

// Field length caps for text mode. Page-controlled values (dialog messages, URLs, file names)
// can be arbitrarily long; the JSON envelope keeps them whole.
const (
	maxShortField  = 200  // ids, codes, types, tabs, sessions
	maxURLField    = 500  // URLs, paths, URIs
	maxProseField  = 1000 // messages, hints, notice text
	maxTitleField  = 300
	ellipsis       = "…"
	reservedIndent = " "
)

func renderText(r *Result) string {
	var b strings.Builder
	line := func(s string) {
		b.WriteString(s)
		b.WriteByte('\n')
	}
	if r.Error != nil || !r.OK {
		e := r.Error
		if e == nil {
			e = action.New(CodeInternal, "the call failed", "")
		}
		s := fmt.Sprintf("error %s: %s", oneLine(string(e.Code), maxShortField), oneLine(e.Message, maxProseField))
		if e.Hint != "" {
			s += " — hint: " + oneLine(e.Hint, maxProseField)
		}
		line(s)
		if loc := location(r); loc != "" {
			line("at " + loc)
		}
	} else {
		parts := []string{"ok"}
		if loc := location(r); loc != "" {
			parts = append(parts, loc)
		}
		if r.Changed {
			parts = append(parts, "changed")
		}
		if r.Cursor > 0 {
			parts = append(parts, "cursor "+strconv.FormatUint(r.Cursor, 10))
		}
		line(strings.Join(parts, " · "))
	}
	shown, hidden := CollapseNotices(r.Notices, MaxNotices)
	for _, n := range shown {
		line("! " + oneLine(n.Type, maxShortField) + ": " + oneLine(n.Text, maxProseField))
	}
	if len(hidden) > 0 {
		line(moreNotices(hidden))
	}
	for _, a := range r.Artifacts {
		line(renderArtifact(a))
	}
	switch {
	case r.Text != "":
		line(block(r.Text))
	case r.Data != nil:
		if d := compactJSON(r.Data); d != "" && d != "null" && d != "{}" {
			line(block(d))
		}
	}
	if s := r.Snapshot; s != nil {
		head := fmt.Sprintf("snapshot %s (%d refs", oneLine(s.Kind, maxShortField), s.Refs)
		if s.Truncated {
			head += ", truncated"
		}
		line(head + "):")
		if s.Text != "" {
			line(block(s.Text))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// compactJSON encodes v without HTML escaping (so & < > stay readable). It returns "" on error.
func compactJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

// oneLine makes a value safe to embed in a single rendered line: line breaks (CR, LF, U+2028,
// U+2029) and other control characters become visible escapes such as \n, and the value is cut
// to max runes. Page-controlled text therefore can never start a line of its own.
func oneLine(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= max {
			b.WriteString(ellipsis)
			break
		}
		n++
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\u2028' || r == '\u2029' || r == '\u0085':
			fmt.Fprintf(&b, `\u%04x`, r)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// block prepares a multi-line body (snapshot text, pre-rendered tool output). Lines stay as they
// are, except that line separators other than LF are escaped, and a line that would look like a
// line of the envelope itself (a notice, an error, the status line) is shifted right by one space.
// Only the envelope's own lines start with those markers in column 0.
func block(s string) string {
	s = strings.TrimRight(s, "\n")
	s = strings.NewReplacer("\r", `\r`, "\u2028", `\u2028`, "\u2029", `\u2029`, "\u0085", `\u0085`).Replace(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if looksLikeEnvelope(l) {
			lines[i] = reservedIndent + l
		}
	}
	return strings.Join(lines, "\n")
}

// envelopePrefixes are how the envelope's own lines start.
var envelopePrefixes = []string{"!", "error ", "ok", "at ", "snapshot "}

func looksLikeEnvelope(l string) bool {
	for _, p := range envelopePrefixes {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

// location renders `session/tab · url · "title"`.
func location(r *Result) string {
	var parts []string
	session, tab := oneLine(r.Session, maxShortField), oneLine(r.Tab, maxShortField)
	switch {
	case session != "" && tab != "":
		parts = append(parts, session+"/"+tab)
	case session != "":
		parts = append(parts, session)
	case tab != "":
		parts = append(parts, tab)
	}
	if r.URL != "" {
		parts = append(parts, oneLine(r.URL, maxURLField))
	}
	if r.Title != "" {
		parts = append(parts, strconv.Quote(truncateRunes(r.Title, maxTitleField)))
	}
	return strings.Join(parts, " · ")
}

func truncateRunes(s string, max int) string {
	n := 0
	for i := range s {
		if n == max {
			return s[:i] + ellipsis
		}
		n++
	}
	return s
}

// CollapseNotices picks at most limit notices to show, keeping their original order. When there are
// too many, urgent notices (pauses, dialogs, crashes …) are kept first, then the earliest others.
func CollapseNotices(all []Notice, limit int) (shown, hidden []Notice) {
	if len(all) <= limit {
		return all, nil
	}
	keep := make([]bool, len(all))
	n := 0
	for pass := 0; pass < 2 && n < limit; pass++ {
		for i, x := range all {
			if n == limit {
				break
			}
			if !keep[i] && (pass == 1 || urgentNotices[x.Type]) {
				keep[i] = true
				n++
			}
		}
	}
	for i, x := range all {
		if keep[i] {
			shown = append(shown, x)
		} else {
			hidden = append(hidden, x)
		}
	}
	return shown, hidden
}

// moreNotices renders the collapse line. The cursor is just before the earliest hidden notice, so
// `events({since})` returns every notice that was not shown.
func moreNotices(hidden []Notice) string {
	var first uint64
	for _, n := range hidden {
		if n.Seq > 0 && (first == 0 || n.Seq < first) {
			first = n.Seq
		}
	}
	if first == 0 {
		return fmt.Sprintf("! +%d more notices — events()", len(hidden))
	}
	return fmt.Sprintf("! +%d more notices — events({since:%d})", len(hidden), first-1)
}

func renderArtifact(a Artifact) string {
	parts := []string{oneLine(a.Kind, maxShortField)}
	if a.ID != "" {
		parts = append(parts, oneLine(a.ID, maxShortField))
	}
	if a.Bytes > 0 {
		parts = append(parts, humanBytes(a.Bytes))
	}
	s := strings.Join(parts, " ")
	if a.Path != "" {
		s += " → " + oneLine(a.Path, maxURLField)
	}
	if a.URI != "" {
		s += " (" + oneLine(a.URI, maxURLField) + ")"
	}
	return s
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return strconv.FormatInt(n, 10) + " B"
	case n < 1024*1024:
		return strconv.FormatFloat(float64(n)/1024, 'f', 1, 64) + " KB"
	default:
		return strconv.FormatFloat(float64(n)/(1024*1024), 'f', 1, 64) + " MB"
	}
}
