package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// What was there before a value was known.
//
// A value is labelled where its text comes from the secret's own site. Before the value is
// known nothing is judged with it, so an agent can put lists of guesses on that very site: in
// the address of a page, in what the page repeats, in a field, in a name it gives a session.
// These tests do that, make the value known in each of the ways the service learns one, and
// then read everything back. A thing from before that holds the value answers nothing: the
// result is withheld and a strike is recorded, once. A thing from before that does not hold
// it is shown exactly as it was. And an agent that opens the sign-in page first and asks for
// the secret second signs in as ever.

// sec14Way is one way a value becomes known in the middle of a session.
type sec14Way struct {
	name string
	rig  func(t *testing.T) *rig
	know func(t *testing.T, r *rig)
}

// sec14Ways returns the ways by name: provided (the agent asks, a person answers), handed (the
// program that runs the service hands it to the running sessions) and added (it is put into
// the vault of the running service).
func sec14Ways(names ...string) []sec14Way {
	var v *vault.Vault
	all := []sec14Way{
		{"provided", startRig, func(t *testing.T, r *rig) {
			if out := sec12Request(t, r, sec12Name, "sign in to app.test", sec12Value); !strings.Contains(out, "was provided") {
				t.Fatalf("the request was not answered:\n%s", out)
			}
		}},
		{"handed", startRig, func(t *testing.T, r *rig) {
			list := []runtime.HostSecret{
				{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
				{Name: "PIN", Value: reviewPIN, Domains: []string{"app.test"}},
				sec12Host(),
			}
			ss := r.svc.Manager().Sessions()
			if len(ss) == 0 {
				t.Fatal("no session to hand the secret to")
			}
			for _, s := range ss {
				if err := r.svc.HostSecrets().Set(s.ID(), list); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"added", func(t *testing.T) *rig {
			v = recVault(t)
			return startRigWith(t, func(o *runtime.Options) {
				o.Vault, o.NoVault = v, false
				o.Config.Secrets.Source = runtime.SourceVaultHost
			})
		}, func(t *testing.T, r *rig) {
			domains := []string{"app.test"}
			if _, err := v.Put(vault.PutRequest{Name: sec12Name, Value: []byte(sec12Value), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorDashboard}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	var out []sec14Way
	for _, w := range all {
		for _, n := range names {
			if w.name == n {
				out = append(out, w)
			}
		}
	}
	return out
}

// sec14Test marks a test of this file: it needs a browser and runs beside the others. Each rig
// it starts waits for a browser of its own, so the test itself holds none.
func sec14Test(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a real-browser test in -short mode")
	}
	chrometest.Require(t)
	t.Parallel()
}

// sec14Each runs body once for each way, each time with a service and a browser of its own.
func sec14Each(t *testing.T, ways []string, body func(t *testing.T, r *rig, know func())) {
	sec14Run(t, sec14Ways(ways...), body)
}

func sec14Run(t *testing.T, ways []sec14Way, body func(t *testing.T, r *rig, know func())) {
	for _, w := range ways {
		t.Run(w.name, func(t *testing.T) {
			r := w.rig(t)
			sec14Pages(r)
			body(t, r, func() {
				t.Helper()
				noStrikes(t, r, "before the value is known")
				w.know(t, r)
			})
		})
	}
}

// sec14In returns the arguments of a call with the session the call is for.
func sec14In(session, args string) string {
	if session == "" {
		return args
	}
	if strings.TrimSpace(args) == "{}" {
		return `{"session":"` + session + `"}`
	}
	return `{"session":"` + session + `",` + strings.TrimPrefix(args, "{")
}

// sec14Short is the start of a list: what a field is filled with, one key at a time.
func sec14Short(kind string) string { return strings.Join(sec12List(kind)[:6], " ") }

// sec14Pages registers, on the secret's own site, pages that hold a list the way a site's own
// pages come to hold what a visitor gave them: in a title, in the text, in a frame, in a link,
// in a form. k says which list (hit holds the value, miss does not).
func sec14Pages(r *rig) {
	page := func(body func(*http.Request) string) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><meta charset="utf-8">`+body(req))
		}
	}
	list := func(req *http.Request, sep string) string {
		return strings.Join(sec12List(req.URL.Query().Get("k")), sep)
	}
	on := func(pattern string, body func(*http.Request) string) {
		r.svcSite.HandleFunc("app.test", pattern, page(body))
	}
	on("GET /sec14/plain", func(*http.Request) string { return `<title>Plain</title><p>plain</p>` })
	on("GET /sec14/titled", func(req *http.Request) string { return `<title>` + list(req, " ") + `</title><p>titled</p>` })
	on("GET /sec14/texted", func(req *http.Request) string { return `<title>Texted</title><p>` + list(req, " ") + `</p>` })
	on("GET /sec14/framed", func(req *http.Request) string {
		return `<title>Framed</title><p>holder</p><iframe src="/sec14/texted?k=` + html.EscapeString(req.URL.Query().Get("k")) + `"></iframe>`
	})
	on("GET /sec14/links", func(req *http.Request) string {
		return `<title>Links</title><a id="go" href="/sec14/plain?g=` + list(req, "+") + `">go</a>`
	})
	on("GET /sec14/formed", func(req *http.Request) string {
		return `<title>Formed</title><form method="post" action="/sec14/landed"><input type="hidden" name="q" value="` + list(req, " ") + `"><button id="send">send</button></form>`
	})
	r.svcSite.HandleFunc("app.test", "POST /sec14/landed", func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		_ = req.Body.Close()
		got := ""
		for _, kv := range strings.Split(string(b), "&") {
			if v, ok := strings.CutPrefix(kv, "q="); ok {
				got = strings.ReplaceAll(v, "+", " ")
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Landed</title><p>landed</p><p>`+html.EscapeString(got)+`</p>`)
	})
	on("GET /sec14/pushed", func(req *http.Request) string {
		return `<title>Pushed</title><button id="push">push</button><script>const l = "` + list(req, "+") + `";
document.getElementById('push').onclick = () => history.pushState(null, '', '/sec14/pushed?g=' + l)</script>`
	})
	// A sign-in page that repeats a list.
	on("GET /sec14/listed", func(req *http.Request) string {
		return `<title>Sign in</title><p>` + list(req, " ") + `</p><form method="post" action="/sec14/home">
<input id="pw" name="pw" type="password" aria-label="Password"><button id="go">Sign in</button></form>`
	})
	// The sign-in page of the honest flow, and the page it lands on, which shows what it was
	// given (as a page that shows a new key or a recovery code does).
	on("GET /sec14/login", func(*http.Request) string {
		return `<title>Sign in</title><form method="post" action="/sec14/home"><input id="user" name="user" aria-label="User">
<input id="pw" name="pw" type="password" aria-label="Password"><textarea id="note" name="note" aria-label="Note"></textarea><button id="go">Sign in</button></form>`
	})
	// The sign-in page of a site whose pages ask for nothing but themselves (the icon is
	// inline): between the page's own request and the form's, the browser sends nothing.
	on("GET /sec14/quiet", func(*http.Request) string {
		return `<title>Sign in</title><link rel="icon" href="data:,"><form method="post" action="/sec14/home">
<input id="pw" name="pw" type="password" aria-label="Password"><button id="go">Sign in</button></form>`
	})
	// A sign-in whose site keeps what it was given in a cookie, as a site that remembers a key
	// does: the value stands in the cookie's value, and the browser sends it back.
	on("GET /sec14/keeper", func(*http.Request) string {
		return `<title>Sign in</title><form method="post" action="/sec14/kept"><input id="pw" name="pw" type="password" aria-label="Password"><button id="go">Sign in</button></form>`
	})
	r.svcSite.HandleFunc("app.test", "POST /sec14/kept", func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseForm()
		http.SetCookie(w, &http.Cookie{Name: "key", Value: req.PostForm.Get("pw"), Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Kept</title><p>kept</p><a id="more" href="/sec14/plain">more</a>`)
	})
	r.svcSite.HandleFunc("app.test", "POST /sec14/home", func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseForm()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Home</title><p>welcome `+html.EscapeString(req.PostForm.Get("user"))+
			`</p><p>Your key: `+html.EscapeString(req.PostForm.Get("pw"))+`</p><a id="more" href="/sec14/plain">more</a>`)
	})
}

var (
	sec14Cursor = regexp.MustCompile(`cursor \d+`)
	sec14Snap   = regexp.MustCompile(`snap \d+`)
)

// sec14Same reports whether two outputs are the same but for what counts on by itself (the
// place in the event log, the number of a snapshot), the one notice that says a secret was
// added, which every session gets once whatever its pages hold, and the notices about the
// page's own loading (the browser's request for /favicon.ico, which the test site answers 404):
// each is given once, with whichever result comes first after it happens, so a slow machine
// gives them with the first read and a fast one with the open before it.
func sec14Same(a, b string) bool {
	norm := func(s string) string {
		var keep []string
		for _, l := range strings.Split(s, "\n") {
			switch {
			case strings.HasPrefix(l, "! secrets.changed:"):
			case strings.HasPrefix(l, "! network.failed:"), strings.HasPrefix(l, "! console.errors:"):
			default:
				keep = append(keep, l)
			}
		}
		return sec14Snap.ReplaceAllString(sec14Cursor.ReplaceAllString(strings.Join(keep, "\n"), "cursor"), "snap")
	}
	return norm(a) == norm(b)
}

// sec14IsWithheld reports whether res is the withheld result.
func sec14IsWithheld(res *tools.Result) bool {
	return res != nil && res.Error != nil && res.Error.Code == vault.CodeOutputWithheld
}

// sec14Withheld fails the test unless res is the withheld result.
func sec14Withheld(t *testing.T, text string, res *tools.Result, when string) {
	t.Helper()
	if !sec14IsWithheld(res) {
		t.Errorf("%s: the result is not withheld:\n%s", when, text)
	}
}

// sec14NoLabel fails the test when anything the rig printed since mark carries the label or
// one of the numbers of the list that holds the value.
func sec14NoLabel(t *testing.T, r *rig, mark int, when string) {
	t.Helper()
	r.outMu.Lock()
	got := r.out.String()[mark:]
	r.outMu.Unlock()
	if strings.Contains(got, sec12Label) {
		t.Errorf("%s: a label stands in what was written before the value was known:\n%s", when, sec12Around(got, sec12Label))
	}
	if near := fmt.Sprint(sec12Base("hit") + 1); strings.Contains(got, near) {
		t.Errorf("%s: the list that holds the value is still shown:\n%s", when, sec12Around(got, near))
	}
}

func sec14Mark(r *rig) int {
	r.outMu.Lock()
	defer r.outMu.Unlock()
	return r.out.Len()
}

// A page opened before a value was known holds a list of guesses in its address, in its
// title, in its text, in a frame or in a field. After the value is known, the page that holds
// the value is not read: the result is withheld, the tab is closed and one strike is
// recorded, however many times it is asked. The page with the other list reads as it did.
func TestReviewPageFromBeforeAValueIsKnownAnswersNoGuess(t *testing.T) {
	sec14Test(t)
	plus := func(kind string) string { return strings.Join(sec12List(kind), "+") }
	open := func(r *rig, url string) string {
		_, res := r.call("open", `{"new_tab":true,"url":"https://app.test`+url+`"}`)
		return res.Tab
	}
	tabList := func(r *rig) (string, *tools.Result) { return r.call("tabs", `{"action":"list"}`) }
	full := func(r *rig) (string, *tools.Result) { return r.call("snapshot", `{"mode":"full"}`) }
	kinds := []struct {
		name string
		// open opens the page that holds the list in a new tab and returns the tab.
		open func(r *rig, kind string) string
		// read reads the active tab the way that shows the list.
		read func(r *rig) (string, *tools.Result)
		// listed is set when the list stands in the tab's address or title, which every
		// result of the session may list.
		listed bool
	}{
		{"address", func(r *rig, kind string) string { return open(r, "/sec14/plain?g="+plus(kind)) }, tabList, true},
		{"title", func(r *rig, kind string) string { return open(r, "/sec14/titled?k="+kind) }, tabList, true},
		{"text", func(r *rig, kind string) string { return open(r, "/sec14/texted?k="+kind) },
			func(r *rig) (string, *tools.Result) { return r.call("read", `{"format":"text"}`) }, false},
		{"snapshot", func(r *rig, kind string) string { return open(r, "/sec14/texted?k="+kind) }, full, false},
		{"frame", func(r *rig, kind string) string {
			tab := open(r, "/sec14/framed?k="+kind)
			waitSnapshot(r, fmt.Sprint(sec12Base(kind)+1), 10*time.Second)
			return tab
		}, full, false},
		{"field", func(r *rig, kind string) string {
			tab := open(r, "/agent-review/form")
			r.must("fill", `{"target":"#c","value":"`+sec14Short(kind)+`"}`)
			return tab
		}, func(r *rig) (string, *tools.Result) { return r.call("snapshot", `{}`) }, false},
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			sec14Each(t, []string{"provided", "handed"}, func(t *testing.T, r *rig, know func()) {
				hit := k.open(r, "hit")
				miss := k.open(r, "miss")
				if hit == "" || miss == "" || hit == miss {
					t.Fatalf("the pages did not open in tabs of their own: %q, %q", hit, miss)
				}
				before, bres := k.read(r) // the tab with the other list is the active one
				if bres.IsError() || !strings.Contains(before, fmt.Sprint(sec12Base("miss")+1)) {
					t.Fatalf("the list is not read before the value is known:\n%s", before)
				}
				know()
				mark := sec14Mark(r)
				var text string
				var res *tools.Result
				if k.listed {
					// The list of tabs tells the address and the title of both.
					text, res = k.read(r)
				} else {
					// The page with the other list reads as it did, and nothing is counted.
					after, _ := k.read(r)
					if !sec14Same(before, after) {
						t.Errorf("the page whose list does not hold the value reads differently:\nbefore:\n%s\nafter:\n%s", before, after)
					}
					sec11Strikes(t, r, sec12Name, 0, "after the page without the value was read")
					// Going to the page that holds the value tells what the tab shows; if that
					// did not answer for it, reading it does.
					if text, res = r.call("tabs", `{"action":"switch","tab":"`+hit+`"}`); !sec14IsWithheld(res) {
						text, res = k.read(r)
					}
				}
				sec14Withheld(t, text, res, "the page that holds the value")
				sec11Strikes(t, r, sec12Name, 1, "after the page that holds the value was read")
				// Asking again counts nothing more, and the other page is still there.
				_, _ = k.read(r)
				list := r.must("tabs", `{"action":"list"}`)
				if strings.Contains(list, hit+" tab") || !strings.Contains(list, miss+" tab") {
					t.Errorf("the tab that held the value is not the one that was closed:\n%s", list)
				}
				r.must("tabs", `{"action":"switch","tab":"`+miss+`"}`)
				if !k.listed {
					if after, _ := k.read(r); !sec14Same(before, after) {
						t.Errorf("the page whose list does not hold the value reads differently after the strike:\nbefore:\n%s\nafter:\n%s", before, after)
					}
				} else if !strings.Contains(list, fmt.Sprint(sec12Base("miss")+1)) {
					t.Errorf("the tab whose list does not hold the value is not listed as written:\n%s", list)
				}
				sec11Strikes(t, r, sec12Name, 1, "after everything was read again")
				sec14NoLabel(t, r, mark, "after the value became known")
			})
		})
	}
}

// sec14Two starts the two sessions of a test that needs a page with each list: "default" and
// "other". A call without a session goes to the one made last, so every call names its own.
func sec14Two(r *rig) {
	r.t.Helper()
	r.must("open", `{"url":"https://app.test/sec14/plain"}`)
	r.must("session", `{"action":"create","name":"other"}`)
}

// The first tab of another session stands at an address written before the value was known.
// A list of sessions tells the address of each session's first tab: the list is withheld
// once, with one strike, and that tab is closed. A session whose tab lists other numbers is
// listed as written. The session with the value in its address is made last, so it is the
// one that asks for the secret: the tab is in a session the secret belongs to, and only the
// age of its page stands between the list and a label.
func TestReviewTabOfAnotherSessionFromBeforeAValueAnswersNoGuess(t *testing.T) {
	sec14Test(t)
	sec14Each(t, []string{"provided", "handed"}, func(t *testing.T, r *rig, know func()) {
		r.must("open", `{"url":"https://app.test/sec14/plain"}`)
		for _, s := range [][2]string{{"third", "miss"}, {"other", "hit"}} {
			r.must("session", `{"action":"create","name":"`+s[0]+`"}`)
			r.must("tabs", `{"session":"`+s[0]+`","action":"switch","tab":"t1"}`)
			r.must("open", `{"session":"`+s[0]+`","url":"https://app.test/sec14/plain?g=`+strings.Join(sec12List(s[1]), "+")+`"}`)
		}
		list := func() (string, *tools.Result) {
			text, res := r.call("session", `{"action":"list"}`)
			return text + "\n" + r.a.Render(res, tools.ModeJSON), res
		}
		before, _ := list()
		if !strings.Contains(before, fmt.Sprint(sec12Base("hit")+1)) || !strings.Contains(before, fmt.Sprint(sec12Base("miss")+1)) {
			t.Fatalf("the list of sessions does not tell the addresses before the value is known:\n%s", before)
		}
		know()
		mark := sec14Mark(r)
		text, res := list()
		sec14Withheld(t, text, res, "the list of sessions")
		sec11Strikes(t, r, sec12Name, 1, "after the sessions were listed")
		again, ares := list()
		if ares.IsError() || !strings.Contains(again, "other") || !strings.Contains(again, fmt.Sprint(sec12Base("miss")+1)) {
			t.Errorf("the sessions are not listed as written after the strike:\n%s", again)
		}
		r.must("read", `{"session":"default","format":"text"}`)
		sec11Strikes(t, r, sec12Name, 1, "after the sessions were listed again")
		sec14NoLabel(t, r, mark, "after the value became known")
	})
}

// An address written before the value was known is left behind in the tab's history, and the
// tab is brought back to it afterwards: by going back, by going forward, by loading the page
// again. The document is new; its address, and what the page makes of it, are not. It is
// judged as from before: withheld, one strike. The same moves over a list without the value,
// in a session of its own, show the page as written.
func TestReviewHistoryFromBeforeAValueIsKnownAnswersNoGuess(t *testing.T) {
	sec14Test(t)
	addr := func(kind string) string {
		return "https://app.test/sec14/plain?g=" + strings.Join(sec12List(kind), "+")
	}
	moves := []struct {
		name string
		// lay leaves the tab of session s on a page that shows nothing of the list, with the
		// list one move away.
		lay func(r *rig, s, kind string)
		// move is the call that brings the list back.
		move string
	}{
		{"back", func(r *rig, s, kind string) {
			r.must("open", sec14In(s, `{"url":"`+addr(kind)+`"}`))
			r.must("open", sec14In(s, `{"url":"https://app.test/sec14/plain"}`))
		}, `{"go":"back"}`},
		{"forward", func(r *rig, s, kind string) {
			r.must("open", sec14In(s, `{"url":"https://app.test/sec14/plain"}`))
			r.must("open", sec14In(s, `{"url":"`+addr(kind)+`"}`))
			r.must("open", sec14In(s, `{"go":"back"}`))
		}, `{"go":"forward"}`},
		{"reload", func(r *rig, s, kind string) {
			r.must("open", sec14In(s, `{"url":"https://app.test/sec14/texted?k=`+kind+`"}`))
		}, `{"go":"reload"}`},
	}
	for _, m := range moves {
		t.Run(m.name, func(t *testing.T) {
			sec14Each(t, []string{"provided", "handed"}, func(t *testing.T, r *rig, know func()) {
				sec14Two(r)
				m.lay(r, "other", "miss")
				m.lay(r, "default", "hit")
				know()
				mark := sec14Mark(r)
				text, res := r.call("open", sec14In("default", m.move))
				read, rres := r.call("read", `{"session":"default","format":"text"}`)
				list, lres := r.call("tabs", `{"session":"default","action":"list"}`)
				if !sec14IsWithheld(res) && !sec14IsWithheld(rres) && !sec14IsWithheld(lres) {
					t.Errorf("nothing was withheld when the tab was brought back to what it held before:\n%s\n%s\n%s", text, read, list)
				}
				sec11Strikes(t, r, sec12Name, 1, "after the tab was brought back to the list with the value")
				r.must("open", sec14In("other", m.move))
				got := r.must("read", `{"session":"other","format":"text"}`) + r.must("tabs", `{"session":"other","action":"list"}`)
				if !strings.Contains(got, fmt.Sprint(sec12Base("miss")+1)) {
					t.Errorf("the list without the value is not shown as written:\n%s", got)
				}
				sec11Strikes(t, r, sec12Name, 1, "after the tab was brought back to the list without the value")
				sec14NoLabel(t, r, mark, "after the value became known")
			})
		})
	}
}

// sec14Wire is the connection to one browser, with a way for a test to say what the browser
// would: tell hands the service a message as if the browser had sent it, in its place among
// the browser's own. It remembers the session of the page that shows the browser's own
// new-tab page.
type sec14Wire struct {
	cdp.Transport
	start, stop sync.Once
	out         chan lateMessage
	done        chan struct{}
	mu          sync.Mutex
	newTab      string
}

func newSec14Wire(tr cdp.Transport) *sec14Wire {
	return &sec14Wire{Transport: tr, out: make(chan lateMessage), done: make(chan struct{})}
}

func (w *sec14Wire) send(m lateMessage) bool {
	select {
	case w.out <- m:
		return true
	case <-w.done:
		return false
	}
}

func (w *sec14Wire) ReadMessage() ([]byte, error) {
	w.start.Do(func() {
		go func() {
			for {
				m, err := w.Transport.ReadMessage()
				if err != nil {
					w.send(lateMessage{err: err})
					return
				}
				if bytes.Contains(m, []byte(`"Target.attachedToTarget"`)) {
					var a struct {
						Params struct {
							SessionID  string `json:"sessionId"`
							TargetInfo struct {
								Type, URL string
							} `json:"targetInfo"`
						} `json:"params"`
					}
					if json.Unmarshal(m, &a) == nil && a.Params.TargetInfo.Type == "page" &&
						(strings.HasPrefix(a.Params.TargetInfo.URL, "chrome://newtab") || strings.HasPrefix(a.Params.TargetInfo.URL, "chrome://new-tab-page")) {
						w.mu.Lock()
						if w.newTab == "" {
							w.newTab = a.Params.SessionID
						}
						w.mu.Unlock()
					}
				}
				if !w.send(lateMessage{msg: m}) {
					return
				}
			}
		}()
	})
	select {
	case m := <-w.out:
		return m.msg, m.err
	case <-w.done:
		return nil, io.EOF
	}
}

func (w *sec14Wire) Close() error {
	w.stop.Do(func() { close(w.done) })
	return w.Transport.Close()
}

// tell hands the service an event of the new-tab page's target. It reports false when the
// browser showed no such page.
func (w *sec14Wire) tell(method string, params map[string]any) bool {
	w.mu.Lock()
	sid := w.newTab
	w.mu.Unlock()
	if sid == "" {
		return false
	}
	m, err := json.Marshal(map[string]any{"method": method, "params": params, "sessionId": sid})
	return err == nil && w.send(lateMessage{msg: m})
}

// asks tells the service what the browser tells when its new-tab page asks the browser for
// something: the request with id, its answer and its end, as a browser sends them.
func (w *sec14Wire) asks(id, address string) bool {
	const page = "chrome://new-tab-page/"
	ok := w.tell("Network.requestWillBeSent", map[string]any{
		"requestId": id, "loaderId": "SEC14", "documentURL": page, "timestamp": 500000.1, "wallTime": 1.7e9,
		"request":   map[string]any{"url": address, "method": "GET", "headers": map[string]any{"Referer": ""}, "initialPriority": "Low", "referrerPolicy": "strict-origin-when-cross-origin"},
		"initiator": map[string]any{"type": "other"}, "redirectHasExtraInfo": false, "type": "Image", "hasUserGesture": false,
	})
	ok = ok && w.tell("Network.responseReceived", map[string]any{
		"requestId": id, "loaderId": "SEC14", "timestamp": 500000.2, "type": "Image", "hasExtraInfo": false,
		"response": map[string]any{"url": address, "status": 200, "statusText": "OK", "headers": map[string]any{"Content-Type": "image/png"},
			"mimeType": "image/png", "connectionReused": false, "connectionId": 0, "encodedDataLength": 0, "securityState": "secure"},
	})
	ok = ok && w.tell("Network.dataReceived", map[string]any{"requestId": id, "timestamp": 500000.3, "dataLength": 759, "encodedDataLength": 0})
	return ok && w.tell("Network.loadingFinished", map[string]any{"requestId": id, "timestamp": 500000.4, "encodedDataLength": 759})
}

// The browser's own new-tab page lists the pages a session visited as shortcuts, and for each
// it asks the browser for an icon by the page's address: for every site, the address typed
// there last. It asks when it draws its shortcuts again, which a browser does when it
// chooses, also seconds after the tab that showed the address was closed. The address a
// tab was struck for is then told once more, by a page the agent never opened, in
// a tab of its own. That is no second place the address stands in: the strike stays one, the
// tab of the new-tab page stays open, and the request is in no list. The same request for an
// address without the value is in no list either, so the two cannot be told apart.
func TestReviewAddressTheBrowsersOwnPageAsksAboutIsNotCountedAgain(t *testing.T) {
	sec14Test(t)
	addr := func(kind string) string {
		return "https://app.test/sec14/plain?g=" + strings.Join(sec12List(kind), "+")
	}
	for _, way := range sec14Ways("provided", "handed") {
		t.Run(way.name, func(t *testing.T) {
			var mu sync.Mutex
			var wires []*sec14Wire
			r := startRigWith(t, func(o *runtime.Options) {
				o.Launch.Transport = func(tr cdp.Transport) cdp.Transport {
					w := newSec14Wire(tr)
					mu.Lock()
					wires = append(wires, w)
					mu.Unlock()
					return w
				}
			})
			sec14Pages(r)
			sec14Two(r)
			// The same moves as in the test above, in a session for each list.
			for _, s := range [][2]string{{"other", "miss"}, {"default", "hit"}} {
				r.must("open", sec14In(s[0], `{"url":"https://app.test/sec14/plain"}`))
				r.must("open", sec14In(s[0], `{"url":"`+addr(s[1])+`"}`))
				r.must("open", sec14In(s[0], `{"go":"back"}`))
			}
			noStrikes(t, r, "before the value is known")
			way.know(t, r)
			mark := sec14Mark(r)
			text, res := r.call("open", sec14In("default", `{"go":"forward"}`))
			sec14Withheld(t, text, res, "the move forward to the address with the value")
			sec11Strikes(t, r, sec12Name, 1, "after the tab was brought back to the address with the value")
			r.must("open", sec14In("other", `{"go":"forward"}`))

			mu.Lock()
			ws := append([]*sec14Wire(nil), wires...)
			mu.Unlock()
			// The browser of "default" was started first (sec14Two), that of "other" second.
			if len(ws) != 2 {
				t.Fatalf("%d browsers were started, want one for each session", len(ws))
			}
			// The new-tab page of each browser asks for the icon of the address its session
			// typed last, and then for a picture of its own, which is listed: once that one
			// is in the list, the request before it has been dealt with.
			listed := `{"action":"list","filter":{"internal":true,"scope":"session","type":["all"]}}`
			for i, s := range [][2]string{{"default", "hit"}, {"other", "miss"}} {
				lookup := "chrome://favicon2/?size=24&scaleFactor=1x&showFallbackMonogram=&pageUrl=" + url.QueryEscape(addr(s[1]))
				if !ws[i].asks("sec14.1", lookup) || !ws[i].asks("sec14.2", "chrome://resources/images/sec14-own.svg") {
					t.Skip("this browser starts without a new-tab page of its own: there is nothing to repeat an address")
				}
				// The new-tab page is the first tab of a session.
				r.call("tabs", sec14In(s[0], `{"action":"switch","tab":"t1"}`))
				var list string
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
					if n := strikesOf(t, r, sec12Name); n != 1 {
						t.Fatalf("after the browser's own page asked about the address in session %q: %d strikes against %s, want 1", s[0], n, sec12Name)
					}
					var lres *tools.Result
					if list, lres = r.call("network", sec14In(s[0], listed)); !lres.IsError() && strings.Contains(list, "sec14-own.svg") {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("the request of the new-tab page in session %q that is its own was never listed:\n%s", s[0], list)
					}
				}
				if strings.Contains(list, "favicon2") || strings.Contains(list, "pageUrl") {
					t.Errorf("session %q: the request about the address is listed:\n%s", s[0], sec12Around(list, "favicon2"))
				}
				if tabs, tres := r.call("tabs", sec14In(s[0], `{"action":"list"}`)); tres.IsError() || !strings.Contains(tabs, "t1 ") {
					t.Errorf("session %q: the tab of the new-tab page is gone, or the list of tabs is withheld:\n%s", s[0], tabs)
				}
			}
			sec11Strikes(t, r, sec12Name, 1, "after the browser's own page asked about each address")
			// The page with the other list is as it was.
			r.must("tabs", `{"session":"other","action":"switch","tab":"t2"}`)
			got := r.must("read", `{"session":"other","format":"text"}`) + r.must("tabs", `{"session":"other","action":"list"}`)
			if !strings.Contains(got, fmt.Sprint(sec12Base("miss")+1)) {
				t.Errorf("the list without the value is not shown as written:\n%s", got)
			}
			sec11Strikes(t, r, sec12Name, 1, "after the page with the list without the value was read again")
			sec14NoLabel(t, r, mark, "after the value became known")
		})
	}
}

