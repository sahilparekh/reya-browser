package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/record/replay"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Replays serves the operator's replay script library: list, read, store, delete, and make a
// script from a session's action log. Running a script is a tool call (record action=run),
// made with an agent token like every other step of a task.
type Replays interface {
	Replays() replay.Library
	Recordings() *record.Store
	SaveReplay(id string, o replay.SaveOptions, lib replay.Library, replace bool) (*replay.Saved, string, []byte, error)
	ImportReplay(name string, b []byte, replace bool) (*replay.Script, string, error)
	LoadReplay(name string) (*replay.Script, []byte, error)
}

// maxReplayBody bounds a stored script and a save request.
const maxReplayBody = replay.MaxBytes

func (s *Server) replayRoutes(add func(string, route)) {
	add("/v1/replays", route{http.MethodGet: {classOperator, s.listReplays}})
	add("/v1/replays/{name...}", route{
		http.MethodGet:    {classOperator, s.getReplay},
		http.MethodPut:    {classOperator, s.putReplay},
		http.MethodDelete: {classOperator, s.deleteReplay},
	})
	add("/v1/sessions/{id}/replay", route{http.MethodPost: {classOperator, s.saveReplay}})
}

// replayStatus is the HTTP status of a replay library error.
func replayStatus(code action.Code) int {
	switch code {
	case replay.CodeNotFound, record.CodeUnavailable:
		return http.StatusNotFound
	case replay.CodeExists:
		return http.StatusConflict
	case replay.CodeInvalid, replay.CodeParamInvalid, replay.CodeParamMissing:
		return http.StatusBadRequest
	}
	return statusFor(code)
}

func (s *Server) writeReplayErr(w http.ResponseWriter, r *http.Request, err error) {
	res := tools.ErrorResult(err)
	s.writeStatus(w, r, res, replayStatus(res.Error.Code))
}

func (s *Server) replays(w http.ResponseWriter, r *http.Request) Replays {
	if s.o.Replays == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "this server keeps no replay scripts", ""))
	}
	return s.o.Replays
}

// listReplays lists the library: name, size, steps, parameters and the secrets each script
// names (never values). A file that does not parse is listed with its problem.
func (s *Server) listReplays(w http.ResponseWriter, r *http.Request) {
	rp := s.replays(w, r)
	if rp == nil {
		return
	}
	list, err := rp.Replays().List()
	if err != nil {
		s.writeReplayErr(w, r, action.Wrap(err, replay.CodeInvalid, "the script folder could not be read", ""))
		return
	}
	if list == nil {
		list = []replay.Info{}
	}
	s.writeData(w, r, map[string]any{"replays": list})
}

// getReplay returns one script, checked as a run would check it.
func (s *Server) getReplay(w http.ResponseWriter, r *http.Request) {
	rp := s.replays(w, r)
	if rp == nil {
		return
	}
	sc, _, err := rp.LoadReplay(r.PathValue("name"))
	if err != nil {
		s.writeReplayErr(w, r, err)
		return
	}
	s.writeData(w, r, map[string]any{"replay": sc})
}

// putReplay stores a script sent as the body. ?force=true replaces one of the same name.
func (s *Server) putReplay(w http.ResponseWriter, r *http.Request) {
	rp := s.replays(w, r)
	if rp == nil {
		return
	}
	b, ok := s.readBody(w, r, maxReplayBody)
	if !ok {
		return
	}
	sc, path, err := rp.ImportReplay(r.PathValue("name"), b, boolParam(r.URL.Query().Get("force"), false))
	if err != nil {
		s.writeReplayErr(w, r, err)
		return
	}
	s.writeData(w, r, map[string]any{"name": sc.Name, "path": path, "steps": len(sc.Steps), "secrets": sc.SecretNames()})
}

func (s *Server) deleteReplay(w http.ResponseWriter, r *http.Request) {
	rp := s.replays(w, r)
	if rp == nil {
		return
	}
	name := r.PathValue("name")
	if err := rp.Replays().Delete(name); err != nil {
		s.writeReplayErr(w, r, err)
		return
	}
	s.writeData(w, r, map[string]any{"deleted": name})
}

// saveReplayRequest is the body of POST /v1/sessions/{id}/replay.
type saveReplayRequest struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	From        string            `json:"from,omitempty"`
	To          string            `json:"to,omitempty"`
	Last        int               `json:"last,omitempty"`
	Params      map[string]string `json:"params,omitempty"`
	Force       bool              `json:"force,omitempty"`
}

// saveReplay makes a library script from a session's action log (the session may have ended;
// its recording is enough).
func (s *Server) saveReplay(w http.ResponseWriter, r *http.Request) {
	rp := s.replays(w, r)
	if rp == nil {
		return
	}
	st := rp.Recordings()
	if st == nil {
		s.writeReplayErr(w, r, action.New(record.CodeUnavailable, "the action log is off", "Set record.enabled = true."))
		return
	}
	b, ok := s.readBody(w, r, 64<<10)
	if !ok {
		return
	}
	var q saveReplayRequest
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil {
		s.write(w, r, fail(tools.CodeInvalidParams, "the body must be {name, description, from, to, last, params, force}", ""))
		return
	}
	if q.Name == "" {
		s.write(w, r, fail(tools.CodeInvalidParams, "name is required", "Give a script name such as app.test/login."))
		return
	}
	if q.Last < 0 {
		s.write(w, r, fail(tools.CodeInvalidParams, "last must be positive", ""))
		return
	}
	ref := r.PathValue("id")
	m, found := st.Find(ref)
	if !found {
		s.writeReplayErr(w, r, action.New(record.CodeUnavailable, "there is no recording of session "+strconv.Quote(ref),
			"Check the session name; recordings are kept for record.retention_days."))
		return
	}
	saved, path, body, err := rp.SaveReplay(m.Session, replay.SaveOptions{Name: q.Name, Description: q.Description,
		From: q.From, To: q.To, Last: q.Last, Params: q.Params}, rp.Replays(), q.Force)
	if err != nil {
		s.writeReplayErr(w, r, err)
		return
	}
	sc := saved.Script
	params := make([]string, 0, len(sc.Params))
	for _, p := range sc.Params {
		params = append(params, p.Name)
	}
	data := map[string]any{"name": sc.Name, "path": path, "bytes": len(body), "steps": len(sc.Steps), "params": params,
		"secrets": sc.SecretNames(), "kept": saved.Kept, "dropped": saved.Dropped}
	if len(saved.Warnings) > 0 {
		data["warnings"] = saved.Warnings
	}
	s.writeData(w, r, data)
}
