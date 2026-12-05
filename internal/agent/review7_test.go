package agent

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// review7: the starts of a typed secret on the agent's output channels, end to end.

// r7LiveCheck types value (as the secret LIVE_PASS) into a login page that, as a password is
// entered, sends what has been typed so far but the last character as JSON (a live strength
// check); the server echoes it back. It returns, by channel, what the agent can read of that
// request: the network detail and the HAR export.
func r7LiveCheck(t *testing.T, value string) map[string]string {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /r7/live", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><title>Live</title><form onsubmit="event.preventDefault()">
<input id="pw" type="password" aria-label="Password"></form><p id="done"></p><script>
document.getElementById('pw').addEventListener('input',function(e){var b=JSON.stringify({pw:e.target.value.slice(0,-1)});
fetch('/r7/check',{method:'POST',headers:{'Content-Type':'application/json'},body:b}).then(function(){document.getElementById('done').textContent='checked'})})</script>`)
	})
	r.svcSite.HandleFunc("app.test", "POST /r7/check", func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(req.Body, 4096))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"checked":%s}`, b) // the server echoes what it checked
	})
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "LIVE_PASS", Value: value, Domains: []string{"app.test"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.must("open", `{"url":"https://app.test/r7/live"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>LIVE_PASS</secret>","observe":"none"}`)
	waitSnapshot(r, "checked", 10*time.Second)
	out := map[string]string{}
	list := r.must("network", `{"action":"list","filter":{"scope":"session"}}`)
	for _, mm := range listLine.FindAllStringSubmatch(list, -1) {
		if strings.Contains(mm[2], "/r7/check") {
			out["network get"], _ = r.call("network", `{"action":"get","id":"`+mm[1]+`","body":true}`)
		}
	}
	if out["network get"] == "" || !strings.Contains(out["network get"], "checked") {
		t.Fatalf("the check request was not found in:\n%s", list)
	}
	text, res := r.call("network", `{"action":"har"}`)
	if res.IsError() || len(res.Artifacts) == 0 {
		t.Fatalf("har: %s", text)
	}
	raw, err := os.ReadFile(res.Artifacts[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	out["har file"] = string(raw)
	r.out.Reset() // the channels are checked by the caller
	return out
}

// A start of the secret, one character short, sent and echoed as it is: hidden on both channels.
func TestReviewTypedSecretStartHiddenOnNetworkChannels(t *testing.T) {
	const v = "AbXcd-Efgh-Ij42"
	for ch, text := range r7LiveCheck(t, v) {
		for n := len(v) - 1; n >= 4; n-- {
			if strings.Contains(text, v[:n]) {
				t.Errorf("%s shows %q", ch, v[:n])
				break
			}
		}
	}
}

// The same with a double quote in the secret: JSON spells the start with a backslash before the
// quote ("Ab\"cd-Efgh-Ij4"); that spelling is hidden too.
func TestReviewTypedSecretStartHiddenInJSON(t *testing.T) {
	const v = `Ab"cd-Efgh-Ij42`
	for ch, text := range r7LiveCheck(t, v) {
		if strings.Contains(text, `cd-Efgh-Ij4`) {
			t.Errorf(`%s shows Ab\"cd-Efgh-Ij4 (14 of the secret's 15 characters)`, ch)
		}
	}
}
