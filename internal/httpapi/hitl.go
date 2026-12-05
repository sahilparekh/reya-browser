package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/hitl"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// HITL is what the person at this machine does through the operator routes: pause, resume, take
// over and hand back a session, check a profile's sign-in, and answer an agent's secret requests
// (*runtime.Service with its manager). Every route of it takes the operator token only.
type HITL interface {
	Pause(ctx context.Context, c session.Caller, ref string, req session.PauseRequest) (session.PauseInfo, bool, error)
	Resume(ctx context.Context, c session.Caller, ref string) (session.PauseInfo, error)
	Takeover(ctx context.Context, c session.Caller, ref, reason string) (session.PauseInfo, error)
	Handback(ctx context.Context, c session.Caller, ref string) (session.PauseInfo, error)
	CheckProfile(ctx context.Context, name, site string, cookies []string) (hitl.CheckResult, error)
	SecretRequests() []runtime.SecretRequest
	ProvideSecret(id string, value []byte, domains []string) (runtime.SecretRequest, string, error)
}

// serviceHITL adapts the runtime service to HITL.
type serviceHITL struct{ svc *runtime.Service }

func (h serviceHITL) Pause(ctx context.Context, c session.Caller, ref string, req session.PauseRequest) (session.PauseInfo, bool, error) {
	return h.svc.Manager().Pause(ctx, c, ref, req)
}

func (h serviceHITL) Resume(ctx context.Context, c session.Caller, ref string) (session.PauseInfo, error) {
	return h.svc.Manager().Resume(ctx, c, ref)
}

func (h serviceHITL) Takeover(ctx context.Context, c session.Caller, ref, reason string) (session.PauseInfo, error) {
	return h.svc.Takeover(ctx, c, ref, reason)
}

func (h serviceHITL) Handback(ctx context.Context, c session.Caller, ref string) (session.PauseInfo, error) {
	return h.svc.Handback(ctx, c, ref)
}

func (h serviceHITL) CheckProfile(ctx context.Context, name, site string, cookies []string) (hitl.CheckResult, error) {
	return h.svc.CheckProfile(ctx, name, site, cookies)
}

func (h serviceHITL) SecretRequests() []runtime.SecretRequest { return h.svc.SecretRequests() }

func (h serviceHITL) ProvideSecret(id string, value []byte, domains []string) (runtime.SecretRequest, string, error) {
	return h.svc.ProvideSecret(id, value, domains)
}

// hitlRoutes adds the operator routes of HITL.
func (s *Server) hitlRoutes(add func(string, route)) {
	add("/v1/sessions/{id}/pause", route{http.MethodPost: {classOperator, s.pauseSession}})
	add("/v1/sessions/{id}/resume", route{http.MethodPost: {classOperator, s.resumeSession}})
	add("/v1/sessions/{id}/takeover", route{http.MethodPost: {classOperator, s.takeoverSession}})
	add("/v1/sessions/{id}/handback", route{http.MethodPost: {classOperator, s.handbackSession}})
	add("/v1/profiles/{name}/check", route{http.MethodGet: {classOperator, s.checkProfile}})
	add("/v1/secrets/requests", route{http.MethodGet: {classOperator, s.listSecretRequests}})
	add("/v1/secrets/requests/{id}", route{http.MethodPost: {classOperator, s.provideSecret}})
}

// hitlCall runs an operator action with the call bookkeeping every route has (refused while the
// server drains, cancelled when it gives up).
func (s *Server) hitlCall(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context) *tools.Result) {
	if s.o.HITL == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "this server does not hand sessions to a person", ""))
		return
	}
	end, refused := s.begin()
	if refused != nil {
		s.write(w, r, refused)
		return
	}
	defer end()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.base, cancel)()
	s.write(w, r, fn(ctx))
}

// pauseBody is the body of the pause and takeover routes; both fields are optional.
type pauseBody struct {
	Reason string `json:"reason"`
	// Private also hides the page from the agent while paused (snapshots, reads, screenshots).
	Private bool `json:"private"`
}

func (s *Server) readPauseBody(w http.ResponseWriter, r *http.Request) (pauseBody, bool) {
	var p pauseBody
	b, ok := s.readBody(w, r, s.o.MaxBodyBytes)
	if !ok {
		return p, false
	}
	if len(b) > 0 {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			s.write(w, r, fail(tools.CodeInvalidParams, "the body must be {\"reason\": text, \"private\": bool}", ""))
			return p, false
		}
	}
	return p, true
}

func (s *Server) pauseSession(w http.ResponseWriter, r *http.Request) {
	p, ok := s.readPauseBody(w, r)
	if !ok {
		return
	}
	s.hitlCall(w, r, func(ctx context.Context) *tools.Result {
		reason := p.Reason
		if reason == "" {
			reason = "paused by the operator"
		}
		info, created, err := s.o.HITL.Pause(ctx, operatorCaller, r.PathValue("id"),
			session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseManual, Reason: reason, Private: p.Private})
		if err != nil {
			return tools.ErrorResult(err)
		}
		s.log.Info("an operator paused a session", "session", r.PathValue("id"), "pause", info.ID)
		return &tools.Result{OK: true, Changed: created || info.By == session.PauseByOperator, Data: map[string]any{"paused": info}}
	})
}

