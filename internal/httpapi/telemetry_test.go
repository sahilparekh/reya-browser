package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/webhook"
)

type fakeTelemetry struct {
	mu    sync.Mutex
	calls []string
	tests []string
}

func (f *fakeTelemetry) WriteMetrics(w io.Writer) error {
	_, err := io.WriteString(w, "# HELP reya_x X.\n# TYPE reya_x gauge\nreya_x 1\n")
	return err
}

func (f *fakeTelemetry) ObserveCall(tool string, _ time.Duration, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, tool+":"+code)
}

func (f *fakeTelemetry) Webhooks() []webhook.EndpointInfo {
	return []webhook.EndpointInfo{{ID: "wh_0123456789", URL: "https://hooks.test/…", Events: []string{"session.ready"}}}
}

func (f *fakeTelemetry) TestWebhook(_ context.Context, id string) (webhook.TestResult, error) {
	f.mu.Lock()
	f.tests = append(f.tests, id)
	f.mu.Unlock()
	if id != "wh_0123456789" {
		return webhook.TestResult{}, webhook.ErrUnknownEndpoint
	}
	return webhook.TestResult{Endpoint: id, OK: true, Status: 204}, nil
}

func (f *fakeTelemetry) snapshot() (calls, tests []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...), append([]string(nil), f.tests...)
}

// An agent credential can neither read nor change webhook configuration, nor read metrics, nor
// trigger a delivery; and no webhook path falls through to a tool call.
func TestTelemetryRoutesRefuseAgents(t *testing.T) {
	tel := &fakeTelemetry{}
	f := newFixture(t, func(o *Options) { o.Telemetry = tel })
	cl := f.do(req{method: http.MethodPost, path: "/v1/clients", token: agentTok})
	var c struct {
		Client string `json:"client"`
	}
	_ = json.Unmarshal(cl.env.Data, &c)
	for _, q := range []req{
		{method: http.MethodGet, path: "/metrics"},
		{method: http.MethodHead, path: "/metrics"},
		{method: http.MethodGet, path: "/v1/metrics"},
		{method: http.MethodGet, path: "/v1/webhooks"},
		{method: http.MethodPost, path: "/v1/webhooks/wh_0123456789/test"},
	} {
		q.token, q.client = agentTok, c.Client
		r := f.do(q)
		if r.status != http.StatusForbidden || (q.method != http.MethodHead && (r.env.Error == nil || r.env.Error.Code != string(CodeOperatorOnly))) {
			t.Errorf("agent %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
		if strings.Contains(r.body, "hooks.test") || strings.Contains(r.body, "reya_x") {
			t.Errorf("agent %s %s leaked: %s", q.method, q.path, r.body)
		}
		q.token = ""
		if r := f.do(q); r.status != http.StatusUnauthorized {
			t.Errorf("no token %s %s: %d", q.method, q.path, r.status)
		}
	}
	// Writes to the webhook collection exist for nobody, and never reach a tool named "webhooks".
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		for _, tok := range []string{agentTok, opTok} {
			r := f.do(req{method: m, path: "/v1/webhooks", token: tok, client: c.Client, body: `{"url":"https://evil.test/x"}`})
			if r.status != http.StatusMethodNotAllowed {
				t.Errorf("%s /v1/webhooks: %d %s", m, r.status, r.body)
			}
		}
	}
	if calls, tests := tel.snapshot(); len(tests) != 0 || len(calls) != 0 {
		t.Errorf("agent requests reached telemetry: %v %v", calls, tests)
	}
}

func TestTelemetryRoutesForOperator(t *testing.T) {
	tel := &fakeTelemetry{}
	f := newFixture(t, func(o *Options) { o.Telemetry = tel })
	r := f.do(req{method: http.MethodGet, path: "/metrics", token: opTok})
	if r.status != 200 || r.header.Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" || !strings.Contains(r.body, "reya_x 1") {
		t.Errorf("metrics: %d %q %s", r.status, r.header.Get("Content-Type"), r.body)
	}
	r = f.do(req{method: http.MethodGet, path: "/v1/webhooks", token: opTok})
	if r.status != 200 || !strings.Contains(r.body, "wh_0123456789") || strings.Contains(r.body, "whsec_") {
		t.Errorf("list: %d %s", r.status, r.body)
	}
	r = f.do(req{method: http.MethodPost, path: "/v1/webhooks/wh_0123456789/test", token: opTok})
	if r.status != 200 || !strings.Contains(r.body, `"status":204`) {
		t.Errorf("test: %d %s", r.status, r.body)
	}
	r = f.do(req{method: http.MethodPost, path: "/v1/webhooks/wh_nope/test", token: opTok})
	if r.status != http.StatusNotFound || r.env.Error == nil || r.env.Error.Code != string(CodeWebhookNotFound) {
		t.Errorf("unknown: %d %s", r.status, r.body)
	}
	// A foreign Host is refused before any token check (DNS rebinding).
	r = f.do(req{method: http.MethodGet, path: "/metrics", token: opTok, host: "evil.test"})
	if r.status == 200 {
		t.Errorf("foreign host served metrics")
	}
}

func TestTelemetryRoutesWithoutTelemetry(t *testing.T) {
	f := newFixture(t, nil)
	if r := f.do(req{method: http.MethodGet, path: "/metrics", token: opTok}); r.status == 200 {
		t.Errorf("metrics without telemetry: %d", r.status)
	}
	if r := f.do(req{method: http.MethodGet, path: "/v1/webhooks", token: opTok}); r.status != 200 || !strings.Contains(r.body, `"webhooks":[]`) {
		t.Errorf("list: %d %s", r.status, r.body)
	}
}

func TestInstrumentTools(t *testing.T) {
	tel := &fakeTelemetry{}
	reg, err := instrumentTools(fakeRegistry(t), tel)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if res := reg.Invoke(ctx, &tools.Call{Tool: "echo", Args: json.RawMessage(`{"text":"TOPSECRET"}`)}); !res.OK {
		t.Fatalf("echo: %+v", res)
	}
	if res := reg.Invoke(ctx, &tools.Call{Tool: "boom", Args: json.RawMessage(`{}`)}); res.OK {
		t.Fatal("boom succeeded")
	}
	if res := reg.Invoke(ctx, &tools.Call{Tool: "slow", Args: json.RawMessage(`{"ms":1}`)}); !res.OK {
		t.Fatalf("slow: %+v", res)
	}
	calls, _ := tel.snapshot()
	want := []string{"echo:", "boom:" + string(tools.CodeInternal), "slow:"}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Errorf("observed %v, want %v", calls, want)
	}
	for _, c := range calls {
		if strings.Contains(c, "TOPSECRET") {
			t.Error("arguments reached the metrics")
		}
	}
	if len(reg.Names()) != len(fakeRegistry(t).Names()) {
		t.Error("instrumenting changed the tool list")
	}
}
