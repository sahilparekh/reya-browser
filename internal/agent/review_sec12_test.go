package agent

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// The secret these tests make known in the middle of a session, and its label.
const (
	sec12Name  = "LATE_PIN"
	sec12Value = "58213377"
	sec12Label = "[secret:" + sec12Name + "]"
)

// sec12Base is the first of the three hundred eight-digit candidates of a list: "hit" holds the
// value third, "miss" does not hold it.
func sec12Base(kind string) int {
	if kind == "hit" {
		return 58213375
	}
	return 68213375
}

func sec12List(kind string) []string {
	out := make([]string, 300)
	for i := range out {
		out[i] = fmt.Sprint(sec12Base(kind) + i)
	}
	return out
}

// sec12Pages registers the pages of these tests.
//
// On evil.test, a site the agent chose:
//   - /sec12/guess sends both lists in the address of a request and in the body of a request,
//     asks for a response that holds them, and asks for a page that is not there (the browser
//     logs the failure with its address: the one kind of console line kept in every mode);
//   - /sec12/late does nothing until the call that opened it has returned, then fails a
//     request and asks a question whose text is from the "hit" list;
//   - /sec12/file is a download whose file name is from the list asked for;
//   - /sec12/blank shows nothing (its address is the agent's to write).
//
// On app.test, the secret's own site, /sec12/own sends the value itself.
func sec12Pages(r *rig) {
	js := func(kind string) string {
		return fmt.Sprintf(`Array.from({length: 300}, (_, i) => String(%d + i))`, sec12Base(kind))
	}
	page := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		}
	}
	r.svcSite.HandleFunc("evil.test", "GET /sec12/guess", page(fmt.Sprintf(`<!doctype html><meta charset="utf-8"><title>Numbers</title><p>ready</p>
<script>const lists = {hit: %s, miss: %s};
fetch('/sec12/none?kind=first');
setTimeout(() => { for (const k of ['hit', 'miss']) { const l = lists[k];
  fetch('/sec12/sink?kind=' + k + '&g=' + l.join('+'));
  fetch('/sec12/sink?kind=' + k + 'body', {method: 'POST', body: l.join(' ')});
  fetch('/sec12/served?kind=' + k).then(x => x.text());
  fetch('/sec12/none?kind=' + k + '&g=' + l.slice(0, 40).join('+')); } }, 300)</script>`, js("hit"), js("miss"))))
	r.svcSite.HandleFunc("evil.test", "GET /sec12/late", page(fmt.Sprintf(`<!doctype html><meta charset="utf-8"><title>Later</title><p>later</p>
<script>const l = %s;
setTimeout(() => { fetch('/sec12/none?kind=late&g=' + l.slice(0, 40).join('+')) }, 1200);
setTimeout(() => { confirm(l.slice(0, 40).join(' ')) }, 2400)</script>`, js("hit"))))
	r.svcSite.HandleFunc("evil.test", "GET /sec12/blank", page(`<!doctype html><meta charset="utf-8"><title>Blank</title><p>blank</p>`))
	r.svcSite.HandleFunc("evil.test", "/sec12/sink", func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		w.WriteHeader(http.StatusNoContent)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec12/served", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, strings.Join(sec12List(req.URL.Query().Get("kind")), " "))
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec12/file", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="sec12dl-`+strings.Join(sec12List(req.URL.Query().Get("kind"))[:12], "-")+`.bin"`)
		fmt.Fprint(w, "file")
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec12/none", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "none", http.StatusNotFound) })
	r.svcSite.HandleFunc("app.test", "GET /sec12/own", page(fmt.Sprintf(`<!doctype html><meta charset="utf-8"><title>Own</title><p>own</p>
<script>setTimeout(() => fetch('/sec12/sink?kind=own&g=%s'), 300)</script>`, sec12Value)))
	r.svcSite.HandleFunc("app.test", "GET /sec12/sink", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
}

// sec12Readers reads back everything an agent can read of what the session kept: the network
// log (the list, a search of it, entries by id with their bodies, the export), the console,
// the events, the action log and its export, the route rules, the dialogs, the downloads, the
// tabs and the sessions. ids are the request ids to get. It returns every output, the files of
// the exports included.
func sec12Readers(r *rig, ids []string) string {
	r.t.Helper()
	var all strings.Builder
	read := func(tool, args string) {
		text, res := r.call(tool, args)
		all.WriteString("== " + tool + " " + args + "\n" + text + "\n" + r.a.Render(res, tools.ModeJSON) + "\n")
		for _, art := range res.Artifacts {
			if zr, err := zip.OpenReader(art.Path); err == nil {
				for _, f := range zr.File {
					if rc, err := f.Open(); err == nil {
						b, _ := io.ReadAll(rc)
						_ = rc.Close()
						if !strings.HasSuffix(f.Name, ".jpg") && !strings.HasSuffix(f.Name, ".png") {
							all.WriteString("-- " + f.Name + "\n" + string(b) + "\n")
						}
					}
				}
				_ = zr.Close()
				continue
			}
			if b, err := os.ReadFile(art.Path); err == nil {
				all.WriteString("-- " + art.Path + "\n" + string(b) + "\n")
			}
		}
	}
	read("network", `{"action":"list","filter":{"scope":"session"},"max_tokens":20000}`)
	read("network", `{"action":"list","filter":{"scope":"session","url":"/sec12/","type":["fetch","xhr","document","other"]},"max_tokens":20000}`)
	read("network", `{"action":"list","filter":{"scope":"session","status":"4xx"},"max_tokens":20000}`)
	for _, id := range ids {
		read("network", `{"action":"get","id":"`+id+`","body":true,"max_tokens":20000}`)
	}
	read("network", `{"action":"har"}`)
	read("network", `{"action":"stats"}`)
	read("network", `{"action":"routes"}`)
	read("console", `{"level":"debug","since":1}`) // after its first line: every line of the tab
	read("console", `{"level":"debug"}`)
	read("events", `{"since":0}`)
	read("events", `{"since":0,"types":["action.done"]}`)
	read("record", `{"last":50}`)
	read("record", `{"action":"export"}`)
	read("dialog", `{"action":"list"}`)
	read("downloads", `{"action":"list"}`)
	read("downloads", `{"action":"get","id":"dl1"}`)
	read("tabs", `{"action":"list"}`)
	read("session", `{"action":"list"}`)
	return all.String()
}

var sec12ID = regexp.MustCompile(`\br\d+\b`)

// sec12Run plays the attack against one way a value becomes known (know), and checks what
// every reader shows before and after.
//
// Before: a tab on a site the agent chose sends and receives two lists of candidates, one with
// the value, and fails requests whose addresses are from them; then the same tab goes to the
// secret's own site, where a value found in what the tab kept would be labelled. The agent
// writes the lists itself into an address, into a route rule, and into a script made of its
// commands; it downloads a file named after them; and a last page asks a question made of the
// list after its call returned. Nothing is hidden yet: no value is known that any of it holds.
//
// Then the value becomes known. Nothing captured before is shown any more, whichever list it
// held; no label stands anywhere; no strike is recorded; and one line says what happened.
//
// After: the same traffic is treated as it always was. From the secret's own site the value is
// labelled; from the other site the list with the value is withheld and counted.
func sec12Run(t *testing.T, r *rig, know func()) {
	t.Helper()
	sec12Pages(r)
	// The lists the agent writes itself are shorter: the action log keeps a value whole only up
	// to a length, and a script is made of whole values.
	hit, miss := strings.Join(sec12List("hit")[:150], "+"), strings.Join(sec12List("miss")[:150], "+")

	_, res := r.call("open", `{"url":"https://evil.test/sec12/guess"}`)
	own := res.Tab
	if res.IsError() || own == "" {
		t.Fatalf("the first page did not open: %+v", res)
	}
	time.Sleep(1200 * time.Millisecond)
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec12/blank?g=`+hit+`"}`)
	r.must("open", `{"url":"https://evil.test/sec12/blank?g=`+miss+`"}`)
	r.must("open", `{"url":"https://evil.test/sec12/blank"}`)
	r.must("record", `{"action":"save","name":"sec12/flow"}`)
	r.must("network", `{"action":"route","route":{"match":"**/sec12/never*","action":"mock","body":"`+strings.ReplaceAll(hit, "+", " ")+`"}}`)
	r.call("open", `{"url":"https://evil.test/sec12/file?kind=hit"}`)
	// A command made of steps: each step is logged, with the arguments the agent gave it.
	r.call("batch", `{"steps":[{"tool":"wait","args":{"for":"text","value":"sec12step `+strings.ReplaceAll(hit[:80], "+", " ")+`","timeout_ms":50}},{"tool":"snapshot","args":{}}],"continue_on_error":true}`)
	time.Sleep(1200 * time.Millisecond)
	toOwn := `{"action":"switch","tab":"` + own + `"}`
	r.must("tabs", toOwn)

	before := sec12Readers(r, nil)
	for _, want := range []string{"/sec12/sink?kind=hit&g=", "/sec12/sink?kind=miss&g=", "Failed to load resource", "/sec12/none?kind=miss",
		"network.request", "/sec12/blank?g=" + fmt.Sprint(sec12Base("miss")), "**/sec12/never*", fmt.Sprint(sec12Base("miss") + 2),
		"sec12dl-" + fmt.Sprint(sec12Base("hit")), "saved replay script", "step 1 wait", "sec12step"} {
		if !strings.Contains(before, want) {
			t.Fatalf("before the value is known, the readers lack %q: the attack captured nothing to hide", want)
		}
	}
	// Ids of the requests that held the lists, to ask for by id afterwards.
	var ids []string
	for _, line := range strings.Split(before, "\n") {
		if len(line) < 400 && (strings.Contains(line, "/sec12/sink") || strings.Contains(line, "/sec12/served") || strings.Contains(line, "/sec12/none")) {
			if id := sec12ID.FindString(line); id != "" && !slicesContains(ids, id) && len(ids) < 12 {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) < 4 {
		t.Fatalf("found %d request ids to ask for: %v", len(ids), ids)
	}
	byID := sec12Readers(r, ids[:2])
	if !strings.Contains(byID, `"action":"get","id":"`+ids[0]) || !strings.Contains(byID, "/sec12/") {
		t.Fatalf("a request asked for by id is not shown before the value is known: %v", ids)
	}
	// The script runs while nothing has changed (it opens the same pages once more).
	r.must("record", `{"action":"run","name":"./sec12/flow"}`)
	r.must("open", `{"url":"https://evil.test/sec12/blank"}`)
	if strings.Contains(before, sec12Label) {
		t.Fatal("a label of a secret nobody added")
	}
	noStrikes(t, r, "before the value is known")

	// The last page: what it does is captured after its call returned, and no call follows
	// until the value is known, so what it has to tell is still waiting for the next result.
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec12/late"}`)
	time.Sleep(4 * time.Second)

	// Until here the value was one more number of a list, and the results held it.
	r.outMu.Lock()
	r.out.Reset()
	r.outMu.Unlock()
	t.Cleanup(func() {
		r.outMu.Lock()
		defer r.outMu.Unlock()
		if !t.Failed() && (strings.Contains(r.out.String(), sec12Value) || strings.Contains(r.logs.String(), sec12Value)) {
			t.Error("the value reached a result or the log after it became known")
		}
	})
	know()

	// The agent turns to the tab on the secret's own site, as it would to sign in: what a
	// result holds is judged by the tab the call is for.
	first, _ := r.call("tabs", toOwn)
	after := first + "\n" + sec12Readers(r, ids)
	run, _ := r.call("record", `{"action":"run","name":"./sec12/flow"}`)
	after += "\n" + run
	if strings.Contains(after, sec12Label) {
		t.Errorf("a label answers the guess: what was captured before the value was known is still shown\n%s", sec12Around(after, sec12Label))
	}
	for _, gone := range []string{"/sec12/sink?kind=hit", "/sec12/sink?kind=miss", "/sec12/served", "/sec12/none", "Failed to load resource",
		"/sec12/blank?g=", "**/sec12/never*", fmt.Sprint(sec12Base("miss") + 2), fmt.Sprint(sec12Base("hit") + 5), "/sec12/guess", "sec12dl", "/sec12/file",
		"sec12step", "step 1 wait"} {
		if strings.Contains(after, gone) {
			t.Errorf("%q, captured before the value was known, is still shown\n%s", gone, sec12Around(after, gone))
		}
	}
	for _, want := range []string{"earlier requests not shown", "earlier console lines not shown", "earlier events not shown", "earlier actions not shown",
		runtime.EventSecretsChanged, "no longer available", "saved before a secret was added", "j1", "opened before a secret was added"} {
		if !strings.Contains(after, want) {
			t.Errorf("after the value is known, nothing says %q", want)
		}
	}
	if n := strings.Count(first+"\n"+run, `secrets.changed`); n > 1 {
		t.Errorf("the change is announced %d times in two results", n)
	}
	noStrikes(t, r, "after the value is known")

	// The question is still waiting on its tab: it is answered without its text.
	if out, res := r.call("dialog", `{"action":"dismiss","id":"j1"}`); res.IsError() || strings.Contains(out, sec12Label) || strings.Contains(out, fmt.Sprint(sec12Base("hit")+5)) {
		t.Errorf("dismissing the question asked before the value was known: error %v\n%s", res.IsError(), out)
	}
	noStrikes(t, r, "after the old question is dismissed")

	// From now on, as before. The secret's own site sends the value: it is labelled.
	r.must("tabs", toOwn)
	r.must("open", `{"url":"https://app.test/sec12/own"}`)
	time.Sleep(1200 * time.Millisecond)
	ownList := r.must("network", `{"action":"list","filter":{"scope":"session"}}`)
	if !strings.Contains(ownList, "/sec12/sink?kind=own&g="+sec12Label) {
		t.Errorf("a request of the secret's own site, sent after the value was known, is not labelled:\n%s", ownList)
	}
	noStrikes(t, r, "after the secret's own site sent the value")
	// The commands made since are in the log, a batch with its steps.
	r.must("batch", `{"steps":[{"tool":"snapshot","args":{}}]}`)
	if log := r.must("record", `{"last":20}`); !strings.Contains(log, "/sec12/own") || !strings.Contains(log, "step 1 snapshot") {
		t.Errorf("the commands made after the value was known are not in the log, a batch with its steps:\n%s", log)
	}
	// The other site sends the list with the value: withheld, and a strike.
	r.call("tabs", `{"action":"new","url":"https://evil.test/sec12/guess"}`)
	sec11Strikes(t, r, sec12Name, 1, "after the other site sent the list with the value")
	late, _ := r.call("network", `{"action":"list","filter":{"scope":"session"},"max_tokens":20000}`)
	lateCon, _ := r.call("console", `{"level":"debug","since":1}`)
	if got := late + lateCon; strings.Contains(got, sec12Label+"+") || strings.Contains(got, "+"+sec12Label) || strings.Contains(got, " "+sec12Label+" ") {
		t.Errorf("the list sent after the value was known shows where the value stands:\n%s", sec12Around(got, sec12Label))
	}
}

// sec12Around returns the text around the first place needle stands in s.
func sec12Around(s, needle string) string {
	i := strings.Index(s, needle)
	if i < 0 {
		return ""
	}
	return "…" + s[max(0, i-300):min(len(s), i+len(needle)+200)] + "…"
}

// sec12Host is the value as a host secret of the secret's own site.
func sec12Host() runtime.HostSecret {
	return runtime.HostSecret{Name: sec12Name, Value: sec12Value, Domains: []string{"app.test"}}
}

// The operator hands a secret to a running session. What the session captured before, from a
// site the agent chose and from the agent itself, used to be listed afterwards with the label
// on the right guess of three hundred, at no cost.
func TestReviewWhatWasCapturedBeforeASecretWasHandedOverIsNotShown(t *testing.T) {
	r := startRig(t)
	sec12Run(t, r, func() {
		ss := r.svc.Manager().Sessions()
		if len(ss) != 1 {
			t.Fatalf("%d sessions", len(ss))
		}
		if err := r.svc.HostSecrets().Set(ss[0].ID(), []runtime.HostSecret{
			{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
			{Name: "PIN", Value: reviewPIN, Domains: []string{"app.test"}},
			sec12Host(),
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// The same when the secret is added to the vault of the running service (the dashboard's add,
// and the answer to a request when the vault is where values are kept).
func TestReviewWhatWasCapturedBeforeASecretWasAddedIsNotShown(t *testing.T) {
	v := recVault(t)
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
	})
	sec12Run(t, r, func() {
		domains := []string{"app.test"}
		if _, err := v.Put(vault.PutRequest{Name: sec12Name, Value: []byte(sec12Value), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorDashboard}); err != nil {
			t.Fatal(err)
		}
	})
}

// The same when the agent asks for the secret and a person provides it: the agent chooses when
// to ask, so it can have the lists captured first.
func TestReviewWhatWasCapturedBeforeASecretWasProvidedIsNotShown(t *testing.T) {
	r := startRig(t)
	sec12Run(t, r, func() {
		out := sec12Request(t, r, sec12Name, "sign in to app.test", sec12Value)
		if !strings.Contains(out, sec12Name+" was provided") {
			t.Fatalf("the request was not answered:\n%s", out)
		}
		if strings.Contains(out, "sec12") || strings.Contains(out, fmt.Sprint(sec12Base("hit")+5)) {
			t.Errorf("the answer to the request carries something captured before:\n%s", out)
		}
	})
}

// sec12Request asks for a secret as the agent, provides value as the person once the request
// is open, and returns what the agent's call answered.
func sec12Request(t *testing.T, r *rig, name, purpose, value string) string {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"action": "request", "name": name, "purpose": purpose, "domains": []string{"app.test"}})
	done := make(chan string, 1)
	go func() {
		out, _ := r.call("secret", string(args))
		done <- out
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var id string
		for _, q := range r.svc.SecretRequests() {
			if q.Name == name {
				id = q.ID
			}
		}
		if id != "" {
			if _, _, err := r.svc.ProvideSecret(id, []byte(value), []string{"app.test"}); err != nil {
				t.Fatal(err)
			}
			break
		}
		select {
		case out := <-done:
			t.Fatalf("the request returned before it was answered:\n%s", out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the request never opened")
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case out := <-done:
		return out
	case <-time.After(30 * time.Second):
		t.Fatal("the request did not return after it was answered")
		return ""
	}
}

// The same when the program that started the service grants a secret to the agent's
// connection while a session runs.
func TestReviewWhatWasCapturedBeforeASecretWasGrantedIsNotShown(t *testing.T) {
	r := startRig(t)
	sec12Run(t, r, func() {
		ss := r.svc.Manager().Sessions()
		if len(ss) != 1 {
			t.Fatalf("%d sessions", len(ss))
		}
		// A grant reaches the sessions the connection opens from then on; the session that
		// runs is handed the same secrets, so that the secret has a site of its own there.
		list := []runtime.HostSecret{
			{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
			{Name: "PIN", Value: reviewPIN, Domains: []string{"app.test"}},
			sec12Host(),
		}
		if err := r.svc.HostSecrets().Grant("review:"+t.Name(), list); err != nil {
			t.Fatal(err)
		}
		if err := r.svc.HostSecrets().Set(ss[0].ID(), list); err != nil {
			t.Fatal(err)
		}
	})
}

// A request for a secret is in flight across the change by design: the agent writes its
// purpose, the person answers, the call returns. A purpose that is a list of guesses was
// judged before the value was known. It is judged again when the call returns: the list with
// the value is a strike, as it is in any call, and the answer is the same either way.
func TestReviewGuessesInARequestThatIsThenAnsweredAreAStrike(t *testing.T) {
	r := startRig(t)
	sec12Pages(r)
	r.must("open", `{"url":"https://app.test/agent-review/form"}`)
	hit := sec12Request(t, r, sec12Name, strings.Join(sec12List("hit"), " "), sec12Value)
	sec11Strikes(t, r, sec12Name, 1, "after a request whose purpose listed the value was answered")
	miss := sec12Request(t, r, "LATE_TWO", strings.Join(sec12List("miss"), " "), "Second-Late-Value-Kq41")
	sec11Strikes(t, r, sec12Name, 1, "after a request whose purpose listed other numbers was answered")
	sec11Strikes(t, r, "LATE_TWO", 0, "after a request whose purpose listed other numbers was answered")
	// The two answers differ by the name asked for and by the place in the event log.
	cursor := regexp.MustCompile(`cursor \d+`)
	same := func(s, name string) string {
		return cursor.ReplaceAllString(strings.ReplaceAll(s, name, "N"), "cursor")
	}
	if a, b := same(hit, sec12Name), same(miss, "LATE_TWO"); a != b || !strings.Contains(hit, "was provided") {
		t.Errorf("the answer tells the two requests apart:\n%s\n---\n%s", hit, miss)
	}
	after := sec12Readers(r, nil)
	if strings.Contains(after, sec12Label) || strings.Contains(after, fmt.Sprint(sec12Base("hit")+5)) {
		t.Errorf("the purpose written before the value was known is still shown\n%s", sec12Around(after, sec12Label))
	}
	if strings.Contains(r.out.String(), "Second-Late-Value-Kq41") {
		t.Error("the second value reached the output")
	}
}

// A call that a change overtakes returns nothing of what it read: not the text it read before
// the value was known, which the last mask would label, and the same when it read no such
// thing. Its arguments are judged again as they would be a moment later.
func TestReviewResultOfACallAChangeOvertookIsNotShown(t *testing.T) {
	svc, a, _ := reviewService(t, nil)
	owner := "review:" + t.Name()
	ctx := WithCaller(context.Background(), session.Caller{Owner: owner})
	grant := func(name, value string) {
		if err := svc.HostSecrets().Grant(owner+":"+name, []runtime.HostSecret{{Name: name, Value: value, Domains: []string{"app.test"}}}); err != nil {
			t.Fatal(err)
		}
	}
	strikes := func(name string) int {
		n, err := svc.Strikes().Count(name)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	plain := func(h tools.Handler) tools.Handler { return h }
	// overtaken runs a call that reads text, during which name=value becomes known.
	overtaken := func(args, text, name, value string) (*tools.Result, string) {
		h := a.guardInput(plain, func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			grant(name, value)
			return a.finish(ctx, c, &tools.Result{OK: true, Tab: "t1", Text: text}, nil, nil)
		})
		res, err := h(ctx, &tools.Call{Tool: "read", Args: json.RawMessage(args), Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		return res, a.Render(res, tools.ModeText) + "\n" + a.Render(res, tools.ModeJSON)
	}

	const v1, v2, v3 = "0vertaken-Value-One-Xp55", "0vertaken-Value-Two-Rs81", "0vertaken-Value-Three-Nb23"
	// The text the call read holds the value; its arguments do not.
	res, out := overtaken(`{"q":"plain"}`, "list a b "+v1+" c", "OVER_ONE", v1)
	if res.Error == nil || res.Error.Code != vault.CodeSecretsChanged || strings.Contains(out, "[secret:") || strings.Contains(out, v1) || strings.Contains(out, "list a b") {
		t.Errorf("a call overtaken by a change shows what it read:\n%s", out)
	}
	if n := strikes("OVER_ONE"); n != 0 {
		t.Errorf("%d strikes for a call whose arguments held no value", n)
	}
	// Neither holds the value: the answer is the same.
	res2, out2 := overtaken(`{"q":"plain"}`, "list a b other c", "OVER_TWO", v2)
	if res2.Error == nil || res2.Error.Code != vault.CodeSecretsChanged || out2 != out {
		t.Errorf("the answer depends on what the call read:\n%s\n---\n%s", out, out2)
	}
	// The arguments hold the value: a strike, and the same answer.
	res3, out3 := overtaken(`{"q":"x `+v3+` y"}`, "list a b other c", "OVER_THREE", v3)
	if res3.Error == nil || res3.Error.Code != vault.CodeSecretsChanged || out3 != out {
		t.Errorf("the answer depends on what the call was given:\n%s\n---\n%s", out, out3)
	}
	if n := strikes("OVER_THREE"); n != 1 {
		t.Errorf("%d strikes for a call whose arguments held the value that became known, want 1", n)
	}

	// A call that no change overtakes is answered as ever.
	h := a.guardInput(plain, func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
		return a.finish(ctx, c, &tools.Result{OK: true, Text: "list a b c"}, nil, nil)
	})
	if res, _ := h(ctx, &tools.Call{Tool: "read", Args: json.RawMessage(`{}`), Owner: owner}); res.IsError() || !strings.Contains(a.Render(res, tools.ModeText), "list a b c") {
		t.Errorf("a call nothing overtook is not answered: %+v", res)
	}

	// The change falls after the call made its result and before the transport renders it.
	const v4 = "0vertaken-Value-Four-Gh67"
	late, _ := h(ctx, &tools.Call{Tool: "read", Args: json.RawMessage(`{}`), Owner: owner})
	late.Text = "list a b " + v4 + " c"
	grant("OVER_FOUR", v4)
	if got := a.Render(late, tools.ModeText); strings.Contains(got, "[secret:") || strings.Contains(got, "list a b") || !strings.Contains(got, string(vault.CodeSecretsChanged)) {
		t.Errorf("a result rendered after a change shows what it held:\n%s", got)
	}
	if late.Error == nil || late.Error.Code != vault.CodeSecretsChanged || !late.IsError() {
		t.Errorf("the result itself still stands after the transport rendered the error: %+v", late)
	}
}