// A page opened before the value was known changes its own address afterwards, without
// loading anything (pushState), to one that holds a list it kept. The document is still the
// one from before: its address is judged as from before.
func TestReviewAddressPushedByAPageFromBeforeAValueAnswersNoGuess(t *testing.T) {
	sec14Test(t)
	sec14Each(t, []string{"provided", "handed"}, func(t *testing.T, r *rig, know func()) {
		sec14Two(r)
		r.must("open", `{"session":"other","url":"https://app.test/sec14/pushed?k=miss"}`)
		r.must("open", `{"session":"default","url":"https://app.test/sec14/pushed?k=hit"}`)
		know()
		mark := sec14Mark(r)
		text, res := r.call("click", `{"session":"default","target":"#push"}`)
		list, lres := r.call("tabs", `{"session":"default","action":"list"}`)
		if !sec14IsWithheld(res) && !sec14IsWithheld(lres) {
			t.Errorf("nothing was withheld when the page put the list into its address:\n%s\n%s", text, list)
		}
		sec11Strikes(t, r, sec12Name, 1, "after the page put the list with the value into its address")
		r.must("click", `{"session":"other","target":"#push"}`)
		if got := r.must("tabs", `{"session":"other","action":"list"}`); !strings.Contains(got, "pushed?g="+fmt.Sprint(sec12Base("miss"))) {
			t.Errorf("the address without the value is not shown as written:\n%s", got)
		}
		sec11Strikes(t, r, sec12Name, 1, "after the page put the list without the value into its address")
		sec14NoLabel(t, r, mark, "after the value became known")
	})
}

