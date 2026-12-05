package httpapi

import (
	"net/http"
	"sort"
	"strconv"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// putSecrets replaces the host secrets of one session. Only the operator token reaches it, so
// an agent can never hand itself a secret. The body is the same JSON list the start-up
// hand-over takes. Values are never logged or echoed: the answer names the secrets and counts
// them, and every error names an entry, never its value.
func (s *Server) putSecrets(w http.ResponseWriter, r *http.Request) {
	if s.o.Secrets == nil {
		s.write(w, r, fail(CodeHostSecretsOff, "this service does not take secrets from the host",
			`Set secrets.source to "host" or "vault+host" and restart the service.`))
		return
	}
	body, ok := s.readBody(w, r, s.o.MaxSecretsBytes)
	if !ok {
		return
	}
	list, err := runtime.ParseHostSecrets(body)
	clear(body)
	defer func() {
		for i := range list {
			list[i].Value = ""
		}
	}()
	if err != nil {
		s.write(w, r, fail(tools.CodeInvalidParams, err.Error(), "Send a JSON list of secrets, the same form as the start-up hand-over."))
		return
	}
	if err := runtime.ValidateHostSecrets(list); err != nil {
		s.write(w, r, fail(tools.CodeInvalidParams, err.Error(), "Fix the named entry and send the whole list again."))
		return
	}
	info, ok := s.findSession(operatorCaller, r.PathValue("id"))
	if !ok {
		s.write(w, r, fail(session.CodeNotFound, "there is no session "+quote(r.PathValue("id")),
			"Secrets are handed over for a session that is open; open it first."))
		return
	}
	// By id: if the session closes meanwhile the store refuses, and a later session that takes
	// the name never sees these secrets.
	if err := s.o.Secrets.Set(info.ID, list); err != nil {
		if action.CodeOf(err) == session.CodeNotFound {
			s.write(w, r, fail(session.CodeNotFound, "session "+quote(info.Name)+" is no longer open",
				"List the sessions, and hand the secrets over to one that is open."))
			return
		}
		s.write(w, r, fail(tools.CodeInvalidParams, err.Error(), "Fix the named entry and send the whole list again."))
		return
	}
	names := make([]string, 0, len(list))
	for _, h := range list {
		if n, err := vault.NormalizeName(h.Name); err == nil {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	s.log.Info("host secrets handed over", "session", info.Name, "count", len(names))
	s.write(w, r, &tools.Result{OK: true, Session: info.Name, Changed: true,
		Data: map[string]any{"secrets": names, "count": len(names)}})
}

// deleteSecrets forgets the host secrets of a session. Values already typed into pages stay
// masked in output until the service stops.
func (s *Server) deleteSecrets(w http.ResponseWriter, r *http.Request) {
	if s.o.Secrets == nil {
		s.write(w, r, fail(CodeHostSecretsOff, "this service does not take secrets from the host", ""))
		return
	}
	if r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
		s.write(w, r, fail(tools.CodeInvalidParams, "DELETE takes no body", ""))
		return
	}
	info, ok := s.findSession(operatorCaller, r.PathValue("id"))
	if !ok {
		s.write(w, r, fail(session.CodeNotFound, "there is no session "+quote(r.PathValue("id")),
			"A session's host secrets go when it closes."))
		return
	}
	if err := s.o.Secrets.Set(info.ID, nil); err != nil {
		if action.CodeOf(err) == session.CodeNotFound {
			s.write(w, r, fail(session.CodeNotFound, "session "+quote(info.Name)+" is no longer open; its secrets went with it", ""))
			return
		}
		s.write(w, r, fail(tools.CodeInvalidParams, err.Error(), ""))
		return
	}
	s.log.Info("host secrets cleared", "session", info.Name)
	s.write(w, r, &tools.Result{OK: true, Session: info.Name, Changed: true, Data: map[string]any{"secrets": []string{}, "count": 0}})
}

// quote quotes a caller-supplied name for a message, cut to a readable length.
func quote(s string) string {
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80]) + "…"
	}
	return strconv.Quote(s)
}
