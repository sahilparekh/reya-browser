package httpapi

import (
	"sort"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// This file exposes what the public-surface snapshot (docs/gen, docs/api/surface.json) records
// about the HTTP API: its routes with the credential each method takes, and the HTTP status each
// error code is answered with. It changes nothing about how requests are served.

// RouteInfo is one registered route: its pattern and, per method, the credential it takes
// ("agent": the agent token or an API key; "operator": the operator token; "any": either).
type RouteInfo struct {
	Pattern string
	Methods map[string]string
}

// Routes lists the server's routes in registration order.
func (s *Server) Routes() []RouteInfo {
	out := make([]RouteInfo, 0, len(s.table))
	for _, e := range s.table {
		ri := RouteInfo{Pattern: e.pattern, Methods: map[string]string{}}
		for m, h := range e.route {
			ri.Methods[m] = h.class.String()
		}
		out = append(out, ri)
	}
	return out
}

// RouteMethods returns a route's methods, sorted.
func (ri RouteInfo) RouteMethods() []string {
	ms := make([]string, 0, len(ri.Methods))
	for m := range ri.Methods {
		ms = append(ms, m)
	}
	sort.Strings(ms)
	return ms
}

// StatusFor is the HTTP status an answer carrying code is sent with.
func StatusFor(code action.Code) int { return statusFor(code) }

func (c class) String() string {
	switch c {
	case classAgent:
		return "agent"
	case classOperator:
		return "operator"
	case classAny:
		return "any"
	}
	return "none"
}