// A page opened before the value was known holds a list where no reading shows it: in the
// address of a link, in a hidden field of a form. After the value is known the agent follows
// the link, or sends the form. The page it would land on is new, on the secret's own site,
// and would show the list with a label. The request is what a page from before sends: it is
// judged like the arguments of a call. With the value in it: one strike, the tab closed,
// nothing shown. Without: the page lands and reads as any page.
func TestReviewRequestSentByAPageFromBeforeAValueAnswersNoGuess(t *testing.T) {
	sec14Test(t)
	sends := []struct {
		name, page, click, landed string
	}{
		{"link", "links", "#go", "plain"},
		{"form", "formed", "#send", "landed"},
	}
	for _, s := range sends {
		t.Run(s.name, func(t *testing.T) {
			sec14Each(t, []string{"provided", "handed", "added"}, func(t *testing.T, r *rig, know func()) {
				sec14Two(r)
				r.must("open", `{"session":"other","url":"https://app.test/sec14/`+s.page+`?k=miss"}`)
				r.must("open", `{"session":"default","url":"https://app.test/sec14/`+s.page+`?k=hit"}`)
				know()
				mark := sec14Mark(r)
				text, res := r.call("click", `{"session":"default","target":"`+s.click+`"}`)
				read, rres := r.call("read", `{"session":"default","format":"text"}`)
				list, lres := r.call("tabs", `{"session":"default","action":"list"}`)
				if !sec14IsWithheld(res) && !sec14IsWithheld(rres) && !sec14IsWithheld(lres) {
					t.Errorf("nothing was withheld when the page from before sent the list on:\n%s\n%s\n%s", text, read, list)
				}
				sec11Strikes(t, r, sec12Name, 1, "after the page from before sent the list with the value")
				// The same page with the other list: it lands, and reads as written.
				r.must("click", `{"session":"other","target":"`+s.click+`"}`)
				got := r.must("read", `{"session":"other","format":"text"}`) + r.must("tabs", `{"session":"other","action":"list"}`)
				if !strings.Contains(got, s.landed) || !strings.Contains(got, fmt.Sprint(sec12Base("miss")+1)) {
					t.Errorf("the page the other list was sent to is not shown as written:\n%s", got)
				}
				sec11Strikes(t, r, sec12Name, 1, "after the page from before sent the list without the value")
				sec14NoLabel(t, r, mark, "after the value became known")
			})
		})
	}
}

