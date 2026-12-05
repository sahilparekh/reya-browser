package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/metrics"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// fanoutTimeout bounds asking every node for a list.
const fanoutTimeout = 15 * time.Second

// Sessions lists the caller's sessions on every node that answers, each marked with its node.
// unreachable names the nodes that did not answer (their sessions are missing: the list is
// partial). limit is the nodes' capacity for the front.
func (r *Router) Sessions(ctx context.Context, c session.Caller) (list []session.Info, unreachable []string, limit int) {
	type out struct {
		node  string
		infos []session.Info
		err   bool
	}
	r.mu.Lock()
	var up []*nodeState
	for name, ns := range r.nodes {
		limit += r.capacityLocked(ns)
		if ns.cl != nil && ns.state == StateUp {
			up = append(up, ns)
		} else {
			unreachable = append(unreachable, name)
		}
	}
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, fanoutTimeout)
	defer cancel()
	res := make(chan out, len(up))
	for _, ns := range up {
		go func() {
			o := out{node: ns.cfg.Name}
			rr, cid, err := r.callOnce(ctx, c, ns, labelOf(c), "session", json.RawMessage(`{"action":"list"}`), "")
			if err == nil && rr.Error != nil && rr.Error.Code == "CLIENT_UNKNOWN" {
				rr, _, err = r.callOnce(ctx, c, ns, labelOf(c), "session", json.RawMessage(`{"action":"list"}`), cid)
			}
			var lr session.ListResult
			raw, _ := rrData(rr)
			if err != nil || rr.IsError() || json.Unmarshal(raw, &lr) != nil {
				o.err = true
			} else {
				for i := range lr.Sessions {
					lr.Sessions[i].Node = ns.cfg.Name
				}
				o.infos = lr.Sessions
			}
			res <- o
		}()
	}
	label := labelOf(c)
	for range up {
		o := <-res
		if o.err {
			unreachable = append(unreachable, o.node)
			continue
		}
		r.mu.Lock()
		for _, i := range o.infos {
			// A node's list is believed about the sessions the front routes to it: it confirms
			// the id of one learnt by name, and names nothing the front does not route there.
			e := r.lookupLocked(label, i.ID)
			if e == nil {
				e = r.lookupLocked(label, i.Name)
			}
			if e == nil || e.node != o.node || (e.id != i.ID && !strings.HasPrefix(e.id, "pending:")) {
				continue
			}
			r.learnLocked(label, o.node, i.Name, i.ID)
			i.Name, i.Node = Clean(i.Name, 128), o.node
			list = append(list, i)
		}
		r.mu.Unlock()
	}
	sort.Strings(unreachable)
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	return list, unreachable, limit
}

func rrData(r *tools.Result) (json.RawMessage, bool) {
	if r == nil {
		return nil, false
	}
	raw, ok := r.Data.(json.RawMessage)
	return raw, ok
}

// NodeProfile is a persistent profile on a node.
type NodeProfile struct {
	Node string
	Info profile.Info
}

// Profiles lists the persistent profiles on every node that answers, as the caller may see
// them (a node shows the profiles the front's key may use).
func (r *Router) Profiles(ctx context.Context, c session.Caller) (list []NodeProfile, unreachable []string) {
	r.mu.Lock()
	var up []*nodeState
	for name, ns := range r.nodes {
		if ns.cl != nil && ns.state == StateUp {
			up = append(up, ns)
		} else {
			unreachable = append(unreachable, name)
		}
	}
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, fanoutTimeout)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, ns := range up {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr, _, err := r.callOnce(ctx, c, ns, labelOf(c), "profile", json.RawMessage(`{"action":"list"}`), "")
			var d struct {
				Profiles []profile.Info `json:"profiles"`
			}
			raw, _ := rrData(rr)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || rr.IsError() || json.Unmarshal(raw, &d) != nil {
				unreachable = append(unreachable, ns.cfg.Name)
				return
			}
			for _, p := range d.Profiles {
				list = append(list, NodeProfile{Node: ns.cfg.Name, Info: p})
			}
		}()
	}
	wg.Wait()
	sort.Strings(unreachable)
	sort.Slice(list, func(i, j int) bool {
		if list[i].Info.Name != list[j].Info.Name {
			return list[i].Info.Name < list[j].Info.Name
		}
		return list[i].Node < list[j].Node
	})
	return list, unreachable
}

// ---- event streams ----