func (s *Server) resumeSession(w http.ResponseWriter, r *http.Request) {
	if !s.noBody(w, r) {
		return
	}
	s.hitlCall(w, r, func(ctx context.Context) *tools.Result {
		info, err := s.o.HITL.Resume(ctx, operatorCaller, r.PathValue("id"))
		if err != nil {
			return tools.ErrorResult(err)
		}
		s.log.Info("an operator resumed a session", "session", r.PathValue("id"), "pause", info.ID)
		return &tools.Result{OK: true, Changed: true, Data: map[string]any{"resumed": info}}
	})
}

func (s *Server) takeoverSession(w http.ResponseWriter, r *http.Request) {
	p, ok := s.readPauseBody(w, r)
	if !ok {
		return
	}
	s.hitlCall(w, r, func(ctx context.Context) *tools.Result {
		info, err := s.o.HITL.Takeover(ctx, operatorCaller, r.PathValue("id"), p.Reason)
		if err != nil {
			res := tools.ErrorResult(err)
			if info.ID != "" {
				res.Data = map[string]any{"paused": info}
			}
			return res
		}
		s.log.Info("an operator took a session over", "session", r.PathValue("id"), "pause", info.ID)
		return &tools.Result{OK: true, Changed: true, Data: map[string]any{"paused": info}}
	})
}

func (s *Server) handbackSession(w http.ResponseWriter, r *http.Request) {
	if !s.noBody(w, r) {
		return
	}
	s.hitlCall(w, r, func(ctx context.Context) *tools.Result {
		info, err := s.o.HITL.Handback(ctx, operatorCaller, r.PathValue("id"))
		if err != nil {
			return tools.ErrorResult(err)
		}
		s.log.Info("an operator handed a session back", "session", r.PathValue("id"), "pause", info.ID)
		return &tools.Result{OK: true, Changed: true, Data: map[string]any{"resumed": info}}
	})
}

// checkProfile answers GET /v1/profiles/{name}/check?site=HOST[&cookie=NAME]…: whether the
// profile is probably signed in to the site, from its cookie names and expiry alone.
func (s *Server) checkProfile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	site := strings.TrimSpace(q.Get("site"))
	if site == "" {
		s.write(w, r, fail(tools.CodeInvalidParams, "site is required", "Add ?site=app.example.com, and cookie=NAME for each sign-in cookie you know."))
		return
	}
	var cookies []string
	for _, c := range q["cookie"] {
		for _, n := range strings.Split(c, ",") {
			if n = strings.TrimSpace(n); n != "" {
				cookies = append(cookies, n)
			}
		}
	}
	s.hitlCall(w, r, func(ctx context.Context) *tools.Result {
		res, err := s.o.HITL.CheckProfile(ctx, r.PathValue("name"), site, cookies)
		if err != nil {
			return tools.ErrorResult(err)
		}
		return &tools.Result{OK: true, Text: res.Summary(), Data: res}
	})
}

func (s *Server) listSecretRequests(w http.ResponseWriter, r *http.Request) {
	s.hitlCall(w, r, func(context.Context) *tools.Result {
		list := s.o.HITL.SecretRequests()
		return &tools.Result{OK: true, Data: map[string]any{"requests": list, "count": len(list)}}
	})
}

// provideBody answers a secret request. The value is never logged or echoed.
type provideBody struct {
	Value   string   `json:"value"`
	Domains []string `json:"domains"`
}

// provideSecret answers an agent's secret request with the person's value. Only the operator
// token reaches it; the answer names the secret and where it was kept, never the value.
func (s *Server) provideSecret(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r, s.o.MaxSecretsBytes)
	if !ok {
		return
	}
	var p provideBody
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	err := dec.Decode(&p)
	clear(body)
	if err != nil || p.Value == "" {
		s.write(w, r, fail(tools.CodeInvalidParams, `the body must be {"value": text, "domains": [sites]} with a value`,
			"The request's own sites are used when domains is left out."))
		return
	}
	value := []byte(p.Value)
	p.Value = ""
	defer clear(value)
	s.hitlCall(w, r, func(context.Context) *tools.Result {
		req, store, err := s.o.HITL.ProvideSecret(r.PathValue("id"), value, p.Domains)
		if err != nil {
			return tools.ErrorResult(err)
		}
		s.log.Info("a secret request was answered", "request", req.ID, "name", req.Name, "session", req.Session, "store", store)
		return &tools.Result{OK: true, Session: req.Session, Changed: true,
			Data: map[string]any{"status": "provided", "request": req.ID, "name": req.Name, "store": store}}
	})
}

// noBody refuses a body on a route that takes none.
func (s *Server) noBody(w http.ResponseWriter, r *http.Request) bool {
	b, ok := s.readBody(w, r, s.o.MaxBodyBytes)
	if !ok {
		return false
	}
	if len(strings.TrimSpace(string(b))) > 0 && strings.TrimSpace(string(b)) != "{}" {
		s.write(w, r, fail(tools.CodeInvalidParams, "this route takes no body", ""))
		return false
	}
	return true
}