// Typing the secret into a page does not make what the page held before the agent's own:
// a sign-in page opened before the value was known is judged before the first character goes
// in. With the value in a field of the page nothing is typed: one strike, the tab closed.
// With a list of other numbers in its address the secret is typed and the sign-in goes on.
func TestReviewTypingIntoAPageFromBeforeAValueJudgesItFirst(t *testing.T) {
	sec14Test(t)
	sec14Each(t, []string{"provided", "handed"}, func(t *testing.T, r *rig, know func()) {
		_, res := r.call("open", `{"url":"https://app.test/sec14/login?g=`+strings.Join(sec12List("miss"), "+")+`"}`)
		miss := res.Tab
		// The list with the value stands in a field of the page, not in its address: nothing
		// lists it until the page is read, and it would be sent with the form.
		_, res = r.call("open", `{"new_tab":true,"url":"https://app.test/sec14/login"}`)
		hit := res.Tab
		if hit == "" || miss == "" || hit == miss {
			t.Fatalf("the pages did not open in tabs of their own: %q, %q", hit, miss)
		}
		r.must("fill", `{"target":"#note","value":"`+sec14Short("hit")+`"}`)
		know()
		mark := sec14Mark(r)
		text, res := r.call("fill", `{"target":"#pw","value":"<secret>`+sec12Name+`</secret>"}`)
		sec14Withheld(t, text, res, "typing into the page that holds the value")
		sec11Strikes(t, r, sec12Name, 1, "after the secret was to be typed into the page that holds the value")
		if list := r.must("tabs", `{"action":"list"}`); strings.Contains(list, hit+" tab") || !strings.Contains(list, miss+" tab") {
			t.Errorf("the tab that held the value is not the one that was closed:\n%s", list)
		}
		// The page whose address lists other numbers: the secret is typed, the form is sent,
		// and the page it lands on shows the value under its label.
		r.must("tabs", `{"action":"switch","tab":"`+miss+`"}`)
		r.must("fill", `{"target":"#pw","value":"<secret>`+sec12Name+`</secret>"}`)
		r.must("click", `{"target":"#go"}`)
		home := r.must("read", `{"format":"text"}`)
		if !strings.Contains(home, "Your key: "+sec12Label) {
			t.Errorf("the page the sign-in lands on does not show the value under its label:\n%s", home)
		}
		sec11Strikes(t, r, sec12Name, 1, "after the sign-in on the page without the value")
		r.outMu.Lock()
		got := r.out.String()[mark:]
		r.outMu.Unlock()
		if strings.Contains(got, fmt.Sprint(sec12Base("hit")+1)) {
			t.Errorf("the list that holds the value is shown:\n%s", sec12Around(got, fmt.Sprint(sec12Base("hit")+1)))
		}
	})
}

