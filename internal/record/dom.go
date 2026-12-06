package record

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// DOM recording: what the session's tabs showed, as rrweb events, beside the action log.
//
// Batches arrive from the browser side (package domrec) and are stored as JSON lines in
// gzip-compressed chunk files, dom/<first seq>.jsonl.gz, each line one batch of one tab:
//
//	{"seq":12,"ts":"2026-12-05T10:00:01.5Z","tab":"t1","doc":"k3j9x0","events":[…rrweb events…]}
//
// A line whose tab is "*" belongs to every tab (a private pause). Markers are rrweb custom events
// (type 5) with tags of their own: reya.action (an agent command), reya.gap (nothing recorded
// during a private pause), reya.dropped (events dropped: over the rate, too large, or the page
// dropped them), reya.limit (the session's DOM recording reached its size limit) and
// reya.withheld (a batch that could not be checked for secret values).
//
// Every string of a batch goes through the masker, and the line once more as bytes, before it is
// written; before that, the joined text of every element is checked against a mirror of the tab's
// document, so a value the page splits across elements is hidden too (see domMirror), and
// resource hints a replay would act on are taken out; every line is masked again when it is read or exported. A batch the masker leaves
// unreadable is replaced by a reya.withheld marker. Writes are bounded twice: a token bucket of
// raw bytes per second for the whole session, and a cap on the compressed bytes per session.
// After a drop, a tab's batches are dropped until its next full snapshot, so what is kept always
// replays from a snapshot.

// DOM marker tags.
const (
	DOMTagAction   = "reya.action"
	DOMTagGap      = "reya.gap"
	DOMTagDropped  = "reya.dropped"
	DOMTagLimit    = "reya.limit"
	DOMTagWithheld = "reya.withheld"
)

// Events about DOM recording published on the bus.
const (
	// EventDOMStarted and EventDOMStopped: a session's DOM recording started or stopped.
	EventDOMStarted = "record.started"
	EventDOMStopped = "record.stopped"
	// EventDOMDropped: events were dropped (rate, size, or by the page); at most once per episode.
	EventDOMDropped = "record.dropped"
)

// AllTabs is the tab of a line that belongs to every tab.
const AllTabs = "*"

// Defaults of the DOM limits.
const (
	defaultDOMRate  = 256 << 10
	defaultDOMBytes = 256 << 20
	domChunkBytes   = 8 << 20
	maxDOMLine      = 32 << 20
	domDropQuiet    = 10 * time.Second
)

// DOMBatch is one batch of a tab's events to store.
type DOMBatch struct {
	Tab string
	// Doc identifies the document that sent it.
	Doc string
	At  time.Time
	// Events is the JSON array of rrweb events, as the page sent it.
	Events json.RawMessage
	// Lost counts the events the page dropped before this batch.
	Lost int
	// TooLarge says the page stopped recording its document because a full snapshot of it is
	// larger than the largest batch.
	TooLarge bool
}

// DOMResult says what became of a batch.
type DOMResult int

// DOM results.
const (
	// DOMStored: written.
	DOMStored DOMResult = iota
	// DOMDropped: dropped (over the rate, or waiting for a full snapshot after a drop); the tab
	// should be asked for a full snapshot once the rate allows.
	DOMDropped
	// DOMLimited: the session's DOM recording reached its size limit; nothing more is stored.
	DOMLimited
	// DOMWithheld: the batch could not be checked for secret values and was replaced by a marker.
	DOMWithheld
	// DOMClosed: the session's recording is closed.
	DOMClosed
)

// DOMMeta is the DOM recording's part of meta.json.
type DOMMeta struct {
	Batches int64    `json:"batches"`
	Events  int64    `json:"events"`
	Bytes   int64    `json:"bytes"`
	Dropped int64    `json:"dropped,omitempty"`
	Limited bool     `json:"limited,omitempty"`
	Tabs    []string `json:"tabs,omitempty"`
}

// domStream is the open DOM recording of one session. Guarded by its sessionLog's mu.
type domStream struct {
	f      *os.File
	zw     *gzip.Writer
	cw     *countWriter
	base   int64 // compressed bytes of the closed chunks
	seq    int64
	tokens float64
	last   time.Time
	tabs   map[string]*domTab
	meta   DOMMeta
	closed bool
	// lastDrop is when record.dropped was last published.
	lastDrop time.Time
	// resync makes a tab first seen after ResyncDOM wait for a full snapshot too.
	resync bool
}

