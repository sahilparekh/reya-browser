package agent

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reya-ai/reya-browser/internal/runtime"
	"github.com/reya-ai/reya-browser/internal/tools"
)

func wallPages(r *rig) {
	html := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
	// A CAPTCHA interstitial as a bot-protection vendor serves it: a 403, the vendor's header and
	// its challenge frame. The frame's host is not reachable here; the frame is still laid out.
	r.svcSite.HandleFunc("app.test", "GET /wall/captcha", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-DataDome", "protected")
		html(w, http.StatusForbidden, `<!doctype html><title>app.test</title><p>Please enable JS and disable any ad blocker</p>
<iframe src="https://geo.captcha-delivery.com/captcha/?initialCid=x" width="400" height="300"></iframe>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /wall/plain", func(w http.ResponseWriter, _ *http.Request) {
		html(w, http.StatusOK, `<!doctype html><title>Plain</title><p>Nothing to see; are you a robot? No.</p>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /wall/slow-down", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3")
		html(w, http.StatusTooManyRequests, `<!doctype html><title>Too Many Requests</title><p>Too many requests</p>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /wall/ok", func(w http.ResponseWriter, _ *http.Request) {
		html(w, http.StatusOK, `<!doctype html><title>OK</title><p>fine</p>`)
	})
}

func noticeOf(res *tools.Result, typ string) *tools.Notice {
	for i := range res.Notices {
		if res.Notices[i].Type == typ {
			return &res.Notices[i]
		}
	}
	return nil
}

// A page that is a CAPTCHA wall is reported with its kind, confidence, evidence and the next
// step (a person takes over), in the result and as a session event; an ordinary page is not.
func TestWallNoticeOnChallengePage(t *testing.T) {
	r := startRig(t)
	wallPages(r)
	text, res := r.call("open", `{"url":"https://app.test/wall/plain"}`)
	if res.IsError() || noticeOf(res, "stealth.bot_wall") != nil {
		t.Fatalf("plain page:\n%s", text)
	}
	text, res = r.call("open", `{"url":"https://app.test/wall/captcha"}`)
	if res.IsError() {
		t.Fatalf("captcha page:\n%s", text)
	}
	n := noticeOf(res, "stealth.bot_wall")
	if n == nil {
		t.Fatalf("no wall notice:\n%s", text)
	}
	for _, want := range []string{"CAPTCHA", "captcha, confidence", "geo.captcha-delivery.com", "next: hand the browser to a human"} {
		if !strings.Contains(n.Text, want) {
			t.Errorf("notice lacks %q: %s", want, n.Text)
		}
	}
	wall, _ := res.Data.(map[string]any)["wall"].(map[string]any)
	if wall["kind"] != "captcha" || wall["next"] != "handoff" || wall["vendor"] != "datadome" {
		t.Errorf("wall data: %v", wall)
	}
	// The wall is in the event log when the call returns, and the result names its seq. (A plain
	// since=0 read pages through the oldest 100 events first; the browser's own background
	// traffic decides how many come before the wall, so the read asks for walls only.)
	seq, _ := strconv.ParseUint(fmt.Sprint(wall["event_seq"]), 10, 64)
	if seq == 0 {
		t.Errorf("the wall data names no event: %v", wall)
	}
	line := fmt.Sprintf("\n%d ", seq)
	if ev := r.must("events", `{"since":0,"types":["stealth.wall"]}`); !strings.Contains(ev, line) {
		t.Errorf("no stealth.wall event %d:\n%s", seq, ev)
	}
	if ev := r.must("events", fmt.Sprintf(`{"since":%d,"types":["stealth.wall"]}`, seq-1)); !strings.Contains(ev, line) || !strings.Contains(ev, "stealth.wall") {
		t.Errorf("reading from event_seq does not find the wall:\n%s", ev)
	}
	// A rate-limit page in a new tab.
	text, res = r.call("open", `{"url":"https://evil.test/wall/slow-down","new_tab":true}`)
	if n := noticeOf(res, "stealth.bot_wall"); n == nil || !strings.Contains(n.Text, "rate_limited") {
		t.Errorf("rate limit:\n%s", text)
	}
}

// With pacing on, a fourth quick navigation to one site waits for the per-site budget, and a
// 429 with Retry-After holds back the next request to that site.
func TestPacingDelaysAndBacksOff(t *testing.T) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Pace.Mode = "standard" })
	wallPages(r)
	for i := range 3 {
		_, res := r.call("open", fmt.Sprintf(`{"url":"https://app.test/wall/plain?n=%d"}`, i))
		if res.IsError() || noticeOf(res, "stealth.paced") != nil {
			t.Fatalf("open %d inside the burst was slowed: %+v", i, res.Notices)
		}
	}
	start := time.Now()
	text, res := r.call("open", `{"url":"https://app.test/wall/plain?n=4"}`)
	took := time.Since(start)
	if n := noticeOf(res, "stealth.paced"); n == nil || !strings.Contains(n.Text, "app.test") {
		t.Fatalf("the fourth open was not paced (%s):\n%s", took, text)
	}
	if took < 3*time.Second {
		t.Errorf("the fourth open took %s; the budget asks for about 5s", took)
	}

	// The server asks for 3 seconds: the next request to that site waits for them.
	r.must("open", `{"url":"https://evil.test/wall/slow-down"}`)
	start = time.Now()
	text, res = r.call("open", `{"url":"https://evil.test/wall/ok"}`)
	took = time.Since(start)
	n := noticeOf(res, "stealth.paced")
	if n == nil || !strings.Contains(n.Text, "asked us to slow down") {
		t.Fatalf("no back-off after a 429:\n%s", text)
	}
	if took < 2*time.Second {
		t.Errorf("the open after a 429 took %s; Retry-After asked for 3s", took)
	}

	// A per-call override can only slow down: "standard" on a standard session changes nothing,
	// and the parameter is accepted.
	if _, res := r.call("open", `{"url":"https://evil.test/wall/ok","pace":"standard"}`); res.IsError() {
		t.Errorf("pace override: %+v", res.Error)
	}
}
