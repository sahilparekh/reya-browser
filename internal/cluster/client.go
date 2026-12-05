package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// clientHeader carries a node-side API client id (the node's httpapi.ClientHeader).
const clientHeader = "X-Reya-Client"

// Limits of what the front reads from a node.
var (
	// maxResultBytes bounds one tool result read from a node (images included).
	maxResultBytes int64 = 64 << 20
	// maxSmallBytes bounds the answers of the front's own requests (health, clients).
	maxSmallBytes int64 = 4 << 20
)

const (
	dialTimeout  = 10 * time.Second
	tlsTimeout   = 10 * time.Second
	infoTimeout  = 10 * time.Second
	clientCallTO = 30 * time.Second
)

// nodeClient speaks to one node with the front's key. The key goes to the node's configured
// origin only: every request is built from the node's base URL, redirects are never followed,
// and no proxy from the environment is used. The key never appears in an error or a log.
type nodeClient struct {
	name  string
	base  *url.URL
	key   string
	front string // the front's id (FrontHeader)
	hc    *http.Client
}

func newNodeClient(n Node, key, front string, pool *x509.CertPool) (*nodeClient, error) {
	u, err := url.Parse(n.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("cluster: node %s has no valid address", n.Name)
	}
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		TLSHandshakeTimeout: tlsTimeout,
		// Headers come when a call's result is ready (a wait may take minutes): calls are bounded
		// by their context instead, and bodies by idleBody.
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     false,
	}
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &nodeClient{name: n.Name, base: u, key: key, front: front, hc: hc}, nil
}

func (c *nodeClient) close() { c.hc.CloseIdleConnections() }

// do sends one request to the node. label is the tenant label; clientID the node-side client.
func (c *nodeClient) do(ctx context.Context, method, path string, query url.Values, label, clientID string, body []byte,
	hdr http.Header) (*http.Response, error) {
	u := *c.base
	u.Path = path
	u.RawQuery = query.Encode()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != c.base.Scheme || req.URL.Host != c.base.Host {
		return nil, errors.New("cluster: refusing to send the node's key to another origin")
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set(TenantHeader, label)
	if c.front != "" {
		req.Header.Set(FrontHeader, c.front)
	}
	if clientID != "" {
		req.Header.Set(clientHeader, clientID)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("User-Agent", "reya-browser-front")
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, cleanErr(err)
	}
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		_ = res.Body.Close()
		return nil, errors.New("the node answered with a redirect, which is not followed")
	}
	idle := bodyIdle
	if isSSE(res) {
		idle = streamIdle
	}
	res.Body = newIdleBody(res.Body, idle)
	return res, nil
}

// cleanErr keeps the cause of a transport error without the request line.
func cleanErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err
}

// envelope is the JSON form of a tools.Result as a node sends it, with Data kept as it was
// encoded and the image member the API adds.
type envelope struct {
	OK        bool             `json:"ok"`
	Session   string           `json:"session"`
	Tab       string           `json:"tab"`
	URL       string           `json:"url"`
	Title     string           `json:"title"`
	Changed   bool             `json:"changed"`
	Cursor    uint64           `json:"cursor"`
	Notices   []tools.Notice   `json:"notices"`
	Snapshot  *tools.Snapshot  `json:"snapshot"`
	Data      json.RawMessage  `json:"data"`
	Text      string           `json:"text"`
	Artifacts []tools.Artifact `json:"artifacts"`
	Image     *tools.Image     `json:"image"`
	Error     *action.Error    `json:"error"`
}

func (e *envelope) result() *tools.Result {
	r := &tools.Result{OK: e.OK, Session: e.Session, Tab: e.Tab, URL: e.URL, Title: e.Title, Changed: e.Changed,
		Cursor: e.Cursor, Notices: e.Notices, Snapshot: e.Snapshot, Text: e.Text, Artifacts: e.Artifacts, Image: e.Image,
		Error: e.Error}
	if d := bytes.TrimSpace(e.Data); len(d) > 0 && string(d) != "null" {
		r.Data = json.RawMessage(d)
	}
	if r.Error != nil {
		r.OK = false
	}
	return r
}

// readEnvelope decodes a node's answer. It fails when the answer is not an envelope.
func readEnvelope(res *http.Response, limit int64) (*envelope, error) {
	defer res.Body.Close()
	held := &budgetReader{r: io.LimitReader(res.Body, limit+1)}
	defer held.release()
	b, err := io.ReadAll(held)
	if err != nil {
		return nil, cleanErr(err)
	}
	if int64(len(b)) > limit {
		return nil, errTooLarge
	}
	var e envelope
	if err := json.Unmarshal(b, &e); err != nil || (!e.OK && e.Error == nil) {
		return nil, fmt.Errorf("the node answered %s, not as reya-browser does", res.Status)
	}
	return &e, nil
}

var errTooLarge = errors.New("the node's answer is larger than the front relays")