type domTab struct {
	needFull bool       // dropped something: keep dropping until a full snapshot
	text     *domMirror // the document as recorded, to mask text split across elements
}

func (d *domStream) tab(name string) *domTab {
	t := d.tabs[name]
	if t == nil {
		t = &domTab{needFull: d.resync}
		d.tabs[name] = t
		if name != AllTabs {
			d.meta.Tabs = append(d.meta.Tabs, name)
		}
	}
	return t
}

func (s *Store) domRate() float64 {
	if s.o.DOMRate > 0 {
		return float64(s.o.DOMRate)
	}
	return defaultDOMRate
}

func (s *Store) domBurst() float64 {
	if s.o.DOMBurst > 0 {
		return float64(s.o.DOMBurst)
	}
	return max(16*s.domRate(), 4<<20)
}

func (s *Store) domMax() int64 {
	if s.o.DOMMaxBytes > 0 {
		return s.o.DOMMaxBytes
	}
	return defaultDOMBytes
}

// domOf returns the session's DOM stream, opening it on first use. l.mu is held.
func (s *Store) domOf(l *sessionLog) (*domStream, error) {
	if l.dom != nil {
		return l.dom, nil
	}
	if err := os.MkdirAll(filepath.Join(l.dir, "dom"), 0o700); err != nil {
		return nil, err
	}
	d := &domStream{tokens: s.domBurst(), last: s.o.Now(), tabs: map[string]*domTab{}}
	l.dom = d
	return d, nil
}

// rotate closes the current chunk (if any) and opens the next one, named by the next sequence
// number.
func (d *domStream) rotate(dir string) error {
	if err := d.closeChunk(); err != nil {
		return err
	}
	name := filepath.Join(dir, "dom", fmt.Sprintf("%012d.jsonl.gz", d.seq+1))
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	d.f, d.cw = f, &countWriter{w: f}
	d.zw, _ = gzip.NewWriterLevel(d.cw, gzip.BestSpeed)
	return nil
}

func (d *domStream) closeChunk() error {
	if d.f == nil {
		return nil
	}
	err := d.zw.Close()
	if cerr := d.f.Close(); err == nil {
		err = cerr
	}
	d.base += d.cw.n
	d.f, d.zw, d.cw = nil, nil, nil
	return err
}

func (d *domStream) bytes() int64 {
	n := d.base
	if d.cw != nil {
		n += d.cw.n
	}
	return n
}

// AppendDOM stores one batch of a tab's rrweb events in the session's recording.
func (s *Store) AppendDOM(ref SessionRef, b DOMBatch) (DOMResult, error) {
	if b.Tab == "" || b.Tab == AllTabs {
		return DOMClosed, errors.New("record: a DOM batch needs its tab")
	}
	l, err := s.open(ref)
	if err != nil {
		return DOMClosed, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return DOMClosed, action.New(CodeUnavailable, "the session's recording has ended", "")
	}
	d, err := s.domOf(l)
	if err != nil {
		return DOMClosed, err
	}
	if d.closed || d.meta.Limited {
		return DOMLimited, nil
	}
	if l.domResync.Swap(false) {
		for _, t := range d.tabs {
			t.needFull = true
		}
		d.resync = true
	}
	if b.At.IsZero() {
		b.At = s.o.Now()
	}
	t := d.tab(b.Tab)
	now := s.o.Now()
	d.tokens = min(s.domBurst(), d.tokens+now.Sub(d.last).Seconds()*s.domRate())
	d.last = now
	size := float64(len(b.Events))

	full := hasFullSnapshot(b.Events)
	switch {
	case b.TooLarge:
		// The page gave up on its document: a snapshot of it alone is over the largest batch.
		t.needFull = false
		s.dropped(ref, l, d, t, b, "too large", max(b.Lost, 1))
	case b.Lost > 0:
		// The page dropped events before this batch (over its own rate, or too large).
		s.dropped(ref, l, d, t, b, "page", b.Lost)
	}
	reason := ""
	switch {
	case size > d.tokens || len(b.Events) > maxDOMLine:
		reason = "rate"
	case t.needFull && !full:
		reason = "resync"
	}
	if reason != "" {
		s.dropped(ref, l, d, t, b, reason, countEvents(b.Events))
		return DOMDropped, nil
	}
	if full {
		t.needFull = false
	}
	d.tokens -= size
	line, ok := s.domLine(d, t, b)
	res := DOMStored
	if !ok {
		line = s.markerLine(d, b.Tab, b.At, DOMTagWithheld, map[string]any{"why": "the batch could not be checked for secret values"})
		res = DOMWithheld
		t.needFull = true
	}
	if err := s.writeDOM(l, d, line); err != nil {
		return DOMClosed, err
	}
	if res == DOMStored {
		d.meta.Batches++
		d.meta.Events += int64(countEvents(b.Events))
	}
	if d.bytes() >= s.domMax() {
		s.limitDOM(ref, l, d, b.At)
		return DOMLimited, nil
	}
	return res, nil
}

