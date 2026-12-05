package agent

import (
	"context"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// SetRouter makes the agent a front's: every call about a session that runs on a node is
// forwarded there (see package cluster), and session and profile lists include the nodes'. It
// must be called before the registry is served. Without it nothing changes.
func (a *Agent) SetRouter(r *cluster.Router) { a.router = r }

// Router is the front's router, nil when the service has no nodes.
func (a *Agent) Router() *cluster.Router { return a.router }

// routed wraps a handler: a front decides first whether the call runs on one of its nodes. It
// wraps every other layer, so a forwarded call is logged, guarded and recorded on its node, where
// its session is, and nothing of it is done here.
func (a *Agent) routed(tool string, h tools.Handler) tools.Handler {
	return func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
		rt := a.router
		if rt == nil {
			return h(ctx, c)
		}
		caller := CallerOf(ctx, c)
		if res := rt.Route(ctx, caller, tool, c); res != nil {
			return res, nil
		}
		res, err := h(ctx, c)
		if err == nil {
			rt.Observe(caller, res)
		}
		return res, err
	}
}

// remoteSessions adds the caller's sessions on the nodes to a list of the front's own.
func (a *Agent) remoteSessions(ctx context.Context, caller session.Caller, res *session.ListResult) []tools.Notice {
	if a.router == nil {
		return nil
	}
	list, down, limit := a.router.Sessions(ctx, caller)
	if !a.router.LocalEnabled() {
		res.Limit, res.Running = 0, 0
		if res.Sessions == nil {
			res.Sessions = []session.Info{}
		}
	}
	res.Sessions = append(res.Sessions, list...)
	res.Limit += limit
	res.Running += len(list)
	res.Unreachable = down
	if len(down) == 0 {
		return nil
	}
	return []tools.Notice{{Type: "cluster.partial", Text: "nodes " + strings.Join(down, ", ") +
		" did not answer: their sessions are missing from this list"}}
}

// remoteProfiles adds the profiles of the nodes to a list of the front's own.
func (a *Agent) remoteProfiles(ctx context.Context, caller session.Caller, ps []profile.Info) (map[string]any, string, []tools.Notice) {
	list, down := a.router.Profiles(ctx, caller)
	if !a.router.LocalEnabled() {
		ps = []profile.Info{}
	}
	text := ""
	if len(ps) > 0 || len(list) == 0 {
		text = renderProfiles(ps)
	}
	nodes := map[string]string{}
	var b strings.Builder
	for _, p := range list {
		ps = append(ps, p.Info)
		nodes[p.Info.Name] = p.Node
		b.WriteString(renderProfiles([]profile.Info{p.Info}) + " · node " + p.Node + "\n")
	}
	if b.Len() > 0 {
		text = strings.TrimLeft(text+"\n"+strings.TrimRight(b.String(), "\n"), "\n")
	}
	data := map[string]any{"profiles": ps, "nodes": nodes}
	var notes []tools.Notice
	if len(down) > 0 {
		data["unreachable_nodes"] = down
		notes = append(notes, tools.Notice{Type: "cluster.partial", Text: "nodes " + strings.Join(down, ", ") +
			" did not answer: their profiles are missing from this list"})
	}
	return data, text, notes
}
