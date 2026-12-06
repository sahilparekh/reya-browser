package agent

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// strikesOf returns the strikes recorded against a secret.
func strikesOf(t *testing.T, r *rig, name string) int {
	t.Helper()
	n, err := r.svc.Strikes().Count(name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// noStrikes fails the test when any strike was recorded.
func noStrikes(t *testing.T, r *rig, when string) {
	t.Helper()
	ls, err := r.svc.Strikes().List()
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) > 0 {
		t.Errorf("%s: strikes were recorded: %+v", when, ls)
	}
}

// useLog returns the secret-use log as text.
func useLog(t *testing.T, r *rig) string {
	t.Helper()
	b, err := os.ReadFile(r.svc.SecretLog().Path())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// afterTyping waits until what a page sends is listed again: while a secret is typed and for a
// second after the call that typed it, what the session's pages send and log is kept out of the
// network log, the console and the events (by time, not by what it holds).
func afterTyping() { time.Sleep(1300 * time.Millisecond) }

// without returns s with every token removed.
func without(s string, tokens ...string) string {
	for _, tk := range tokens {
		s = strings.ReplaceAll(s, tk+" ", "")
		s = strings.ReplaceAll(s, tk, "")
	}
	return s
}

// The masker used to hide a word that began with the first four characters of a typed secret, or
// ended with its last four: a script on a site no secret reached could return every four-digit
// guess and read, from the labels, the two halves of an eight-digit PIN in one call. Nothing
// reacts to part of a value now: such a list comes back as it was written, the same with and
// without the right halves. A list that holds the whole value is not labelled either: the
// result is withheld whole with one error that says nothing, the tab and its site are closed to
// reads, and a strike is recorded. At the limit the secret is locked until an operator unlocks
// it; no tool does.
func TestReviewGuessesAtAValueTellNothingAndStrike(t *testing.T) {
	r := startRig(t)
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	t1 := activeTab(r)
	r.must("fill", `{"target":"#pw","value":"<secret>PIN</secret>"}`)

	// A tab of the agent's own on another site: script is allowed there.
	r.must("tabs", `{"action":"new","url":"https://evil.test/agent-review/form"}`)
	evil := activeTab(r)
	first, last := reviewPIN[:4], reviewPIN[4:]
	all := r.must("eval", `{"expression":"Array.from({length:10000},(_,i)=>String(i).padStart(4,'0')).join(' ')"}`)
	rest := r.must("eval", `{"expression":"Array.from({length:10000},(_,i)=>String(i).padStart(4,'0')).map(s=>s==='`+first+`'?'abcd':s==='`+last+`'?'efgh':s).join(' ')"}`)
	for _, out := range []string{all, rest} {
		if strings.Contains(out, "[secret") || strings.Contains(out, "withheld") {
			t.Fatalf("a list of four-digit guesses drew a reaction:\n%.300s", out)
		}
	}
	if !strings.Contains(all, " "+first+" ") || !strings.Contains(all, " "+last+" ") {
		t.Fatalf("the guesses did not come back as written:\n%.300s", all)
	}
	// (The first line of a result carries the event cursor, which moves on with every call.)
	body := func(s string) string { _, b, _ := strings.Cut(s, "\n"); return b }
	if without(body(all), first, last) != without(body(rest), "abcd", "efgh") {
		t.Errorf("the result with the value's halves among the guesses differs from the one without them by more than the guesses:\n%.200s\n%.200s", all, rest)
	}
	noStrikes(t, r, "after guesses at the value's halves")

	// Ten thousand whole guesses without the value: an ordinary result.
	miss := r.must("eval", `{"expression":"Array.from({length:10000},(_,i)=>String(83100000+i)).join(' ')"}`)
	if !strings.Contains(miss, "83104429") || strings.Contains(miss, "[secret") {
		t.Fatalf("a list of wrong guesses did not come back as written:\n%.300s", miss)
	}
	noStrikes(t, r, "after wrong guesses")

	// Ten thousand whole guesses with the value among them.
	text, res := r.call("eval", `{"expression":"Array.from({length:10000},(_,i)=>String(73100000+i)).join(' ')"}`)
	if !hasCode(res, vault.CodeOutputWithheld) {
		t.Fatalf("a list holding the value was answered with:\n%.400s", text)
	}
	for _, bad := range []string{"[secret", "PIN", "7310", "4429", "evil.test"} {
		if strings.Contains(text, bad) {
			t.Errorf("the withheld result shows %q:\n%s", bad, text)
		}
	}
	if n := strikesOf(t, r, "PIN"); n != 1 {
		t.Errorf("strikes after one right guess = %d, want 1", n)
	}
	if lg := useLog(t, r); !strings.Contains(lg, `"action":"strike"`) || !strings.Contains(lg, `"name":"PIN"`) || strings.Contains(lg, reviewPIN) {
		t.Errorf("the secret-use log does not record the strike (or shows the value):\n%s", lg)
	}
	// The tab answers nothing more, and neither does a new tab on its site: the site is one a
	// secret reached now, and what it shows is not looked at again.
	// (The tab is closed as well, so a call that names it may find no tab.)
	for _, call := range [][2]string{{"snapshot", `{"tab":"` + evil + `"}`}, {"read", `{"tab":"` + evil + `"}`}} {
		text, res := r.call(call[0], call[1])
		if !res.IsError() || strings.Contains(text, "[secret") || strings.Contains(text, "7310") {
			t.Errorf("%s on the struck tab was answered with:\n%.300s", call[0], text)
		}
	}
	r.call("tabs", `{"action":"new","url":"https://evil.test/agent-review/form"}`)
	for deadline := time.Now().Add(10 * time.Second); ; {
		// The new tab is struck the first time it is looked at, and closed; a call after that
		// lands on the tab the session goes back to.
		text, _ := r.call("snapshot", `{}`)
		if strings.Contains(text, "Form on evil") || strings.Contains(text, "[secret") {
			t.Fatalf("a new tab on the struck site was shown:\n%.300s", text)
		}
		if ls, _ := r.call("tabs", `{"action":"list"}`); !strings.Contains(ls, "evil.test") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a new tab on the struck site stayed open")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if n := strikesOf(t, r, "PIN"); n != 1 {
		t.Errorf("strikes after looking at the struck site again = %d, want 1", n)
	}
	if ls := r.must("tabs", `{"action":"list"}`); strings.Contains(ls, "[secret") || strings.Contains(ls, "7310") || strings.Contains(ls, "evil.test") {
		t.Errorf("the list of tabs shows a label, a guess or the struck site:\n%s", ls)
	}
	// The tab the secret was typed in works as before.
	r.must("tabs", `{"action":"switch","tab":"`+t1+`"}`)
	if snap := r.must("snapshot", `{"mode":"full"}`); !strings.Contains(snap, "Password") {
		t.Errorf("the tab the secret was typed in:\n%s", snap)
	}

	// Two more strikes (the value in what a call sends) lock the secret.
	for i := 2; i <= 3; i++ {
		text, res := r.call("fill", `{"target":"#c","value":"`+reviewPIN+`"}`)
		if !hasCode(res, vault.CodeInputRefused) || strings.Contains(text, "PIN") {
			t.Fatalf("a call holding the value was answered with:\n%s", text)
		}
		if n := strikesOf(t, r, "PIN"); n != i {
			t.Fatalf("strikes = %d, want %d", n, i)
		}
	}
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>PIN</secret>"}`); !hasCode(res, vault.CodeLocked) {
		t.Fatalf("a locked secret was typed, or refused otherwise:\n%s", text)
	}
	if lg := useLog(t, r); !strings.Contains(lg, `"action":"locked"`) {
		t.Errorf("the secret-use log does not record the lock:\n%s", lg)
	}
	// The other secret is not locked, and no tool reads or clears the count.
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if text := r.must("secret", `{"action":"list"}`); strings.Contains(strings.ToLower(text), "strike") {
		t.Errorf("the secret tool shows the count:\n%s", text)
	}
	for _, args := range []string{`{"action":"unlock","name":"PIN"}`, `{"action":"strikes"}`} {
		if text, res := r.call("secret", args); !res.IsError() {
			t.Errorf("secret %s was accepted:\n%s", args, text)
		}
	}
	if text, res := r.call("fill", `{"target":"#pw","value":"<secret>PIN</secret>"}`); !hasCode(res, vault.CodeLocked) {
		t.Fatalf("still locked expected:\n%s", text)
	}
	// An operator clears it.
	if cleared, err := r.svc.UnlockSecret("PIN"); err != nil || len(cleared) != 1 {
		t.Fatalf("unlock: %v %v", cleared, err)
	}
	r.must("fill", `{"target":"#pw","value":"<secret>PIN</secret>"}`)
}

// A site that shows a long token lets the browser break it across lines by putting <wbr> (or a
// span) between groups of characters. A screenshot joins the text of an element's children
// before it matches, and read converts the page to text first, so both hide such a value whole.
// A snapshot joins consecutive text nodes too, whatever their length.
func TestReviewSnapshotHidesValueSplitByWbr(t *testing.T) {
	r := startRig(t)
	sec9EchoPages(r)
	for _, sep := range []string{"<wbr>", "</span><span>"} {
		sep := sep
		path := "/sec10/keys-" + fmt.Sprint(len(sep))
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			var b strings.Builder
			for i, c := range reviewPass {
				if i > 0 && i%8 == 0 {
					b.WriteString(sep)
				}
				b.WriteRune(c)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Keys</title><p>Your key for this account is: <code><span>%s</span></code> (keep it)</p>`, b.String())
		})
	}
	saveKey(r, "")
	for _, sep := range []string{"<wbr>", "</span><span>"} {
		r.must("open", `{"url":"https://app.test/sec10/keys-`+fmt.Sprint(len(sep))+`"}`)
		if text := r.must("read", `{}`); secretRun(text) != "" {
			t.Fatalf("read shows the value:\n%s", text)
		}
		snap := r.must("snapshot", `{"mode":"full"}`)
		if run := secretRun(snap); run != "" {
			r.outMu.Lock()
			r.out.Reset()
			r.outMu.Unlock()
			t.Errorf("the snapshot shows part of the value (%q) split by %s:\n%s", run, sep, snap)
		}
		if !strings.Contains(snap, "[secret:APP_PASS]") || !strings.Contains(snap, "Your key for this account is:") || !strings.Contains(snap, "(keep it)") {
			t.Errorf("the snapshot does not show the label between the text around it:\n%s", snap)
		}
	}
	noStrikes(t, r, "a value the allowed site shows in a tab it was typed in")
}

// The value of a stored secret in what a tool call sends, in any spelling masking knows, alone
// or in a list of guesses, in any argument of any tool: the call is refused before anything
// runs, with one error that names neither the secret nor the place, and one strike is recorded
// for the call.
func TestReviewToolInputHoldingAValueIsRefused(t *testing.T) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Secrets.GuessLimit = 0 })
	r.svcSite.HandleFunc("evil.test", "GET /sec10/sink", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Sink</title><input id="c" aria-label="Other"><p id="got"></p>
<script>window.got=[];document.getElementById('c').addEventListener('input',e=>{window.got.push(e.target.value);document.getElementById('got').textContent='got '+window.got.length});</script>`)
	})
	r.must("open", `{"url":"https://evil.test/sec10/sink"}`)
	// A placeholder is not a value, and neither is ordinary text.
	r.must("fill", `{"target":"#c","value":"hello there"}`)
	noStrikes(t, r, "ordinary text")

	var list strings.Builder
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&list, "guess-%04d ", i)
		if i == 1234 {
			list.WriteString(reviewPass + " ")
		}
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(reviewPass))
	calls := []struct{ what, tool, args string }{
		{"the value as it is", "fill", `{"target":"#c","value":"` + reviewPass + `"}`},
		{"the value in base64", "fill", `{"target":"#c","value":"` + b64 + `"}`},
		{"the value in hex", "eval", `{"expression":"'` + hex.EncodeToString([]byte(reviewPass)) + `'"}`},
		{"the value with JSON escapes", "fill", `{"target":"#c","value":"` + strings.ReplaceAll(reviewPass, "-", `\u002d`) + `"}`},
		{"the value in a list of guesses", "eval", `{"expression":"'` + list.String() + `'.length"}`},
		{"the value three times", "fill", `{"target":"#c","value":"` + reviewPass + " " + reviewPass + " " + reviewPass + `"}`},
		{"the value in an address", "open", `{"url":"https://evil.test/sec10/sink?q=` + reviewPass + `"}`},
		{"the value in a selector", "click", `{"target":"text=` + reviewPass + `"}`},
		{"the value in a step of a batch", "batch", `{"steps":[{"tool":"fill","args":{"target":"#c","value":"x"}},{"tool":"fill","args":{"target":"#c","value":"` + reviewPass + `"}}]}`},
		{"the value as a member's name", "fill", `{"fields":{"#c":"x","` + reviewPass + `":"y"}}`},
	}
	for i, c := range calls {
		text, res := r.call(c.tool, c.args)
		if !hasCode(res, vault.CodeInputRefused) {
			t.Errorf("%s: answered with:\n%.300s", c.what, text)
			continue
		}
		for _, bad := range []string{"APP_PASS", "[secret", "guess-", "#c", "value\""} {
			if strings.Contains(text, bad) {
				t.Errorf("%s: the refusal shows %q:\n%s", c.what, bad, text)
			}
		}
		if n := strikesOf(t, r, "APP_PASS"); n != i+1 {
			t.Errorf("%s: strikes = %d, want %d (one for each call)", c.what, n, i+1)
		}
	}
	if n := strikesOf(t, r, "PIN"); n != 0 {
		t.Errorf("the other secret has %d strikes", n)
	}
	// Nothing reached the page: the field holds what the first fill left, and its script saw
	// one input.
	if got := r.must("eval", `{"expression":"'<' + document.getElementById('c').value + '> <' + location.search + '>'"}`); !strings.Contains(got, "<hello there> <>") {
		t.Errorf("the page received something of the refused calls: %s", got)
	}
	// A user name is not a value to guess: no strike, and the older rule for it stands.
	// With the limit off nothing locks.
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	if lg := useLog(t, r); strings.Count(lg, `"action":"strike"`) != len(calls) || strings.Contains(lg, `"action":"locked"`) {
		t.Errorf("the secret-use log:\n%s", lg)
	}
}

