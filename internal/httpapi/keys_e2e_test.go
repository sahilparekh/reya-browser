package httpapi

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// takesSession reports whether a tool's parameters name a session.
// byRouteNames are the agent routes that take an id, as the isolation test covers them.
var byRouteNames = []string{"GET /v1/sessions/{id}", "DELETE /v1/sessions/{id}", "GET /v1/sessions/{id}/events", "GET /v1/events",
	"POST /v1/events", "POST /v1/sessions", "DELETE /v1/clients/{id}", "POST /v1/clients/{id}/ping", "POST /v1/{tool}"}

func takesSession(params any) bool {
	var walk func(t reflect.Type) bool
	walk = func(t reflect.Type) bool {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return false
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.Anonymous && walk(f.Type) {
				return true
			}
			if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name == "session" {
				return true
			}
		}
		return false
	}
	return params != nil && walk(reflect.TypeOf(params))
}

// One API key's session does not exist for another key, nor for this machine's agent token:
// every agent route that takes an id, and every example of every tool that takes a session,
// aimed at it fails, and it is untouched afterwards. The routes come from the server's own table
// and the tools from its registry, so a new route or tool is covered (or fails the test) as soon
// as it exists.
func TestKeysIsolatedEndToEnd(t *testing.T) {
	dir := t.TempDir()
	if err := permtest.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st := apikey.Open(filepath.Join(dir, apikey.FileName))
	_, keyA, err := st.Create(apikey.Spec{Name: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	_, keyB, err := st.Create(apikey.Spec{Name: "bravo"})
	if err != nil {
		t.Fatal(err)
	}
	e := startHTTPE2EWith(t, func(o *Options) { o.Keys = st })
	newClient := func(tok, name string) string {
		st, env, body := e.do(context.Background(), "POST", "/v1/clients", tok, "", `{"name":"`+name+`"}`)
		var d struct {
			Client string `json:"client"`
		}
		if st != 200 || json.Unmarshal(env.Data, &d) != nil || d.Client == "" {
			t.Fatalf("client: %d %s", st, body)
		}
		return d.Client
	}
	ca := newClient(keyA, "a")
	call := func(tok, client, tool, args string) (int, envelope, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second*e.slow)
		defer cancel()
		return e.do(ctx, "POST", "/v1/"+tool, tok, client, args)
	}
	if st, env, body := e.do(context.Background(), "POST", "/v1/sessions", keyA, ca, `{"name":"alpha-work"}`); st != 200 || !env.OK {
		t.Fatalf("a creates: %s", body)
	}
	stA, envA, body := call(keyA, ca, "open", `{"url":"https://app.test/e2e/login","session":"alpha-work"}`)
	if stA != 200 || !envA.OK {
		t.Fatalf("a opens: %s", body)
	}
	var sessID string
	{
		_, env, body := e.do(context.Background(), "GET", "/v1/sessions/alpha-work", keyA, ca, "")
		var d struct {
			ID string `json:"id"`
		}
		if !env.OK || json.Unmarshal(env.Data, &d) != nil || d.ID == "" {
			t.Fatalf("a's session: %s", body)
		}
		sessID = d.ID
	}

	toolCalls, routeCalls := 0, 0
	for _, other := range []struct{ name, tok string }{{"key b", keyB}, {"agent token", agentTok}} {
		cb := newClient(other.tok, "b")
		for _, ref := range []string{"alpha-work", sessID} {
			// Routes.
			byRoute := map[string]func() (int, envelope, string){
				"GET /v1/sessions/{id}": func() (int, envelope, string) {
					return e.do(context.Background(), "GET", "/v1/sessions/"+ref, other.tok, cb, "")
				},
				"DELETE /v1/sessions/{id}": func() (int, envelope, string) {
					return e.do(context.Background(), "DELETE", "/v1/sessions/"+ref, other.tok, cb, "")
				},
				"GET /v1/sessions/{id}/events": func() (int, envelope, string) {
					return e.do(context.Background(), "GET", "/v1/sessions/"+ref+"/events", other.tok, cb, "")
				},
				"GET /v1/events": func() (int, envelope, string) {
					return e.do(context.Background(), "GET", "/v1/events?session="+url.QueryEscape(ref), other.tok, cb, "")
				},
				"POST /v1/events": func() (int, envelope, string) {
					return call(other.tok, cb, "events", `{"session":"`+ref+`"}`)
				},
				"POST /v1/sessions": func() (int, envelope, string) {
					return e.do(context.Background(), "POST", "/v1/sessions", other.tok, cb, `{"name":"alpha-work"}`)
				},
				"DELETE /v1/clients/{id}": func() (int, envelope, string) {
					return e.do(context.Background(), "DELETE", "/v1/clients/"+ca, other.tok, "", "")
				},
				"POST /v1/clients/{id}/ping": func() (int, envelope, string) {
					return e.do(context.Background(), "POST", "/v1/clients/"+ca+"/ping", other.tok, "", "")
				},
				"POST /v1/{tool}": func() (int, envelope, string) {
					return call(other.tok, cb, "snapshot", `{"session":"`+ref+`"}`)
				},
			}
			// Routes that take no id of another caller's: what they show is checked below or
			// elsewhere.
			noID := map[string]bool{"GET /health": true, "GET /v1/health": true, "HEAD /health": true, "HEAD /v1/health": true,
				"GET /v1/version": true, "GET /v1/tools": true, "POST /v1/clients": true, "GET /v1/sessions": true, "GET /v1/auth": true}
			for _, rt := range e.srv.table {
				for m, h := range rt.route {
					if h.class == classOperator {
						continue
					}
					k := m + " " + rt.pattern
					if noID[k] {
						continue
					}
					try, ok := byRoute[k]
					if !ok {
						t.Errorf("agent route %s is not covered by the isolation test", k)
						continue
					}
					routeCalls++
					if st, env, body := try(); st == 200 && env.OK {
						t.Errorf("%s, %s %s on a's session %s: %s", other.name, m, rt.pattern, ref, body)
					}
				}
			}
			// Every example of every tool that takes a session, aimed at a's.
			for _, spec := range e.srv.o.Registry.All() {
				if spec.Planned || spec.HumanOnly || !takesSession(spec.Params) {
					continue
				}
				for _, ex := range spec.Examples {
					var args map[string]any
					if err := json.Unmarshal([]byte(ex.Args), &args); err != nil {
						t.Fatalf("%s example %s: %v", spec.Name, ex.Args, err)
					}
					args["session"] = ref
					toolCalls++
					b, _ := json.Marshal(args)
					st, env, body := call(other.tok, cb, spec.Name, string(b))
					if st == 200 && env.OK {
						t.Errorf("%s, tool %s %s on a's session: %s", other.name, spec.Name, b, body)
					}
					if strings.Contains(body, "app.test/e2e/login") || strings.Contains(body, "Sign in to app.test") {
						t.Errorf("%s, tool %s %s shows a's page: %s", other.name, spec.Name, b, body)
					}
				}
			}
		}
		// Lists leave a's session out.
		_, _, body := e.do(context.Background(), "GET", "/v1/sessions", other.tok, cb, "")
		if strings.Contains(body, sessID) || strings.Contains(body, "alpha-work") {
			t.Errorf("%s lists a's session: %s", other.name, body)
		}
		_, _, body = call(other.tok, cb, "session", `{"action":"list"}`)
		if strings.Contains(body, sessID) || strings.Contains(body, "alpha-work") {
			t.Errorf("%s's session list shows a's session: %s", other.name, body)
		}
	}

	if toolCalls < 40 || routeCalls < 2*2*len(byRouteNames) {
		t.Fatalf("too few attempts: %d tool calls, %d route calls", toolCalls, routeCalls)
	}
	t.Logf("%d tool calls, %d route calls", toolCalls, routeCalls)
	// a's session is untouched and still a's.
	st2, env, body := call(keyA, ca, "snapshot", `{"session":"alpha-work"}`)
	if st2 != 200 || !env.OK || !strings.Contains(body, "Sign in to app.test") {
		t.Fatalf("a's session after the attempts: %s", body)
	}
	// The operator sees it, with the key that owns it.
	found := false
	for _, i := range e.srv.o.Sessions.List(session.Caller{Owner: "operator", Human: true}).Sessions {
		found = found || (i.ID == sessID && i.Key == apikey.IDOf(keyA))
	}
	if !found {
		t.Error("the operator's list does not show a's session with its key")
	}
}
