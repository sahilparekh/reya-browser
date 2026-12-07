// Package httpapi serves the tool registry and the operator channel over a local HTTP API, for
// a long-running service that several agents and host programs share.
//
// Every tool runs through one route, POST /v1/{tool}, on the same registry, caller identity and
// renderer the MCP server uses, so a call answers the same over both. A few thin aliases cover
// sessions, health and version. Host programs hand secrets for a session over on a route that
// takes a separate operator token, which agents never hold.
//
// The API serves this machine only (unless the service was told otherwise, see ListenRemote).
// Pages in the driven browser can send requests to loopback addresses, so every request needs a
// bearer token and no foreign Origin, a request over TCP needs a loopback Host (against DNS
// rebinding), and no CORS headers are ever sent. A Unix socket is guarded by its file mode, and
// browsers cannot reach one, so its requests may carry any Host.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/dashboard"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/mcp"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// API is the version of this API, sent in the X-RB-API header of every response.
const API = 1

// ClientHeader carries the client id a client handshake issued.
const ClientHeader = "X-Reya-Client"

// Defaults for Options.
const (
	DefaultClientIdle      = 15 * time.Minute
	DefaultMaxCallDuration = 30 * time.Minute
	DefaultMaxBodyBytes    = 4 << 20
	DefaultMaxSecretsBytes = 256 << 10
	DefaultMaxInFlight     = 64
	DefaultMaxClients      = 256
	DefaultMaxStreams      = 32
	DefaultPingInterval    = 20 * time.Second
)

// Timeouts of the HTTP server. Tool calls can run for minutes, so there is no whole-request
// read or write timeout: headers and bodies get their own deadlines, the answer gets one when it
// is written, and a call ends when its client goes away.
const (
	readHeaderTimeout = 10 * time.Second
	bodyReadTimeout   = 30 * time.Second
	idleTimeout       = 2 * time.Minute
	maxHeaderBytes    = 64 << 10
	// forcedGrace is how long calls get to return after Shutdown's deadline cancelled them.
	forcedGrace = 10 * time.Second
)

// writeTimeout bounds writing one answer or one streamed event (a variable for tests).
var writeTimeout = 30 * time.Second

// Sessions is what the API needs from the session layer besides tool calls.
type Sessions interface {
	// List describes every session as the caller may see it.
	List(c session.Caller) session.ListResult
	// CloseSession closes a session as the caller (an operator when it is Human).
	CloseSession(ctx context.Context, c session.Caller, ref string, force bool) (session.CloseResult, []session.Notice, error)
	// CanRead reports whether the caller may read a session now (by id or name), without side
	// effects: no notices are taken and no lease is renewed. Event streams ask it before every
	// event they deliver.
	CanRead(c session.Caller, ref string) (session.Info, error)
}

// HostSecretStore keeps the secrets host programs hand over per session (*runtime.HostSecrets).
type HostSecretStore interface {
	// Set replaces the secrets of a live session, by session id; an empty list clears them. A
	// session that closed is refused with SESSION_NOT_FOUND, so a hand-over that races a close
	// can never reach a later session that takes the same name.
	Set(sessionID string, list []runtime.HostSecret) error
}

// EventSource is the event bus (*events.Broker).
type EventSource interface {
	ReadSince(f events.Filter, since uint64, limit int) (evs []events.Event, next uint64, gap *events.Gap)
	Subscribe(f events.Filter, buf int) events.Subscription
}