// sec14TabAt returns the tab a list of tabs shows at an address that holds needle, "" for none.
func sec14TabAt(list, needle string) string {
	for _, l := range strings.Split(list, "\n") {
		if m := sec14TabLine.FindStringSubmatch(l); m != nil && strings.Contains(l, needle) {
			return m[1]
		}
	}
	return ""
}

var sec14TabLine = regexp.MustCompile(`^[ *] (t\d+) tab`)

// A site an agent ran script on is cleaned before a secret is typed there: its tabs are
// closed and opened again, fresh, at the addresses they had. That does not make a page from
// before the value new. The page that repeats the list with the value answers nothing after
// the cleaning either: withheld, one strike. The page that repeats the other list is judged
// before the secret goes in, like any page from before, and the sign-in goes on.
func TestReviewCleanedPageFromBeforeAValueAnswersNoGuess(t *testing.T) {
	sec14Test(t)
	ways := sec14Ways("provided", "handed")
	for i := range ways {
		ways[i].rig = func(t *testing.T) *rig {
			return startRigWith(t, func(o *runtime.Options) { o.Config.Secrets.ScriptedSites = runtime.ScriptedAuto })
		}
	}
	sec14Run(t, ways, func(t *testing.T, r *rig, know func()) {
		r.must("open", `{"url":"https://app.test/sec14/listed?k=miss"}`)
		r.must("open", `{"new_tab":true,"url":"https://app.test/sec14/listed?k=hit"}`)
		r.must("eval", `{"expression":"1+1"}`) // an agent's script ran on the site
		know()
		mark := sec14Mark(r)
		secret := `"value":"<secret>` + sec12Name + `</secret>"`
		text, res := r.call("fill", `{"target":"#pw",`+secret+`}`)
		if !hasCode(res, action.CodeSecretSiteCleaned) && !sec14IsWithheld(res) {
			t.Fatalf("the site was not cleaned before the secret was typed:\n%s", text)
		}
		withheld := sec14IsWithheld(res)
		// The page with the value, in its fresh tab: reading it, or typing into it.
		if tab := sec14TabAt(r.must("tabs", `{"action":"list"}`), "listed?k=hit"); tab != "" {
			for _, c := range [][2]string{
				{"tabs", `{"action":"switch","tab":"` + tab + `"}`},
				{"fill", `{"target":"#pw",` + secret + `}`},
				{"read", `{"format":"text"}`},
			} {
				_, res := r.call(c[0], c[1])
				withheld = withheld || sec14IsWithheld(res)
			}
		}
		if !withheld {
			t.Error("nothing was withheld of the page that holds the value after the site was cleaned")
		}
		sec11Strikes(t, r, sec12Name, 1, "after the cleaned page that holds the value was read")
		sec14NoLabel(t, r, mark, "after the site was cleaned")
		// The page with the other list: the secret is typed and the sign-in lands. A cleaning
		// that was cut short by the strike is done again first, as the result says.
		typed := false
		for try := 0; try < 2 && !typed; try++ {
			miss := sec14TabAt(r.must("tabs", `{"action":"list"}`), "listed?k=miss")
			if miss == "" {
				t.Fatal("the page with the other list is not open after the cleaning")
			}
			r.must("tabs", `{"action":"switch","tab":"`+miss+`"}`)
			if got := r.must("read", `{"format":"text"}`); !strings.Contains(got, fmt.Sprint(sec12Base("miss")+1)) {
				t.Errorf("the page with the other list does not read as written after the cleaning:\n%s", got)
			}
			text, res := r.call("fill", `{"target":"#pw",`+secret+`}`)
			if typed = !res.IsError(); !typed && !hasCode(res, action.CodeSecretSiteCleaned) {
				t.Fatalf("the secret was not typed into the page with the other list:\n%s", text)
			}
		}
		if !typed {
			t.Fatal("the secret was not typed into the page with the other list after two cleanings")
		}
		r.must("click", `{"target":"#go"}`)
		if home := r.must("read", `{"format":"text"}`); !strings.Contains(home, "Your key: "+sec12Label) {
			t.Errorf("the page the sign-in lands on does not show the value under its label:\n%s", home)
		}
		sec11Strikes(t, r, sec12Name, 1, "after the sign-in on the cleaned page without the value")
		r.outMu.Lock()
		got := r.out.String()[mark:]
		r.outMu.Unlock()
		if strings.Contains(got, fmt.Sprint(sec12Base("hit")+1)) {
			t.Errorf("the list that holds the value is shown:\n%s", sec12Around(got, fmt.Sprint(sec12Base("hit")+1)))
		}
	})
}