// dropped counts n dropped events of a tab; the first drop of an episode is marked in the stream
// and published (at most once per domDropQuiet). From now on the tab's batches are dropped until
// one holds a full snapshot. l.mu is held.
func (s *Store) dropped(ref SessionRef, l *sessionLog, d *domStream, t *domTab, b DOMBatch, reason string, n int) {
	d.meta.Dropped += int64(n)
	if t.needFull {
		return
	}
	t.needFull = true
	s.writeDOMMarker(l, d, b.Tab, b.At, DOMTagDropped, map[string]any{"reason": reason, "events": n})
	if now := s.o.Now(); now.Sub(d.lastDrop) >= domDropQuiet {
		d.lastDrop = now
		s.publishOperator(ref.ID, b.Tab, EventDOMDropped, map[string]any{"kind": "dom", "reason": reason, "events": n})
	}
}

// limitDOM ends a session's DOM recording at its size limit. l.mu is held.
func (s *Store) limitDOM(ref SessionRef, l *sessionLog, d *domStream, at time.Time) {
	s.writeDOMMarker(l, d, AllTabs, at, DOMTagLimit, map[string]any{"bytes": d.bytes(), "limit": s.domMax()})
	d.meta.Limited = true
	_ = d.closeChunk()
	d.closed = true
	for _, t := range d.tabs {
		t.text = nil
	}
	d.meta.Bytes = d.bytes()
	l.meta.DOM = cloneDOMMeta(d.meta)
	_ = writeJSONFile(filepath.Join(l.dir, "meta.json"), l.meta)
	s.publishOperator(ref.ID, "", EventLimit, map[string]any{"kind": "dom", "bytes": d.bytes(), "limit": s.domMax()})
}

// publishOperator publishes an event about the DOM recording for the operator only: like the
// recording itself, it is never shown to agents (their readers and webhooks leave out private
// events).
func (s *Store) publishOperator(session, tab, typ string, data any) {
	if s.o.Bus == nil {
		return
	}
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	s.o.Bus.Publish(events.Event{Session: session, Tab: tab, Type: typ, Data: b, Private: true})
}

// ResyncDOM has every tab of a session's DOM recording wait for a full snapshot: what arrives
// next without one is dropped. It takes no lock a write holds and makes no call, so it may run
// under the session's own lock (at the start of a private pause).
func (s *Store) ResyncDOM(id string) {
	s.mu.Lock()
	l := s.logs[id]
	s.mu.Unlock()
	if l != nil {
		l.domResync.Store(true)
	}
}

// MarkDOM adds a marker to a session's DOM recording, if it has one: tab "" or AllTabs marks
// every tab. Markers do not count against the rate.
func (s *Store) MarkDOM(id, tab string, at time.Time, tag string, payload map[string]any) {
	s.mu.Lock()
	l := s.logs[id]
	s.mu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended || l.dom == nil || l.dom.closed {
		return
	}
	if tab == "" {
		tab = AllTabs
	}
	if at.IsZero() {
		at = s.o.Now()
	}
	s.writeDOMMarker(l, l.dom, tab, at, tag, payload)
	if tag == DOMTagGap {
		// What a tab sends after a private pause starts from a fresh snapshot.
		for _, t := range l.dom.tabs {
			t.needFull = true
		}
	}
}