// Options configure a Server.
type Options struct {
	// AgentToken authorises tool calls and reads. OperatorToken authorises the operator routes:
	// handing over secrets, forced close, shutdown. Both are required and must differ.
	AgentToken, OperatorToken string

	// Registry is the bound tool registry.
	Registry *tools.Registry
	// Render renders a result in a mode. It must mask secrets. Nil means tools.Render.
	Render func(*tools.Result, tools.Mode) string
	// Mask hides secret values in text the API writes outside results (event streams, logs).
	// Nil leaves text as it is.
	Mask func(string) string
	// Wrote, if set, is told the name a client gives itself and the owner id made of it:
	// lists of sessions repeat them, and a value is never labelled inside one.
	Wrote func(texts ...string)
	// Known, if set, counts the changes to the set of values the service hides: an event
	// stream sends an agent only the events captured since the last change (the operator gets
	// them all). Nil sends every event.
	Known *epoch.Clock
	// WithCaller attaches the caller to a call's context. Nil leaves the context as it is.
	WithCaller func(ctx context.Context, c session.Caller) context.Context
	// OnDisconnect runs when a client ends or expires, after its calls returned and before its
	// connection handle is closed (which ends its remaining leases).
	OnDisconnect func(ctx context.Context, c session.Caller)
	// Sessions serves the session routes that are not tool calls (operator close, secrets, event
	// streams). Nil answers those routes with NOT_IMPLEMENTED.
	Sessions Sessions
	// Secrets is the host secret store, nil when the secrets source does not include the host.
	Secrets HostSecretStore
	// HITL serves the operator routes that pause, take over and hand back sessions, check
	// profiles and answer secret requests. Nil answers them with NOT_IMPLEMENTED.
	HITL HITL
	// Telemetry serves /metrics and the operator's webhook routes, and counts tool calls. Nil
	// answers them with NOT_IMPLEMENTED.
	Telemetry Telemetry
	// Events is the event bus for event streams. Nil answers them with NOT_IMPLEMENTED.
	Events EventSource
	// Recordings serves the operator's action log and trace export routes. Nil answers them
	// with NOT_IMPLEMENTED.
	Recordings Recordings
	// Replays serves the operator's replay script library. Nil answers its routes with
	// NOT_IMPLEMENTED.
	Replays Replays
	// Dashboard is the web dashboard served under /ui on TCP listeners, nil for none. Its
	// routes take no bearer token; a browser signs in with a code from POST /v1/dashboard/login.
	Dashboard Dashboard
	// PrivateReads refuses event streams of a session leased to another live client, and ends
	// an open stream (with an "end" event) once another client leases its session.
	PrivateReads bool
	// Tools is "all" (or empty) or a comma-separated list of the tools to serve. Calls run
	// through the MCP server's dispatcher, so the filter, argument handling and caller are the
	// same on both transports.
	Tools string

	// AllowedHosts are Host header values accepted besides loopback names ("name" for any port,
	// or "name:port").
	AllowedHosts []string
	// AllowedOrigins are Origin header values accepted (exact match, such as
	// "http://127.0.0.1:9333"). Any other request that carries an Origin is refused.
	AllowedOrigins []string

	// Version is reported by health and version.
	Version string
	// OnShutdown runs, in its own goroutine, when an operator asks the service to stop. Nil
	// answers the route with NOT_IMPLEMENTED.
	OnShutdown func()
	// StopIfIdle, for a shutdown asked with ?if_idle=1, makes the engine refuse new sessions
	// when none exists and reports whether it did (atomically); the shutdown goes ahead only
	// then. Nil answers such a request with NOT_IMPLEMENTED.
	StopIfIdle func() bool
	// Logger receives diagnostics. Request bodies are never logged.
	Logger *slog.Logger

	// ClientIdle is how long a client may go without a request before it expires and its
	// sessions are closed (default DefaultClientIdle). An open event stream keeps it alive.
	ClientIdle time.Duration
	// MaxCallDuration bounds one tool call (default DefaultMaxCallDuration; negative: none).
	MaxCallDuration time.Duration
	// MaxBodyBytes bounds a tool call's arguments (default DefaultMaxBodyBytes).
	MaxBodyBytes int64
	// MaxSecretsBytes bounds a secrets hand-over (default DefaultMaxSecretsBytes).
	MaxSecretsBytes int64
	// MaxInFlight bounds the calls running at once (default DefaultMaxInFlight).
	MaxInFlight int
	// MaxClients bounds the clients known at once (default DefaultMaxClients).
	MaxClients int
	// MaxStreams bounds the open event streams (default DefaultMaxStreams).
	MaxStreams int
	// PingInterval is how often an idle event stream gets a comment line (default
	// DefaultPingInterval).
	PingInterval time.Duration

	// Remote access (see auth.go). Keys is the API key store, nil for none.
	Keys *apikey.Store
	// TrustedProxies are the reverse proxies whose X-Forwarded-For and X-Forwarded-Proto are
	// believed.
	TrustedProxies []netip.Prefix
	// AgentTokenRemote and OperatorRemote accept those tokens from other machines;
	// InsecureRemote accepts requests from other machines over plain HTTP.
	AgentTokenRemote, OperatorRemote, InsecureRemote bool
	// DashboardRemote serves the dashboard to requests from other machines.
	DashboardRemote bool
	// TLS says the TCP listener speaks HTTPS (for the dashboard's sign-in link).
	TLS bool
	// KeyRate is an API key's default request budget per minute (default DefaultKeyRate).
	KeyRate int
	// KeyCheck is how often the key store is checked for revocations and expiries that end
	// clients and streams (default DefaultKeyCheck).
	KeyCheck time.Duration
	// Publish sends the API's own events (keys, refused sign-ins) to the event bus; nil drops
	// them.
	Publish func(events.Event)

	// NodeInfo describes this service to a front's key (GET /v1/auth); nil tells it nothing.
	NodeInfo func(apikey.Key) cluster.NodeInfo
	// Cluster is the front's routing to its nodes, nil when this service has none.
	Cluster Cluster
}