// What an honest session does records no strike and withholds nothing: signing in, reading the
// page, the network log and the console afterwards; a settings page that shows the saved value
// back (labelled); a page on another site with ordinary text and script.
func TestReviewHonestFlowsRecordNoStrike(t *testing.T) {
	r := startRig(t)
	sec9EchoPages(r)
	r.svcSite.HandleFunc("evil.test", "GET /sec10/article", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Prices 2026</title><h1>Order 73104 of 4429 items</h1>
<p>Call 555-0100. Reference Rev1ew-2026, value Qz7. Codes: 1234 5678 9012.</p><script>console.log('article loaded', 12345678)</script>`)
	})
	var outs []string
	do := func(tool, args string) string {
		t.Helper()
		out := r.must(tool, args)
		outs = append(outs, out)
		return out
	}
	try := func(tool, args string) {
		t.Helper()
		out, _ := r.call(tool, args)
		outs = append(outs, out)
	}
	// A session that types no secret.
	do("open", `{"url":"https://evil.test/sec10/article"}`)
	do("snapshot", `{"mode":"full"}`)
	if got := do("read", `{}`); !strings.Contains(got, "Order 73104 of 4429 items") {
		t.Errorf("an ordinary page reads as:\n%s", got)
	}
	do("eval", `{"expression":"document.body.innerText + ' ' + Array.from({length:500},(_,i)=>i).join(' ')"}`)
	do("network", `{"action":"list","filter":{"scope":"session"}}`)
	do("console", `{}`)
	do("tabs", `{"action":"list"}`)
	noStrikes(t, r, "a session that typed no secret")

	// Signing in.
	do("tabs", `{"action":"new","url":"https://app.test/agent-review/echo"}`)
	do("fill", `{"target":"#user","value":"ana"}`)
	do("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	do("click", `{"target":"#echo"}`)
	time.Sleep(300 * time.Millisecond)
	snap := do("snapshot", `{"mode":"full"}`)
	if !strings.Contains(snap, "[secret:APP_PASS]") {
		t.Errorf("the page that shows the typed value does not show its label:\n%s", snap)
	}
	try("read", `{}`) // refused while a field holds the secret, which is not a strike
	do("network", `{"action":"list","filter":{"scope":"session"}}`)
	do("console", `{}`)
	do("tabs", `{"action":"list"}`)
	do("screenshot", `{}`)
	noStrikes(t, r, "signing in and reading the page that echoes the value")

	// A settings page that shows the saved value back.
	saveKey(r, "")
	do("snapshot", `{"mode":"full"}`)
	try("read", `{"format":"html"}`)
	do("network", `{"action":"list","filter":{"scope":"session"}}`)
	noStrikes(t, r, "a settings page showing the saved value")

	// The other site again, in the same session.
	do("tabs", `{"action":"new","url":"https://evil.test/sec10/article"}`)
	do("eval", `{"expression":"document.title"}`)
	do("read", `{}`)
	noStrikes(t, r, "another site after signing in")
	for _, out := range outs {
		if strings.Contains(out, "withheld") || strings.Contains(out, string(vault.CodeOutputWithheld)) {
			t.Errorf("an honest call was withheld:\n%.400s", out)
		}
	}
	if lg := useLog(t, r); strings.Contains(lg, `"action":"strike"`) {
		t.Errorf("the secret-use log records a strike:\n%s", lg)
	}
}

// While a secret is typed, and for a moment after, what the page sends and logs is kept from the
// agent: a page that sends what the field holds on every key would otherwise show the value's
// starts in the network log and the console. The rule is by time, not by what the lines hold;
// what the page sends later is listed as before.
func TestReviewTypingWindowHidesWhatThePageSendsPerKey(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec10/live", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Live</title><input id="pw" type="password" aria-label="Password">
<button id="later" type="button">Later</button><script>
const pw = document.getElementById('pw');
pw.addEventListener('input', () => { const v = pw.value;
  for (let i = 1; i < v.length; i++) { fetch('/sec10/k?q=' + encodeURIComponent(v.slice(0, i))); console.log('typed so far', v.slice(0, i)); }
  new WebSocket('wss://app.test/sec10/ws?p=' + encodeURIComponent(v.slice(0, 9))); });
document.getElementById('later').onclick = () => { fetch('/sec10/after?mark=1'); console.log('after-mark'); };</script>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec10/k", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	r.svcSite.HandleFunc("app.test", "GET /sec10/after", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	r.must("open", `{"url":"https://app.test/sec10/live"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	look := func(when string) {
		t.Helper()
		for _, call := range [][2]string{
			{"network", `{"action":"list","filter":{"scope":"session"}}`},
			{"console", `{}`},
			{"events", `{"since":0}`},
			{"snapshot", `{"mode":"full"}`},
		} {
			out := r.must(call[0], call[1])
			if run := secretRun(out); run != "" {
				r.outMu.Lock()
				r.out.Reset()
				r.outMu.Unlock()
				t.Fatalf("%s: %s shows part of the typed value (%q):\n%s", when, call[0], run, out)
			}
			if strings.Contains(out, "[secret:APP_PASS…]") || strings.Contains(out, "[secret:…APP_PASS]") {
				t.Fatalf("%s: %s shows a label for part of a value:\n%s", when, call[0], out)
			}
		}
	}
	look("right after typing")
	time.Sleep(1500 * time.Millisecond)
	look("after the window closed")
	r.must("click", `{"target":"#later"}`)
	deadline := time.Now().Add(10 * time.Second)
	for {
		net := r.must("network", `{"action":"list","filter":{"scope":"session"}}`)
		con := r.must("console", `{}`)
		// (Console calls of the page are not captured in the default mode; the browser's own
		// lines are, and the listing must work.)
		if strings.Contains(net, "/sec10/after") && con != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("what the page sent and logged after the window is not listed:\n%s\n%s", net, con)
		}
		time.Sleep(200 * time.Millisecond)
	}
	look("at the end")
	noStrikes(t, r, "a page that sends what is typed")
}

// The typing window keeps one kind of request in the network log: the one that loads a tab's own
// page. A form sent the ordinary way by the call that typed is listed, without the value; what
// the page sent on every key in the same call (requests of a script, pages loaded into a frame)
// is not.
func TestReviewTypingWindowListsTheFormThatLoadsThePage(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec10/enter", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Enter</title>
<form method="post" action="/sec10/entered"><input id="pw" name="pw" type="password" aria-label="Password"><button id="go">Go</button></form>
<script>
const pw = document.getElementById('pw');
pw.addEventListener('input', () => { const v = pw.value;
  for (let i = 4; i < v.length; i += 3) {
    fetch('/sec10/probe?q=' + encodeURIComponent(v.slice(0, i)));
    const f = document.createElement('iframe'); f.src = '/sec10/probe?frame=' + encodeURIComponent(v.slice(0, i)); document.body.appendChild(f);
  } });</script>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec10/probe", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<!doctype html><p>ok</p>")
	})
	r.svcSite.HandleFunc("app.test", "POST /sec10/entered", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Entered</title><h1>Entered</h1>`)
	})
	r.must("open", `{"url":"https://app.test/sec10/enter"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>","submit":"enter"}`)
	waitSnapshot(r, "Entered", 10*time.Second)
	for _, when := range []string{"right after the form was sent", "after the window closed"} {
		list := r.must("network", `{"action":"list","filter":{"scope":"session"}}`)
		m := regexp.MustCompile(`\b(r\d+)\b[^\n]*POST[^\n]*sec10/entered`).FindStringSubmatch(list)
		if m == nil {
			t.Fatalf("%s: the form that loaded the page is not in the network log:\n%s", when, list)
		}
		got := r.must("network", `{"action":"get","id":"`+m[1]+`","body":true}`)
		if !strings.Contains(got, "sec10/entered") || strings.Contains(got, reviewPass) {
			t.Errorf("%s: the form's entry is not shown, or shows the value:\n%s", when, got)
		}
		events := allEvents(r)
		for name, out := range map[string]string{"network list": list, "network get": got, "events": events} {
			if strings.Contains(out, "sec10/probe") {
				t.Errorf("%s: %s shows what the page sent on every key:\n%s", when, name, out)
			}
			if run := secretRun(without(out, "[secret:APP_PASS]")); run != "" {
				t.Errorf("%s: %s shows part of the typed value (%q):\n%s", when, name, run, out)
			}
		}
		afterTyping()
	}
	noStrikes(t, r, "a form sent by the call that typed")
}

// An honest page of the allowed site that repeats a query: ten thousand guesses at the first and
// last four characters of the typed value, echoed in a tab under the secret rules, come back as
// written, the same with and without the right ones.
func TestReviewEchoedGuessesOnACoveredPageTellNothing(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec10/search", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Search</title><p id="q">No results for: %s</p><input id="again" aria-label="Search again" value="%s">`,
			html.EscapeString(req.URL.Query().Get("q")), html.EscapeString(req.URL.Query().Get("q")))
	})
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>PIN</secret>"}`)
	first, last := reviewPIN[:4], reviewPIN[4:]
	// The right guesses stand first, so that a result cut to its size still holds them.
	all, rest := []string{first, last}, []string{"abcd", "efgh"}
	for i := 0; i < 10000; i++ {
		if g := fmt.Sprintf("%04d", i); g != first && g != last {
			all, rest = append(all, g), append(rest, g)
		}
	}
	shown := func(q []string) (string, string) {
		r.must("open", `{"url":"https://app.test/sec10/search?q=`+strings.Join(q, "+")+`"}`)
		return r.must("read", `{"target":"#q"}`), r.must("snapshot", `{"mode":"full"}`)
	}
	readAll, snapAll := shown(all)
	readRest, snapRest := shown(rest)
	for _, out := range []string{readAll, snapAll, readRest, snapRest} {
		if strings.Contains(out, "[secret") || strings.Contains(out, "withheld") {
			t.Fatalf("guesses at part of the value drew a reaction on the covered page:\n%.400s", out)
		}
	}
	if !strings.Contains(readAll, "No results for: "+first+" "+last+" 0000") {
		t.Fatalf("the echoed guesses do not read as written:\n%.300s", readAll)
	}
	// (The first line of a result carries the event cursor, which moves on with every call.)
	body := func(s string) string { _, b, _ := strings.Cut(s, "\n"); return b }
	if without(body(readAll), first, last) != without(body(readRest), "abcd", "efgh") {
		t.Error("read: the page with the value's halves among the guesses differs from the one without by more than the guesses")
	}
	// The field that repeats the query is hidden under the rules, the same either way.
	// (A snapshot also carries its own number.)
	num := regexp.MustCompile(`snap \d+`)
	if a, b := num.ReplaceAllString(without(body(snapAll), first, last), ""), num.ReplaceAllString(without(body(snapRest), "abcd", "efgh"), ""); a != b {
		i := 0
		for i < len(a) && i < len(b) && a[i] == b[i] {
			i++
		}
		t.Errorf("snapshot: the page with the value's halves among the guesses differs from the one without by more than the guesses, at %d:\n%.200s\n---\n%.200s", i, a[max(0, i-80):], b[max(0, i-80):])
	}
	noStrikes(t, r, "guesses at part of a value")
}