// markAction adds an agent command's marker to its tab's DOM track. l.mu is held.
func (s *Store) markAction(l *sessionLog, e *Entry) {
	if l.dom == nil || l.dom.closed || e.Tab == "" || e.Private || l.ended {
		return
	}
	p := map[string]any{"id": e.ID, "tool": e.Tool, "ok": e.OK}
	if e.Action != "" {
		p["action"] = e.Action
	}
	if len(e.Targets) > 0 && e.Targets[0].Desc != "" {
		p["target"] = clipRunes(e.Targets[0].Desc, 120)
	}
	s.writeDOMMarker(l, l.dom, e.Tab, e.TS.Add(time.Duration(e.MS)*time.Millisecond), DOMTagAction, p)
}

func (s *Store) writeDOMMarker(l *sessionLog, d *domStream, tab string, at time.Time, tag string, payload map[string]any) {
	_ = s.writeDOM(l, d, s.markerLine(d, tab, at, tag, payload))
}

// markerLine is a line holding one rrweb custom event.
func (s *Store) markerLine(d *domStream, tab string, at time.Time, tag string, payload map[string]any) []byte {
	d.seq++
	ev := []map[string]any{{"type": 5, "timestamp": at.UnixMilli(), "data": map[string]any{"tag": tag, "payload": payload}}}
	evs, _ := marshal(ev)
	dl := domLine{Seq: d.seq, TS: at.UTC(), Tab: s.maskString(tab), Events: s.maskTree(evs)}
	if out, ok := s.maskDOMLine(dl); ok {
		return out
	}
	line, _ := marshal(dl)
	return line
}

// maskDOMLine encodes a line and masks it once more as bytes (see maskLine). The store's own
// fields, the sequence number and the time, are set aside while it is masked and put back
// afterwards: a run of digits in the time that happens to be a piece of a typed secret (its last
// four characters "9931" in the fraction of a second) would otherwise become a label, and the
// line would no longer decode when it is read back: the batch would be missing from the
// recording for good. False when the masked line is not a line any more.
func (s *Store) maskDOMLine(l domLine) ([]byte, bool) {
	seq, ts := l.Seq, l.TS
	l.Seq, l.TS = 0, time.Time{}
	b, err := marshal(l)
	if err != nil {
		return nil, false
	}
	out, ok := s.maskLine(b)
	if !ok {
		return nil, false
	}
	var m domLine
	if json.Unmarshal(out, &m) != nil || m.Seq != 0 || !m.TS.IsZero() {
		return nil, false
	}
	m.Seq, m.TS = seq, ts
	if out, err = marshal(m); err != nil {
		return nil, false
	}
	return out, true
}

// wholeLabel reports whether a masked number became one label as a whole.
func wholeLabel(m string) bool {
	return strings.HasPrefix(m, "[") && strings.HasSuffix(m, "]") && strings.Count(m, "[") == 1
}

// maskLine masks a line once more as bytes, after every string of it was masked. A change that
// only falls inside numbers (see maskValue) is not one: the line is kept as it is. False when
// the masked line is not valid JSON for another reason.
func (s *Store) maskLine(line []byte) ([]byte, bool) {
	if s.o.Masker == nil {
		return line, true
	}
	out := s.o.Masker.MaskBytes(line)
	if bytes.Equal(out, line) || json.Valid(out) {
		return out, true
	}
	if z, ok := blankNumbers(line); ok && bytes.Equal(s.o.Masker.MaskBytes(z), z) {
		return line, true
	}
	return nil, false
}

// blankNumbers returns a copy of a JSON text with every number replaced by spaces.
func blankNumbers(b []byte) ([]byte, bool) {
	out := bytes.Clone(b)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return out, true
		}
		if err != nil {
			return nil, false
		}
		if n, ok := tok.(json.Number); ok {
			end := int(dec.InputOffset())
			start := end - len(n)
			if start < 0 || string(b[start:end]) != string(n) {
				return nil, false
			}
			for i := start; i < end; i++ {
				out[i] = ' '
			}
		}
	}
}

