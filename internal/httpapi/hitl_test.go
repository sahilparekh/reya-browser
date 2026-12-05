package httpapi

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/hitl"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// fakeHITL records what the operator routes asked for.
type fakeHITL struct {
	mu    sync.Mutex
	calls []string
	value string
}

func (f *fakeHITL) rec(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeHITL) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeHITL) Pause(_ context.Context, c session.Caller, ref string, req session.PauseRequest) (session.PauseInfo, bool, error) {
	f.rec("pause " + ref + " " + string(req.By) + " " + req.Reason)
	if ref == "busy" {
		return session.PauseInfo{}, false, action.New(session.CodePaused, "already paused", "")
	}
	return session.PauseInfo{ID: "p_1", By: req.By, Kind: req.Kind, Reason: req.Reason, Private: req.Private}, true, nil
}

func (f *fakeHITL) Resume(_ context.Context, c session.Caller, ref string) (session.PauseInfo, error) {
	f.rec("resume " + ref)
	return session.PauseInfo{ID: "p_1"}, nil
}

func (f *fakeHITL) Takeover(_ context.Context, c session.Caller, ref, reason string) (session.PauseInfo, error) {
	f.rec("takeover " + ref)
	if ref == "headless" {
		return session.PauseInfo{}, action.New(session.CodeHeadless, "no window", "pause it instead")
	}
	return session.PauseInfo{ID: "p_2", By: session.PauseByOperator, Kind: session.PauseTakeover}, nil
}

func (f *fakeHITL) Handback(_ context.Context, c session.Caller, ref string) (session.PauseInfo, error) {
	f.rec("handback " + ref)
	return session.PauseInfo{ID: "p_2"}, nil
}

func (f *fakeHITL) CheckProfile(_ context.Context, name, site string, cookies []string) (hitl.CheckResult, error) {
	f.rec("check " + name + " " + site + " " + strings.Join(cookies, ","))
	return hitl.CheckResult{Profile: name, Site: site, Status: hitl.StatusLive, Heuristic: len(cookies) == 0}, nil
}

func (f *fakeHITL) SecretRequests() []runtime.SecretRequest {
	f.rec("requests")
	return []runtime.SecretRequest{{ID: "sr_1", Name: "ACME_PASS", Session: "work", Sites: []string{"acme.test"}, OpenedAt: time.Now()}}
}

func (f *fakeHITL) ProvideSecret(id string, value []byte, domains []string) (runtime.SecretRequest, string, error) {
	f.rec("provide " + id + " " + strings.Join(domains, ","))
	f.mu.Lock()
	f.value = string(value)
	f.mu.Unlock()
	if id != "sr_1" {
		return runtime.SecretRequest{}, "", action.New("SECRET_UNKNOWN", "no open request "+id, "")
	}
	return runtime.SecretRequest{ID: id, Name: "ACME_PASS", Session: "work"}, "host", nil
}

func hitlRoutesForTest() []req {
	return []req{
		{method: "POST", path: "/v1/sessions/work/pause", body: `{"reason":"look"}`},
		{method: "POST", path: "/v1/sessions/work/resume"},
		{method: "POST", path: "/v1/sessions/work/takeover"},
		{method: "POST", path: "/v1/sessions/work/handback"},
		{method: "GET", path: "/v1/profiles/acme/check?site=acme.test"},
		{method: "GET", path: "/v1/secrets/requests"},
		{method: "POST", path: "/v1/secrets/requests/sr_1", body: `{"value":"Planted-Value-4410"}`},
	}
}

