package httpapi

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/dashboard"
	"github.com/sahilparekh/reya-browser/internal/hitl/live"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// CodeDashboardOff: the service serves no dashboard (dashboard.enabled is false), or has no
// TCP listener a browser could reach.
const CodeDashboardOff action.Code = "DASHBOARD_OFF"

// Dashboard is the web dashboard mounted under /ui (*dashboard.Handler). Its routes take no
// bearer token: a browser signs in with a one-time code that only the operator route below
// makes.
type Dashboard interface {
	http.Handler
	// NewLogin makes a one-time sign-in code and returns the path that spends it.
	NewLogin(next string) (path string, ttl time.Duration)
	// SignOutAll signs every browser out.
	SignOutAll() int
	// Close ends the live viewers (their connections are not the HTTP server's any more).
	Close()
}

// newDashboard builds the dashboard of a service, or returns nil when it is turned off.
func newDashboard(svc *runtime.Service, o Options) Dashboard {
	cfg := svc.Config()
	if !cfg.Dashboard.Enabled {
		return nil
	}
	var remote func() []dashboard.RemoteSession
	if o.Cluster != nil {
		c := o.Cluster
		remote = func() []dashboard.RemoteSession {
			var out []dashboard.RemoteSession
			for _, r := range c.Routed() {
				out = append(out, dashboard.RemoteSession(r))
			}
			return out
		}
	}
	return dashboard.New(dashboard.Options{
		Remote:  remote,
		Backend: dashboard.ServiceBackend(svc, cfg.Live.PrivateTakeover),
		Live: live.Options{FPS: cfg.Live.FPS, Quality: cfg.Live.Quality, MaxWidth: cfg.Live.MaxWidth,
			MaxHeight: cfg.Live.MaxHeight, MaxViewers: cfg.Live.MaxViewers},
		AllowRemote:   cfg.Dashboard.AllowRemote,
		LoginSameSite: cfg.Dashboard.LoginSameSite,
		Version:       o.Version,
		Logger:        o.Logger,
	})
}

// isDashboardPath reports a path the dashboard serves.
func isDashboardPath(p string) bool {
	return p == dashboard.Prefix || strings.HasPrefix(p, dashboard.Prefix+"/")
}

// dashboardRoutes adds the operator routes that let the person at this machine into the
// dashboard.
func (s *Server) dashboardRoutes(add func(string, route)) {
	add("/v1/dashboard/login", route{http.MethodPost: {classOperator, s.dashboardLogin}})
	add("/v1/dashboard/signout", route{http.MethodPost: {classOperator, s.dashboardSignOut}})
}

// dashboardLogin makes a one-time sign-in link for the dashboard. It takes the operator token,
// which agents never hold, so no agent can make one.
func (s *Server) dashboardLogin(w http.ResponseWriter, r *http.Request) {
	if s.o.Dashboard == nil {
		s.write(w, r, fail(CodeDashboardOff, "this service serves no dashboard", "Set dashboard.enabled = true and restart the service."))
		return
	}
	b, ok := s.readBody(w, r, 4<<10)
	if !ok {
		return
	}
	var p struct {
		Session string `json:"session"`
	}
	if len(bytes.TrimSpace(b)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			s.write(w, r, fail(tools.CodeInvalidParams, `the body must be {"session": "name or id"} or empty`, ""))
			return
		}
	}
	next := ""
	if p.Session != "" {
		info, found := s.findSession(operatorCaller, p.Session)
		if !found {
			s.write(w, r, fail(session.CodeNotFound, "there is no session "+quote(p.Session), "List the sessions with `reya-browser status`."))
			return
		}
		next = info.ID
	}
	base := s.dashboardBase()
	if base == "" {
		s.write(w, r, fail(CodeDashboardOff, "the service has no TCP listener for a browser to reach",
			"The port was in use when the service started; free it and restart the service."))
		return
	}
	path, ttl := s.o.Dashboard.NewLogin(next)
	s.log.Info("a dashboard sign-in link was made")
	s.writeData(w, r, map[string]any{"url": base + path, "expires_s": int(ttl / time.Second)})
}

func (s *Server) dashboardSignOut(w http.ResponseWriter, r *http.Request) {
	if s.o.Dashboard == nil {
		s.write(w, r, fail(CodeDashboardOff, "this service serves no dashboard", ""))
		return
	}
	n := s.o.Dashboard.SignOutAll()
	s.log.Info("every dashboard browser was signed out", "count", n)
	s.writeData(w, r, map[string]any{"signed_out": n})
}

// dashboardBase is http://host:port of the first TCP listener, with a loopback address in place
// of an unspecified one.
func (s *Server) dashboardBase() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.addrs {
		if a.Network() != "tcp" {
			continue
		}
		host, port, err := net.SplitHostPort(a.String())
		if err != nil {
			continue
		}
		if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
			host = "127.0.0.1"
		}
		scheme := "http://"
		if s.o.TLS {
			scheme = "https://"
		}
		return scheme + net.JoinHostPort(host, port)
	}
	return ""
}