type domLine struct {
	Seq    int64           `json:"seq"`
	TS     time.Time       `json:"ts"`
	Tab    string          `json:"tab"`
	Doc    string          `json:"doc,omitempty"`
	Events json.RawMessage `json:"events"`
}

// domLine masks a batch and returns its line; false when it could not be checked. Text the page
// splits across elements is checked whole against the tab's mirror of the document (see
// domMirror), and resource hints are taken out, before every string is masked.
func (s *Store) domLine(d *domStream, t *domTab, b DOMBatch) ([]byte, bool) {
	if !s.maskerReady() {
		return nil, false
	}
	v, ok := decodeTree(b.Events)
	list, isList := v.([]any)
	if !ok || !isList {
		return nil, false
	}
	if t.text == nil {
		t.text = newDOMMirror()
	}
	t.text.mask = nil
	if s.o.Masker != nil {
		t.text.mask = s.maskString
	}
	if !t.text.batch(list) {
		t.text = nil
		return nil, false
	}
	evs, err := marshal(s.maskValue(v))
	if err != nil {
		return nil, false
	}
	d.seq++
	line, ok := s.maskDOMLine(domLine{Seq: d.seq, TS: b.At.UTC(), Tab: s.maskString(b.Tab), Doc: s.maskString(b.Doc), Events: evs})
	if !ok {
		d.seq--
		return nil, false
	}
	return line, true
}

// maskTree returns raw with every string, key and number masked, without cutting anything (the
// replay needs the text whole). Nil when it does not parse.
func (s *Store) maskTree(raw json.RawMessage) json.RawMessage {
	v, ok := decodeTree(raw)
	if !ok {
		return nil
	}
	out, err := marshal(s.maskValue(v))
	if err != nil {
		return nil
	}
	return out
}

// decodeTree decodes one JSON value, numbers kept as they are written.
func decodeTree(raw json.RawMessage) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return nil, false
	}
	return v, true
}

// maskValue masks every string, key and number of a decoded value.
func (s *Store) maskValue(v any) any {
	if s.o.Masker == nil {
		return v
	}
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case string:
			return s.maskString(t)
		case json.Number:
			// A number holds a secret only when it is one whole (a numeric value); a piece of a
			// typed secret's digits inside a timestamp or a coordinate is a chance match, and
			// turning the number into text would break the replay.
			if m := s.maskString(string(t)); m != string(t) && wholeLabel(m) {
				return m
			}
			return t
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, x := range t {
				out[s.maskString(k)] = walk(x)
			}
			return out
		}
		return v
	}
	return walk(v)
}

// writeDOM appends a line to the current chunk, rotating first when it is full. l.mu is held.
func (s *Store) writeDOM(l *sessionLog, d *domStream, line []byte) error {
	if d.closed {
		return nil
	}
	if d.f == nil || d.cw.n >= domChunkBytes {
		if err := d.rotate(l.dir); err != nil {
			return err
		}
	}
	if _, err := d.zw.Write(append(line, '\n')); err != nil {
		return err
	}
	return d.zw.Flush()
}

// endDOM closes a session's DOM stream and records it in the meta. l.mu is held.
func (s *Store) endDOM(l *sessionLog) {
	d := l.dom
	if d == nil {
		return
	}
	_ = d.closeChunk()
	d.closed = true
	for _, t := range d.tabs {
		t.text = nil
	}
	d.meta.Bytes = d.bytes()
	l.meta.DOM = cloneDOMMeta(d.meta)
}

func cloneDOMMeta(m DOMMeta) *DOMMeta {
	m.Tabs = slices.Clone(m.Tabs)
	return &m
}

// hasFullSnapshot reports whether a batch holds a full snapshot (rrweb event type 2).
func hasFullSnapshot(raw json.RawMessage) bool {
	// Cheap first: the type field as rrweb writes it.
	if !bytes.Contains(raw, []byte(`"type":2`)) {
		return false
	}
	var evs []struct {
		Type int `json:"type"`
	}
	if json.Unmarshal(raw, &evs) != nil {
		return false
	}
	for _, e := range evs {
		if e.Type == 2 {
			return true
		}
	}
	return false
}

// countEvents counts the elements of a JSON array cheaply (top-level commas are not counted
// exactly; the decoder is used).
func countEvents(raw json.RawMessage) int {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return 0
	}
	n := 0
	for dec.More() {
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			break
		}
		n++
	}
	return n
}

