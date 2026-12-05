package httpapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// The operator routes of the person-in-the-loop keep the Host and Origin checks of every other
// route: a page in a browser cannot reach them with a stolen operator token.
func TestReviewHITLRoutesKeepHostAndOriginChecks(t *testing.T) {
	h := &fakeHITL{}
	f := newFixture(t, func(o *Options) { o.HITL = h })
	for _, q := range hitlRoutesForTest() {
		q.token = opTok
		bad := q
		bad.host = "evil.test"
		if r := f.do(bad); r.status < 400 {
			t.Errorf("foreign Host on %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
		bad = q
		bad.header = map[string]string{"Origin": "http://evil.test"}
		if r := f.do(bad); r.status < 400 {
			t.Errorf("foreign Origin on %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
	}
	if got := h.seen(); len(got) != 0 {
		t.Fatalf("refused requests reached the service: %q", got)
	}
	// A profile name that tries to leave the profiles directory reaches the service as it is
	// written, for the store to refuse; the path is not cleaned into another route.
	r := f.do(req{method: "GET", path: "/v1/profiles/..%2F..%2Fetc/check?site=app.test", token: opTok})
	if got := h.seen(); r.env.OK && (len(got) != 1 || !strings.HasPrefix(got[0], "check ../../etc ")) {
		t.Errorf("escaped profile name: %d %s %q", r.status, r.body, got)
	}
}

// pausedSessions is fakeSessions whose session "work" is under a private pause: the manager
// refuses agents' reads of it with SESSION_PAUSED.
type pausedSessions struct{ *fakeSessions }

func (p pausedSessions) CanRead(c session.Caller, ref string) (session.Info, error) {
	i, err := p.fakeSessions.CanRead(c, ref)
	if err == nil && i.Name == "work" && !c.Human {
		return session.Info{}, action.New(session.CodePaused, "session work was paused by the operator", "")
	}
	return i, err
}

// While the operator's pause is private, an agent's event stream of the session must not carry
// what the person does (addresses of the pages they open), whether or not private reads are on.
func TestReviewEventStreamIgnoresPrivatePause(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "private_reads"}[private], func(t *testing.T) {
			bus := events.New(events.Config{})
			t.Cleanup(bus.Close)
			fs := pausedSessions{&fakeSessions{list: []session.Info{{ID: "s_aaa", Name: "work"}}}}
			f := newFixture(t, func(o *Options) {
				o.Events = bus
				o.Sessions = fs
				o.PrivateReads = private
				o.PingInterval = 50 * time.Millisecond
			})
			c := f.client("")
			publish(bus, "s_aaa", "network.request", `{"url":"https://bank.test/account?statement=PERSONAL-9917"}`)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			hr, _ := http.NewRequestWithContext(ctx, "GET", f.ts.URL+"/v1/sessions/work/events?since=0", nil)
			hr.Header.Set("Authorization", "Bearer "+agentTok)
			hr.Header.Set(ClientHeader, c)
			res, err := f.ts.Client().Do(hr)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				return // refused: the private pause holds
			}
			b, _ := io.ReadAll(res.Body) // until the deadline
			if strings.Contains(string(b), "PERSONAL-9917") {
				t.Errorf("the stream delivered the person's page during a private pause:\n%s", b)
			}
		})
	}
}