// Every operator route of the person-in-the-loop refuses the agent token and no token, and
// does nothing for them.
func TestHITLRoutesTakeOnlyTheOperatorToken(t *testing.T) {
	h := &fakeHITL{}
	f := newFixture(t, func(o *Options) { o.HITL = h })
	c := f.client("")
	for _, q := range hitlRoutesForTest() {
		q.token, q.client = agentTok, c
		if r := f.do(q); r.status != 403 || r.code() != "OPERATOR_ONLY" {
			t.Errorf("agent token on %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
		q.token, q.client = "", ""
		if r := f.do(q); r.status != 401 {
			t.Errorf("no token on %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
	}
	if got := h.seen(); len(got) != 0 {
		t.Fatalf("refused requests reached the service: %q", got)
	}
	// The agent's tool route cannot reach them either: they are not tools.
	for _, p := range []string{"/v1/pause", "/v1/takeover", "/v1/provide"} {
		if r := f.do(req{method: "POST", path: p, body: `{}`, token: agentTok, client: c}); r.env.OK {
			t.Errorf("%s answered an agent: %s", p, r.body)
		}
	}
	for _, q := range hitlRoutesForTest() {
		q.token = opTok
		if r := f.do(q); r.status != 200 || !r.env.OK {
			t.Errorf("operator on %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
	}
	want := []string{"pause work operator look", "resume work", "takeover work", "handback work", "check acme acme.test ",
		"requests", "provide sr_1 "}
	if got := h.seen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("calls = %q", got)
	}
}

func TestHITLRoutes(t *testing.T) {
	h := &fakeHITL{}
	f := newFixture(t, func(o *Options) { o.HITL = h })
	op := func(method, path, body string) resp {
		return f.do(req{method: method, path: path, body: body, token: opTok})
	}

	if r := op("POST", "/v1/sessions/work/pause", `{"reason":"check the basket","private":true}`); !strings.Contains(r.body, `"private":true`) {
		t.Errorf("private pause: %s", r.body)
	}
	if r := op("POST", "/v1/sessions/busy/pause", ""); r.status != 409 || r.code() != "SESSION_PAUSED" {
		t.Errorf("pause of a paused session: %d %s", r.status, r.body)
	}
	if r := op("POST", "/v1/sessions/work/pause", `{"bogus":1}`); r.status != 400 {
		t.Errorf("unknown field: %d %s", r.status, r.body)
	}
	if r := op("POST", "/v1/sessions/work/resume", `{"x":1}`); r.status != 400 {
		t.Errorf("resume with a body: %d %s", r.status, r.body)
	}
	if r := op("POST", "/v1/sessions/headless/takeover", ""); r.status != 409 || r.code() != "SESSION_HEADLESS" || !strings.Contains(r.body, "pause it instead") {
		t.Errorf("headless takeover: %d %s", r.status, r.body)
	}
	if r := op("GET", "/v1/profiles/acme/check", ""); r.status != 400 {
		t.Errorf("check without a site: %d %s", r.status, r.body)
	}
	if r := op("GET", "/v1/profiles/acme/check?site=acme.test&cookie=sid,auth&cookie=x", ""); !strings.Contains(r.body, `"status":"live"`) {
		t.Errorf("check: %s", r.body)
	}
	// The value goes to the service and nowhere else: not the answer, not the log.
	const planted = "Planted-Value-4410"
	r := op("POST", "/v1/secrets/requests/sr_1", `{"value":"`+planted+`","domains":["acme.test"]}`)
	if !r.env.OK || !strings.Contains(r.body, `"status":"provided"`) || strings.Contains(r.body, planted) {
		t.Errorf("provide: %s", r.body)
	}
	r = op("POST", "/v1/secrets/requests/sr_9", `{"value":"`+planted+`"}`)
	if r.env.OK || strings.Contains(r.body, planted) {
		t.Errorf("provide to an unknown request: %s", r.body)
	}
	if r := op("POST", "/v1/secrets/requests/sr_1", `{"value":""}`); r.status != 400 {
		t.Errorf("empty value: %d %s", r.status, r.body)
	}
	if r := op("POST", "/v1/secrets/requests/sr_1", `{"value":"`+planted+`","extra":1}`); r.status != 400 || strings.Contains(r.body, planted) {
		t.Errorf("unknown field: %d %s", r.status, r.body)
	}
	h.mu.Lock()
	got := h.value
	h.mu.Unlock()
	if got != planted {
		t.Errorf("the service got %q", got)
	}
	want := []string{"check acme acme.test sid,auth,x", "provide sr_1 acme.test"}
	for _, w := range want {
		found := false
		for _, s := range h.seen() {
			found = found || s == w
		}
		if !found {
			t.Errorf("missing call %q in %q", w, h.seen())
		}
	}
	if strings.Contains(f.logs.String(), planted) {
		t.Error("the value reached the log")
	}
}

func TestHITLRoutesOffWithoutService(t *testing.T) {
	f := newFixture(t, nil)
	for _, q := range hitlRoutesForTest() {
		q.token = opTok
		if r := f.do(q); r.status != 501 || r.code() != "NOT_IMPLEMENTED" {
			t.Errorf("%s %s: %d %s", q.method, q.path, r.status, r.body)
		}
	}
}