// Stream relays the event stream of a caller's session that runs on a node. open is called once
// the node accepted the stream (the caller's response starts then); every event, gap and end the
// node sends is written as it came, with the node's event ids: a session never moves, so its
// node's ids are the stream's cursor, and a client resumes with Last-Event-ID as it would on
// the node. When the connection to the node drops, the relay resumes after the last id it
// passed on; when the node restarted (the session is gone) or cannot be reached, the client gets
// a gap event saying so and the reason to end with is returned.
func (r *Router) Stream(ctx context.Context, c session.Caller, ref string, q StreamQuery, open func() bool,
	w io.Writer, flush func() error) (reason string, refused *tools.Result) {
	label := labelOf(c)
	r.mu.Lock()
	e := r.lookupLocked(label, ref)
	var ns *nodeState
	var inst string
	if e != nil {
		ns = r.nodes[e.node]
		if ns != nil {
			inst = ns.info.Instance
		}
	}
	r.mu.Unlock()
	if e == nil || ns == nil || ns.cl == nil {
		return "", tools.ErrorResult(action.New(session.CodeNotFound, "there is no session "+quote(ref), "List the sessions with GET /v1/sessions."))
	}
	if aerr := r.reachable(e.node); aerr != nil {
		return "", tools.ErrorResult(aerr)
	}
	id := e.id
	if strings.HasPrefix(id, "pending:") {
		id = e.name
	}
	opened := false
	last := q.LastID
	for attempt := 0; ; attempt++ {
		qq := q
		qq.LastID = last
		res, err := r.openStream(ctx, c, ns, label, id, qq)
		if err != nil {
			if ctx.Err() != nil {
				return "", nil
			}
			var tr *refusedErr
			if errors.As(err, &tr) {
				if !opened {
					return "", tr.r
				}
				return r.streamGone(w, flush, e.node, inst, "the node refused to resume the stream"), nil
			}
			if attempt >= 2 || !opened {
				if !opened {
					return "", tools.ErrorResult(action.New(CodeNodeUnreachable, "node "+e.node+", which runs this session, did not answer", "Retry later."))
				}
				return r.streamGone(w, flush, e.node, inst, "its node "+e.node+" does not answer"), nil
			}
			select {
			case <-ctx.Done():
				return "", nil
			case <-time.After(time.Second):
			}
			continue
		}
		if !opened {
			if !open() {
				_ = res.Body.Close()
				return "", nil
			}
			opened = true
		}
		ended, lastID := relay(ctx, res.Body, w, flush)
		_ = res.Body.Close()
		if lastID != "" && lastID != last {
			// Events got through: the retry budget is for a node that does not answer.
			last, attempt = lastID, -1
		}
		if ended || ctx.Err() != nil {
			return "", nil
		}
		// The connection to the node dropped without an end: resume, unless the node
		// restarted.
		info, ierr := ns.cl.info(ctx)
		if ctx.Err() != nil {
			return "", nil
		}
		if ierr == nil && info.Instance != inst {
			return r.streamGone(w, flush, e.node, inst, "its node "+e.node+" restarted"), nil
		}
		if attempt >= 2 {
			return r.streamGone(w, flush, e.node, inst, "its node "+e.node+" does not answer"), nil
		}
		if attempt >= 0 {
			select {
			case <-ctx.Done():
				return "", nil
			case <-time.After(time.Second):
			}
		}
	}
}

// streamGone tells the client events were lost and why, and returns the end reason.
func (r *Router) streamGone(w io.Writer, flush func() error, node, _ string, why string) string {
	b, _ := json.Marshal(map[string]string{"reason": why, "node": node})
	_, _ = io.WriteString(w, "event: gap\ndata: "+string(b)+"\n\n")
	_ = flush()
	return "session unreachable: " + why
}

func (r *Router) openStream(ctx context.Context, c session.Caller, ns *nodeState, label, id string, q StreamQuery) (*http.Response, error) {
	stale := ""
	for fresh := false; ; fresh = true {
		cid, err := r.clientFor(ctx, c, ns, stale)
		if err != nil {
			var ne *nodeError
			if errors.As(err, &ne) {
				return nil, &refusedErr{tools.ErrorResult(ne.e)}
			}
			return nil, err
		}
		res, err := ns.cl.stream(ctx, label, cid, id, q)
		if err != nil {
			return nil, err
		}
		if isSSE(res) {
			return res, nil
		}
		e, err := readEnvelope(res, maxSmallBytes)
		if err != nil {
			return nil, err
		}
		if e.Error != nil && e.Error.Code == "CLIENT_UNKNOWN" && !fresh {
			stale = cid
			continue
		}
		out := e.result()
		if out.Error != nil && refusedCodes[out.Error.Code] {
			out = tools.ErrorResult(action.New(CodeNodeUnreachable, "node "+ns.cfg.Name+" refused the front's request",
				"Ask the operator to check the node's key (reya-browser node test)."))
		}
		return nil, &refusedErr{out}
	}
}

