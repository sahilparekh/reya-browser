package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// operatorCaller is who operator routes act as: a person, who may close sessions leased to a
// live agent.
var operatorCaller = session.Caller{Owner: "api:operator", Human: true}

// route is one path's handlers by method, each with the token class it takes.
type route map[string]routeHandler

type routeHandler struct {
	class class
	h     http.HandlerFunc
}

func (s *Server) routes() {
	m := http.NewServeMux()
	add := func(pattern string, rt route) {
		if strings.HasPrefix(pattern, "/v1/sessions/{id}") {
			// On a front, every operator route about a session that runs on a node says where it
			// is instead of acting (localSession lets other credentials through).
			for m, h := range rt {
				if h.class != classAgent {
					h.h = s.localSession(h.h)
					rt[m] = h
				}
			}
		}
		s.table = append(s.table, routeEntry{pattern: pattern, route: rt})
		m.HandleFunc(pattern, s.dispatchMethod(rt))
	}

	// HEAD answers like GET without a body (the server drops it), for probes that only look at
	// the status.
	health := route{http.MethodGet: {classAny, s.health}, http.MethodHead: {classAny, s.health}}
	add("/health", health)
	add("/v1/health", health)
	add("/v1/version", route{http.MethodGet: {classAny, s.version}})
	add("/v1/tools", route{http.MethodGet: {classAgent, s.listTools}})

	add("/v1/clients", route{http.MethodPost: {classAgent, s.createClient}})
	add("/v1/clients/{id}", route{http.MethodDelete: {classAgent, s.deleteClient}})
	add("/v1/clients/{id}/ping", route{http.MethodPost: {classAgent, s.pingClient}})

	add("/v1/sessions", route{
		http.MethodGet:  {classAgent, s.withClient(s.listSessions)},
		http.MethodPost: {classAgent, s.withClient(s.createSession)},
	})
	add("/v1/sessions/{id}", route{
		http.MethodGet:    {classAgent, s.withClient(s.getSession)},
		http.MethodDelete: {classAny, s.closeSession},
	})
	add("/v1/sessions/{id}/secrets", route{
		http.MethodPut:    {classOperator, s.putSecrets},
		http.MethodDelete: {classOperator, s.deleteSecrets},
	})
	add("/v1/sessions/{id}/events", route{http.MethodGet: {classAgent, s.withClient(s.sessionEvents)}})
	// /v1/events is both the events tool (POST) and the event stream (GET).
	add("/v1/events", route{
		http.MethodGet:  {classAgent, s.withClient(s.queryEvents)},
		http.MethodPost: {classAgent, s.withClient(s.callTool)},
	})
	s.hitlRoutes(add)
	s.telemetryRoutes(add)
	s.recordingRoutes(add)
	s.replayRoutes(add)
	s.dashboardRoutes(add)
	s.authRoutes(add)
	add("/v1/admin/shutdown", route{http.MethodPost: {classOperator, s.shutdown}})
	add("/v1/{tool}", route{http.MethodPost: {classAgent, s.withClient(s.callTool)}})
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.authorize(w, r, classAny); !ok {
			return
		}
		s.write(w, r, fail(CodeRouteNotFound, "no route "+r.URL.Path, "Tools are called with POST /v1/{tool}."))
	})
	s.mux = m
}

// dispatchMethod picks the handler for the request's method after checking its token. An
// unknown method still needs a valid token before it learns which methods exist.
func (s *Server) dispatchMethod(rt route) http.HandlerFunc {
	allow := make([]string, 0, len(rt))
	for m := range rt {
		allow = append(allow, m)
	}
	sort.Strings(allow)
	return func(w http.ResponseWriter, r *http.Request) {
		h, ok := rt[r.Method]
		if !ok {
			if _, ok := s.authorize(w, r, classAny); !ok {
				return
			}
			w.Header().Set("Allow", strings.Join(allow, ", "))
			hint := "Use " + strings.Join(allow, " or ") + "."
			if slices.Contains(allow, http.MethodPost) && r.Method == http.MethodGet {
				hint = "Tools are called with POST and a JSON body of their arguments."
			}
			s.write(w, r, fail(CodeMethodNotAllowed, r.Method+" is not allowed here", hint))
			return
		}
		if _, ok := s.authorize(w, r, h.class); !ok {
			return
		}
		h.h(w, r)
	}
}

