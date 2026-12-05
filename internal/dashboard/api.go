package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Limits of request bodies.
const (
	maxBody       = 64 << 10
	maxSecretBody = 256 << 10
)

// CodeVaultUnavailable: the service has no usable vault to store in.
const CodeVaultUnavailable = "VAULT_UNAVAILABLE"

// statusFor maps an error code to an HTTP status.
func statusFor(code string) int {
	switch {
	case code == CodeVaultUnavailable:
		return http.StatusServiceUnavailable
	case strings.HasSuffix(code, "NOT_FOUND"), code == string(vault.CodeUnknown):
		return http.StatusNotFound
	case strings.HasSuffix(code, "NOT_PAUSED"), strings.HasSuffix(code, "EXISTS"), strings.HasSuffix(code, "CLOSED"),
		strings.HasSuffix(code, "PAUSED"), strings.HasSuffix(code, "BUSY"):
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// failErr writes an error from the service. Its message and hint name things, never values.
func (h *Handler) failErr(w http.ResponseWriter, err error) {
	code := string(action.CodeOf(err))
	if code == "" {
		code = "FAILED"
	}
	msg, hint := err.Error(), ""
	var ae *action.Error
	if errors.As(err, &ae) {
		msg, hint = ae.Message, ae.Hint
	}
	h.fail(w, statusFor(code), code, msg, hint)
}

// readJSON decodes a JSON body of at most limit bytes into v. The body buffer is wiped.
func (h *Handler) readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); r.ContentLength != 0 && mt != "application/json" {
		h.fail(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "the body must be JSON", "")
		return false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	defer clear(b)
	if err != nil {
		h.fail(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "the request body is too large or incomplete", "")
		return false
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return true
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", "the body is not the JSON this route takes", "")
		return false
	}
	return true
}

func (h *Handler) call(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	stop := context.AfterFunc(h.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

// ---- overview and sessions ----

func (h *Handler) me(w http.ResponseWriter, _ *http.Request) {
	h.ok(w, map[string]any{"signed_in": true, "version": h.o.Version, "secrets_source": h.b.SecretsSource()})
}

// sessionView is a session as the dashboard lists it.
type sessionView struct {
	session.Info
	Viewers  int `json:"viewers"`
	Requests int `json:"secret_requests"`
}

func (h *Handler) views() []sessionView {
	reqs := map[string]int{}
	for _, q := range h.b.SecretRequests() {
		reqs[q.SessionID]++
	}
	list := h.b.Sessions()
	out := make([]sessionView, 0, len(list))
	for _, i := range list {
		out = append(out, sessionView{Info: i, Viewers: h.hub.Viewers(i.ID), Requests: reqs[i.ID]})
	}
	return out
}

func (h *Handler) listSessions(w http.ResponseWriter, _ *http.Request) {
	reqs := h.b.SecretRequests()
	out := map[string]any{"sessions": h.views(), "secret_requests": len(reqs)}
	if h.o.Remote != nil {
		remote := h.o.Remote()
		if remote == nil {
			remote = []RemoteSession{}
		}
		out["node_sessions"] = remote
	}
	h.ok(w, out)
}

func (h *Handler) getSession(w http.ResponseWriter, r *http.Request) {
	info, ok := h.findSession(r.PathValue("id"))
	if !ok {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "there is no session "+quote(r.PathValue("id")), "")
		return
	}
	tabs, _ := h.b.Tabs(info.ID)
	var reqs []any
	for _, q := range h.b.SecretRequests() {
		if q.SessionID == info.ID {
			reqs = append(reqs, q)
		}
	}
	h.ok(w, map[string]any{"session": sessionView{Info: info, Viewers: h.hub.Viewers(info.ID), Requests: len(reqs)},
		"tabs": tabs, "secret_requests": reqs})
}

type pauseBody struct {
	Reason  string `json:"reason"`
	Private bool   `json:"private"`
}

func (h *Handler) pauseSession(w http.ResponseWriter, r *http.Request) {
	var p pauseBody
	if !h.readJSON(w, r, maxBody, &p) {
		return
	}
	info, ok := h.findSession(r.PathValue("id"))
	if !ok {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "there is no session "+quote(r.PathValue("id")), "")
		return
	}
	if p.Reason == "" {
		p.Reason = "paused from the dashboard"
	}
	ctx, done := h.call(r)
	defer done()
	pi, err := h.b.Pause(ctx, info.ID, p.Reason, p.Private)
	if err != nil {
		h.failErr(w, err)
		return
	}
	h.log.Info("the dashboard paused a session", "session", info.Name, "pause", pi.ID)
	h.ok(w, map[string]any{"paused": pi})
}

func (h *Handler) resumeSession(w http.ResponseWriter, r *http.Request) {
	var p struct{}
	if !h.readJSON(w, r, maxBody, &p) {
		return
	}
	info, ok := h.findSession(r.PathValue("id"))
	if !ok {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "there is no session "+quote(r.PathValue("id")), "")
		return
	}
	ctx, done := h.call(r)
	defer done()
	pi, err := h.b.Resume(ctx, info.ID)
	if err != nil {
		h.failErr(w, err)
		return
	}
	h.log.Info("the dashboard resumed a session", "session", info.Name, "pause", pi.ID)
	h.ok(w, map[string]any{"resumed": pi})
}