// Bounds of a relayed event stream: one line, and one event (the lines up to a blank one).
const (
	maxSSELine  = 1 << 20
	maxSSEEvent = 4 << 20
)

// relay copies an event stream line by line, flushing after each event. It reports whether the
// node sent its end event, and the last event id passed on.
func relay(ctx context.Context, body io.Reader, w io.Writer, flush func() error) (ended bool, lastID string) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), maxSSELine)
	var ev strings.Builder
	name, id := "", ""
	for sc.Scan() {
		if ctx.Err() != nil {
			return false, lastID
		}
		line := sc.Text()
		if ev.Len()+len(line) > maxSSEEvent {
			// A node that sends an event this large (or never ends one) is treated as failed.
			return false, lastID
		}
		ev.WriteString(line)
		ev.WriteByte('\n')
		switch {
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "id:"):
			id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case line == "":
			if _, err := io.WriteString(w, ev.String()); err != nil {
				return false, lastID
			}
			if flush() != nil {
				return false, lastID
			}
			if id != "" {
				lastID = id
			}
			if name == "end" {
				return true, lastID
			}
			ev.Reset()
			name, id = "", ""
		}
	}
	return false, lastID
}

// refusedErr is a node's refusal of a stream, as the result to give the client.
type refusedErr struct{ r *tools.Result }

func (e *refusedErr) Error() string { return "refused" }

// ---- health and metrics ----

