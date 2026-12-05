package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Recordings serves the action log routes: the store (nil when the log is off) and what a
// trace export of a session needs from the service.
type Recordings interface {
	Recordings() *record.Store
	TraceOptions(id string, bodies bool) record.ExportOptions
}

// DOMRecordings turns a running session's DOM recording on and off. The service implements it;
// a Recordings without it answers those routes with NOT_IMPLEMENTED.
type DOMRecordings interface {
	DOMRecordingOf(ref string) (runtime.DOMRecording, error)
	SetDOMRecording(ctx context.Context, ref string, on bool) (runtime.DOMRecording, error)
}

// recordingRoutes are operator routes. Agents read their own session's log through the record
// tool, which serves the same entries.
func (s *Server) recordingRoutes(add func(string, route)) {
	add("/v1/recordings", route{http.MethodGet: {classOperator, s.listRecordings}})
	add("/v1/sessions/{id}/actions", route{http.MethodGet: {classOperator, s.sessionActions}})
	add("/v1/sessions/{id}/thumbs/{file}", route{http.MethodGet: {classOperator, s.sessionThumb}})
	add("/v1/sessions/{id}/export", route{http.MethodPost: {classOperator, s.exportTrace}})
	add("/v1/sessions/{id}/recording", route{http.MethodGet: {classOperator, s.domRecording}, http.MethodPost: {classOperator, s.setDOMRecording}})
	add("/v1/sessions/{id}/dom", route{http.MethodGet: {classOperator, s.sessionDOM}})
}

// recordingStatus is the HTTP status of a recording error.
func recordingStatus(code action.Code) int {
	switch code {
	case record.CodeUnavailable:
		return http.StatusNotFound
	case record.CodeNotActive:
		return http.StatusConflict
	case record.CodeTraceTooLarge:
		return http.StatusRequestEntityTooLarge
	case record.CodeExportFailed:
		return http.StatusInternalServerError
	}
	return statusFor(code)
}

func (s *Server) writeRecordingErr(w http.ResponseWriter, r *http.Request, err error) {
	res := tools.ErrorResult(err)
	s.writeStatus(w, r, res, recordingStatus(res.Error.Code))
}

// recordings returns the store, or writes why there is none.
func (s *Server) recordings(w http.ResponseWriter, r *http.Request) *record.Store {
	if s.o.Recordings == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "this server keeps no action log", ""))
		return nil
	}
	st := s.o.Recordings.Recordings()
	if st == nil {
		s.writeRecordingErr(w, r, action.New(record.CodeUnavailable, "the action log is off",
			"Set record.enabled = true and check that the data folder is writable."))
		return nil
	}
	return st
}

func (s *Server) listRecordings(w http.ResponseWriter, r *http.Request) {
	st := s.recordings(w, r)
	if st == nil {
		return
	}
	list := st.List()
	if list == nil {
		list = []record.Meta{}
	}
	s.writeData(w, r, map[string]any{"recordings": list})
}

// sessionActions returns a session's action log: ?after=SEQ continues a read, ?last=N keeps the
// last N entries, ?limit=N caps a page (at most 1000).
func (s *Server) sessionActions(w http.ResponseWriter, r *http.Request) {
	st := s.recordings(w, r)
	if st == nil {
		return
	}
	q := r.URL.Query()
	var rq record.Query
	var bad string
	num := func(name string, dst *int64) {
		if v := q.Get(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				bad = name
				return
			}
			*dst = n
		}
	}
	var last, limit int64
	num("after", &rq.After)
	num("last", &last)
	num("limit", &limit)
	if bad != "" {
		s.write(w, r, fail(tools.CodeInvalidParams, bad+" must be a whole number", ""))
		return
	}
	rq.Last, rq.Limit = int(min(last, 100_000)), int(min(limit, 1000))
	pg, err := st.Read(r.PathValue("id"), rq)
	if err != nil {
		s.writeRecordingErr(w, r, err)
		return
	}
	s.writeData(w, r, pg)
}

