package action

import (
	"errors"
	"time"
)

// Result is what every page action returns: whether it worked, where the page
// is now, what changed, and an observation of the page, so an agent rarely
// needs a separate call to see what happened.
type Result struct {
	OK    bool   `json:"ok"`
	Tool  string `json:"tool,omitempty"`
	URL   string `json:"url,omitempty"`
	Title string `json:"title,omitempty"`
	// Changed is true when the URL or title changed, the observation shows a
	// difference, or the action opened a tab.
	Changed bool `json:"changed"`
	// Notices are things the agent should know about, in order.
	Notices []Notice `json:"notices,omitempty"`
	// Snapshot is the page observation attached to the result, if any.
	Snapshot *Observation `json:"snapshot,omitempty"`
	// Data is the action's own output (the point clicked, the value typed …).
	Data map[string]any `json:"data,omitempty"`
	// Settle says how long the page took to come to rest after the action.
	Settle *Settle `json:"settle,omitempty"`
	// Error is set when OK is false.
	Error *Error `json:"error,omitempty"`
	// Elapsed is the wall time of the whole call.
	Elapsed time.Duration `json:"-"`
}

// Notice is one thing that happened during an action, in one line.
type Notice struct {
	Type string         `json:"type"`
	Text string         `json:"text"`
	Data map[string]any `json:"data,omitempty"`
}

// Observation is a page snapshot (or a diff against the previous one)
// attached to a result.
type Observation struct {
	// Mode is "full" or "diff".
	Mode string `json:"mode"`
	// Snap numbers the snapshots of a tab; Base is the snapshot a diff is
	// relative to.
	Snap      int    `json:"snap"`
	Base      int    `json:"base,omitempty"`
	Refs      int    `json:"refs"`
	Tokens    int    `json:"tokens"`
	Truncated bool   `json:"truncated"`
	Text      string `json:"text"`
}

// Settle reports the wait after an action.
type Settle struct {
	MS int64 `json:"ms"`
	// Why is quiet, cap, navigation or none.
	Why string `json:"why"`
}

// Fail returns a failed result carrying err (see AsError).
func Fail(tool string, err error) *Result {
	return &Result{Tool: tool, Error: AsError(err)}
}

// AsError returns err as an *Error: the first one in its chain, or a new
// one with code CodePageError wrapping it.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Wrap(err, CodePageError, err.Error(), "Take a snapshot to see the page's current state, then retry.")
}

// AddNotice appends a notice.
func (r *Result) AddNotice(typ, text string, data map[string]any) {
	r.Notices = append(r.Notices, Notice{Type: typ, Text: text, Data: data})
}

// Set records one data value.
func (r *Result) Set(key string, v any) {
	if r.Data == nil {
		r.Data = map[string]any{}
	}
	r.Data[key] = v
}