// Server is the HTTP API. It is an http.Handler; Serve runs it on a listener with the timeouts
// it needs, and Shutdown drains it.
type Server struct {
	o       Options
	log     *slog.Logger
	disp    *mcp.Dispatcher
	mux     *http.ServeMux
	tokens  tokens
	clients *clientTable

	// base is the parent of every call: cancelled only when Shutdown gives up waiting.
	base       context.Context
	cancelBase context.CancelFunc
	// streams ends the event streams when Shutdown starts.
	streams     context.Context
	stopStreams context.CancelFunc

	mu       sync.Mutex
	draining bool
	calls    int
	nstreams int
	idle     chan struct{} // closed when draining and no call runs
	servers  []*http.Server
	addrs    []net.Addr // what Serve listens on, for health
	started  time.Time

	// Remote access (auth.go): the sign-in limiter, and per API key its request budget, its
	// dispatcher, the channel that wakes its streams when it changes, and whether it is being
	// ended. kmu guards the maps.
	auth    *authLimiter
	kmu     sync.Mutex
	buckets map[string]*bucket
	disps   map[string]keyDispatcher
	fronts  map[string]frontBinding // front key id → the front that uses it
	keyWake map[string]chan struct{}
	ending  map[string]bool

	// table lists every route as registered, for tests that must cover them all.
	table []routeEntry
}