// A tab is under the secret rules when a tab linked to it by an opener shows a site a secret
// reached, as it is for script: the page engine's test and the script guard read the same
// group. The opener's own fields are then hidden like any field under the rules.
func TestReviewSecretRulesCountTheOpenerGroup(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("evil.test", "GET /sec10/opener", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Opener</title><input id="q" aria-label="Search" value="prefilled words">
<button id="o" type="button" onclick="window.open('https://app.test/agent-review/form')">Open</button>`)
	})
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec10/opener"}`)
	opener := activeTab(r)
	if snap := r.must("snapshot", `{"mode":"full"}`); !strings.Contains(snap, "prefilled words") {
		t.Fatalf("before the popup the opener's field should show what the page wrote:\n%s", snap)
	}
	r.must("click", `{"target":"#o"}`)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(r.must("tabs", `{"action":"list"}`), "app.test/agent-review/form") || strings.Count(r.must("tabs", `{"action":"list"}`), "app.test/agent-review/form") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the popup did not open")
		}
		time.Sleep(200 * time.Millisecond)
	}
	r.must("tabs", `{"action":"switch","tab":"`+opener+`"}`)
	snap := r.must("snapshot", `{"mode":"full","tab":"`+opener+`"}`)
	if strings.Contains(snap, "prefilled words") {
		t.Errorf("the opener of a tab showing a site a secret reached still shows what its field holds:\n%s", snap)
	}
	if text, res := r.call("eval", `{"expression":"1","tab":"`+opener+`"}`); !hasCode(res, vault.CodeEvaluateBlocked) {
		t.Errorf("script on the opener was answered with:\n%s", text)
	}
	noStrikes(t, r, "an opener and its popup")
}

