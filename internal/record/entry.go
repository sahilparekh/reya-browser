// Package record keeps a per-session record of what agents did: one action log entry per command
// (its arguments as the agent sent them, a summary of what came back, timing, the tab and the
// addresses before and after, and what each targeted element resolved to), optional small
// screenshots, and an export that bundles the log with the session's network log into one zip.
//
// Everything stored passes through the same masker as the agent channel before it reaches the
// disk (see [Masker]): secret values never appear whole in a stored entry, and
// a secret typed with a placeholder is stored as the placeholder, which carries the secret's name
// only. Screenshots come from the masked-screenshot path of the page engine, never from a raw
// capture. The package itself never talks to the browser.
//
// Layout under the root (normally <data>/recordings):
//
//	<session-id>/meta.json           who the session was, when it started and ended
//	<session-id>/actions.jsonl       one entry per line (older parts: actions.1.jsonl, actions.2.jsonl …)
//	<session-id>/thumbs/<id>.<before|after>.jpg
//	<session-id>/network.har         the network log, saved when the session ended (optional)
//
// Directories are 0700 and files 0600. Recordings outlive their session until the retention
// period ends.
package record

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Version is the entry and manifest format version.
const Version = 1

// Event types published on the event bus.
const (
	// EventActionDone carries a compact summary of each logged command.
	EventActionDone = "action.done"
	// EventLimit is published once when a session's recording reaches its size limit.
	EventLimit = "record.limit"
)

// Sources of a command, from the caller's lease owner id.
const (
	SourceMCP       = "mcp"
	SourceREST      = "rest"
	SourceCLI       = "cli"
	SourceDashboard = "dashboard"
	SourceDaemon    = "daemon"
	SourceOther     = "other"
	// SourceReplay marks a command a replay script ran (Caller is still who ran the script).
	SourceReplay = "replay"
)

// Entry is one logged command. Batch steps are entries of their own that name their batch in
// Parent and their position in Step.
type Entry struct {
	V       int       `json:"v"`
	ID      string    `json:"id"`
	Seq     int64     `json:"seq"`
	Session string    `json:"session"`
	TS      time.Time `json:"ts"`
	// Source is mcp, rest, cli, dashboard, daemon or other; Caller is the lease owner id.
	Source string `json:"source,omitempty"`
	Caller string `json:"caller,omitempty"`
	Tool   string `json:"tool"`
	Action string `json:"action,omitempty"`
	// Parent and Step place a batch step: the batch's entry id and the step's number, from 1.
	Parent string `json:"parent,omitempty"`
	Step   *int   `json:"step,omitempty"`
	// Replay names the replay run and script step that sent the command ("r_1a2b3c4d:s3").
	Replay string `json:"replay,omitempty"`
	// Args are the arguments as the agent sent them, masked. A secret placeholder stays as it was
	// written (it names the secret, never its value).
	Args json.RawMessage `json:"args,omitempty"`
	Tab  string          `json:"tab,omitempty"`
	// URLBefore is the active tab's address when the command started, URLAfter and TitleAfter
	// what the agent was shown when it ended.
	URLBefore  string    `json:"url_before,omitempty"`
	URLAfter   string    `json:"url_after,omitempty"`
	TitleAfter string    `json:"title_after,omitempty"`
	MS         int64     `json:"ms"`
	OK         bool      `json:"ok"`
	Error      *Error    `json:"error,omitempty"`
	Result     *Result   `json:"result,omitempty"`
	Targets    []Target  `json:"targets,omitempty"`
	Thumbs     *Thumbs   `json:"thumbs,omitempty"`
	Private    bool      `json:"private,omitempty"`
	Notes      []string  `json:"notes,omitempty"`
	thumbBytes thumbData `json:"-"`
	// Stamp is the count of the service's clock when the command began, read before its
	// arguments were judged (package epoch). It is kept in memory beside the log, never
	// written: a reader for agents is given only the entries whose stamp is fresh
	// (Query.Fresh).
	Stamp uint64 `json:"-"`
}

// Error is a failed command's error.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