// sessionThumb returns one stored screenshot named by an entry's thumbs field.
func (s *Server) sessionThumb(w http.ResponseWriter, r *http.Request) {
	st := s.recordings(w, r)
	if st == nil {
		return
	}
	b, err := st.Thumb(r.PathValue("id"), "thumbs/"+r.PathValue("file"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = action.New(record.CodeUnavailable, "no such screenshot", "")
		}
		s.writeRecordingErr(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// exportMaxDuration bounds building one trace.
const exportMaxDuration = 10 * time.Minute

// exportTrace answers with a session's trace archive (a zip): the action log, its screenshots,
// the network log and the session's events. ?bodies=true adds text response bodies to the
// network log of a session that still runs; ?thumbs=false leaves the screenshots out and
// ?dom=false the DOM recording. The
// archive is built in a private temporary file first, so a failure is an error envelope, never
// a cut-off zip.
func (s *Server) exportTrace(w http.ResponseWriter, r *http.Request) {
	st := s.recordings(w, r)
	if st == nil {
		return
	}
	ref := r.PathValue("id")
	m, ok := st.Find(ref)
	if !ok {
		s.writeRecordingErr(w, r, action.New(record.CodeUnavailable, "there is no recording of session "+strconv.Quote(ref),
			"Check the session name; recordings are kept for record.retention_days."))
		return
	}
	q := r.URL.Query()
	bodies, thumbs := boolParam(q.Get("bodies"), false), boolParam(q.Get("thumbs"), true)
	end, refused := s.begin()
	if refused != nil {
		s.write(w, r, refused)
		return
	}
	defer end()
	ctx, cancel := context.WithTimeout(r.Context(), exportMaxDuration)
	defer cancel()
	defer context.AfterFunc(s.base, cancel)()

	f, err := os.CreateTemp(st.Root(), ".export-*.zip")
	if err != nil {
		s.writeRecordingErr(w, r, action.Wrap(err, record.CodeExportFailed, "the trace could not be written", "Check free disk space."))
		return
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	o := s.o.Recordings.TraceOptions(m.Session, bodies)
	o.NoThumbs = !thumbs
	o.NoDOM = !boolParam(q.Get("dom"), true)
	if _, err := st.Export(ctx, m.Session, f, o); err != nil {
		s.writeRecordingErr(w, r, err)
		return
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		s.writeRecordingErr(w, r, action.Wrap(err, record.CodeExportFailed, "the trace could not be read back", ""))
		return
	}
	name := m.Session
	if m.Name != "" {
		name = m.Name
	}
	name = record.SafeName(name) + "-" + time.Now().UTC().Format("20060102-150405") + record.TraceExt
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("Cache-Control", "no-store")
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(exportMaxDuration))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

// boolParam reads a query flag; empty gives def.
func boolParam(v string, def bool) bool {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func (s *Server) domRecordings(w http.ResponseWriter, r *http.Request) DOMRecordings {
	d, ok := s.o.Recordings.(DOMRecordings)
	if !ok || s.o.Recordings == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "this server has no DOM recording", ""))
		return nil
	}
	return d
}

// domRecording returns a running session's DOM recording state.
func (s *Server) domRecording(w http.ResponseWriter, r *http.Request) {
	d := s.domRecordings(w, r)
	if d == nil {
		return
	}
	st, err := d.DOMRecordingOf(r.PathValue("id"))
	if err != nil {
		s.writeRecordingErr(w, r, err)
		return
	}
	s.writeData(w, r, st)
}

// setDOMRecording turns a running session's DOM recording on or off: {"dom": true|false}.
func (s *Server) setDOMRecording(w http.ResponseWriter, r *http.Request) {
	d := s.domRecordings(w, r)
	if d == nil {
		return
	}
	b, ok := s.readBody(w, r, 4<<10)
	if !ok {
		return
	}
	var body struct {
		DOM *bool `json:"dom"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.DOM == nil {
		s.write(w, r, fail(tools.CodeInvalidParams, `the body must be {"dom": true} or {"dom": false}`, ""))
		return
	}
	st, err := d.SetDOMRecording(r.Context(), r.PathValue("id"), *body.DOM)
	if err != nil {
		s.writeRecordingErr(w, r, err)
		return
	}
	s.log.Info("an operator turned a session's DOM recording", "session", r.PathValue("id"), "on", *body.DOM)
	s.writeData(w, r, st)
}

// sessionDOM returns a session's DOM recording, masked: ?after=SEQ continues a read, ?tab=T keeps
// one tab, ?max_kb=N bounds a page (default 4096, at most 32768).
func (s *Server) sessionDOM(w http.ResponseWriter, r *http.Request) {
	st := s.recordings(w, r)
	if st == nil {
		return
	}
	q, err := DOMQueryOf(r.URL.Query().Get("after"), r.URL.Query().Get("tab"), r.URL.Query().Get("max_kb"))
	if err != nil {
		s.write(w, r, fail(tools.CodeInvalidParams, err.Error(), ""))
		return
	}
	pg, err := st.ReadDOM(r.PathValue("id"), q)
	if err != nil {
		s.writeRecordingErr(w, r, err)
		return
	}
	s.writeData(w, r, pg)
}

// DOMQueryOf parses the query of a DOM recording read.
func DOMQueryOf(after, tab, maxKB string) (record.DOMQuery, error) {
	var q record.DOMQuery
	if after != "" {
		n, err := strconv.ParseInt(after, 10, 64)
		if err != nil || n < 0 {
			return q, errors.New("after must be a whole number")
		}
		q.After = n
	}
	if len(tab) > 32 {
		return q, errors.New("tab is too long")
	}
	q.Tab = tab
	if maxKB != "" {
		n, err := strconv.Atoi(maxKB)
		if err != nil || n < 1 {
			return q, errors.New("max_kb must be a positive whole number")
		}
		q.MaxBytes = min(n, 32<<10) << 10
	}
	return q, nil
}