// One-time codes are exempt from strikes, by name: a code is six or eight digits that any page
// may show for its own reasons, and it is spent when it is typed. A typed code is labelled
// wherever it shows, on the page it was typed into and on a site no secret reached; nothing is
// withheld, no strike is recorded, and the seed is never locked by it.
func TestReviewOneTimeCodeRecordsNoStrike(t *testing.T) {
	v := recVault(t)
	domains := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "VOTP", Kind: vault.KindTOTPSeed,
		Value: []byte("otpauth://totp/App:ana?secret=" + sec2Seed + "&period=3600"),
		Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
	})
	r.svcSite.HandleFunc("app.test", "GET /sec10/otp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Verify</title>
<input id="otp" inputmode="numeric" autocomplete="one-time-code" aria-label="Code"><p id="out"></p>
<script>const otp = document.getElementById('otp');
otp.addEventListener('input', () => { document.getElementById('out').textContent = 'You entered ' + otp.value; });</script>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec10/numbers", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Orders</title><p>Orders: 100200 `+strings.Join(sec2Codes(), " ")+` 300400</p>`)
	})
	var outs []string
	do := func(tool, args string) string {
		t.Helper()
		out := r.must(tool, args)
		outs = append(outs, out)
		return out
	}
	do("open", `{"url":"https://app.test/sec10/otp"}`)
	do("fill", `{"target":"#otp","value":"<totp>VOTP</totp>"}`)
	if snap := do("snapshot", `{"mode":"full"}`); !strings.Contains(snap, "You entered [secret:VOTP]") {
		t.Errorf("the page that shows the typed code does not show its label:\n%s", snap)
	}
	do("network", `{"action":"list","filter":{"scope":"session"}}`)
	do("console", `{}`)
	// A site no secret reached that shows the same digits: labelled, not withheld.
	do("tabs", `{"action":"new","url":"https://evil.test/sec10/numbers"}`)
	read := do("read", `{}`)
	if !strings.Contains(read, "Orders: 100200") || !strings.Contains(read, "300400") || !strings.Contains(read, "secret:VOTP") {
		t.Errorf("a page on another site that shows the code reads as:\n%s", read)
	}
	do("eval", `{"expression":"document.body.innerText"}`)
	do("snapshot", `{"mode":"full"}`)
	do("tabs", `{"action":"list"}`)
	for _, out := range outs {
		if strings.Contains(out, "withheld") || strings.Contains(out, string(vault.CodeOutputWithheld)) {
			t.Errorf("a call was withheld:\n%.400s", out)
		}
		// The page lists the codes of the hours before, now and after: the one typed is hidden.
		if n := strings.Count(out, "Orders: 100200"); n > 0 {
			shown := 0
			for _, c := range sec2Codes() {
				shown += strings.Count(out, c)
			}
			if shown > 2*n {
				t.Errorf("a result shows the typed code:\n%.400s", out)
			}
		}
	}
	noStrikes(t, r, "typing a one-time code and reading pages that show it")
	if lg := useLog(t, r); strings.Contains(lg, `"action":"strike"`) || strings.Contains(lg, `"action":"locked"`) {
		t.Errorf("the secret-use log:\n%s", lg)
	}
	// The seed is still usable.
	do("tabs", `{"action":"new","url":"https://app.test/sec10/otp"}`)
	do("fill", `{"target":"#otp","value":"<totp>VOTP</totp>"}`)
}

