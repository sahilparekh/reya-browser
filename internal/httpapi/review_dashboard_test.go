package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/wsock"
)

// echoPage shows what is typed into its field as page text.
const echoPage = `<!doctype html><html><head><meta charset="utf-8"><title>Echo</title>
<style>body{margin:0} #box{position:absolute;left:0;top:0;width:400px;height:100px;font-size:30px}
#echo{position:absolute;left:0;top:200px}</style></head><body>
<input id="box"><p id="echo"></p>
<script>
const box = document.getElementById('box');
box.addEventListener('input', () => { document.getElementById('echo').textContent = 'typed: ' + box.value; });
</script></body></html>`

// reviewTakeover opens the echo page for an agent, has the agent pause its session for a person
// (human action=pause), signs a dashboard in and takes control of the session in the live view.
func reviewTakeover(t *testing.T) (e *e2eHTTP, agentClient, sess string, lv *liveWS) {
	t.Helper()
	e = startHTTPE2E(t)
	e.site.HandleFunc("app.test", "GET /echo", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, echoPage)
	})
	a := e.client("agent-a")
	env, _ := e.must(a, "open", map[string]any{"url": "https://app.test/echo"})
	sess = env.Session
	// The agent asks a person for help: its own pause, not private.
	e.must(a, "human", map[string]any{"action": "pause", "session": sess, "reason": "please sign in for me"})

	st, lenv, body := e.do(context.Background(), "POST", "/v1/dashboard/login", opTok, "", `{"session":"`+sess+`"}`)
	var link struct {
		URL string `json:"url"`
	}
	if st != 200 || json.Unmarshal(lenv.Data, &link) != nil {
		t.Fatalf("login link: %d %s", st, body)
	}
	jar, _ := cookiejar.New(nil)
	res, err := (&http.Client{Jar: jar}).Get(link.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	base, _ := url.Parse(e.base + "/ui/")
	cookies := jar.Cookies(base)
	if len(cookies) != 1 {
		t.Fatalf("sign-in: %d %v", res.StatusCode, cookies)
	}
	id := ""
	for _, s := range e.svc.Manager().Sessions() {
		if s.Name() == sess {
			id = s.ID()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := wsock.Dial(ctx, "ws"+strings.TrimPrefix(e.base, "http")+"/ui/ws/sessions/"+id+"/live",
		http.Header{"Origin": {e.base}, "Cookie": {cookies[0].Name + "=" + cookies[0].Value}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	lv = &liveWS{t: t, c: c}
	lv.next("a frame", func(m map[string]any) bool { return m["t"] == "frame" })
	lv.send(map[string]any{"t": "control", "action": "take"})
	lv.next("control", func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "you" && m["paused"] != nil })
	return e, a, sess, lv
}

// live.private_takeover (on by default) promises that agents cannot see the page while a person
// works in it from the live view. Taking control of a session an agent had paused leaves that
// pause as it is, not private, so the agent reads what the person types.
func TestReviewPrivateTakeoverIgnoredForAnExistingPause(t *testing.T) {
	e, a, sess, lv := reviewTakeover(t)
	if !e.svc.Config().Live.PrivateTakeover {
		t.Fatal("this test needs live.private_takeover on (the default)")
	}
	lv.send(lv.at("down", 100, 50))
	lv.send(lv.at("up", 100, 50))
	lv.send(map[string]any{"t": "text", "text": "typed-by-the-person-4711"})

	deadline := time.Now().Add(20 * time.Second * e.slow)
	for {
		st, _, body := e.do(context.Background(), "POST", "/v1/read", agentTok, a, `{"session":"`+sess+`"}`)
		if st != 200 {
			return // refused while the person works: what private_takeover promises
		}
		if strings.Contains(body, "typed-by-the-person-4711") {
			t.Fatalf("the agent read the page while a person held control in the live view: %s", body)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent could read the page during the takeover (the typed text never showed): %s", body)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// The live view tells the person "You are in control: the agent waits", but when the pause is
// the agent's own the agent may end it at any time and drive (or close the session).
func TestReviewAgentEndsAPersonsControlOfItsPause(t *testing.T) {
	e, a, sess, lv := reviewTakeover(t)
	st, _, body := e.do(context.Background(), "POST", "/v1/human", agentTok, a, `{"action":"resume","session":"`+sess+`"}`)
	if st == 200 {
		lv.next("the end of control", func(m map[string]any) bool { return m["t"] == "status" && m["control"] == "" })
		t.Fatalf("the agent resumed the session while a person held control in the live view: %s", body)
	}
}