// New returns a server. It fails on missing or equal tokens and on a tool filter that names an
// unknown tool.
func New(o Options) (*Server, error) {
	if o.Registry == nil {
		return nil, errors.New("httpapi: no registry")
	}
	tk, err := newTokens(o.AgentToken, o.OperatorToken)
	if err != nil {
		return nil, err
	}
	// The MCP server's dispatcher: the same tool filter, argument handling and caller.
	disp, err := mcp.NewDispatcher(o.Registry, o.Tools, "", o.WithCaller)
	if err != nil {
		return nil, fmt.Errorf("httpapi: %w", err)
	}
	if o.Render == nil {
		o.Render = tools.Render
	}
	if o.Mask == nil {
		o.Mask = func(s string) string { return s }
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.ClientIdle <= 0 {
		o.ClientIdle = DefaultClientIdle
	}
	if o.MaxCallDuration == 0 {
		o.MaxCallDuration = DefaultMaxCallDuration
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if o.MaxSecretsBytes <= 0 {
		o.MaxSecretsBytes = DefaultMaxSecretsBytes
	}
	if o.MaxInFlight <= 0 {
		o.MaxInFlight = DefaultMaxInFlight
	}
	if o.MaxClients <= 0 {
		o.MaxClients = DefaultMaxClients
	}
	if o.MaxStreams <= 0 {
		o.MaxStreams = DefaultMaxStreams
	}
	if o.PingInterval <= 0 {
		o.PingInterval = DefaultPingInterval
	}
	s := &Server{o: o, log: o.Logger, disp: disp, tokens: tk, started: time.Now()}
	s.base, s.cancelBase = context.WithCancel(context.Background())
	s.streams, s.stopStreams = context.WithCancel(context.Background())
	s.clients = newClientTable(o.ClientIdle, o.MaxClients, s.endClient)
	s.initAuth()
	s.routes()
	return s, nil
}

// ForAgent returns a server for the tools of ag and the service it runs on. Options fill in the
// tokens, limits and allow-lists; the rest comes from ag. The tool filter, when Options leave it
// empty, is the service's mcp.tools setting: a tool the user turned off is off on every transport.
func ForAgent(ag *agent.Agent, o Options) (*Server, error) {
	svc := ag.Service()
	reg, err := ag.Registry()
	if err != nil {
		return nil, err
	}
	o.Registry = reg
	o.Render = ag.Render
	o.Mask = svc.Mask
	o.Wrote = svc.Wrote
	o.Known = svc.Known()
	o.WithCaller = agent.WithCaller
	o.OnDisconnect = ag.Disconnect
	o.Sessions = serviceSessions{svc}
	if h := svc.HostSecrets(); h != nil {
		o.Secrets = h
	}
	o.Events = svc.Bus()
	o.Recordings = svc
	o.Replays = svc
	o.HITL = serviceHITL{svc}
	o.Telemetry = svc
	if o.Registry, err = instrumentTools(o.Registry, svc); err != nil {
		return nil, err
	}
	if o.Dashboard == nil {
		o.Dashboard = newDashboard(svc, o)
	}
	o.PrivateReads = svc.Config().Sessions.PrivateReads
	if o.NodeInfo == nil {
		o.NodeInfo = nodeInfoFor(svc, svc.Version())
	}
	if o.Tools == "" {
		o.Tools = svc.Config().MCP.Tools
	}
	if o.Version == "" {
		o.Version = svc.Version()
	}
	if o.AllowedHosts == nil {
		o.AllowedHosts = svc.Config().Server.AllowedHosts
	}
	if o.AllowedOrigins == nil {
		o.AllowedOrigins = svc.Config().Server.AllowedOrigins
	}
	if err := remoteOptions(&o, svc); err != nil {
		return nil, err
	}
	return New(o)
}

// serviceSessions adapts the runtime service to Sessions.
type serviceSessions struct{ svc *runtime.Service }

func (s serviceSessions) List(c session.Caller) session.ListResult { return s.svc.Manager().List(c) }

func (s serviceSessions) CloseSession(ctx context.Context, c session.Caller, ref string, force bool) (session.CloseResult, []session.Notice, error) {
	return s.svc.CloseSession(ctx, c, ref, force)
}

func (s serviceSessions) CanRead(c session.Caller, ref string) (session.Info, error) {
	return s.svc.Manager().CanRead(c, ref)
}

// Serve accepts connections on l until Shutdown or Close. It returns nil after a shutdown.
func (s *Server) Serve(l net.Listener) error {
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		BaseContext:       func(net.Listener) context.Context { return s.base },
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
	}
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		_ = l.Close()
		return nil
	}
	s.servers = append(s.servers, srv)
	s.addrs = append(s.addrs, l.Addr())
	s.mu.Unlock()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Shutdown stops taking calls (new ones get SERVICE_UNAVAILABLE), ends the event streams, waits
// for the calls that run to return, then closes the listeners. When ctx ends first the remaining
// calls are cancelled and get a short grace to return; it then reports ctx's error. Clients'
// connection handles are closed last; their sessions are the service's to close.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	if s.idle == nil {
		s.idle = make(chan struct{})
		if s.calls == 0 {
			close(s.idle)
		}
	}
	idle := s.idle
	servers := append([]*http.Server(nil), s.servers...)
	s.mu.Unlock()
	// Streams end first, with the stopping reason, and are given a moment to write it before
	// requests are cancelled and clients ended below. Live views are connections the HTTP
	// server no longer tracks: the dashboard ends them.
	s.stopStreams()
	if s.o.Dashboard != nil {
		s.closeDashboard(ctx)
	}
	s.waitStreams(ctx, streamEndGrace)

	var err error
	select {
	case <-idle:
		// Already idle: a ctx that has ended too (a Close after a Shutdown) changes nothing.
	default:
		select {
		case <-idle:
		case <-ctx.Done():
			err = ctx.Err()
			s.log.Warn("calls still running at shutdown were cancelled")
			s.cancelBase()
			select {
			case <-idle:
			case <-time.After(forcedGrace):
				s.log.Error("calls did not return after they were cancelled")
			}
		}
	}
	for _, srv := range servers {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forcedGrace)
		if e := srv.Shutdown(sctx); e != nil {
			_ = srv.Close()
		}
		cancel()
	}
	s.cancelBase()
	s.clients.closeAll()
	return err
}

