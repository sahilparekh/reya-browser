package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	rbruntime "github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Several services behind one address (package cluster).
//
// On a node: a front's API key (apikey.Restrictions.Front) names, in every request, the tenant
// of the front it acts for (cluster.TenantHeader). The label is validated and namespaced under
// the key's id (cluster.NodeTenant), so a front's tenants are kept apart from one another, from
// this machine's callers and from every other key, like any two keys are. Any other credential
// that sends the header is refused, and so is a front key that does not. GET /v1/auth answers a
// front key with what the front needs to know of this node (cluster.NodeInfo).
//
// On a front: Options.Cluster routes event streams of sessions that run on a node, adds the
// nodes to health and metrics, and turns operator routes about such a session away (they belong
// to the node's operator).

// Cluster is a front's side of the API (*cluster.Router).
type Cluster interface {
	// Remote reports whether ref names a session of c's that runs on a node.
	Remote(c session.Caller, ref string) bool
	// Where names the node of a session (by id or name, any tenant), for operator routes.
	Where(ref string) (node, dashboard string, ok bool)
	// Stream relays the event stream of a session that runs on a node to w, after the cursor
	// in q ("" for live), until ctx ends or the node's stream ends. open starts the response
	// once the node accepted. It returns why the stream ended when the client should be told
	// ("" when the node's own end event was relayed, or ctx ended); a refusal before anything
	// was sent comes back as a result to write instead.
	Stream(ctx context.Context, c session.Caller, ref string, q cluster.StreamQuery, open func() bool, w io.Writer,
		flush func() error) (reason string, refused *tools.Result)
	// WithPlacement attaches a session create's node choice to ctx.
	WithPlacement(ctx context.Context, node string, labels map[string]string) context.Context
	// Health describes the nodes for /health.
	Health() map[string]any
	// WriteMetrics writes the nodes' metrics.
	WriteMetrics(w io.Writer) error
	// EndTenant closes what an API key that ended (revoked, expired, removed) has on the nodes.
	EndTenant(label string)
	// Routed lists the sessions on the nodes, for the operator's dashboard.
	Routed() []cluster.RoutedSession
}

// placementArgs takes a session create's node choice out of its body: "node" (a node's name, or
// "local" for the front itself) and "node_labels" (labels the node must have).
func placementArgs(extra map[string]any) (string, map[string]string, *tools.Result) {
	bad := fail(tools.CodeInvalidParams, `"node" must be a node's name and "node_labels" an object of strings`,
		`For example {"node_labels":{"region":"eu"}}.`)
	node := ""
	if v, ok := extra["node"]; ok {
		s, isStr := v.(string)
		if !isStr || (s != "" && s != cluster.LocalLabel && !cluster.ValidName(s)) {
			return "", nil, bad
		}
		node = s
		delete(extra, "node")
	}
	var labels map[string]string
	if v, ok := extra["node_labels"]; ok {
		m, isMap := v.(map[string]any)
		if !isMap {
			return "", nil, bad
		}
		lbl := make([]string, 0, len(m))
		for k, val := range m {
			s, isStr := val.(string)
			if !isStr {
				return "", nil, bad
			}
			lbl = append(lbl, k+"="+s)
		}
		parsed, err := cluster.ParseLabels(strings.Join(lbl, ","))
		if err != nil || len(parsed) != len(m) {
			return "", nil, bad
		}
		labels = parsed
		delete(extra, "node_labels")
	}
	return node, labels, nil
}

// localSession turns operator requests about a session that runs on a node away: the node's
// operator acts on it there (its CLI or dashboard). The front never acts on a node with an
// agent credential on an operator's behalf.
func (s *Server) localSession(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.o.Cluster != nil && principalOf(r).class() == classOperator {
			ref := r.PathValue("id")
			if _, local := s.findSession(operatorCaller, ref); !local {
				if node, dash, ok := s.o.Cluster.Where(ref); ok {
					hint := "Run the command on node " + node + "'s machine"
					if dash != "" {
						hint += ", or open its dashboard at " + dash
					}
					s.write(w, r, fail(cluster.CodeSessionOnNode, "session "+quote(ref)+" runs on node "+node, hint+"."))
					return
				}
			}
		}
		h(w, r)
	}
}