// DOMStatus describes a session's DOM recording.
type DOMStatus struct {
	Session string `json:"session"`
	DOMMeta
}

// DOMStatusOf returns the DOM recording of a recording (Find's ref), if it has one.
func (s *Store) DOMStatusOf(ref string) (DOMStatus, bool) {
	m, ok := s.Find(ref)
	if !ok || m.DOM == nil {
		return DOMStatus{}, false
	}
	return DOMStatus{Session: m.Session, DOMMeta: *m.DOM}, true
}

// ---- reading ----

// DOMQuery selects batches.
type DOMQuery struct {
	// After returns lines with a sequence number greater than this.
	After int64
	// Tab keeps one tab's lines (and the lines of every tab); empty keeps all.
	Tab string
	// MaxBytes bounds a page's lines (0: 4 MiB); at least one line is returned.
	MaxBytes int
}

// DOMPage is a read of a DOM recording.
type DOMPage struct {
	Session string            `json:"session"`
	Batches []json.RawMessage `json:"batches"`
	// Next is the sequence number to pass as After to continue.
	Next int64 `json:"next"`
	More bool  `json:"more,omitempty"`
}

// domChunks lists a recording's chunk files with their first sequence numbers, in order.
func domChunks(dir string) ([]string, []int64) {
	matches, _ := filepath.Glob(filepath.Join(dir, "dom", "*.jsonl.gz"))
	type chunk struct {
		first int64
		path  string
	}
	var cs []chunk
	for _, m := range matches {
		n, err := strconv.ParseInt(strings.TrimSuffix(filepath.Base(m), ".jsonl.gz"), 10, 64)
		if err == nil && n > 0 {
			cs = append(cs, chunk{n, m})
		}
	}
	slices.SortFunc(cs, func(a, b chunk) int { return int(a.first - b.first) })
	paths, firsts := make([]string, len(cs)), make([]int64, len(cs))
	for i, c := range cs {
		paths[i], firsts[i] = c.path, c.first
	}
	return paths, firsts
}

// eachDOMLine calls fn with every complete line of the chunks from the one holding after+1 on,
// until fn returns false. A chunk still being written ends at its last complete line.
func eachDOMLine(dir string, after int64, fn func(line []byte) bool) {
	paths, firsts := domChunks(dir)
	for i, p := range paths {
		if i+1 < len(paths) && firsts[i+1] <= after+1 {
			continue
		}
		if !eachChunkLine(p, fn) {
			return
		}
	}
}

func eachChunkLine(path string, fn func([]byte) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return true
	}
	br := bufio.NewReaderSize(zr, 256<<10)
	for {
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// A long line: gather it whole, within bounds.
			buf := bytes.Clone(line)
			for errors.Is(err, bufio.ErrBufferFull) && len(buf) <= maxDOMLine+1024 {
				line, err = br.ReadSlice('\n')
				buf = append(buf, line...)
			}
			line = buf
		}
		if err != nil {
			// io.EOF, or io.ErrUnexpectedEOF for a chunk still open: what came before is whole.
			return true
		}
		// The reader reuses its buffer: hand out a copy the caller may keep.
		if !fn(bytes.Clone(bytes.TrimRight(line, "\n"))) {
			return false
		}
	}
}

// remaskDOM masks a stored line again for reading (its sequence number and time left as they
// are, see maskDOMLine); a line the masker leaves unreadable becomes a withheld marker, and so
// does one that does not decode as a line (an older build wrote some with a label in their time).
// Nil for a line that is not a batch.
func (s *Store) remaskDOM(line []byte) []byte {
	var h struct {
		Seq int64  `json:"seq"`
		Tab string `json:"tab"`
	}
	if json.Unmarshal(line, &h) != nil || h.Seq <= 0 {
		return nil
	}
	var l domLine
	decoded := json.Unmarshal(line, &l) == nil
	if decoded && s.o.Masker == nil {
		return line
	}
	if decoded && s.maskerReady() {
		if b, ok := s.maskDOMLine(l); ok {
			return b
		}
	}
	ts := l.TS
	if !decoded {
		// The time is gone: the first event's own time stands in for it.
		var e struct {
			Events []struct {
				Timestamp int64 `json:"timestamp"`
			} `json:"events"`
		}
		_ = json.Unmarshal(line, &e)
		if len(e.Events) > 0 && e.Events[0].Timestamp > 0 {
			ts = time.UnixMilli(e.Events[0].Timestamp).UTC()
		}
	}
	tab := h.Tab
	if s.maskString(tab) != tab {
		tab = AllTabs
	}
	ev := []map[string]any{{"type": 5, "timestamp": ts.UnixMilli(), "data": map[string]any{"tag": DOMTagWithheld, "payload": map[string]any{}}}}
	evs, _ := marshal(ev)
	b, _ := marshal(domLine{Seq: h.Seq, TS: ts, Tab: tab, Events: evs})
	return b
}