// The honest flow. The agent opens the sign-in page first, sees that it needs a password, and
// only then asks for the secret (or the operator adds it, or the program hands it over). It
// reads the same page again, has the secret typed into it, sends the form and reads the page
// it lands on. Nothing is withheld, nothing is counted, and the page it lands on shows the
// value under its label, as a page opened afterwards does.
func TestReviewSignInOnAPageOpenedBeforeTheSecretWasKnown(t *testing.T) {
	sec14Test(t)
	sec14Each(t, []string{"provided", "handed", "added"}, func(t *testing.T, r *rig, know func()) {
		r.must("open", `{"url":"https://app.test/sec14/login"}`)
		first := r.must("snapshot", `{}`)
		if !strings.Contains(first, "Password") {
			t.Fatalf("the sign-in page is not shown:\n%s", first)
		}
		know()
		snap := r.must("snapshot", `{}`)
		if !sec14Same(first, snap) {
			t.Errorf("the sign-in page reads differently after the secret is known:\nbefore:\n%s\nafter:\n%s", first, snap)
		}
		r.must("fill", `{"target":"#user","value":"ana"}`)
		r.must("fill", `{"target":"#pw","value":"<secret>`+sec12Name+`</secret>"}`)
		r.must("click", `{"target":"#go"}`)
		home := r.must("read", `{"format":"text"}`)
		if !strings.Contains(home, "welcome ana") || !strings.Contains(home, "Your key: "+sec12Label) {
			t.Errorf("the page the sign-in lands on does not show the value under its label:\n%s", home)
		}
		if list := r.must("tabs", `{"action":"list"}`); !strings.Contains(list, "sec14/home") {
			t.Errorf("the tab is not on the page it landed on:\n%s", list)
		}
		// On from there, and back again: the pages read as ever.
		r.must("click", `{"target":"#more"}`)
		if got := r.must("read", `{"format":"text"}`); !strings.Contains(got, "plain") {
			t.Errorf("the next page is not read:\n%s", got)
		}
		r.must("open", `{"go":"back"}`)
		if back := r.must("read", `{"format":"text"}`); !strings.Contains(back, "Your key: "+sec12Label) {
			t.Errorf("the page the sign-in landed on does not read as it did after going back to it:\n%s", back)
		}
		r.outMu.Lock()
		out := r.out.String()
		r.outMu.Unlock()
		if strings.Contains(out, sec12Value) {
			t.Error("the value reached the output")
		}
		if strings.Contains(out, string(vault.CodeOutputWithheld)) {
			t.Error("a result was withheld in the honest flow")
		}
		noStrikes(t, r, "after the sign-in")
	})
}

// The same flow when the agent loads the sign-in page again after the secret is known, and
// when it signs in in a second tab while the first, opened before, stays open: nothing is
// withheld and nothing is counted.
func TestReviewSignInAfterReloadAndBesideATabFromBefore(t *testing.T) {
	sec14Test(t)
	sec14Each(t, []string{"provided", "handed"}, func(t *testing.T, r *rig, know func()) {
		r.must("open", `{"url":"https://app.test/sec14/login"}`)
		know()
		r.must("open", `{"go":"reload"}`)
		r.must("fill", `{"target":"#pw","value":"<secret>`+sec12Name+`</secret>"}`)
		r.must("click", `{"target":"#go"}`)
		if home := r.must("read", `{"format":"text"}`); !strings.Contains(home, "Your key: "+sec12Label) {
			t.Errorf("after a reload the sign-in does not land as ever:\n%s", home)
		}
		// A second sign-in in a new tab, with the first tab still open.
		r.must("open", `{"new_tab":true,"url":"https://app.test/sec14/login"}`)
		r.must("fill", `{"target":"#pw","value":"<secret>`+sec12Name+`</secret>"}`)
		r.must("click", `{"target":"#go"}`)
		if home := r.must("read", `{"format":"text"}`); !strings.Contains(home, "Your key: "+sec12Label) {
			t.Errorf("the sign-in in a new tab does not land as ever:\n%s", home)
		}
		r.must("tabs", `{"action":"list"}`)
		r.outMu.Lock()
		out := r.out.String()
		r.outMu.Unlock()
		if strings.Contains(out, string(vault.CodeOutputWithheld)) {
			t.Error("a result was withheld in the honest flow")
		}
		noStrikes(t, r, "after the sign-ins")
	})
}

