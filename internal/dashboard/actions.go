package dashboard

import (
	"errors"
	"net/http"
	"os"
	"strconv"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// ActionLog is implemented by a Backend that keeps an action log of its sessions; the session
// page then shows it. Entries were masked when they were stored, and every answer is masked again
// on its way out.
type ActionLog interface {
	// Actions returns a session's entries after seq after (the last ones when after is 0).
	Actions(id string, after int64) (record.Page, error)
	// ActionThumb returns a stored screenshot named by an entry ("thumbs/<file>").
	ActionThumb(id, file string) ([]byte, error)
}

// recentActions is how many entries a first read of the action log returns.
const recentActions = 50

// sessionActions returns a session's action log after ?after=.
func (h *Handler) sessionActions(w http.ResponseWriter, r *http.Request) {
	al, ok := h.b.(ActionLog)
	if !ok {
		h.fail(w, http.StatusNotFound, string(record.CodeUnavailable), "this service keeps no action log", "")
		return
	}
	info, ok := h.findSession(r.PathValue("id"))
	if !ok {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "there is no session "+quote(r.PathValue("id")), "")
		return
	}
	var after int64
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", "after must be an entry number", "")
			return
		}
		after = n
	}
	pg, err := al.Actions(info.ID, after)
	if err != nil {
		if action.CodeOf(err) == record.CodeUnavailable {
			// Nothing logged yet (or the log is off): an empty log, not an error on the page.
			h.ok(w, record.Page{Session: info.ID, Entries: []record.Entry{}, Next: after})
			return
		}
		h.failErr(w, err)
		return
	}
	h.ok(w, pg)
}

// actionThumb returns one stored screenshot of a session's action log.
func (h *Handler) actionThumb(w http.ResponseWriter, r *http.Request) {
	al, ok := h.b.(ActionLog)
	info, found := h.findSession(r.PathValue("id"))
	if !ok || !found {
		h.fail(w, http.StatusNotFound, string(record.CodeUnavailable), "no such screenshot", "")
		return
	}
	b, err := al.ActionThumb(info.ID, r.PathValue("file"))
	if err != nil || len(b) == 0 {
		if err == nil || errors.Is(err, os.ErrNotExist) || action.CodeOf(err) == record.CodeUnavailable {
			h.fail(w, http.StatusNotFound, string(record.CodeUnavailable), "no such screenshot", "")
			return
		}
		h.failErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// Actions implements ActionLog.
func (b serviceBackend) Actions(id string, after int64) (record.Page, error) {
	st := b.svc.Recordings()
	if st == nil {
		return record.Page{}, action.New(record.CodeUnavailable, "the action log is off", "")
	}
	q := record.Query{After: after, Limit: 200}
	if after == 0 {
		q.Last = recentActions
	}
	return st.Read(id, q)
}

// ActionThumb implements ActionLog.
func (b serviceBackend) ActionThumb(id, file string) ([]byte, error) {
	st := b.svc.Recordings()
	if st == nil {
		return nil, action.New(record.CodeUnavailable, "the action log is off", "")
	}
	return st.Thumb(id, "thumbs/"+file)
}