// ReadDOM returns lines of a recording's DOM events (Find's ref), masked again.
func (s *Store) ReadDOM(ref string, q DOMQuery) (DOMPage, error) {
	m, ok := s.Find(ref)
	if !ok {
		return DOMPage{}, action.New(CodeUnavailable, fmt.Sprintf("there is no recording of session %q", ref),
			"Check the session name; recordings are kept for record.retention_days.")
	}
	if q.MaxBytes <= 0 {
		q.MaxBytes = 4 << 20
	}
	pg := DOMPage{Session: m.Session, Next: q.After, Batches: []json.RawMessage{}}
	if _, err := os.Stat(filepath.Join(m.Dir, "dom")); err != nil {
		return pg, action.New(CodeNotActive, "this session has no DOM recording",
			"DOM recording is off unless record.visual is dom or both, or the operator turns it on for the session.")
	}
	size := 0
	eachDOMLine(m.Dir, q.After, func(line []byte) bool {
		var h struct {
			Seq int64  `json:"seq"`
			Tab string `json:"tab"`
		}
		if json.Unmarshal(line, &h) != nil || h.Seq <= q.After {
			return true
		}
		if size > 0 && size+len(line) > q.MaxBytes {
			pg.More = true
			return false
		}
		pg.Next = h.Seq
		if q.Tab != "" && h.Tab != q.Tab && h.Tab != AllTabs {
			return true
		}
		b := s.remaskDOM(line)
		if b == nil {
			return true
		}
		size += len(b)
		pg.Batches = append(pg.Batches, json.RawMessage(b))
		return true
	})
	return pg, nil
}

// exportDOM writes each tab's events, masked again, as rrweb JSON lines (one event per line):
// dom/<tab>.jsonl. It returns how many tabs and events it wrote.
func (s *Store) exportDOM(dir string, add func(name string, fn func(io.Writer) error) error) (tabs, events int, err error) {
	if _, err := os.Stat(filepath.Join(dir, "dom")); err != nil {
		return 0, 0, nil
	}
	seen := map[string]bool{}
	var names []string
	eachDOMLine(dir, 0, func(line []byte) bool {
		var h struct {
			Tab string `json:"tab"`
		}
		if json.Unmarshal(line, &h) == nil && h.Tab != "" && h.Tab != AllTabs && !seen[h.Tab] && safeTab(h.Tab) {
			seen[h.Tab] = true
			names = append(names, h.Tab)
		}
		return true
	})
	for _, tab := range names {
		if err := add("dom/"+tab+".jsonl", func(w io.Writer) error {
			var werr error
			eachDOMLine(dir, 0, func(line []byte) bool {
				b := s.remaskDOM(line)
				var l struct {
					Tab    string            `json:"tab"`
					Events []json.RawMessage `json:"events"`
				}
				if b == nil || json.Unmarshal(b, &l) != nil || (l.Tab != tab && l.Tab != AllTabs) {
					return true
				}
				for _, ev := range l.Events {
					if _, werr = w.Write(append(bytes.Clone(ev), '\n')); werr != nil {
						return false
					}
					events++
				}
				return true
			})
			return werr
		}); err != nil {
			return tabs, events, err
		}
		tabs++
	}
	return tabs, events, nil
}

// safeTab is what a tab id may look like in a file name.
func safeTab(t string) bool {
	if t == "" || len(t) > 32 {
		return false
	}
	for _, r := range t {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