// eventView is one event as the dashboard shows it.
type eventView struct {
	Seq  uint64          `json:"seq"`
	TS   time.Time       `json:"ts"`
	Type string          `json:"type"`
	Tab  string          `json:"tab,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// recentEvents is how many events a first look at a session shows.
const recentEvents = 100

// sessionEvents returns a session's events after ?since= (the most recent ones without it).
func (h *Handler) sessionEvents(w http.ResponseWriter, r *http.Request) {
	info, ok := h.findSession(r.PathValue("id"))
	if !ok {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "there is no session "+quote(r.PathValue("id")), "")
		return
	}
	var since uint64
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", "since must be an event number", "")
			return
		}
		since = n
	}
	var all []events.Event
	next := since
	for range 50 {
		evs, n := h.b.Events(info.ID, next, events.MaxReadLimit)
		all = append(all, evs...)
		if len(all) > recentEvents {
			all = all[len(all)-recentEvents:]
		}
		if n <= next || len(evs) == 0 {
			if n > next {
				next = n
			}
			break
		}
		next = n
	}
	out := make([]eventView, 0, len(all))
	for _, e := range all {
		out = append(out, eventView{Seq: e.Seq, TS: e.TS, Type: e.Type, Tab: e.Tab, Data: e.Data})
	}
	h.ok(w, map[string]any{"events": out, "next": next})
}

// thumbnail serves a small picture of a session's active tab: the live view's latest frame when
// someone watches, otherwise a capture, kept for a few seconds.
func (h *Handler) thumbnail(w http.ResponseWriter, r *http.Request) {
	info, ok := h.findSession(r.PathValue("id"))
	if !ok || info.State != session.StateReady {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "no picture of that session", "")
		return
	}
	jpeg, ok := h.hub.LatestFrame(info.ID, h.activeTab(info.ID), 5*time.Second)
	if !ok {
		h.thumbMu.Lock()
		t, have := h.thumbs[info.ID]
		h.thumbMu.Unlock()
		if have && time.Since(t.at) < 4*time.Second {
			jpeg = t.jpeg
		} else {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			var err error
			jpeg, err = h.b.Thumbnail(ctx, info.ID)
			cancel()
			if err != nil || len(jpeg) == 0 {
				h.fail(w, http.StatusNotFound, "NO_PICTURE", "the session's tab could not be captured now", "")
				return
			}
			h.thumbMu.Lock()
			for id, t := range h.thumbs {
				if time.Since(t.at) > time.Minute {
					delete(h.thumbs, id)
				}
			}
			h.thumbs[info.ID] = thumb{jpeg: jpeg, at: time.Now()}
			h.thumbMu.Unlock()
		}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(jpeg)
}

func (h *Handler) activeTab(id string) string {
	tabs, err := h.b.Tabs(id)
	if err != nil {
		return ""
	}
	for _, t := range tabs {
		if t.Active {
			return t.ID
		}
	}
	return ""
}

// ---- secret requests ----

func (h *Handler) listRequests(w http.ResponseWriter, _ *http.Request) {
	list := h.b.SecretRequests()
	h.ok(w, map[string]any{"requests": list})
}

// provideBody answers a secret request. The value is never logged or echoed.
type provideBody struct {
	Value   string   `json:"value"`
	Domains []string `json:"domains"`
}

func (h *Handler) provide(w http.ResponseWriter, r *http.Request) {
	var p provideBody
	if !h.readJSON(w, r, maxSecretBody, &p) {
		return
	}
	value := []byte(p.Value)
	p.Value = ""
	defer clear(value)
	if len(value) == 0 {
		h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", "the value is empty", "")
		return
	}
	var domains []string
	for _, d := range p.Domains {
		if d = strings.TrimSpace(d); d != "" {
			domains = append(domains, d)
		}
	}
	req, store, err := h.b.ProvideSecret(r.PathValue("id"), value, domains)
	if err != nil {
		h.failErr(w, err)
		return
	}
	h.log.Info("a secret request was answered from the dashboard", "request", req.ID, "name", req.Name, "session", req.Session, "store", store)
	h.ok(w, map[string]any{"status": "provided", "request": req.ID, "name": req.Name, "store": store, "sites": req.Sites})
}

// ---- vault ----

func (h *Handler) vault() (Vault, bool, error) {
	v, err := h.b.Vault()
	if v == nil {
		if err == nil {
			err = action.New(CodeVaultUnavailable, "this service has no vault",
				"Add the first secret with `reya-browser secret add NAME --domains SITE`, then restart the service.")
		} else {
			err = action.Wrap(err, CodeVaultUnavailable, "the vault cannot be used: "+string(action.CodeOf(err)),
				"Check the vault key (`reya-browser doctor`), then restart the service.")
		}
		return nil, false, err
	}
	return v, true, nil
}

func (h *Handler) listVault(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{"source": h.b.SecretsSource()}
	v, ok, err := h.vault()
	if !ok {
		var ae *action.Error
		if errors.As(err, &ae) {
			out["unavailable"] = map[string]string{"code": string(ae.Code), "message": ae.Message, "hint": ae.Hint}
		}
		out["secrets"] = []vault.Meta{}
		h.ok(w, out)
		return
	}
	list, _ := v.List(0, 0)
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	st := v.Status()
	out["secrets"] = list
	out["read_only"] = st.ReadOnly
	out["unreadable"] = st.Unreadable
	h.ok(w, out)
}

// vaultBody adds or changes a secret. Without a value only the scope and note change.
type vaultBody struct {
	Value     string   `json:"value"`
	Kind      string   `json:"kind"`
	Domains   []string `json:"domains"`
	AnyDomain bool     `json:"any_domain"`
	Note      *string  `json:"note"`
}

func (h *Handler) putVault(w http.ResponseWriter, r *http.Request) {
	var p vaultBody
	if !h.readJSON(w, r, maxSecretBody, &p) {
		return
	}
	value := []byte(p.Value)
	p.Value = ""
	defer clear(value)
	v, ok, err := h.vault()
	if !ok {
		h.failErr(w, err)
		return
	}
	name := r.PathValue("name")
	scope := vault.ScopeUpdate{AnyDomain: p.AnyDomain, Note: p.Note}
	var domains []string
	for _, d := range p.Domains {
		if d = strings.TrimSpace(d); d != "" {
			domains = append(domains, d)
		}
	}
	if len(domains) > 0 {
		scope.Domains = &domains
	} else if p.AnyDomain {
		scope.Domains = vault.StringList()
	}
	if len(value) == 0 {
		if p.Kind != "" {
			h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", "the kind changes only with a new value", "Enter the value again to change its kind.")
			return
		}
		meta, err := v.UpdateScope(name, scope, vault.ActorDashboard)
		if err != nil {
			h.failErr(w, err)
			return
		}
		h.log.Info("a secret's scope was changed from the dashboard", "name", meta.Name)
		h.ok(w, map[string]any{"secret": meta, "created": false})
		return
	}
	var kind vault.Kind
	if p.Kind != "" {
		if kind, err = vault.ParseKind(p.Kind); err != nil {
			h.failErr(w, err)
			return
		}
	}
	if scope.Domains == nil && !h.exists(v, name) {
		// A new secret needs its sites; a new value for an existing one keeps them.
		h.fail(w, http.StatusBadRequest, string(vault.CodeScopeInvalid), "give the sites the secret may be typed on",
			"List them (example.com, *.example.com), or allow any site.")
		return
	}
	res, err := v.Put(vault.PutRequest{Name: name, Kind: kind, Value: value, Scope: scope, Actor: vault.ActorDashboard})
	if err != nil {
		h.failErr(w, err)
		return
	}
	h.log.Info("a secret was stored from the dashboard", "name", res.Meta.Name, "created", res.Created)
	h.ok(w, map[string]any{"secret": res.Meta, "created": res.Created, "warnings": res.Warnings})
}

func (h *Handler) exists(v Vault, name string) bool {
	n, err := vault.NormalizeName(name)
	if err != nil {
		return false
	}
	list, _ := v.List(0, 0)
	for _, m := range list {
		if m.Name == n {
			return true
		}
	}
	return false
}

func (h *Handler) deleteVault(w http.ResponseWriter, r *http.Request) {
	v, ok, err := h.vault()
	if !ok {
		h.failErr(w, err)
		return
	}
	if err := v.Delete(r.PathValue("name"), vault.ActorDashboard); err != nil {
		h.failErr(w, err)
		return
	}
	h.log.Info("a secret was deleted from the dashboard", "name", r.PathValue("name"))
	h.ok(w, map[string]any{"deleted": r.PathValue("name")})
}