// Result summarises what the command returned to the agent.
type Result struct {
	Changed  bool      `json:"changed,omitempty"`
	Notices  []Notice  `json:"notices,omitempty"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Text is the start of the text result; TextBytes its whole length.
	Text      string `json:"text,omitempty"`
	TextBytes int    `json:"text_bytes,omitempty"`
	// Data is the structured result when it is small; DataBytes its encoded length.
	Data      json.RawMessage `json:"data,omitempty"`
	DataBytes int             `json:"data_bytes,omitempty"`
	Artifacts []Artifact      `json:"artifacts,omitempty"`
}

// Notice is a one-line notice that rode on the result.
type Notice struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Snapshot describes the observation the agent was shown (not its text).
type Snapshot struct {
	Kind      string `json:"kind"`
	Refs      int    `json:"refs"`
	Truncated bool   `json:"truncated,omitempty"`
	Bytes     int    `json:"bytes"`
}

// Artifact is a file the command produced.
type Artifact struct {
	Kind  string `json:"kind"`
	Path  string `json:"path,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
}

// Target is an element a command acted on, as the page engine resolved it, with the locator
// bundle captured at that moment (see the page engine's target sink).
type Target struct {
	Desc     string          `json:"desc,omitempty"`
	Ref      string          `json:"ref,omitempty"`
	Role     string          `json:"role,omitempty"`
	Name     string          `json:"name,omitempty"`
	Locators json.RawMessage `json:"locators,omitempty"`
}

// Thumbs are the paths of the entry's screenshots, relative to the session's directory.
type Thumbs struct {
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

type thumbData struct{ before, after []byte }

// SetThumbs attaches the masked JPEG screenshots taken before and after the command; Append
// writes them beside the log and fills in Thumbs. Either may be nil.
func (e *Entry) SetThumbs(before, after []byte) { e.thumbBytes = thumbData{before, after} }

// Summary is the compact form of an entry published as action.done and shown in lists.
type Summary struct {
	ID       string `json:"id"`
	Tool     string `json:"tool"`
	Action   string `json:"action,omitempty"`
	Parent   string `json:"parent,omitempty"`
	Target   string `json:"target,omitempty"`
	OK       bool   `json:"ok"`
	Code     string `json:"code,omitempty"`
	MS       int64  `json:"ms"`
	Tab      string `json:"tab,omitempty"`
	URLAfter string `json:"url_after,omitempty"`
	Source   string `json:"source,omitempty"`
	Thumbs   bool   `json:"thumbs,omitempty"`
	Private  bool   `json:"private,omitempty"`
}

// Summarize returns the compact form of e.
func Summarize(e *Entry) Summary {
	s := Summary{ID: e.ID, Tool: e.Tool, Action: e.Action, Parent: e.Parent, OK: e.OK, MS: e.MS, Tab: e.Tab,
		URLAfter: e.URLAfter, Source: e.Source, Private: e.Private, Thumbs: e.Thumbs != nil}
	if len(e.Targets) > 0 {
		s.Target = e.Targets[0].Desc
	}
	if e.Error != nil {
		s.Code = e.Error.Code
	}
	return s
}

// SourceOf maps a lease owner id onto a source name.
func SourceOf(owner string) string {
	switch {
	case hasPrefix(owner, "mcp:"):
		return SourceMCP
	case hasPrefix(owner, "api:"):
		return SourceREST
	case hasPrefix(owner, "cli:"):
		return SourceCLI
	case owner == "dashboard":
		return SourceDashboard
	case owner == "daemon":
		return SourceDaemon
	}
	return SourceOther
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }

// Line renders an entry as one line of text: its id and time (a batch step: its parent's id and
// step number), the tool and action, the first target, the outcome and time taken, the tab and
// the address after.
func (e *Entry) Line() string {
	var b strings.Builder
	if e.Parent != "" && e.Step != nil {
		fmt.Fprintf(&b, "  %s step %d ", e.ID, *e.Step)
	} else {
		fmt.Fprintf(&b, "%s %s ", e.ID, e.TS.Local().Format("15:04:05"))
	}
	b.WriteString(e.Tool)
	if e.Action != "" {
		b.WriteString(" " + e.Action)
	}
	if len(e.Targets) > 0 && e.Targets[0].Desc != "" {
		b.WriteString(" " + clipRunes(e.Targets[0].Desc, 120))
	}
	switch {
	case e.OK:
		fmt.Fprintf(&b, " · ok %dms", e.MS)
	case e.Error != nil:
		fmt.Fprintf(&b, " · error %s %dms", e.Error.Code, e.MS)
	default:
		fmt.Fprintf(&b, " · failed %dms", e.MS)
	}
	if e.Private {
		b.WriteString(" · private pause")
	}
	if e.Tab != "" {
		b.WriteString(" · " + e.Tab)
	}
	if e.URLAfter != "" {
		b.WriteString(" " + clipRunes(e.URLAfter, 200))
	}
	return b.String()
}

// clipRunes cuts s to n runes, marking the cut with an ellipsis.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