// frontTenant checks the tenant header against the credential: only a front key may send it,
// and a front key must send a valid one. It fills in the principal's label.
func (s *Server) frontTenant(r *http.Request, p *principal) *tools.Result {
	vals := r.Header.Values(cluster.TenantHeader)
	front := p.kind == credKey && p.key.Restrict.Front
	switch {
	case len(vals) == 0 && !front:
		return nil
	case len(vals) > 0 && !front:
		return fail(cluster.CodeTenantNotAllowed, "only a front's key may name a tenant",
			"Leave the "+cluster.TenantHeader+" header out.")
	case len(vals) != 1 || !cluster.ValidLabel(vals[0]):
		return fail(cluster.CodeTenantNotAllowed, "a front key must name one valid tenant",
			"Send "+cluster.TenantHeader+": with 1-64 characters of a-z, 0-9, '_' or '-'.")
	case s.o.Cluster != nil:
		// A front's own nodes would see this front's tenants as one: fronts do not chain.
		return fail(cluster.CodeFrontKeyInUse, "this service is itself a front (it has nodes); a front's nodes cannot be fronts",
			"Point the other front at this service's nodes instead.")
	}
	if res := s.bindFront(p.key.ID, r.Header.Get(cluster.FrontHeader)); res != nil {
		return res
	}
	p.label = vals[0]
	return nil
}

// frontBindTTL is how long a front key stays bound to the front that last used it.
const frontBindTTL = 10 * time.Minute

// bindFront lets one front at a time use a front key: two fronts on one key would see each
// other's tenants as their own. A second front is refused while the first used the key lately
// or holds sessions here; after that the key moves to it (a front that was reinstalled).
func (s *Server) bindFront(keyID, front string) *tools.Result {
	if front != "" && !cluster.ValidFrontID(front) {
		return fail(cluster.CodeTenantNotAllowed, "the front id is not valid", "")
	}
	now := time.Now()
	s.kmu.Lock()
	defer s.kmu.Unlock()
	if s.fronts == nil {
		s.fronts = map[string]frontBinding{}
	}
	b, ok := s.fronts[keyID]
	if ok && b.front != front && (now.Sub(b.last) < frontBindTTL || s.frontHolds(keyID)) {
		return fail(cluster.CodeFrontKeyInUse, "this front key is used by another front; each front needs a key of its own",
			"Make another key for this front with `reya-browser key create NAME --front` on the node.")
	}
	s.fronts[keyID] = frontBinding{front: front, last: now}
	return nil
}

type frontBinding struct {
	front string
	last  time.Time
}

// frontHolds reports whether a front key's tenants hold sessions here.
func (s *Server) frontHolds(keyID string) bool {
	if s.o.Sessions == nil {
		return false
	}
	prefix := cluster.NodeTenant(keyID, "")
	for _, i := range s.o.Sessions.List(operatorCaller).Sessions {
		if strings.HasPrefix(i.Key, prefix) && i.State != session.StateClosed {
			return true
		}
	}
	return false
}

// instanceID is a random id of this process's API, which changes at every start: a front
// that sees it change knows the sessions it held here are gone.
var instanceID = func() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}()

