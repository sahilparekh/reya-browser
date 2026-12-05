package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/hitl/live"
	"github.com/sahilparekh/reya-browser/internal/wsock"
)

// livePage logs what reaches it, and whether the browser marked it as trusted (real) input.
const livePage = `<!doctype html><html><head><meta charset="utf-8"><title>Live</title>
<style>body{margin:0} #box{position:absolute;left:0;top:0;width:400px;height:100px;font-size:30px}
#btn{position:absolute;left:0;top:200px;width:400px;height:200px}</style></head><body>
<input id="box"><button id="btn">Press</button>
<script>
function log(o){ fetch('/live/log', {method:'POST', body: JSON.stringify(o)}); }
document.getElementById('btn').addEventListener('click', e => log({ev:'click', trusted:e.isTrusted, x:e.clientX, y:e.clientY}));
const box = document.getElementById('box');
box.addEventListener('keydown', e => log({ev:'keydown', key:e.key, trusted:e.isTrusted}));
box.addEventListener('input', e => log({ev:'input', value:box.value, trusted:e.isTrusted}));
</script></body></html>`

type pageLog struct {
	Ev      string  `json:"ev"`
	Trusted bool    `json:"trusted"`
	Key     string  `json:"key"`
	Value   string  `json:"value"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
}

type liveWS struct {
	t    *testing.T
	c    *wsock.Conn
	meta live.Meta
	seq  uint32
}

func (l *liveWS) send(m map[string]any) {
	l.t.Helper()
	b, _ := json.Marshal(m)
	if err := l.c.WriteMessage(wsock.Text, b); err != nil {
		l.t.Fatal(err)
	}
}

// next reads until a text message satisfies match, keeping the latest frame's metadata.
func (l *liveWS) next(what string, match func(map[string]any) bool) map[string]any {
	l.t.Helper()
	_ = l.c.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		typ, b, err := l.c.ReadMessage()
		if err != nil {
			l.t.Fatalf("waiting for %s: %v", what, err)
		}
		if typ == wsock.Binary {
			seq, m, jpeg, ok := live.DecodeFrame(b)
			if !ok || len(jpeg) < 2 || jpeg[0] != 0xff || jpeg[1] != 0xd8 {
				l.t.Fatalf("a frame that is not a JPEG")
			}
			l.seq, l.meta = seq, m
			if match(map[string]any{"t": "frame"}) {
				return map[string]any{"t": "frame"}
			}
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			l.t.Fatal(err)
		}
		if match(m) {
			return m
		}
	}
}

// at returns a mouse message aimed at CSS pixel (x, y) of the latest frame.
func (l *liveWS) at(e string, x, y float64) map[string]any {
	psf := l.meta.PageScale
	if psf <= 0 {
		psf = 1
	}
	return map[string]any{"t": "mouse", "e": e, "button": "left", "clicks": 1, "seq": l.seq,
		"nx": x * psf / l.meta.DeviceWidth, "ny": (y*psf + l.meta.OffsetTop) / l.meta.DeviceHeight}
}

func TestLiveViewWithARealBrowser(t *testing.T) {
	e := startHTTPE2E(t)
	logs := make(chan pageLog, 64)
	site := e.site
	site.HandleFunc("app.test", "GET /live", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, livePage)
	})
	site.HandleFunc("app.test", "POST /live/log", func(w http.ResponseWriter, r *http.Request) {
		var l pageLog
		if json.NewDecoder(r.Body).Decode(&l) == nil {
			select {
			case logs <- l:
			default:
			}
		}
	})
	// The page posts each report with its own request, so two can arrive in either order:
	// a report that is not the one waited for is kept for a later expect.
	var kept []pageLog
	expect := func(what string, ok func(pageLog) bool) pageLog {
		t.Helper()
		for i, l := range kept {
			if ok(l) {
				kept = append(kept[:i], kept[i+1:]...)
				return l
			}
		}
		deadline := time.After(20 * time.Second * e.slow)
		for {
			select {
			case l := <-logs:
				if ok(l) {
					return l
				}
				kept = append(kept, l)
			case <-deadline:
				t.Fatalf("the page never saw %s", what)
			}
		}
	}
	quiet := func(what string, d time.Duration) {
		t.Helper()
		select {
		case l := <-logs:
			t.Fatalf("%s reached the page: %+v", what, l)
		case <-time.After(d):
		}
	}

	a := e.client("agent-a")
	env, _ := e.must(a, "open", map[string]any{"url": "https://app.test/live"})
	sess := env.Session

	// Agents cannot make a sign-in link, nor use their token on the dashboard.
	if st, _, body := e.do(context.Background(), "POST", "/v1/dashboard/login", agentTok, a, "{}"); st == 200 {
		t.Fatalf("an agent made a dashboard link: %s", body)
	}
	if st, _, _ := e.do(context.Background(), "GET", "/ui/api/sessions", agentTok, a, ""); st != 403 {
		t.Fatalf("agent token on the dashboard API: %d", st)
	}
	if st, _, _ := e.do(context.Background(), "GET", "/ui/api/sessions", opTok, "", ""); st != 403 {
		t.Fatalf("operator token on the dashboard API: %d", st)
	}

	// The operator signs a browser in.
	st, lenv, body := e.do(context.Background(), "POST", "/v1/dashboard/login", opTok, "", `{"session":"`+sess+`"}`)
	var link struct {
		URL string `json:"url"`
	}
	if st != 200 || json.Unmarshal(lenv.Data, &link) != nil || !strings.HasPrefix(link.URL, e.base+"/ui/login?code=") {
		t.Fatalf("login link: %d %s", st, body)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	res, err := browser.Get(link.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	base, _ := url.Parse(e.base + "/ui/")
	cookies := jar.Cookies(base)
	if res.StatusCode != 200 || len(cookies) != 1 {
		t.Fatalf("sign-in: %d %v", res.StatusCode, cookies)
	}
	cookie := cookies[0].Name + "=" + cookies[0].Value

	// The dashboard's session list names the session's id.
	req, _ := http.NewRequest("GET", e.base+"/ui/api/sessions", nil)
	res, err = browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var list struct {
		Data struct {
			Sessions []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"sessions"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &list) != nil || len(list.Data.Sessions) != 1 {
		t.Fatalf("sessions: %s", b)
	}
	id := list.Data.Sessions[0].ID

	wsURL := "ws" + strings.TrimPrefix(e.base, "http") + "/ui/ws/sessions/" + id + "/live"
	origin := e.base
	dial := func(h http.Header) (*wsock.Conn, int) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, res, err := wsock.Dial(ctx, wsURL, h)
		if err != nil {
			if res == nil {
				t.Fatal(err)
			}
			return nil, res.StatusCode
		}
		return c, 101
	}
	for _, tc := range []struct {
		name string
		h    http.Header
	}{
		{"the agent token", http.Header{"Origin": {origin}, "Authorization": {"Bearer " + agentTok}}},
		{"the operator token", http.Header{"Origin": {origin}, "Authorization": {"Bearer " + opTok}}},
		{"no cookie", http.Header{"Origin": {origin}}},
		{"another origin", http.Header{"Origin": {"https://app.test"}, "Cookie": {cookie}}},
		{"no origin", http.Header{"Cookie": {cookie}}},
	} {
		if c, st := dial(tc.h); c != nil || st == 101 {
			t.Fatalf("the live view opened with %s", tc.name)
		}
	}

	c, st := dial(http.Header{"Origin": {origin}, "Cookie": {cookie}})
	if c == nil {
		t.Fatalf("the live view did not open: %d", st)
	}
	defer c.Close()
	lv := &liveWS{t: t, c: c}
	lv.next("a frame", func(m map[string]any) bool { return m["t"] == "frame" })
	if lv.meta.DeviceWidth <= 0 || lv.meta.DeviceHeight <= 0 {
		t.Fatalf("frame meta %+v", lv.meta)
	}

	// Before taking over, input is refused and never reaches the page.
	lv.send(lv.at("down", 200, 300))
	lv.next("the refusal", func(m map[string]any) bool { return m["t"] == "error" && m["code"] == live.CodeNotPaused })
	lv.send(map[string]any{"t": "text", "text": "nope"})
	lv.next("the refusal", func(m map[string]any) bool { return m["t"] == "error" && m["code"] == live.CodeNotPaused })
	quiet("input sent without control", time.Second)

	// Take over: the session pauses for the person; the agent is refused meanwhile.
	lv.send(map[string]any{"t": "control", "action": "take"})
	lv.next("control", func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" && m["paused"] != nil })
	if st, _, body := e.do(context.Background(), "POST", "/v1/click", agentTok, a, `{"session":"`+sess+`","target":"#btn"}`); st == 200 {
		t.Fatalf("the agent clicked during a takeover: %s", body)
	}
	if st, env, body := e.do(context.Background(), "POST", "/v1/read", agentTok, a, `{"session":"`+sess+`"}`); st == 200 || env.Error == nil || env.Error.Code != "SESSION_PAUSED" {
		t.Fatalf("the agent read the page during a private takeover: %d %s", st, body)
	}

	// The person's mouse and keys reach the page as real input.
	lv.send(lv.at("move", 200, 300))
	lv.send(lv.at("down", 200, 300))
	lv.send(lv.at("up", 200, 300))
	click := expect("the click", func(l pageLog) bool { return l.Ev == "click" })
	if !click.Trusted || click.X < 190 || click.X > 210 || click.Y < 290 || click.Y > 310 {
		t.Fatalf("click %+v", click)
	}
	lv.send(lv.at("down", 100, 50))
	lv.send(lv.at("up", 100, 50))
	lv.send(map[string]any{"t": "key", "e": "down", "key": "a", "code": "KeyA", "kc": 65, "text": "a"})
	lv.send(map[string]any{"t": "key", "e": "up", "key": "a", "code": "KeyA", "kc": 65})
	if k := expect("the key", func(l pageLog) bool { return l.Ev == "keydown" }); !k.Trusted || k.Key != "a" {
		t.Fatalf("key %+v", k)
	}
	expect("typed text", func(l pageLog) bool { return l.Ev == "input" && l.Value == "a" && l.Trusted })
	lv.send(map[string]any{"t": "text", "text": "bc"})
	expect("pasted text", func(l pageLog) bool { return l.Ev == "input" && l.Value == "abc" })

	// Hand back: input is refused again and the agent drives.
	lv.send(map[string]any{"t": "control", "action": "handback"})
	lv.next("the hand-back", func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "" && m["paused"] == nil })
	lv.send(map[string]any{"t": "key", "e": "down", "key": "z", "code": "KeyZ", "kc": 90, "text": "z"})
	lv.next("the refusal", func(m map[string]any) bool { return m["t"] == "error" && m["code"] == live.CodeNotPaused })
	quiet("input after the hand-back", 500*time.Millisecond)
	e.must(a, "click", map[string]any{"session": sess, "target": "#btn"})
	expect("the agent's click", func(l pageLog) bool { return l.Ev == "click" })

	// Nothing an agent reads carries a frame.
	evs, _, _ := e.svc.Bus().ReadSince(events.Filter{Session: id, Private: true}, 0, events.MaxReadLimit)
	for _, ev := range evs {
		if strings.HasPrefix(ev.Type, "live.") || bytes.Contains(ev.Data, []byte("/9j/")) || len(ev.Data) > 64<<10 {
			t.Errorf("event %s carries live data (%d bytes)", ev.Type, len(ev.Data))
		}
	}
	if strings.Contains(e.seen.String(), "/9j/") {
		t.Error("an agent response carried a JPEG")
	}
}

// A person takes control of a pause the agent started: the pause turns private and only the
// operator ends it, the agent's waiting call ends normally at the hand-back, and the agent
// drives again.
func TestLiveViewTakesAnAgentsPause(t *testing.T) {
	e, a, sess, lv := reviewTakeover(t)
	waited := make(chan string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second*e.slow)
		defer cancel()
		_, _, body := e.do(ctx, "POST", "/v1/human", agentTok, a, `{"action":"wait","session":"`+sess+`","timeout_ms":60000}`)
		waited <- body
	}()
	for _, call := range []string{`{"action":"resume","session":"` + sess + `"}`, `{"action":"cancel","session":"` + sess + `"}`} {
		if st, env, body := e.do(context.Background(), "POST", "/v1/human", agentTok, a, call); st == 200 || env.Error == nil || env.Error.Code != "SESSION_PAUSED" {
			t.Fatalf("the agent ended a pause a person holds (%s): %d %s", call, st, body)
		}
	}
	if st, env, body := e.do(context.Background(), "POST", "/v1/read", agentTok, a, `{"session":"`+sess+`"}`); st == 200 || env.Error == nil || env.Error.Code != "SESSION_PAUSED" {
		t.Fatalf("the agent read the page under a held private pause: %d %s", st, body)
	}
	if st, env, body := e.do(context.Background(), "POST", "/v1/human", agentTok, a, `{"action":"status","session":"`+sess+`"}`); st != 200 || !strings.Contains(string(env.Data), `"person":"in_control"`) {
		t.Fatalf("status during control: %d %s", st, body)
	}
	// Letting go keeps the pause, held: the status says nobody is in control.
	lv.send(map[string]any{"t": "control", "action": "release"})
	lv.next("the release", func(m map[string]any) bool {
		p, _ := m["paused"].(map[string]any)
		return m["t"] == "status" && m["control"] == "" && p != nil && p["person"] == "away"
	})
	if st, _, body := e.do(context.Background(), "POST", "/v1/human", agentTok, a, `{"action":"status","session":"`+sess+`"}`); st != 200 || !strings.Contains(body, "nobody is in control") {
		t.Fatalf("status while away: %d %s", st, body)
	}
	select {
	case body := <-waited:
		t.Fatalf("the agent's wait ended before the hand-back: %s", body)
	default:
	}
	lv.send(map[string]any{"t": "control", "action": "take"})
	lv.next("control", func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" })
	lv.send(map[string]any{"t": "control", "action": "handback"})
	lv.next("the hand-back", func(m map[string]any) bool { return m["t"] == "status" && m["paused"] == nil })
	select {
	case body := <-waited:
		if !strings.Contains(body, `"resumed":true`) {
			t.Fatalf("the agent's wait: %s", body)
		}
	case <-time.After(30 * time.Second * e.slow):
		t.Fatal("the agent's wait did not end at the hand-back")
	}
	e.must(a, "read", map[string]any{"session": sess, "format": "text"})
}