// refusedCodes are a node's answers about the front's own credentials or request, not about the
// caller's call: the caller is told the node cannot be used, not the node's reason.
var refusedCodes = map[action.Code]bool{
	tools.CodeUnauthorized: true, "AUTH_LOCKED": true, "TLS_REQUIRED": true, "REMOTE_KEY_REQUIRED": true,
	"OPERATOR_ONLY": true, "AGENT_ONLY": true, tools.CodeForbiddenOrigin: true, CodeTenantNotAllowed: true, CodeFrontKeyInUse: true,
	"CLIENT_REQUIRED": true, "ROUTE_NOT_FOUND": true, "METHOD_NOT_ALLOWED": true,
}

// info asks the node for its NodeInfo (GET /v1/auth with the front key).
func (c *nodeClient) info(ctx context.Context) (NodeInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	res, err := c.do(ctx, http.MethodGet, "/v1/auth", nil, LocalLabel, "", nil, nil)
	if err != nil {
		return NodeInfo{}, err
	}
	e, err := readEnvelope(res, maxSmallBytes)
	if err != nil {
		return NodeInfo{}, err
	}
	if e.Error != nil {
		return NodeInfo{}, fmt.Errorf("the node refused the front's key: %s: %s", Clean(string(e.Error.Code), 40), Clean(e.Error.Message, 200))
	}
	var d struct {
		Credential string    `json:"credential"`
		Node       *NodeInfo `json:"node"`
		Key        *struct {
			Restrict struct {
				Front bool `json:"front"`
			} `json:"restrict"`
		} `json:"key"`
	}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		return NodeInfo{}, errors.New("the node's answer about itself does not parse")
	}
	if d.Credential != "key" || d.Key == nil || !d.Key.Restrict.Front || d.Node == nil {
		return NodeInfo{}, errors.New("the key given for this node is not a front key there (make one with `reya-browser key create NAME --front` on the node)")
	}
	if d.Node.Instance == "" {
		return NodeInfo{}, errors.New("the node did not say which run of its service answers")
	}
	return d.Node.clean(), nil
}

// newClient starts a node-side API client for a tenant label; it returns its id and idle
// timeout.
func (c *nodeClient) newClient(ctx context.Context, label, name string) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, clientCallTO)
	defer cancel()
	b, _ := json.Marshal(map[string]string{"name": name})
	res, err := c.do(ctx, http.MethodPost, "/v1/clients", nil, label, "", b, nil)
	if err != nil {
		return "", 0, err
	}
	e, err := readEnvelope(res, maxSmallBytes)
	if err != nil {
		return "", 0, err
	}
	if e.Error != nil {
		return "", 0, &nodeError{e.Error}
	}
	var d struct {
		Client string `json:"client"`
		Idle   int    `json:"idle_timeout_s"`
	}
	if json.Unmarshal(e.Data, &d) != nil || d.Client == "" {
		return "", 0, errors.New("the node's answer to a new client does not parse")
	}
	return d.Client, time.Duration(d.Idle) * time.Second, nil
}

// pingClient keeps a node-side client alive. It reports false when the node no longer knows it.
func (c *nodeClient) pingClient(ctx context.Context, label, id string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, clientCallTO)
	defer cancel()
	res, err := c.do(ctx, http.MethodPost, "/v1/clients/"+url.PathEscape(id)+"/ping", nil, label, "", nil, nil)
	if err != nil {
		return true, err
	}
	e, err := readEnvelope(res, maxSmallBytes)
	if err != nil {
		return true, err
	}
	return e.Error == nil || e.Error.Code != "CLIENT_UNKNOWN", nil
}

// endClient ends a node-side client: the node closes the sessions it holds.
func (c *nodeClient) endClient(ctx context.Context, label, id string) {
	ctx, cancel := context.WithTimeout(ctx, clientCallTO)
	defer cancel()
	res, err := c.do(ctx, http.MethodDelete, "/v1/clients/"+url.PathEscape(id), nil, label, "", nil, nil)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxSmallBytes))
		_ = res.Body.Close()
	}
}

// call runs one tool call on the node as the node-side client.
func (c *nodeClient) call(ctx context.Context, label, clientID, tool string, args json.RawMessage) (*tools.Result, error) {
	res, err := c.do(ctx, http.MethodPost, "/v1/"+url.PathEscape(tool), nil, label, clientID, args, nil)
	if err != nil {
		return nil, err
	}
	e, err := readEnvelope(res, maxResultBytes)
	if err != nil {
		return nil, err
	}
	out := e.result()
	if res.StatusCode == http.StatusTooManyRequests {
		if v, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && v > 0 {
			out.Data = map[string]any{"retry_after_s": v}
		}
	}
	return out, nil
}

// nodeError is a node's refusal of one of the front's own requests.
type nodeError struct{ e *action.Error }

func (n *nodeError) Error() string { return "the node refused: " + string(n.e.Code) }