// nodeInfoFor builds what a front key is told about this node.
func nodeInfoFor(svc *rbruntime.Service, version string) func(k apikey.Key) cluster.NodeInfo {
	return func(k apikey.Key) cluster.NodeInfo {
		mgr := svc.Manager()
		list := mgr.List(operatorCaller)
		info := cluster.NodeInfo{Instance: instanceID, Version: version, Sessions: list.Running, Limit: list.Limit,
			Profiles: []string{}, Held: []cluster.HeldSession{}}
		if d := svc.Displays(); d != nil {
			info.HeadlessDefault = svc.Config().Browser.HeadlessFor(d.Windowed())
			info.Headed = d.Windowed()
			if !info.Headed && runtime.GOOS == "linux" {
				if _, err := d.XvfbPath(); err == nil {
					info.Headed = true
				}
			}
		}
		if ps, err := svc.Profiles().List(); err == nil {
			for _, p := range ps {
				if k.Restrict.AllowsProfile(p.Name) {
					info.Profiles = append(info.Profiles, p.Name)
				}
			}
		}
		waiting := map[string]bool{}
		for _, req := range svc.SecretRequests() {
			waiting[req.SessionID] = true
		}
		prefix := cluster.NodeTenant(k.ID, "")
		for _, i := range list.Sessions {
			label, ok := strings.CutPrefix(i.Key, prefix)
			if !ok || label == "" {
				continue
			}
			h := cluster.HeldSession{ID: i.ID, Name: i.Name, Label: label, State: string(i.State), Headless: i.Headless,
				Profile: i.Profile, WaitingSecret: waiting[i.ID]}
			if i.Paused != nil {
				h.Paused = svc.Mask(i.Paused.Reason)
				if h.Paused == "" {
					h.Paused = "paused"
				}
			}
			info.Held = append(info.Held, h)
		}
		return info
	}
}

// remoteStream relays the event stream of a session that runs on a node (Cluster.Stream). The
// stream counts against the same limits as one of this service's own, and ends the same way:
// when the client ends, the API key it was opened with changes, or the service stops.
func (s *Server) remoteStream(w http.ResponseWriter, r *http.Request, c *apiClient, ref string, types []string) {
	q := r.URL.Query()
	cq := cluster.StreamQuery{Types: strings.Join(types, ","), Tab: q.Get("tab")}
	for _, v := range []string{q.Get("since"), r.Header.Get("Last-Event-ID")} {
		if v != "" {
			cq.LastID = strings.TrimSpace(v)
		}
	}
	if !s.openStream() {
		s.write(w, r, fail(CodeBusy, "too many event streams are open", "Close a stream you no longer read."))
		return
	}
	defer s.closeStream()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()
	defer context.AfterFunc(s.streams, cancel)()
	var keyEnded atomic.Bool
	if p := principalOf(r); p.kind == credKey && s.o.Keys != nil {
		gone := s.keyWatch(p.key.ID)
		if !s.o.Keys.Valid(p.key.ID, p.key.Generation) {
			s.write(w, r, unauthorized())
			return
		}
		per := p.key.Restrict.MaxStreams
		if per <= 0 {
			per = keyShare(s.o.MaxStreams)
		}
		if ok, why := s.auth.quota.takeStream(p, per, s.o.MaxStreams); !ok {
			s.write(w, r, fail(CodeBusy, why, "Close a stream you no longer read."))
			return
		}
		defer s.auth.quota.releaseStream(p)
		id, gen := p.key.ID, p.key.Generation
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-gone:
					if !s.o.Keys.Valid(id, gen) {
						keyEnded.Store(true)
						cancel()
						return
					}
					gone = s.keyWatch(id)
				}
			}
		}()
	}
	rc := http.NewResponseController(w)
	open := func() bool {
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		_, err := io.WriteString(w, ": events of session "+ref+" (relayed from its node)\n\n")
		return err == nil && rc.Flush() == nil
	}
	write := &deadlineWriter{w: w, rc: rc}
	opened := false
	reason, refused := s.o.Cluster.Stream(ctx, c.caller, ref, cq, func() bool { opened = open(); return opened }, write, rc.Flush)
	if refused != nil {
		s.write(w, r, refused)
		return
	}
	if !opened {
		return
	}
	switch {
	case reason != "":
	case s.streams.Err() != nil:
		reason = endStopping
	case keyEnded.Load():
		reason = endKey
	case c.ctx.Err() != nil:
		reason = endClient
	}
	if reason != "" && r.Context().Err() == nil {
		b, _ := json.Marshal(map[string]string{"reason": reason})
		_, _ = io.WriteString(write, "event: end\ndata: "+string(b)+"\n\n")
		_ = rc.Flush()
	}
}

// deadlineWriter bounds each write of a relayed stream.
type deadlineWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (d *deadlineWriter) Write(b []byte) (int, error) {
	_ = d.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	return d.w.Write(b)
}