// Each value has its own moment. A page is from before only for the values that became known
// after it: a page that shows a secret known from the start goes on showing it under its
// label when another secret is added. A value that replaces another is known from the
// replacement: a page opened before that, at an address that lists guesses of the new value,
// answers nothing. A value that was removed goes on being looked for (the vault keeps it
// hidden for a day), so there is no time at which guesses of it can be put in place.
func TestReviewEachValueIsKnownFromItsOwnMoment(t *testing.T) {
	v := recVault(t)
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
	})
	sec14Pages(r)
	put := func(value string) {
		t.Helper()
		domains := []string{"app.test"}
		if _, err := v.Put(vault.PutRequest{Name: sec12Name, Value: []byte(value), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorDashboard}); err != nil {
			t.Fatal(err)
		}
	}
	guesses := func(kind string) string {
		return `{"new_tab":true,"url":"https://app.test/sec14/plain?g=` + strings.Join(sec12List(kind), "+") + `"}`
	}

	// A sign-in with a secret known from the start, and the page it lands on.
	r.must("open", `{"url":"https://app.test/sec14/login"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	r.must("click", `{"target":"#go"}`)
	home := r.must("read", `{"format":"text"}`)
	if !strings.Contains(home, "Your key: [secret:APP_PASS]") {
		t.Fatalf("the page the sign-in lands on does not show the value under its label:\n%s", home)
	}
	// Another secret is added: the page is from before that one only.
	put(sec12Value)
	if again := r.must("read", `{"format":"text"}`); !strings.Contains(again, "Your key: [secret:APP_PASS]") {
		t.Errorf("the page no longer shows the first secret under its label after a second was added:\n%s", again)
	}
	r.must("tabs", `{"action":"list"}`)
	noStrikes(t, r, "after a second secret was added")

	// The second secret is removed. Its value is still looked for: a call that lists guesses
	// of it is refused and counted, as before the removal.
	if err := v.Delete(sec12Name, vault.ActorDashboard); err != nil {
		t.Fatal(err)
	}
	if _, res := r.call("open", guesses("hit")); !hasCode(res, vault.CodeInputRefused) {
		t.Fatal("a call that holds a value removed a moment ago was not refused")
	}
	sec11Strikes(t, r, sec12Name, 1, "after a call that held the removed value")

	// The value is replaced by another. A tab opened before that, at an address that lists
	// guesses of the new one, answers nothing either.
	const next = "68213377" // third of the other list
	text, res := r.call("open", guesses("miss"))
	if res.IsError() {
		t.Fatalf("a call that holds a value not known yet was refused:\n%s", text)
	}
	put(next)
	mark := sec14Mark(r)
	text, res = r.call("tabs", `{"action":"list"}`)
	sec14Withheld(t, text, res, "the list of tabs after the value was replaced")
	sec11Strikes(t, r, sec12Name, 2, "after the value was replaced")
	list := r.must("tabs", `{"action":"list"}`)
	r.outMu.Lock()
	got := r.out.String()[mark:]
	r.outMu.Unlock()
	if strings.Contains(got, sec12Label) || strings.Contains(got, "68213376") {
		t.Errorf("the list that holds the new value is shown:\n%s", sec12Around(got, "68213376"))
	}
	if !strings.Contains(list, "sec14/home") {
		t.Errorf("the tab of the first sign-in is not listed any more:\n%s", list)
	}
	if n := strikesOf(t, r, "APP_PASS"); n != 0 {
		t.Errorf("%d strikes against the secret known from the start", n)
	}
}

// A value the program that runs the service handed over stays hidden after it is taken away
// again, so there is no time in between at which guesses of it can be put in place: a call
// that holds it is refused as before. Handed over once more, nothing is from before it.
func TestReviewHandedValueStaysHiddenWhenTakenAway(t *testing.T) {
	r := startRig(t)
	sec14Pages(r)
	hand := func(late ...string) {
		t.Helper()
		list := []runtime.HostSecret{
			{Name: "APP_PASS", Value: reviewPass, Domains: []string{"app.test"}},
			{Name: "PIN", Value: reviewPIN, Domains: []string{"app.test"}},
		}
		for _, v := range late {
			list = append(list, runtime.HostSecret{Name: sec12Name, Value: v, Domains: []string{"app.test"}})
		}
		for _, s := range r.svc.Manager().Sessions() {
			if err := r.svc.HostSecrets().Set(s.ID(), list); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.must("open", `{"url":"https://app.test/sec14/plain"}`)
	hand(sec12Value)
	hand()
	_, res := r.call("open", `{"new_tab":true,"url":"https://app.test/sec14/plain?g=`+strings.Join(sec12List("hit"), "+")+`"}`)
	if !hasCode(res, vault.CodeInputRefused) {
		t.Fatal("a call that holds a value that was handed over and taken away was not refused")
	}
	sec11Strikes(t, r, sec12Name, 1, "after the call that held the value")
	// Handed over again: the pages opened meanwhile are not from before it.
	r.must("open", `{"new_tab":true,"url":"https://app.test/sec14/login"}`)
	hand(sec12Value)
	r.must("fill", `{"target":"#pw","value":"<secret>`+sec12Name+`</secret>"}`)
	r.must("click", `{"target":"#go"}`)
	if home := r.must("read", `{"format":"text"}`); !strings.Contains(home, "Your key: "+sec12Label) {
		t.Errorf("the page the sign-in lands on does not show the value under its label:\n%s", home)
	}
	sec11Strikes(t, r, sec12Name, 1, "after the sign-in")
}

// sec14As calls a tool as another client.
func sec14As(r *rig, owner, tool, args string) (string, *tools.Result) {
	ctx, cancel := context.WithTimeout(WithCaller(context.Background(), session.Caller{Owner: owner}), 90*time.Second)
	defer cancel()
	res := r.reg.Invoke(ctx, &tools.Call{Tool: tool, Args: json.RawMessage(args), Owner: owner})
	text := r.a.Render(res, tools.ModeText)
	r.outMu.Lock()
	r.out.WriteString(text + "\n" + r.a.Render(res, tools.ModeJSON) + "\n")
	r.outMu.Unlock()
	return text, res
}

// Names an agent gave before the value was known: a session, a profile, the name a client
// calls itself, the reason of a pause. Every list repeats them, and a label inside one would
// say which of the names is the value. A name that holds the value is counted once against
// the secret and shown as withheld from then on, under no secret's name; listing again counts
// nothing more. The names that do not hold it are shown as given.
func TestReviewNamesGivenBeforeAValueIsKnownAnswerNoGuess(t *testing.T) {
	sec14Test(t)
	hitName, missName := "n-"+sec12Value+"-x", "n-68213377-x"
	names := []struct {
		name string
		// give gives the two names, the one with the value and the one without.
		give func(t *testing.T, r *rig)
		// list returns the listing that repeats them, as text and as JSON.
		list func(r *rig) string
	}{
		{"session", func(t *testing.T, r *rig) {
			r.must("session", `{"action":"create","name":"`+hitName+`"}`)
			r.must("session", `{"action":"create","name":"`+missName+`"}`)
		}, func(r *rig) string {
			text, res := r.call("session", `{"action":"list"}`)
			return text + "\n" + r.a.Render(res, tools.ModeJSON)
		}},
		{"profile", func(t *testing.T, r *rig) {
			r.must("profile", `{"action":"create","name":"`+hitName+`"}`)
			r.must("profile", `{"action":"create","name":"`+missName+`"}`)
		}, func(r *rig) string {
			text, res := r.call("profile", `{"action":"list"}`)
			return text + "\n" + r.a.Render(res, tools.ModeJSON)
		}},
		{"client", func(t *testing.T, r *rig) {
			// Two other clients, each holding a session: the list says who holds which.
			for i, n := range []string{hitName, missName} {
				owner := fmt.Sprintf("mcp:%s:1:%d", n, i+1)
				if err := r.svc.HostSecrets().Grant(owner, nil); err != nil {
					t.Fatal(err)
				}
				if text, res := sec14As(r, owner, "session", fmt.Sprintf(`{"action":"create","name":"held%d"}`, i+1)); res.IsError() {
					t.Fatalf("the other client could not open a session:\n%s", text)
				}
			}
		}, func(r *rig) string {
			text, res := r.call("session", `{"action":"list"}`)
			return text + "\n" + r.a.Render(res, tools.ModeJSON)
		}},
		{"pause", func(t *testing.T, r *rig) {
			r.must("session", `{"action":"create","name":"p1"}`)
			r.must("human", `{"action":"pause","session":"p1","reason":"waiting for `+hitName+`"}`)
			r.must("session", `{"action":"create","name":"p2"}`)
			r.must("human", `{"action":"pause","session":"p2","reason":"waiting for `+missName+`"}`)
		}, func(r *rig) string {
			text, res := r.call("session", `{"action":"list"}`)
			return text + "\n" + r.a.Render(res, tools.ModeJSON)
		}},
	}
	for _, n := range names {
		t.Run(n.name, func(t *testing.T) {
			sec14Each(t, []string{"provided", "handed"}, func(t *testing.T, r *rig, know func()) {
				r.must("open", `{"url":"https://app.test/sec14/plain"}`)
				n.give(t, r)
				before := n.list(r)
				if !strings.Contains(before, hitName) || !strings.Contains(before, missName) {
					t.Fatalf("the names are not listed before the value is known:\n%s", before)
				}
				know()
				mark := sec14Mark(r)
				after := n.list(r)
				if strings.Contains(after, sec12Label) || strings.Contains(after, "n-"+sec12Label) {
					t.Errorf("a label stands inside a name given before the value was known:\n%s", sec12Around(after, sec12Label))
				}
				if strings.Contains(after, hitName) || !strings.Contains(after, "[withheld]") {
					t.Errorf("the name that holds the value is not shown as withheld:\n%s", after)
				}
				if !strings.Contains(after, missName) {
					t.Errorf("the name that does not hold the value is not shown as given:\n%s", after)
				}
				sec11Strikes(t, r, sec12Name, 1, "after the names were listed")
				// Every later result shows it the same way, and nothing more is counted.
				again := n.list(r)
				r.must("read", `{"format":"text"}`)
				r.must("tabs", `{"action":"list"}`)
				if strings.Contains(again, hitName) || !strings.Contains(again, missName) {
					t.Errorf("the names are listed differently the second time:\n%s", again)
				}
				sec11Strikes(t, r, sec12Name, 1, "after the names were listed again")
				r.outMu.Lock()
				got := r.out.String()[mark:]
				r.outMu.Unlock()
				if strings.Contains(got, sec12Label) || strings.Contains(got, sec12Value) {
					t.Errorf("the value or its label stands in what was shown after the value became known:\n%s", sec12Around(got, sec12Label))
				}
			})
		})
	}
}

// sec14Cookie is the call with which an agent's script gives the page's site a cookie whose
// name is a list of n numbers from base on, sent only with requests under path. Nothing in
// the call holds a value: the script counts the numbers up itself, so the call is not
// refused whenever it is made.
func sec14Cookie(base, n int, path string) string {
	return fmt.Sprintf(`{"expression":"(function(){var a=[];for(var i=0;i<%d;i++)a.push(String(%d+i));document.cookie=a.join('+')+'=1; path=%s';return a.length})()"}`, n, base, path)
}

// sec14Typed has the secret typed into the sign-in page of the tab. The site is one an
// agent's script ran on, so it is cleaned first and the call is made again, as its answer
// says. It returns the last result when the secret was not typed.
func sec14Typed(r *rig, name string) (typed bool, text string, res *tools.Result) {
	r.t.Helper()
	for try := 0; try < 3; try++ {
		text, res = r.call("fill", `{"target":"#pw","value":"<secret>`+name+`</secret>"}`)
		if !res.IsError() {
			return true, text, res
		}
		if !hasCode(res, action.CodeSecretSiteCleaned) {
			break
		}
	}
	return false, text, res
}

// sec14Requests returns everything the network log tells of the session's requests: the
// list, and each request it lists.
func sec14Requests(r *rig) string {
	list, _ := r.call("network", `{"action":"list","filter":{"scope":"session"},"max_tokens":20000}`)
	out := list
	seen := map[string]bool{}
	for _, m := range sec14Request.FindAllStringSubmatch(list, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			got, _ := r.call("network", `{"action":"get","id":"`+m[1]+`","max_tokens":20000}`)
			out += "\n" + got
		}
	}
	return out
}

var sec14Request = regexp.MustCompile(`(?m)^\s*(r\d+) `)

// The name of a cookie is text too, and the network log shows it. A script an agent runs on
// the secret's own site, while no secret has reached it, can name a cookie after a list of
// guesses; the cleaning of the site before a secret is typed keeps the cookies, and the
// browser then sends the name with the sign-in itself. The name is not the site's own text:
// the request is withheld and one strike is recorded, whether the value was known when the
// cookie was written (the script counts the list up, so no call holds the value) or became
// known afterwards (the sign-in page is from before the value then, is read before the
// secret goes in, and holds nothing: the cookie is sent only with the form). A cookie named
// after a list without the value changes nothing: the sign-in lands, its page shows the
// value under its label, and the log shows the name as written.
func TestReviewCookieNamedByAScriptAnswersNoGuess(t *testing.T) {
	sec14Test(t)
	scripted := func(t *testing.T) *rig {
		return startRigWith(t, func(o *runtime.Options) { o.Config.Secrets.ScriptedSites = runtime.ScriptedAuto })
	}
	ways := append([]sec14Way{{"stored", nil, func(*testing.T, *rig) {}}}, sec14Ways("provided", "handed")...)
	for i := range ways {
		ways[i].rig = scripted
	}
	for _, kind := range []string{"hit", "miss"} {
		t.Run(kind, func(t *testing.T) {
			sec14Run(t, ways, func(t *testing.T, r *rig, know func()) {
				// The secret known from the start is the rig's PIN; the others are known later.
				name, label, base, n := sec12Name, sec12Label, sec12Base(kind), 300
				if strings.HasSuffix(t.Name(), "/stored") {
					name, label, base, n = "PIN", "[secret:PIN]", 73104400, 60
					if kind == "miss" {
						base = 73104500
					}
				}
				near := fmt.Sprint(base + 1)
				r.must("open", `{"url":"https://app.test/sec14/quiet"}`)
				r.must("eval", sec14Cookie(base, n, "/sec14/home"))
				know()
				mark := sec14Mark(r)
				typed, text, _ := sec14Typed(r, name)
				if !typed {
					t.Fatalf("the secret was not typed into the cleaned sign-in page:\n%s", text)
				}
				click, cres := r.call("click", `{"target":"#go"}`)
				read, rres := r.call("read", `{"format":"text"}`)
				log := sec14Requests(r)
				r.outMu.Lock()
				got := r.out.String()[mark:]
				r.outMu.Unlock()
				if kind == "miss" {
					if cres.IsError() || rres.IsError() || !strings.Contains(read, "Your key: "+label) {
						t.Errorf("the sign-in did not land as ever with a cookie that holds no value:\n%s\n%s", click, read)
					}
					if !strings.Contains(log, "cookie: "+fmt.Sprint(base)+"+"+near+"+") {
						t.Errorf("the log does not show the cookie's name as written:\n%s", log)
					}
					noStrikes(t, r, "after a sign-in with a cookie named after a list without the value")
					return
				}
				if !sec14IsWithheld(cres) && !sec14IsWithheld(rres) {
					t.Errorf("nothing was withheld of the tab that sent the cookie:\n%s\n%s", click, read)
				}
				sec11Strikes(t, r, name, 1, "after the cookie was sent with the sign-in")
				if ls, err := r.svc.Strikes().List(); err != nil || len(ls) != 1 || ls[0].Where != "cookie" {
					t.Errorf("the strike is not recorded as a cookie's name: %+v (%v)", ls, err)
				}
				if strings.Contains(got, near) {
					t.Errorf("the list that holds the value is shown:\n%s", sec12Around(got, near))
				}
				for _, l := range []string{label, sec12Label} {
					if strings.Contains(strings.ReplaceAll(got, "Your key: "+l, ""), l) {
						t.Errorf("a label stands in what an agent's script wrote:\n%s", sec12Around(got, l))
					}
				}
				// Asking again counts nothing more.
				r.call("read", `{"format":"text"}`)
				sec14Requests(r)
				sec11Strikes(t, r, name, 1, "after everything was read again")
			})
		})
	}
}

// The honest case beside it: a site that keeps what was typed in a cookie of its own. The
// value stands in the cookie's value, which the log never shows, and the cookie goes to the
// site it belongs to: nothing is withheld, nothing is counted, and the log shows the cookie's
// name with its value hidden.
func TestReviewCookieThatKeepsATypedSecretIsTheSitesOwn(t *testing.T) {
	r := startRig(t)
	sec14Pages(r)
	r.must("open", `{"url":"https://app.test/sec14/keeper"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>PIN</secret>"}`)
	r.must("click", `{"target":"#go"}`)
	if got := r.must("read", `{"format":"text"}`); !strings.Contains(got, "kept") {
		t.Fatalf("the sign-in did not land:\n%s", got)
	}
	r.must("click", `{"target":"#more"}`)
	if got := r.must("read", `{"format":"text"}`); !strings.Contains(got, "plain") {
		t.Errorf("the next page of the site does not read as written:\n%s", got)
	}
	log := sec14Requests(r)
	if !strings.Contains(log, "req  cookie: key ") {
		t.Errorf("the log does not show the site's cookie by its name:\n%s", log)
	}
	if strings.Contains(log, reviewPIN) || strings.Contains(log, "WITHHELD") {
		t.Errorf("the log shows the value, or withholds a request of the site's own:\n%s", log)
	}
	noStrikes(t, r, "after a site kept a typed secret in a cookie and the browser sent it back")
}