// streamURL opens a session's event stream on the node.
func (c *nodeClient) stream(ctx context.Context, label, clientID, id string, q StreamQuery) (*http.Response, error) {
	v := url.Values{}
	if q.Types != "" {
		v.Set("types", q.Types)
	}
	if q.Tab != "" {
		v.Set("tab", q.Tab)
	}
	h := http.Header{}
	h.Set("Accept", "text/event-stream")
	if q.LastID != "" {
		h.Set("Last-Event-ID", q.LastID)
	}
	return c.do(ctx, http.MethodGet, "/v1/sessions/"+url.PathEscape(id)+"/events", v, label, clientID, nil, h)
}

// StreamQuery is what an event stream asked for: the cursor to resume after ("" for live) and
// its filters.
type StreamQuery struct {
	LastID string
	Types  string
	Tab    string
}

// isSSE reports whether a response is an event stream.
func isSSE(res *http.Response) bool {
	return res.StatusCode == http.StatusOK && strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream")
}

// Probe asks a node about itself with a key, as the front's health checks do: it says whether
// the node answers, whether the key is a front key there, and what the node holds for it.
func Probe(ctx context.Context, n Node, key, front string, pool *x509.CertPool) (NodeInfo, error) {
	c, err := newNodeClient(n, key, front, pool)
	if err != nil {
		return NodeInfo{}, err
	}
	defer c.close()
	return c.info(ctx)
}

// Probe asks a configured node about itself with its stored key and certificates.
func (s *Store) Probe(ctx context.Context, name string) (NodeInfo, error) {
	nodes, err := s.Load()
	if err != nil {
		return NodeInfo{}, err
	}
	i := slices.IndexFunc(nodes, func(n Node) bool { return n.Name == name })
	if i < 0 {
		return NodeInfo{}, errNotFound
	}
	key, err := s.Key(name)
	if err != nil {
		return NodeInfo{}, err
	}
	pool, err := s.CA(nodes[i])
	if err != nil {
		return NodeInfo{}, err
	}
	front, err := s.FrontID()
	if err != nil {
		return NodeInfo{}, err
	}
	return Probe(ctx, nodes[i], key, front, pool)
}

// Bounds of what the front reads from nodes.
var (
	// bodyIdle ends an answer that sends nothing for this long.
	bodyIdle = 2 * time.Minute
	// streamIdle ends an event stream that sends nothing (not even its pings) for this long.
	streamIdle = 90 * time.Second
	// resultBudget bounds the bytes of node answers the front holds at once, all calls together.
	resultBudget = newBudget(512 << 20)
)

// errFrontBusy: the front holds as many bytes of node answers as it may.
var errFrontBusy = errors.New("the front is relaying as much as it may at once")

// idleBody closes a body that sends nothing for a while.
type idleBody struct {
	rc    io.ReadCloser
	t     *time.Timer
	d     time.Duration
	timed chan struct{}
}

func newIdleBody(rc io.ReadCloser, d time.Duration) io.ReadCloser {
	b := &idleBody{rc: rc, d: d, timed: make(chan struct{})}
	b.t = time.AfterFunc(d, func() {
		close(b.timed)
		_ = rc.Close()
	})
	return b
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.t.Reset(b.d)
	}
	select {
	case <-b.timed:
		if err != nil {
			err = errors.New("the node stopped sending")
		}
	default:
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.t.Stop()
	return b.rc.Close()
}

// budget is a count of bytes held, with a bound.
type budget struct {
	mu        sync.Mutex
	used, max int64
}

func newBudget(max int64) *budget { return &budget{max: max} }

func (b *budget) take(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+n > b.max {
		return false
	}
	b.used += n
	return true
}

func (b *budget) give(n int64) {
	b.mu.Lock()
	b.used -= n
	b.mu.Unlock()
}

// budgetReader counts what it reads against resultBudget, and fails when it is spent.
type budgetReader struct {
	r    io.Reader
	held int64
}

func (r *budgetReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		if !resultBudget.take(int64(n)) {
			return 0, errFrontBusy
		}
		r.held += int64(n)
	}
	return n, err
}

func (r *budgetReader) release() {
	resultBudget.give(r.held)
	r.held = 0
}

// clean makes every string of a node's report safe to print; sessions whose name or id do not
// survive unchanged are dropped.
func (i NodeInfo) clean() NodeInfo {
	i.Instance = Clean(i.Instance, 64)
	i.Version = Clean(i.Version, 64)
	ps := i.Profiles[:0:0]
	for _, p := range i.Profiles {
		if c := Clean(p, 128); c == p {
			ps = append(ps, p)
		}
	}
	i.Profiles = ps
	held := make([]HeldSession, 0, len(i.Held))
	for _, h := range i.Held {
		if Clean(h.ID, 64) != h.ID || Clean(h.Name, 128) != h.Name || Clean(h.Profile, 128) != h.Profile {
			continue
		}
		h.State = Clean(h.State, 32)
		h.Paused = Clean(h.Paused, 200)
		held = append(held, h)
	}
	i.Held = held
	return i
}
