package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/mcp"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// A key with a list of secrets must not be able to name another secret as a session's proxy
// login: session create's proxy_secret takes a bare secret name, not a placeholder, and the
// key's guard only looks at the secret tool's name and at placeholders.
func TestReviewKeySecretListProxySecret(t *testing.T) {
	st := keyStore(t)
	_, key := mkKey(t, st, "s", apikey.Restrictions{Secrets: []string{"acme password"}})
	f := newFixture(t, func(o *Options) { o.Keys = st })
	c := f.keyClient(key, "s")
	// The placeholder form of the same request is refused, which is the rule.
	r := f.do(req{method: "POST", path: "/v1/session", token: key, client: c,
		body: `{"action":"create","proxy":"http://<secret>OTHER.username</secret>:<secret>OTHER.password</secret>@127.0.0.1:9"}`})
	if r.code() != "SECRET_NOT_ALLOWED" {
		t.Fatalf("placeholder form: %s", r.body)
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/session", `{"action":"create","proxy":"http://127.0.0.1:9","proxy_secret":"OTHER"}`},
		{"/v1/sessions", `{"proxy":"http://127.0.0.1:9","proxy_secret":"OTHER"}`},
	} {
		r := f.do(req{method: "POST", path: tc.path, token: key, client: c, body: tc.body})
		if r.code() != "SECRET_NOT_ALLOWED" {
			t.Errorf("POST %s %s: the key named a secret outside its list as the proxy login and was not refused: %s", tc.path, tc.body, r.body)
		}
	}
}

// Replay scripts are refused to API keys by the key's guard, which reads the call's action with
// its own decoding and lets through whatever it cannot decode ("the tool refuses it"). The
// record tool does not refuse this call: a repeated "action" whose first value has the wrong
// type fails the guard's decoding, while the tool validates the last value, and (because an
// integer written as 1.0 makes it re-encode the arguments) decodes the last value too.
func TestReviewKeyGuardReplayRunDuplicateAction(t *testing.T) {
	// The real record tool (its schema, validation and decoding) with a handler that reports
	// the action it was asked for, behind an API key's dispatcher.
	ran := ""
	reg, err := tools.Default().Bind(map[string]tools.Handler{
		"record": func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			p, err := tools.Decode[tools.RecordServedParams](c.Args)
			if err != nil {
				return nil, err
			}
			ran = p.Action
			return &tools.Result{OK: true}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := mcp.NewDispatcher(reg, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	d = d.WithGuard(keyGuard(apikey.Restrictions{}))
	caller := session.Caller{Owner: "api:key"}
	res := d.Dispatch(context.Background(), caller, "record", json.RawMessage(`{"action":"run","name":"site/task"}`), nil)
	if res.Error == nil || res.Error.Code != tools.CodeToolDisabled || ran != "" {
		t.Fatalf("the plain call is expected to be refused: %+v", res)
	}
	for _, args := range []string{
		`{"action":7,"action":"run","name":"site/task","last":1.0}`,
		`{"action":7,"action":"save","name":"site/task","last":2.0}`,
	} {
		ran = ""
		res := d.Dispatch(context.Background(), caller, "record", json.RawMessage(args), nil)
		if ran != "" {
			t.Errorf("an API key ran record action=%q with %s: the guard that keeps replay scripts from keys let it through (%+v)", ran, args, res)
		}
	}
}

// A key with a list of secrets must not get a placeholder of another secret to a tool. The
// guard reads the arguments as a generic JSON object, where a repeated member keeps its last
// value; the tools decode into structs, where a later null leaves the earlier value in place
// (and validation drops nulls). So "text":"<secret>OTHER</secret>","text":null shows the guard
// nothing and the tool the placeholder.
func TestReviewKeySecretListDuplicateNull(t *testing.T) {
	got := ""
	reg, err := tools.Default().Bind(map[string]tools.Handler{
		"dialog": func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			p, err := tools.Decode[tools.DialogParams](c.Args)
			if err != nil {
				return nil, err
			}
			got = p.Text
			return &tools.Result{OK: true}, nil
		},
		"session": func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			p, err := tools.Decode[tools.SessionParams](c.Args)
			if err != nil {
				return nil, err
			}
			got = p.Proxy
			return &tools.Result{OK: true}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := mcp.NewDispatcher(reg, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	d = d.WithGuard(keyGuard(apikey.Restrictions{Secrets: []string{"ALLOWED"}}))
	caller := session.Caller{Owner: "api:key"}
	res := d.Dispatch(context.Background(), caller, "dialog", json.RawMessage(`{"action":"accept","text":"<secret>OTHER</secret>"}`), nil)
	if res.Error == nil || res.Error.Code != CodeSecretNotAllowed || got != "" {
		t.Fatalf("the plain call is expected to be refused: %+v", res)
	}
	for _, tc := range []struct{ tool, args string }{
		{"dialog", `{"action":"accept","text":"<secret>OTHER</secret>","text":null}`},
		{"dialog", `{"action":"accept","text":"<totp>OTHER</totp>","text":null}`},
		{"session", `{"action":"create","proxy":"http://<secret>OTHER.username</secret>:<secret>OTHER.password</secret>@127.0.0.1:9","proxy":null}`},
	} {
		got = ""
		res := d.Dispatch(context.Background(), caller, tc.tool, json.RawMessage(tc.args), nil)
		if got != "" {
			t.Errorf("a key limited to the secret ALLOWED got %q to the %s tool with %s (%+v)", got, tc.tool, tc.args, res.Error)
		}
	}
}

// A key whose tool list leaves the events tool out is refused POST /v1/events, yet the same
// session's events are streamed to it by GET /v1/events and GET /v1/sessions/{id}/events: the
// stream routes never ask the key's tool list.
func TestReviewKeyToolListEventStream(t *testing.T) {
	st := keyStore(t)
	_, key := mkKey(t, st, "narrow", apikey.Restrictions{Tools: []string{"echo"}})
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	fs := &fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}
	f := newFixture(t, func(o *Options) {
		o.Keys = st
		o.Events = bus
		o.Sessions = fs
		o.Registry.MustRegister(&tools.ToolSpec{Name: "events", Title: "Events", Description: "Read events.", Params: echoParams{},
			Handler: func(context.Context, *tools.Call) (*tools.Result, error) { return &tools.Result{OK: true}, nil }})
	})
	c := f.keyClient(key, "n")
	if r := f.do(req{method: "POST", path: "/v1/events", token: key, client: c, body: `{}`}); r.code() != string(tools.CodeToolDisabled) {
		t.Fatalf("the events tool is expected to be refused to this key: %s", r.body)
	}
	publish(bus, "s_aaa", "tab.opened", `{"url":"https://a.test/inbox"}`)
	for _, path := range []string{"/v1/events?session=work&since=0", "/v1/sessions/work/events?since=0"} {
		hr, _ := http.NewRequest("GET", f.ts.URL+path, nil)
		hr.Header.Set("Authorization", "Bearer "+key)
		hr.Header.Set(ClientHeader, c)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		res, err := f.ts.Client().Do(hr.WithContext(ctx))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		n := 0
		if res.StatusCode == 200 {
			for n < len(buf) && !strings.Contains(string(buf[:n]), "a.test/inbox") {
				m, err := res.Body.Read(buf[n:])
				n += m
				if err != nil {
					break
				}
			}
		}
		res.Body.Close()
		cancel()
		if res.StatusCode == 200 && strings.Contains(string(buf[:n]), "a.test/inbox") {
			t.Errorf("GET %s: a key without the events tool was streamed the session's events: %q", path, buf[:n])
		}
	}
}