// NodeStatus describes one node for the operator.
type NodeStatus struct {
	Name         string            `json:"name"`
	URL          string            `json:"url"`
	State        string            `json:"state"`
	Draining     bool              `json:"draining,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Weight       int               `json:"weight"`
	MaxSessions  int               `json:"max_sessions,omitempty"`
	Sessions     int               `json:"sessions"`
	NodeSessions int               `json:"node_sessions"`
	Limit        int               `json:"node_limit"`
	Version      string            `json:"version,omitempty"`
	LastOK       *time.Time        `json:"last_ok,omitempty"`
	LastError    string            `json:"last_error,omitempty"`
	DashboardURL string            `json:"dashboard_url,omitempty"`
	// Waiting are the front's sessions on the node that wait for its operator: paused for a
	// person, or for an answer to a secret request (answered on the node).
	Waiting []WaitingSession `json:"waiting,omitempty"`
}

// WaitingSession is a session on a node waiting for its operator.
type WaitingSession struct {
	Session string `json:"session"`
	ID      string `json:"id"`
	Tenant  string `json:"tenant"`
	Paused  string `json:"paused,omitempty"`
	Secret  bool   `json:"secret_request,omitempty"`
}

// Status describes every node, sorted by name.
func (r *Router) Status() []NodeStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]NodeStatus, 0, len(r.nodes))
	for name, ns := range r.nodes {
		st := NodeStatus{Name: name, URL: ns.cfg.URL, State: ns.state, Draining: ns.cfg.Draining, Labels: ns.cfg.Labels,
			Weight: ns.cfg.Weight, MaxSessions: ns.cfg.MaxSessions, Sessions: r.countLocked(name),
			NodeSessions: ns.info.Sessions, Limit: ns.info.Limit, Version: ns.info.Version, LastError: ns.lastErr,
			DashboardURL: ns.cfg.DashboardURL}
		if !ns.lastOK.IsZero() {
			t := ns.lastOK.UTC()
			st.LastOK = &t
		}
		for _, byID := range r.table {
			for _, e := range byID {
				if e.node == name && (e.paused != "" || e.waitingSecret) {
					st.Waiting = append(st.Waiting, WaitingSession{Session: e.name, ID: e.id, Tenant: e.label, Paused: e.paused, Secret: e.waitingSecret})
				}
			}
		}
		sort.Slice(st.Waiting, func(i, j int) bool { return st.Waiting[i].Session < st.Waiting[j].Session })
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Health is the nodes' part of /health.
func (r *Router) Health() map[string]any {
	st := r.Status()
	up := 0
	for _, s := range st {
		if s.State == StateUp {
			up++
		}
	}
	r.mu.Lock()
	loadErr := r.loadErr
	r.mu.Unlock()
	out := map[string]any{"local": r.o.Local, "nodes": st, "nodes_up": up}
	if loadErr != "" {
		out["nodes_file_error"] = loadErr
	}
	return out
}

// SessionNodes maps the front's routed sessions (by id) to their node, for the operator's views.
func (r *Router) SessionNodes() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]string{}
	for _, byID := range r.table {
		for id, e := range byID {
			out[id] = e.node
		}
	}
	return out
}

type routerMetrics struct {
	reg       *metrics.Registry
	calls     *metrics.Counter
	errors    *metrics.Counter
	conflicts *metrics.Counter
	health    *metrics.Counter
	duration  *metrics.Histogram
}

func newRouterMetrics(r *Router) *routerMetrics {
	reg := metrics.NewRegistry()
	m := &routerMetrics{reg: reg}
	gauge := func(name, help string, v func(ns *nodeState) float64) {
		reg.NewGaugeFunc(name, help, []string{"node"}, func(emit func(float64, ...string)) {
			r.mu.Lock()
			defer r.mu.Unlock()
			for n, ns := range r.nodes {
				emit(v(ns), n)
			}
		})
	}
	gauge("reya_node_up", "Whether the node answers the front's health checks (1) or not (0).", func(ns *nodeState) float64 {
		if ns.state == StateUp {
			return 1
		}
		return 0
	})
	gauge("reya_node_draining", "Whether the node takes no new sessions (1).", func(ns *nodeState) float64 {
		if ns.cfg.Draining {
			return 1
		}
		return 0
	})
	reg.NewGaugeFunc("reya_node_sessions", "Sessions the front runs on the node.", []string{"node"}, func(emit func(float64, ...string)) {
		r.mu.Lock()
		defer r.mu.Unlock()
		for n := range r.nodes {
			emit(float64(r.countLocked(n)), n)
		}
	})
	m.calls = reg.NewCounter("reya_node_calls_total", "Tool calls the front forwarded to the node, by outcome (ok, error, refused, unreachable, cancelled).", "node", "outcome")
	m.errors = reg.NewCounter("reya_node_errors_total", "Failures of the front's requests to the node (unreachable, refused).", "node", "kind")
	m.conflicts = reg.NewCounter("reya_node_conflicts_total", "Sessions a node claimed that the front routes elsewhere (the claims are ignored).", "node")
	m.health = reg.NewCounter("reya_node_health_checks_total", "Health checks of the node, by outcome (ok, failed).", "node", "outcome")
	m.duration = reg.NewHistogram("reya_node_call_duration_seconds", "Time of the tool calls the front forwarded to the node.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}, "node")
	return m
}

// WriteMetrics writes the nodes' metrics in the Prometheus text format.
func (r *Router) WriteMetrics(w io.Writer) error { return r.met.reg.WriteText(w) }

// String describes the router for logs.
func (r *Router) String() string {
	st := r.Status()
	parts := make([]string, 0, len(st))
	for _, s := range st {
		parts = append(parts, fmt.Sprintf("%s=%s", s.Name, s.State))
	}
	return strings.Join(parts, " ")
}

// RoutedSession is a session the front runs on a node, as its operator sees it.
type RoutedSession struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Tenant        string `json:"tenant"`
	Node          string `json:"node"`
	Dashboard     string `json:"dashboard_url,omitempty"`
	State         string `json:"state"`
	Paused        string `json:"paused,omitempty"`
	WaitingSecret bool   `json:"waiting_secret,omitempty"`
}

// Routed lists the sessions the front routes to its nodes, of every tenant, for the operator.
func (r *Router) Routed() []RoutedSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []RoutedSession
	for label, byID := range r.table {
		for _, e := range byID {
			if strings.HasPrefix(e.id, "pending:") {
				continue
			}
			rs := RoutedSession{ID: e.id, Name: e.name, Tenant: label, Node: e.node, State: e.state, Paused: e.paused,
				WaitingSecret: e.waitingSecret}
			if ns := r.nodes[e.node]; ns != nil {
				rs.Dashboard = ns.cfg.DashboardURL
			}
			out = append(out, rs)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Node != out[j].Node {
			return out[i].Node < out[j].Node
		}
		return out[i].Name < out[j].Name
	})
	return out
}