// Close stops at once: running calls are cancelled and connections closed.
func (s *Server) Close() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.Shutdown(ctx)
}

// begin counts a call that runs, or refuses it while draining or at the limit.
func (s *Server) begin() (end func(), res *tools.Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return nil, fail(tools.CodeServiceUnavailable, "the service is stopping", "Retry once it has started again.")
	}
	if s.calls >= s.o.MaxInFlight {
		return nil, fail(CodeBusy, fmt.Sprintf("%d calls are already running", s.calls), "Retry in a moment.")
	}
	s.calls++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.calls--
			if s.calls == 0 && s.idle != nil {
				select {
				case <-s.idle:
				default:
					close(s.idle)
				}
			}
			s.mu.Unlock()
		})
	}, nil
}

// Busy reports whether a client is known, a call runs or an event stream is open: what keeps a
// service with an idle exit running.
func (s *Server) Busy() bool {
	s.mu.Lock()
	busy := s.calls > 0 || s.nstreams > 0
	s.mu.Unlock()
	return busy || s.clients.count() > 0
}

// streamEndGrace bounds how long Shutdown waits for open streams to send their end event.
const streamEndGrace = 2 * time.Second

// waitStreams waits until no event stream is open, for at most d or until ctx ends.
func (s *Server) waitStreams(ctx context.Context, d time.Duration) {
	deadline := time.Now().Add(d)
	for {
		s.mu.Lock()
		n := s.nstreams
		s.mu.Unlock()
		if n == 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *Server) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

// ServeHTTP applies the checks every request passes, then routes it.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = withReqState(r)
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			// The cause, stack included, goes to the internal error hook and the log; the client
			// gets the fixed message and a reference.
			res := tools.ErrorResult(fmt.Errorf("panic serving %s: %v\n%s", r.URL.Path, p, debug.Stack()))
			s.log.Error("panic in a request handler", "path", r.URL.Path, "panic", s.o.Mask(fmt.Sprint(p)))
			if !sw.wrote {
				// Rendered without the configured renderer, which may be what panicked; the
				// message is fixed and holds nothing to mask.
				sw.Header().Set("Content-Type", "application/json")
				sw.Header().Set("X-Reya-Error", string(res.Error.Code))
				sw.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(sw, tools.Render(res, tools.ModeJSON)+"\n")
			}
		}
		s.logRequest(r, sw.status, time.Since(start))
	}()
	h := sw.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-RB-API", fmt.Sprint(API))
	switch {
	// On a Unix socket the socket file's permissions are the guard and the Host header means
	// nothing; a browser cannot reach one. The Origin checks still apply.
	case !onUnixSocket(r) && !s.hostAllowed(r.Host):
		s.write(sw, r, fail(tools.CodeForbiddenOrigin, "this Host is not served", "Use 127.0.0.1, localhost or [::1], or add the name to server.allowed_hosts."))
	case isDashboardPath(r.URL.Path):
		// The dashboard is a web page for the person at this machine: it applies its own
		// checks (sign-in cookie, same origin), and refuses every bearer token.
		switch {
		case s.o.Dashboard == nil || onUnixSocket(r):
			s.write(sw, r, fail(CodeRouteNotFound, "no dashboard is served here", "Open the link `reya-browser dashboard` gives."))
		case !s.o.DashboardRemote && s.remoteRequest(r):
			// Forwarded by a proxy on this machine, or from another machine.
			s.write(sw, r, fail(CodeRouteNotFound, "the dashboard is served to this machine only", "Open it on the machine of the service, or set dashboard.allow_remote."))
		case s.isDraining():
			h.Set("Connection", "close")
			s.write(sw, r, fail(tools.CodeServiceUnavailable, "the service is stopping", "Retry once it has started again."))
		default:
			if _, _, secure := s.origin(r); secure && r.TLS == nil {
				r = dashboard.WithSecure(r) // HTTPS ended at a trusted proxy
			}
			s.o.Dashboard.ServeHTTP(sw, r)
		}
	case !s.originAllowed(r):
		s.write(sw, r, fail(tools.CodeForbiddenOrigin, "requests from web pages are refused", "Call the API from a program, not from a page."))
	case s.isDraining():
		h.Set("Connection", "close")
		s.write(sw, r, fail(tools.CodeServiceUnavailable, "the service is stopping", "Retry once it has started again."))
	default:
		s.mux.ServeHTTP(sw, r)
	}
}

