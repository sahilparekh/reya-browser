package network

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// Summary is one request in a list.
type Summary struct {
	ID         string  `json:"id"`
	Tab        string  `json:"tab,omitempty"`
	Method     string  `json:"method"`
	Status     int     `json:"status,omitempty"`
	StatusText string  `json:"statusText,omitempty"`
	Error      string  `json:"error,omitempty"`
	Type       string  `json:"type"`
	URL        string  `json:"url"`
	Size       int64   `json:"size"`
	MS         int64   `json:"ms"` // -1 while pending
	State      string  `json:"state"`
	WS         *WSInfo `json:"ws,omitempty"`
	Rule       string  `json:"rule,omitempty"`
	Cursor     string  `json:"cursor"` // the entry's update cursor
}

// Gap reports updates a cursor-based read missed because they were evicted.
type Gap struct {
	Code    action.Code `json:"code"`
	Dropped uint64      `json:"dropped"`
	Hint    string      `json:"hint"`
}

// ListResult is the answer to a list.
type ListResult struct {
	Entries []Summary `json:"entries"`
	// Total is how many entries matched before the limit.
	Total int `json:"total"`
	// Retained is how many entries the session holds.
	Retained int `json:"retained"`
	// Cursor is where a follow-up read with after= continues.
	Cursor string `json:"cursor"`
	// Older, when set, pages back: pass it as before=.
	Older string `json:"older,omitempty"`
	// More is true when a read with after= was cut by the limit; read again
	// from Cursor right away.
	More bool `json:"more,omitempty"`
	// Hidden counts the retained entries that are no longer listed because they were captured
	// before the service learned a value it hides. Every entry from before is counted,
	// whatever it holds and whatever the filter.
	Hidden int      `json:"hidden,omitempty"`
	Notes  []string `json:"notes,omitempty"`
	Gap    *Gap     `json:"gap,omitempty"`
	Filter string   `json:"filter,omitempty"`
}

// matchLocked checks scope, cursors and metadata (not q).
func (r *Recorder) matchLocked(f *Filter, e *Entry) bool {
	if r.hiddenLocked(e) {
		return false
	}
	if f == nil {
		return true
	}
	if f.After > 0 && e.UpdSeq <= f.After {
		return false
	}
	if f.Before > 0 && e.UpdSeq >= f.Before {
		return false
	}
	switch f.Scope {
	case ScopeNav:
		if m, ok := r.navs[e.Tab]; ok && e.Seq < m.seq {
			return false
		}
	case ScopeAction:
		if e.UpdSeq <= f.ActionSeq {
			return false
		}
	}
	return f.matchMeta(e, r.masker)
}

type candidate struct {
	e    Entry
	msgs []string
}

// selectLocked returns copies of the entries matching f except q, in
// creation order.
func (r *Recorder) selectLocked(f *Filter) []candidate {
	var out []candidate
	wantMsgs := f != nil && (f.Q != "" || f.QRe != nil)
	for _, e := range r.entries[r.head:] {
		if !r.matchLocked(f, e) {
			continue
		}
		c := candidate{e: e.snapshot()}
		if wantMsgs {
			if m := r.msgs[e.ID]; m != nil {
				for _, msg := range m.q[m.head:] {
					c.msgs = append(c.msgs, msg.Data)
				}
			}
		}
		out = append(out, c)
	}
	return out
}

// matchQ applies the text search to a candidate: URL, stored text bodies
// and messages.
func (r *Recorder) matchQ(f *Filter, c *candidate) bool {
	if f == nil || (f.Q == "" && f.QRe == nil) {
		return true
	}
	// Search the masked view, so q= cannot probe for a secret the Masker
	// learned after capture.
	has := func(s []byte) bool {
		s = r.maskOut(s)
		if f.QRe != nil {
			return f.QRe.Match(s)
		}
		return bytes.Contains(bytes.ToLower(s), []byte(f.Q))
	}
	if has([]byte(c.e.URL)) {
		return true
	}
	for _, ref := range []*BodyRef{c.e.ReqBody, c.e.RespBody} {
		if ref == nil || ref.State != BodyStored || ref.Binary {
			continue
		}
		if data, ok := r.bodies.peek(ref.SHA256); ok && has(data) {
			return true
		}
	}
	for _, m := range c.msgs {
		if has([]byte(m)) {
			return true
		}
	}
	return false
}