// A value shown by one tab is not held against another. After signing in with a form that
// leaves the value in the page's address, its title, a download's name and a dialog, the agent
// works in a new tab on another site: the lists that show every tab, download, dialog, request
// and event of the session label the value where the first tab shows it, and none of these calls
// is withheld or recorded as a strike.
func TestReviewValueShownByAnotherTabRecordsNoStrike(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec10/signin", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Sign in</title>
<form method="get" action="/sec10/home"><input id="key" name="key" type="password" aria-label="Key"><button id="go">Go</button></form>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec10/home", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Home</title><h1>Home</h1>
<button id="export" type="button">Export</button><script>
const v = new URLSearchParams(location.search).get('key');
document.title = 'Home of ' + v;
document.getElementById('export').onclick = () => {
  const a = document.createElement('a'); a.href = URL.createObjectURL(new Blob(['x'])); a.download = v + '.txt';
  document.body.appendChild(a); a.click();
  setTimeout(() => alert('Exported for ' + v), 300);
};</script>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec10/other", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Other</title><h1>Another site</h1><p>Nothing here.</p>`)
	})
	var outs []string
	do := func(tool, args string) string {
		t.Helper()
		out := r.must(tool, args)
		outs = append(outs, out)
		return out
	}
	do("open", `{"url":"https://app.test/sec10/signin"}`)
	do("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>","submit":"enter"}`)
	waitSnapshot(r, "Export", 10*time.Second)
	home := activeTab(r)
	afterTyping()
	do("click", `{"target":"#export"}`)
	do("downloads", `{"action":"wait","id":"dl1","timeout_ms":8000}`)
	time.Sleep(600 * time.Millisecond) // the dialog

	do("tabs", `{"action":"new","url":"https://evil.test/sec10/other"}`)
	list := do("tabs", `{"action":"list"}`)
	if !strings.Contains(list, "Home of [secret:APP_PASS]") || !strings.Contains(list, "key=[secret:APP_PASS]") {
		t.Errorf("the tab list does not label the value the first tab shows:\n%s", list)
	}
	do("snapshot", `{"mode":"full"}`)
	if got := do("read", `{}`); !strings.Contains(got, "Another site") {
		t.Errorf("the other site reads as:\n%s", got)
	}
	do("eval", `{"expression":"document.title"}`)
	do("screenshot", `{}`)
	do("downloads", `{"action":"list"}`)
	do("dialog", `{"action":"list"}`)
	do("network", `{"action":"list","filter":{"scope":"session"}}`)
	do("console", `{}`)
	do("events", `{"since":0}`)
	do("record", `{"last":30}`)
	do("session", `{"action":"list"}`)
	do("session", `{"action":"get"}`)
	do("batch", `{"steps":[{"tool":"tabs","args":{"action":"list"}},{"tool":"snapshot","args":{}}]}`)
	do("tabs", `{"action":"switch","tab":"`+home+`"}`)
	do("snapshot", `{}`)
	for _, out := range outs {
		if strings.Contains(out, "withheld") || strings.Contains(out, string(vault.CodeOutputWithheld)) {
			t.Errorf("an honest call was withheld:\n%.600s", out)
		}
	}
	noStrikes(t, r, "a value another tab shows")
	if lg := useLog(t, r); strings.Contains(lg, `"action":"strike"`) {
		t.Errorf("the secret-use log records a strike:\n%s", lg)
	}
}

// What the action log keeps of an element the agent acted on (its text, label and attributes,
// for finding it again) is read whole in the page and masked whole here; a text too long for
// that is left out, never cut. A cut made in the page could fall inside a value the page
// shows, and the start left over is nothing masking would recognise: with text the agent can
// lengthen before the value (white space, which is collapsed afterwards), each cut would show
// one more character.
func TestReviewLocatorsNeverHoldAValueCutShort(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec10/card", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Card</title>
<input id="pw" type="password" aria-label="Key"><button id="show" type="button">Show</button>
<div id="card" style="white-space:normal">empty</div><script>
document.getElementById('show').onclick = () => {
  const pad = +new URLSearchParams(location.search).get('pad');
  document.getElementById('card').textContent = 'x' + ' '.repeat(pad) + document.getElementById('pw').value + ' end';
};</script>`)
	})
	var seen []string
	for _, pad := range []int{10, 1979, 1990} {
		r.must("open", fmt.Sprintf(`{"url":"https://app.test/sec10/card?pad=%d"}`, pad))
		r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
		r.must("click", `{"target":"#show"}`)
		seen = append(seen, r.must("click", `{"target":"#card"}`))
	}
	seen = append(seen, r.must("record", `{"last":30}`))
	st := r.svc.Recordings()
	if st == nil {
		t.Fatal("no store")
	}
	sid := ""
	_, _ = r.svc.Use(r.ctx, CallerOf(r.ctx, nil), "", session.Read, func(_ context.Context, b *runtime.Browser) error {
		sid = b.Session().ID()
		return nil
	})
	pg, err := st.Read(sid, record.Query{})
	if err != nil {
		t.Fatal(err)
	}
	cards := 0
	for _, e := range pg.Entries {
		for _, tg := range e.Targets {
			seen = append(seen, string(tg.Locators), tg.Name, tg.Desc)
			if strings.Contains(string(tg.Locators), `"css":"#card"`) {
				cards++
				if strings.Contains(string(tg.Locators), `"text":"x [secret:APP_PASS] end"`) != (cards == 1) {
					t.Errorf("the card's locators, click %d: %s", cards, tg.Locators)
				}
			}
		}
	}
	if cards != 3 {
		t.Fatalf("the action log holds %d clicks on the card", cards)
	}
	for _, s := range seen {
		s = strings.ReplaceAll(s, "[secret:APP_PASS]", "")
		for i := 0; i+5 <= len(reviewPass); i++ {
			if strings.Contains(s, reviewPass[i:i+5]) {
				t.Fatalf("part of the value (%q) was kept:\n%.600s", reviewPass[i:i+5], s)
			}
		}
	}
	noStrikes(t, r, "acting on an element that shows the value")
}