// ---- service ----

// health identifies the service and says where it listens and how busy it is. It needs a token
// like every route, so it can say more than "is this ours".
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if principalOf(r).kind == credKey {
		// An API key's holder is told who answers, not how the service runs.
		s.writeJSON(w, map[string]any{"service": "reya-browser", "version": s.o.Version, "api": API})
		return
	}
	s.mu.Lock()
	listeners := make([]map[string]string, 0, len(s.addrs))
	for _, a := range s.addrs {
		listeners = append(listeners, map[string]string{"network": a.Network(), "address": a.String()})
	}
	s.mu.Unlock()
	out := map[string]any{"service": "reya-browser", "version": s.o.Version, "api": API, "pid": os.Getpid(),
		"uptime_s": int(time.Since(s.started).Seconds()), "listeners": listeners}
	if s.o.Sessions != nil {
		out["sessions"] = len(s.o.Sessions.List(operatorCaller).Sessions)
	}
	if s.o.Keys != nil {
		if err := s.o.Keys.Err(); err != nil {
			out["api_keys_error"] = err.Error()
		}
	}
	if s.o.Cluster != nil && principalOf(r).kind == credOperator {
		// Node addresses and the sessions waiting on them are the operator's to see.
		out["cluster"] = s.o.Cluster.Health()
	}
	s.writeJSON(w, out)
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	s.writeData(w, r, map[string]any{"version": s.o.Version, "api": API})
}

func (s *Server) listTools(w http.ResponseWriter, r *http.Request) {
	s.writeData(w, r, map[string]any{"tools": s.dispatcher(principalOf(r)).Tools()})
}

func (s *Server) shutdown(w http.ResponseWriter, r *http.Request) {
	if s.o.OnShutdown == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "this service cannot be stopped over the API", "Stop it from where it was started."))
		return
	}
	if r.URL.Query().Get("if_idle") == "1" {
		// Only when no session exists or is being created: `reya-browser update` restarts an
		// idle service and must never close someone's sessions.
		if s.o.StopIfIdle == nil {
			s.write(w, r, fail(tools.CodeNotImplemented, "this service cannot be stopped only when idle", "Stop it with a plain shutdown."))
			return
		}
		if !s.o.StopIfIdle() {
			s.writeStatus(w, r, fail(CodeBusy, "sessions are open, so the service was not stopped",
				"Stop it when its sessions are done."), http.StatusConflict)
			return
		}
	}
	s.log.Info("an operator asked the service to stop")
	s.writeData(w, r, map[string]any{"stopping": true})
	go s.o.OnShutdown()
}

// ---- clients ----