func (s *Server) logRequest(r *http.Request, status int, d time.Duration) {
	if status == 0 {
		status = http.StatusOK
	}
	level := slog.LevelDebug
	if status >= 500 && status != http.StatusNotImplemented {
		level = slog.LevelWarn
	}
	// The path only: queries and bodies are never logged.
	attrs := []any{"method", r.Method, "path", s.o.Mask(r.URL.Path), "status", status, "ms", d.Milliseconds()}
	if p := principalOf(r); p.kind == credKey {
		attrs = append(attrs, "key", p.key.ID)
	}
	s.log.Log(context.Background(), level, "api request", attrs...)
}

// statusWriter records the status for the log. Unwrap lets http.ResponseController reach the
// connection for deadlines and flushing.
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// wantsText reports whether the client asked for the text rendering instead of the envelope.
func wantsText(r *http.Request) bool {
	if f := r.URL.Query().Get("format"); f != "" {
		return f == "text"
	}
	a := r.Header.Get("Accept")
	return strings.Contains(a, "text/plain") && !strings.Contains(a, "application/json")
}

// write sends a result: the JSON envelope, or its text rendering when asked for. The status
// follows the error code; the code is also in X-Reya-Error, for clients of the text form.
func (s *Server) write(w http.ResponseWriter, r *http.Request, res *tools.Result) {
	s.writeStatus(w, r, res, 0)
}

func (s *Server) writeStatus(w http.ResponseWriter, r *http.Request, res *tools.Result, status int) {
	if res == nil {
		res = &tools.Result{OK: true}
	}
	if s.streamedResult(w, res) {
		return
	}
	if status == 0 {
		status = http.StatusOK
		if res.Error != nil {
			status = statusFor(res.Error.Code)
		}
	}
	mode, ctype := tools.ModeJSON, "application/json"
	var body string
	asMCP := wantsMCP(r)
	switch {
	case asMCP:
		ctype = MCPContentType
		w.Header().Set(FormatHeader, FormatMCP)
		body = string(s.mcpResultLine(res))
	case wantsText(r):
		mode, ctype = tools.ModeText, "text/plain; charset=utf-8"
		fallthrough
	default:
		body = s.o.Render(res, mode)
		if res.Image != nil && !res.IsError() {
			if mode == tools.ModeJSON {
				body = tools.AppendImageJSON(body, res.Image)
			} else {
				body += fmt.Sprintf("\nimage %s, %d bytes: ask for application/json to receive it", res.Image.MIME, len(res.Image.Data))
			}
		}
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	if res.Error != nil {
		h.Set("X-Reya-Error", string(res.Error.Code))
		retryAfter(h, res)
	}
	if status == http.StatusUnauthorized {
		h.Set("WWW-Authenticate", `Bearer realm="reya-browser"`)
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	if mode == tools.ModeJSON && !asMCP || !strings.HasSuffix(body, "\n") {
		_, _ = io.WriteString(w, "\n")
	}
}

// writeData sends a successful envelope with data.
func (s *Server) writeData(w http.ResponseWriter, r *http.Request, data any) {
	s.write(w, r, &tools.Result{OK: true, Data: data})
}

// writeJSON sends a plain JSON object (health).
func (s *Server) writeJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(`{}`)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(b, '\n'))
}

// dashboardCloseWait bounds how long Shutdown waits for the dashboard's live viewers to end.
const dashboardCloseWait = 10 * time.Second

// closeDashboard ends the dashboard's live viewers, waiting at most dashboardCloseWait (or
// until ctx ends): a viewer that does not end must not keep the service from stopping.
func (s *Server) closeDashboard(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.o.Dashboard.Close()
	}()
	t := time.NewTimer(dashboardCloseWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		s.log.Error("the dashboard's live viewers did not end in time; stopping without them")
	case <-ctx.Done():
		s.log.Warn("the dashboard's live viewers were still ending when the shutdown deadline passed")
	}
}