// List returns the entries matching f. Without f.After it returns the last
// f.Limit matches (tail), oldest first, and Older pages back. With f.After it
// returns the first f.Limit matches changed after the cursor, so a follower
// never skips one. Entries are ordered by their last change.
func (r *Recorder) List(f *Filter) ListResult {
	if f == nil {
		f = &Filter{}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	r.mu.Lock()
	cands := r.selectLocked(f)
	head := r.seq
	retained := len(r.entries) - r.head
	stale := r.staleCountLocked()
	var dropped uint64
	if f.After > 0 {
		dropped = r.evictions.droppedAfter(f.After)
	}
	r.mu.Unlock()

	matched := cands[:0]
	for i := range cands {
		if r.matchQ(f, &cands[i]) {
			matched = append(matched, cands[i])
		}
	}
	slices.SortStableFunc(matched, func(a, b candidate) int {
		switch {
		case a.e.UpdSeq < b.e.UpdSeq:
			return -1
		case a.e.UpdSeq > b.e.UpdSeq:
			return 1
		}
		return 0
	})
	res := ListResult{Total: len(matched), Retained: retained, Cursor: Cursor(head), Filter: f.Describe(), Hidden: stale}
	if stale > 0 {
		res.Notes = append(res.Notes, epoch.Note(stale, "request"))
	}
	shown := matched
	if len(matched) > limit {
		if f.After > 0 {
			shown = matched[:limit]
			res.More = true
			res.Cursor = Cursor(shown[len(shown)-1].e.UpdSeq)
		} else {
			shown = matched[len(matched)-limit:]
			res.Older = Cursor(shown[0].e.UpdSeq)
		}
	}
	res.Entries = make([]Summary, len(shown))
	for i := range shown {
		res.Entries[i] = r.summary(&shown[i].e)
	}
	if dropped > 0 {
		res.Gap = &Gap{Code: CodeCursorExpired, Dropped: dropped,
			Hint: fmt.Sprintf("%d updates after the cursor were dropped from retention; continue from %s", dropped, res.Cursor)}
		res.Notes = append(res.Notes, string(CodeCursorExpired)+": "+res.Gap.Hint)
	}
	return res
}

func (r *Recorder) summary(e *Entry) Summary {
	s := Summary{
		ID: e.ID, Tab: e.Tab, Method: e.Method, Status: e.Status, StatusText: renderMask(r.masker, e.StatusText),
		Error: renderMask(r.masker, e.Error), Type: e.Type, URL: renderMask(r.masker, e.URL), Size: e.BodyBytes,
		MS: int64(e.DurationMS()), State: e.State, Rule: e.Rule, Cursor: Cursor(e.UpdSeq),
	}
	if e.DurationMS() < 0 {
		s.MS = -1
	}
	if e.WS != nil {
		ws := *e.WS
		ws.Error = renderMask(r.masker, ws.Error)
		s.WS = &ws
	}
	return s
}

// Get returns a copy of one entry, with secrets masked again.
func (r *Recorder) Get(id string) (Entry, error) {
	r.mu.Lock()
	e := r.byID[id]
	if e == nil || r.hiddenLocked(e) {
		err := r.missingLocked(id, e)
		r.mu.Unlock()
		return Entry{}, err
	}
	c := e.snapshot()
	r.mu.Unlock()
	return r.maskEntry(c), nil
}

func (r *Recorder) maskEntry(c Entry) Entry {
	if r.masker == nil {
		return c
	}
	c.URL = renderMask(r.masker, c.URL)
	c.Initiator.URL = renderMask(r.masker, c.Initiator.URL)
	c.Error = renderMask(r.masker, c.Error)
	c.StatusText = renderMask(r.masker, c.StatusText)
	if len(c.Initiator.Stack) > 0 {
		st := make([]StackFrame, len(c.Initiator.Stack))
		for i, f := range c.Initiator.Stack {
			f.URL = renderMask(r.masker, f.URL)
			f.Function = renderMask(r.masker, f.Function)
			st[i] = f
		}
		c.Initiator.Stack = st
	}
	if c.WS != nil {
		ws := *c.WS
		ws.Error = renderMask(r.masker, ws.Error)
		c.WS = &ws
	}
	for _, ref := range []**BodyRef{&c.ReqBody, &c.RespBody} {
		if *ref != nil && (*ref).Note != "" {
			b := **ref
			b.Note = renderMask(r.masker, b.Note)
			*ref = &b
		}
	}
	c.ReqHeaders = maskHeaders(r.masker, c.ReqHeaders)
	c.RespHeaders = maskHeaders(r.masker, c.RespHeaders)
	return c
}

func maskHeaders(m Masker, hs []Header) []Header {
	out := make([]Header, len(hs))
	for i, h := range hs {
		out[i] = Header{Name: h.Name, Value: renderMask(m, h.Value)}
	}
	return out
}

// Entries returns copies of every entry matching f (q included), in
// creation order, ignoring the limit. HAR export uses it.
func (r *Recorder) Entries(f *Filter) []Entry {
	r.mu.Lock()
	cands := r.selectLocked(f)
	r.mu.Unlock()
	out := make([]Entry, 0, len(cands))
	for i := range cands {
		if r.matchQ(f, &cands[i]) {
			out = append(out, r.maskEntry(cands[i].e))
		}
	}
	return out
}