func (s *Server) createClient(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r, 4<<10)
	if !ok {
		return
	}
	var p struct {
		Name string `json:"name"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			s.write(w, r, fail(tools.CodeInvalidParams, `the body must be {"name": "..."} or empty`, "Name the agent, or send no body."))
			return
		}
	}
	c, why := s.clients.create(p.Name, principalOf(r))
	if c == nil {
		s.write(w, r, fail(CodeBusy, why, "End clients that are done with DELETE /v1/clients/{id}."))
		return
	}
	if s.o.Wrote != nil {
		s.o.Wrote(p.Name, c.caller.Owner)
	}
	s.log.Debug("api client started", "owner", s.o.Mask(c.caller.Owner))
	s.writeData(w, r, map[string]any{"client": c.id, "owner": c.caller.Owner, "header": ClientHeader,
		"idle_timeout_s": int(s.o.ClientIdle.Seconds())})
}

func (s *Server) pingClient(w http.ResponseWriter, r *http.Request) {
	c := s.clients.acquireFor(r.PathValue("id"), principalOf(r))
	if c == nil {
		s.write(w, r, fail(CodeClientUnknown, "this client id is unknown or has expired", "POST /v1/clients again."))
		return
	}
	s.clients.release(c)
	s.writeData(w, r, map[string]any{"client": c.id, "idle_timeout_s": int(s.o.ClientIdle.Seconds())})
}

func (s *Server) deleteClient(w http.ResponseWriter, r *http.Request) {
	if !s.clients.endFor(r.PathValue("id"), principalOf(r)) {
		s.write(w, r, fail(CodeClientUnknown, "this client id is unknown or has expired", ""))
		return
	}
	s.writeData(w, r, map[string]any{"ended": true})
}

// ---- tool calls ----

func (s *Server) callTool(w http.ResponseWriter, r *http.Request, c *apiClient) {
	tool := r.PathValue("tool")
	if tool == "" {
		tool = strings.TrimPrefix(r.URL.Path, "/v1/")
	}
	args, ok := s.readBody(w, r, s.o.MaxBodyBytes)
	if !ok {
		return
	}
	s.invoke(w, r, c, tool, args)
}

// invoke runs one tool call for a client and writes its result. The call's context ends when
// the client disconnects, when the client is ended, at the call's time limit, and when a
// shutdown stops waiting.
func (s *Server) invoke(w http.ResponseWriter, r *http.Request, c *apiClient, tool string, args json.RawMessage) {
	end, refused := s.begin()
	if refused != nil {
		s.write(w, r, refused)
		return
	}
	defer end()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.base, cancel)()
	defer context.AfterFunc(c.ctx, cancel)()
	p := principalOf(r)
	defer s.keyCalls(p, cancel)()
	limited := ctx
	if s.o.MaxCallDuration > 0 {
		var stop context.CancelFunc
		limited, stop = context.WithTimeout(ctx, s.o.MaxCallDuration)
		defer stop()
	}
	// A forwarding MCP server asked for the call's progress as it runs.
	var progress func(progress, total float64, message string)
	if wantsMCP(r) {
		pw := &progressWriter{ResponseWriter: w, mask: s.o.Mask}
		w, progress = pw, pw.report
	}
	// The MCP server's dispatcher, so a call runs exactly as it would there.
	res := s.dispatcher(p).Dispatch(limited, c.callerFor(p), tool, args, progress)
	if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil && res.Error != nil &&
		res.Error.Code != tools.CodeTimeout {
		res.Error = action.New(tools.CodeTimeout, fmt.Sprintf("the call ran longer than the API's limit of %s", s.o.MaxCallDuration),
			"Split the work into shorter calls.")
		res.OK = false
	}
	s.writeCancelled(w, r, c, res)
}

// writeCancelled writes a call's result. A call that failed because it was cancelled from
// outside says why: the service is stopping (503, retry later), the client was ended elsewhere
// (409, its sessions are gone), or the caller itself went away (499, which only the log sees).
func (s *Server) writeCancelled(w http.ResponseWriter, r *http.Request, c *apiClient, res *tools.Result) {
	failed := res == nil || res.IsError()
	switch {
	case r.Context().Err() != nil && s.base.Err() == nil && (c == nil || c.ctx.Err() == nil):
		// Nobody reads this answer; the status tells the log what happened.
		s.writeStatus(w, r, res, statusClientClosed)
		return
	case !failed:
	case s.base.Err() != nil:
		res = fail(tools.CodeServiceUnavailable, "the call was cancelled because the service is stopping",
			"Retry once it has started again.")
	case c != nil && c.ctx.Err() != nil:
		res = fail(tools.CodeCancelled, "the call was cancelled because this client was ended",
			"Start a new client with POST /v1/clients; its sessions were closed.")
		s.writeStatus(w, r, res, http.StatusConflict)
		return
	}
	s.write(w, r, res)
}

// ---- sessions ----

// sessionArgs builds the session tool's arguments for an alias route.
func sessionArgs(action, name string, extra map[string]any) json.RawMessage {
	m := map[string]any{"action": action}
	if name != "" {
		m["name"] = name
	}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request, c *apiClient) {
	s.invoke(w, r, c, "session", sessionArgs("list", "", nil))
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request, c *apiClient) {
	s.invoke(w, r, c, "session", sessionArgs("get", r.PathValue("id"), nil))
}

// createSession is the session tool's create; the body holds its other arguments.
func (s *Server) createSession(w http.ResponseWriter, r *http.Request, c *apiClient) {
	body, ok := s.readBody(w, r, s.o.MaxBodyBytes)
	if !ok {
		return
	}
	extra := map[string]any{}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := tools.CheckMembers(body); err != nil {
			s.write(w, r, tools.ErrorResult(err))
			return
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&extra); err != nil || extra == nil {
			s.write(w, r, fail(tools.CodeInvalidParams, "the body must be a JSON object of session arguments", `For example {"name":"a","profile":"acme"}.`))
			return
		}
	}
	if a, ok := extra["action"]; ok && a != "create" {
		s.write(w, r, fail(tools.CodeInvalidParams, "POST /v1/sessions only creates sessions", "Leave action out, or call POST /v1/session."))
		return
	}
	delete(extra, "action")
	if s.o.Cluster != nil {
		// A front: where the session goes is the front's to decide, among what the caller may
		// ask for; the session tool itself never sees these.
		node, labels, bad := placementArgs(extra)
		if bad != nil {
			s.write(w, r, bad)
			return
		}
		r = r.WithContext(s.o.Cluster.WithPlacement(r.Context(), node, labels))
	}
	s.invoke(w, r, c, "session", sessionArgs("create", "", extra))
}

// closeSession closes a session. With the agent token it is the session tool's close, under the
// caller's lease; with the operator token it is a person's close, which force=true lets through a
// live agent's lease.
func (s *Server) closeSession(w http.ResponseWriter, r *http.Request) {
	force := false
	switch v := r.URL.Query().Get("force"); v {
	case "", "false", "0":
	case "true", "1":
		force = true
	default:
		s.write(w, r, fail(tools.CodeInvalidParams, "force must be true or false", ""))
		return
	}
	if principalOf(r).class() == classAgent {
		if force {
			s.write(w, r, fail(CodeOperatorOnly, "only an operator may force a session closed",
				"Close your own sessions without force, or ask the user."))
			return
		}
		s.withClient(func(w http.ResponseWriter, r *http.Request, c *apiClient) {
			s.invoke(w, r, c, "session", sessionArgs("close", r.PathValue("id"), nil))
		})(w, r)
		return
	}
	if s.o.Sessions == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "sessions cannot be closed by an operator here", ""))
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
	res, notices, err := s.o.Sessions.CloseSession(ctx, operatorCaller, r.PathValue("id"), force)
	var out *tools.Result
	if err != nil {
		out = tools.ErrorResult(err)
	} else {
		out = &tools.Result{OK: true, Session: res.Name, Changed: true, Data: res}
		s.log.Info("an operator closed a session", "session", res.Name, "force", force)
	}
	for _, n := range notices {
		out.Notices = append(out.Notices, tools.Notice{Type: n.Type, Text: n.Text})
	}
	s.writeCancelled(w, r, nil, out)
}

// findSession finds a session by id, then by name, as the caller sees it.
func (s *Server) findSession(c session.Caller, ref string) (session.Info, bool) {
	if s.o.Sessions == nil || ref == "" {
		return session.Info{}, false
	}
	list := s.o.Sessions.List(c).Sessions
	for _, i := range list {
		if i.ID == ref {
			return i, true
		}
	}
	for _, i := range list {
		if strings.EqualFold(i.Name, ref) {
			return i, true
		}
	}
	return session.Info{}, false
}
