package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// The answer `reya-browser mcp --service` asks for with ?format=mcp: what an MCP server needs to
// answer a tools/call exactly as one that runs the engine itself, made by the service, which
// holds the secrets the masking needs.
//
// The body is newline-delimited JSON. Zero or more progress lines come while the call runs (the
// status is then 200 whatever the call's outcome), and one last line carries the result: its text
// rendering and its JSON envelope (with the "image" member of a screenshot), both masked as the
// text and JSON answers are. Every answer to such a request carries FormatHeader, so a client can
// tell a service that does not know the format.
const (
	// FormatMCP is the value of the format query parameter.
	FormatMCP = "mcp"
	// FormatHeader is set to FormatMCP on every answer in that format.
	FormatHeader = "X-Reya-Format"
	// MCPContentType is the media type of answers in that format.
	MCPContentType = "application/x-ndjson"
)

// MCPLine is one line of a format=mcp answer: Progress, or the result (Text and Result).
type MCPLine struct {
	Progress *MCPProgress    `json:"progress,omitempty"`
	Text     string          `json:"text,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
}

// MCPProgress is a progress report of the running call. Message is masked.
type MCPProgress struct {
	Progress float64 `json:"progress"`
	Total    float64 `json:"total,omitempty"`
	Message  string  `json:"message,omitempty"`
}

func wantsMCP(r *http.Request) bool { return r.URL.Query().Get("format") == FormatMCP }

// mcpLine encodes one line, without HTML escaping: the text and envelope are passed on as the
// service rendered them.
func mcpLine(l MCPLine) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(l); err != nil {
		return []byte(`{"text":"error INTERNAL: the result could not be encoded","result":{"ok":false,"changed":false,"error":{"code":"INTERNAL","message":"the result could not be encoded"}}}` + "\n")
	}
	return buf.Bytes()
}

// mcpResultLine renders res for a format=mcp answer: the text first, then the envelope, in the
// order the MCP server renders them (a result overtaken by a change of the known values is
// replaced at the first rendering, so both say the same).
func (s *Server) mcpResultLine(res *tools.Result) []byte {
	text := s.o.Render(res, tools.ModeText)
	body := s.o.Render(res, tools.ModeJSON)
	if res.Image != nil && !res.IsError() {
		body = tools.AppendImageJSON(body, res.Image)
	}
	return mcpLine(MCPLine{Text: text, Result: json.RawMessage(body)})
}

// progressWriter streams a call's progress as format=mcp lines. Once the first line is sent the
// status is 200 and the headers are out; the result line follows.
type progressWriter struct {
	http.ResponseWriter
	mask func(string) string

	mu      sync.Mutex
	started bool
	done    bool
}

func (p *progressWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }

// report sends one progress line, unless the call has returned.
func (p *progressWriter) report(progress, total float64, msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	if !p.started {
		h := p.Header()
		h.Set("Content-Type", MCPContentType)
		h.Set(FormatHeader, FormatMCP)
		p.ResponseWriter.WriteHeader(http.StatusOK)
		p.started = true
	}
	if msg != "" && p.mask != nil {
		msg = p.mask(msg)
	}
	rc := http.NewResponseController(p.ResponseWriter)
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, _ = p.ResponseWriter.Write(mcpLine(MCPLine{Progress: &MCPProgress{Progress: progress, Total: total, Message: msg}}))
	_ = rc.Flush()
}

// finish stops progress lines and reports whether the headers are out.
func (p *progressWriter) finish() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = true
	return p.started
}

// streamedResult writes the result line of an answer whose headers are out, and reports whether
// w is such an answer.
func (s *Server) streamedResult(w http.ResponseWriter, res *tools.Result) bool {
	p, ok := w.(*progressWriter)
	if !ok || !p.finish() {
		return false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout))
	_, _ = w.Write(s.mcpResultLine(res))
	return true
}
