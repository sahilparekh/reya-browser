package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// chanPass is typed into the page of the channel tests (15 characters).
const chanPass = "Rq7-Vx3-Lm9-Tz4"

// chanPieces returns the starts and ends of chanPass, at least four characters long and short of
// the whole value, that s contains, and whether s holds the whole value.
func chanPieces(s string) (pieces []string, whole bool) {
	for n := len(chanPass) - 1; n >= 4; n-- {
		for _, p := range []string{chanPass[:n], chanPass[len(chanPass)-n:]} {
			if strings.Contains(s, p) {
				pieces = append(pieces, p)
			}
		}
	}
	return pieces, strings.Contains(s, chanPass)
}

// The channels that carry what a page chose to show, after a secret was typed into it: the text
// of a dialog, a download's file name, a tab's title and address in the tab list, the results of
// the steps of a batch. The page puts the whole value, a start (all but the last character) and
// an end (all but the first) in each. The whole value never reaches the agent. A start or an
// end the page itself shows is shown as the page wrote it: nothing reacts to part of a value
// (a label on a part would answer guesses at how a value begins or ends), which is a limit the
// documentation states.
func TestTypedSecretHiddenOnPageChannels(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /chan/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><title>Channels</title>
<form onsubmit="event.preventDefault()"><input id="pw" type="password" aria-label="Password"></form>
<button id="go" type="button">Go</button><p id="out"></p><script>
document.getElementById('go').onclick=function(){
 var v=document.getElementById('pw').value,s=v.slice(0,-1),e=v.slice(1);
 document.title='T '+s+' | '+e;
 history.replaceState(null,'','?s='+encodeURIComponent(s)+'&e='+encodeURIComponent(e)+'&v='+encodeURIComponent(v));
 document.getElementById('out').textContent='start '+s+' end '+e+' whole '+v;
 var a=document.createElement('a');a.href=URL.createObjectURL(new Blob(['x']));a.download=s+'.txt';
 document.body.appendChild(a);a.click();
 setTimeout(function(){alert('A '+s+' / '+e+' / '+v)},400);
};</script>`)
	})
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "CHAN_PASS", Value: chanPass, Domains: []string{"app.test"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.must("open", `{"url":"https://app.test/chan/page"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>CHAN_PASS</secret>","observe":"none"}`)
	r.out.Reset()
	r.call("batch", `{"continue_on_error":true,"steps":[
		{"tool":"click","args":{"target":"#go"}},
		{"tool":"wait","args":{"for":"time","value":"900"}},
		{"tool":"tabs","args":{"action":"list"}},
		{"tool":"snapshot","args":{}}]}`)
	r.call("dialog", `{"action":"list"}`)
	r.call("downloads", `{"action":"wait","id":"dl1","timeout_ms":5000}`)
	r.call("downloads", `{"action":"list"}`)
	r.call("tabs", `{"action":"list"}`)
	r.call("dialog", `{"action":"dismiss"}`)
	r.call("snapshot", `{}`)
	out := r.out.String()
	if !strings.Contains(out, "[secret:CHAN_PASS]") {
		t.Fatalf("the page's text did not reach the output at all:\n%s", out)
	}
	start, end := chanPass[:len(chanPass)-1], chanPass[1:]
	for what, want := range map[string]string{
		"the dialog's text":     "alert on t2 was accepted automatically: 'A " + start + " / " + end + " / [secret:CHAN_PASS]'",
		"the download's name":   "dl1 completed",
		"the tab's title":       "T " + start + " | " + end,
		"the tab's address":     "&v=[secret:CHAN_PASS]",
		"the batch's step data": `"steps":[`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%s did not reach the output (%q):\n%s", what, want, out)
		}
	}
	if _, whole := chanPieces(out); whole {
		r.out.Reset()
		t.Errorf("the output shows the whole value:\n%s", out)
	}
	if strings.Contains(out, "[secret:…") || strings.Contains(out, "CHAN_PASS…") || strings.Contains(out, "withheld") {
		t.Errorf("something reacted to a part of the value:\n%s", out)
	}
	noStrikes(t, r, "a page that shows the value it was given")
}

// Every field of a result is masked before it leaves: an error's message and hint, notices, the
// paths of artifacts and the data (the shape of a batch's step results), for the whole value of
// a secret typed in a live session. A start or an end of it is left as it is, in every field:
// nothing reacts to part of a value.
func TestTypedSecretHiddenInResultFields(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /chan/form", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset=utf-8><title>Form</title>
<form onsubmit="event.preventDefault()"><input id="pw" type="password" aria-label="Password"></form>`)
	})
	if err := r.svc.HostSecrets().Grant("review:"+t.Name(), []runtime.HostSecret{
		{Name: "CHAN_PASS", Value: chanPass, Domains: []string{"app.test"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.must("open", `{"url":"https://app.test/chan/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>CHAN_PASS</secret>","observe":"none"}`)
	start, end := chanPass[:len(chanPass)-1], chanPass[1:]
	for name, piece := range map[string]string{"whole": chanPass, "start": start, "end": end} {
		res := &tools.Result{
			OK:    false,
			Error: action.New("X", "no element matches 'pw "+piece+"'", "the page shows "+piece+"; try another target"),
			Notices: []tools.Notice{
				{Type: "dialog.opened", Text: "alert: " + piece},
			},
			Artifacts: []tools.Artifact{{Kind: "download", ID: "dl1", Path: "/tmp/dl/" + piece + ".txt"}},
			Data: map[string]any{
				"steps": []any{
					map[string]any{"tool": "tabs", "ok": true, "data": map[string]any{"tabs": []any{
						map[string]any{"title": "T " + piece, "url": "https://app.test/?p=" + piece},
					}}},
					map[string]any{"tool": "click", "ok": false, "error": map[string]any{"hint": piece}},
				},
				piece: "a key",
			},
		}
		r.a.maskResult(res)
		text := r.a.Render(res, tools.ModeText) + "\n" + r.a.Render(res, tools.ModeJSON)
		fields := []string{res.Error.Message, res.Error.Hint, res.Notices[0].Text, res.Artifacts[0].Path}
		if name == "whole" {
			if got, whole := chanPieces(text); len(got) > 0 || whole {
				t.Errorf("%s: the result shows %q (whole value: %v):\n%s", name, got, whole, text)
			}
			for _, f := range fields {
				if got, whole := chanPieces(f); len(got) > 0 || whole || !strings.Contains(f, "[secret:CHAN_PASS]") {
					t.Errorf("%s: a field shows %q (whole value: %v): %q", name, got, whole, f)
				}
			}
			continue
		}
		if strings.Contains(text, "[secret") || strings.Count(text, piece) < 2*(len(fields)+3) {
			t.Errorf("%s: something reacted to a part of the value:\n%s", name, text)
		}
		for _, f := range fields {
			if !strings.Contains(f, piece) {
				t.Errorf("%s: a field was changed for a part of the value: %q", name, f)
			}
		}
	}
}