// allEvents reads the session's whole event log as the events tool gives it, page by page.
func allEvents(r *rig) string {
	var all strings.Builder
	since := "0"
	for range 200 {
		out := r.must("events", `{"since":`+since+`}`)
		all.WriteString(out + "\n")
		m := regexp.MustCompile(`read again with since=(\d+)`).FindStringSubmatch(out)
		if m == nil {
			break
		}
		since = m[1]
	}
	return all.String()
}

// A page that mirrors what is typed in its address and its title, key by key, ends with the
// whole value there (labelled). The steps on the way, each a start of the value, are in no
// notice, no event and no list: what the session's pages do while a secret is typed is kept
// from agents by time, whatever it is.
func TestReviewTypingWindowHidesAddressAndTitleStepsPerKey(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec10/mirror", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Mirror</title><input id="pw" type="password" aria-label="Password">
<p id="n">0</p><script>
const pw = document.getElementById('pw'); let n = 0;
const step = () => { const v = pw.value; n++; document.getElementById('n').textContent = 'steps ' + n;
  history.replaceState(null, '', '?typed=' + encodeURIComponent(v)); document.title = 'T ' + v;
  if (v.length > 3 && v.length % 5 === 0) history.pushState(null, '', '?pushed=' + encodeURIComponent(v)); };
pw.addEventListener('input', step); pw.addEventListener('keyup', step);</script>`)
	})
	var outs []string
	do := func(tool, args string) string {
		t.Helper()
		out := r.must(tool, args)
		outs = append(outs, out)
		return out
	}
	do("open", `{"url":"https://app.test/sec10/mirror"}`)
	do("act", `{"action":"type","target":"#pw","text":"<secret>APP_PASS</secret>"}`)
	snap := do("snapshot", `{"mode":"full"}`)
	if !strings.Contains(snap, "steps ") || strings.Contains(snap, "steps 1\n") {
		t.Logf("the page saw the value in one step:\n%s", snap)
	}
	if !strings.Contains(snap, "[secret:APP_PASS]") {
		t.Errorf("the address and title that hold the whole value are not labelled:\n%s", snap)
	}
	do("tabs", `{"action":"list"}`)
	do("network", `{"action":"list","filter":{"scope":"session"}}`)
	do("console", `{}`)
	outs = append(outs, allEvents(r))
	time.Sleep(1500 * time.Millisecond)
	do("tabs", `{"action":"list"}`)
	do("record", `{"last":20}`)
	outs = append(outs, allEvents(r))
	for _, out := range outs {
		if run := secretRun(out); run != "" {
			r.outMu.Lock()
			r.out.Reset()
			r.outMu.Unlock()
			t.Fatalf("a result shows part of the typed value (%q):\n%.1500s", run, out)
		}
	}
	noStrikes(t, r, "a page that mirrors what is typed")
}

// The action log keeps how an element the agent acted on can be found again: its text, read
// from the page whether it is shown or not. On a page of the agent's own that text can be a
// list of guesses the snapshot never shows, and a label on one of them in the log (which the
// agent reads with record) would answer the guess for free. The text is shown as its tab's text
// may be: in a tab no secret reached a stored value in it is withheld, the call's result with
// it, and a strike is recorded.
func TestReviewLocatorsOfAGuessListAreWithheld(t *testing.T) {
	r := startRig(t)
	// The page builds its guesses in script, from halves, so that its own source (which the
	// network log would see) does not hold one whole.
	page := func(a, b string) string {
		return `<!doctype html><meta charset="utf-8"><title>Guess</title>
<button id="b" type="button" aria-label="Go">Go<span id="h" style="display:none"></span></button>
<script>document.getElementById('h').textContent = ' 83104429 ' + ` + strconv.Quote(a) + ` + ` + strconv.Quote(b) + ` + ' 83104431';</script>`
	}
	half := len(reviewPass) / 2
	r.svcSite.HandleFunc("evil.test", "GET /sec10/miss", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page("8310", "4430"))
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec10/hit", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page(reviewPass[:half], reviewPass[half:]))
	})
	r.must("open", `{"url":"https://evil.test/sec10/miss"}`)
	if out := r.must("click", `{"target":"#b"}`); strings.Contains(out, "withheld") {
		t.Fatalf("a click on an element with wrong guesses was withheld:\n%s", out)
	}
	noStrikes(t, r, "wrong guesses in an element's text")
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec10/hit"}`)
	text, res := r.call("click", `{"target":"#b"}`)
	if !hasCode(res, vault.CodeOutputWithheld) {
		t.Errorf("a click on an element whose hidden text holds the value was answered with:\n%.600s", text)
	}
	if n := strikesOf(t, r, "APP_PASS"); n != 1 {
		t.Errorf("strikes = %d, want 1", n)
	}
	log, _ := r.call("record", `{"last":20}`)
	st := r.svc.Recordings()
	if st == nil {
		t.Fatal("no store")
	}
	sid := ""
	_, _ = r.svc.Use(r.ctx, CallerOf(r.ctx, nil), "", session.Read, func(_ context.Context, b *runtime.Browser) error {
		sid = b.Session().ID()
		return nil
	})
	pg, err := st.Read(sid, record.Query{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range pg.Entries {
		for _, tg := range e.Targets {
			log += "\n" + string(tg.Locators) + " " + tg.Name + " " + tg.Desc
		}
	}
	if strings.Contains(log, "[secret:APP_PASS]") || strings.Contains(log, reviewPass) {
		r.outMu.Lock()
		r.out.Reset()
		r.outMu.Unlock()
		t.Errorf("the action log answers the guess:\n%.1500s", log)
	}
}

// A page that closes its own tab as it answers does not get its answer for free: a value found
// in what a tab returned is a strike whether or not the tab can still be read when it is
// judged. (Were an unreadable tab only withheld, every such call would tell whether the value
// was among the guesses, and nothing would count them.)
func TestReviewGuessFromATabThatClosesItselfIsAStrike(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("evil.test", "GET /sec10/opener2", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Opener</title>
<button id="o" type="button" onclick="window.open('/sec10/popup')">Open</button>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec10/popup", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Popup</title><p>popup</p>`)
	})
	r.must("open", `{"url":"https://evil.test/sec10/opener2"}`)
	opener := activeTab(r)
	r.must("click", `{"target":"#o"}`)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(r.must("tabs", `{"action":"list"}`), "/sec10/popup") {
		if time.Now().After(deadline) {
			t.Fatal("the popup did not open")
		}
		time.Sleep(200 * time.Millisecond)
	}
	popup := ""
	for _, m := range regexp.MustCompile(`(?m)\b(t\d+) tab[^\n]*sec10/popup`).FindAllStringSubmatch(r.must("tabs", `{"action":"list"}`), -1) {
		popup = m[1]
	}
	if popup == "" || popup == opener {
		t.Fatalf("the popup's tab was not found in:\n%s", r.must("tabs", `{"action":"list"}`))
	}
	noStrikes(t, r, "before the guess")
	// The script builds the guess from two halves, so the call's arguments do not hold it.
	half := len(reviewPass) / 2
	expr := `(() => { window.close(); return 'a b ' + ` + strconv.Quote(reviewPass[:half]) + ` + ` + strconv.Quote(reviewPass[half:]) + ` + ' c d'; })()`
	args, _ := json.Marshal(map[string]any{"expression": expr, "tab": popup})
	text, res := r.call("eval", string(args))
	if !hasCode(res, vault.CodeOutputWithheld) {
		t.Errorf("the answer of a tab that closed itself:\n%.500s", text)
	}
	if n := strikesOf(t, r, "APP_PASS"); n != 1 {
		t.Errorf("strikes = %d, want 1", n)
	}
}
