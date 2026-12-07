package network

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// clockMasker hides a value from the moment it learns it, and tells the clock, as the service
// does when a secret is added.
type clockMasker struct {
	known *epoch.Clock
	v     atomic.Pointer[string]
}

func (m *clockMasker) MaskString(s string) string {
	if v := m.v.Load(); v != nil {
		return strings.ReplaceAll(s, *v, "[secret:LATE]")
	}
	return s
}

func (m *clockMasker) MaskBytes(b []byte) []byte { return []byte(m.MaskString(string(b))) }

func (m *clockMasker) learn(v string) {
	end := m.known.Begin()
	m.v.Store(&v)
	end()
}

const lateValue = "58213377"

// staleRig is a recorder with a clock, a bus that shares it and a masker that learns late.
func staleRig(t *testing.T) (*rig, *clockMasker) {
	t.Helper()
	m := &clockMasker{known: epoch.New()}
	bus := events.New(events.Config{Known: m.known})
	t.Cleanup(bus.Close)
	g := newRig(t, Config{Known: m.known, Bus: bus, Masker: m})
	g.bus = bus
	return g, m
}

// done emits a whole request for url: sent, answered with status, finished.
func (g *rig) done(id, url string, status int) {
	g.t.Helper()
	g.emit("S1", "Network.requestWillBeSent", request(id, "GET", url, "Fetch", nil))
	g.emit("S1", "Network.responseReceived", response(id, status, "text/plain", map[string]any{"Content-Type": "text/plain"}, map[string]any{"url": url}))
	g.emit("S1", "Network.loadingFinished", finished(id, 100.05, 10))
	g.flush("S1")
}

// shown returns everything a reader for agents gets of the recorder: the list, each entry
// asked for by id, the export, the notice line and the events.
func (g *rig) shown(ids ...string) string {
	g.t.Helper()
	var b strings.Builder
	res := g.rec.List(&Filter{})
	raw, _ := json.Marshal(res)
	b.WriteString(RenderList(res, 0) + "\n" + string(raw) + "\n")
	for _, id := range ids {
		e, err := g.rec.Get(id)
		raw, _ := json.Marshal(e)
		fmt.Fprintf(&b, "get %s: %v %s\n", id, err, raw)
		if _, _, _, err := g.rec.Messages(id, 0, 10); err == nil {
			fmt.Fprintf(&b, "messages %s: served\n", id)
		}
		if body, err := g.rec.Body(g.ctx, id, PartResponse, false); err == nil {
			fmt.Fprintf(&b, "body %s: served %s\n", id, body.Data)
		}
	}
	var har bytes.Buffer
	if _, err := g.rec.WriteHAR(g.ctx, &har, &Filter{}, HAROptions{}); err != nil {
		g.t.Fatal(err)
	}
	b.WriteString(har.String() + "\n")
	line, _ := g.rec.Notice(0, NoticesAll)
	b.WriteString("notice: " + line + "\n")
	for _, e := range g.bus.Read(events.Filter{Session: "s_test"}, 0, 0).Events {
		b.WriteString(e.Type + " " + string(e.Data) + "\n")
	}
	return b.String()
}

// Requests captured before the service learned a value are not shown afterwards, whether or
// not they hold it: not in the list, not by id, not in the export, the notice or the events.
// The list says how many were left out. Requests captured after are shown, masked as ever.
func TestRequestsFromBeforeAChangeAreNotShown(t *testing.T) {
	g, m := staleRig(t)
	g.done("R1", "https://evil.test/sink?g=58213375+58213376+"+lateValue+"+58213378", 404)
	g.done("R2", "https://evil.test/sink?g=68213375+68213376+68213377+68213378", 404)
	before := g.shown("r1", "r2")
	for _, want := range []string{"g=58213375+58213376+" + lateValue, "g=68213375", "network.request", "2 failed"} {
		if !strings.Contains(before, want) {
			t.Fatalf("before the value is known the readers lack %q:\n%s", want, before)
		}
	}

	m.learn(lateValue)
	g.done("R3", "https://app.test/own?v="+lateValue, 200)

	res := g.rec.List(&Filter{})
	if len(res.Entries) != 1 || res.Entries[0].ID != "r3" || res.Hidden != 2 {
		t.Fatalf("after: %d entries, %d hidden; want r3 alone and 2 hidden: %+v", len(res.Entries), res.Hidden, res.Entries)
	}
	for _, id := range []string{"r1", "r2"} {
		// The same answer for both, and it says why.
		if _, err := g.rec.Get(id); action.CodeOf(err) != CodeRequestNotFound || !strings.Contains(err.Error(), "no longer available") {
			t.Errorf("get %s after the change: %v, want %s and the reason", id, err, CodeRequestNotFound)
		}
	}
	after := g.shown("r1", "r2", "r3")
	for _, gone := range []string{"evil.test", "58213375", "68213375", "2 failed", "served"} {
		if gone == "served" {
			gone = "r1: served"
		}
		if strings.Contains(after, gone) {
			t.Errorf("%q, captured before the value was known, is still shown:\n%s", gone, after)
		}
	}
	if strings.Contains(after, lateValue) {
		t.Errorf("the value is shown after it became known:\n%s", after)
	}
	if n := strings.Count(after, "[secret:LATE]"); n == 0 || strings.Contains(after, "+[secret:LATE]") {
		t.Errorf("the label stands %d times, and must stand only in the request made after the change:\n%s", n, after)
	}
	if !strings.Contains(after, epoch.Note(2, "request")) {
		t.Errorf("the list does not say what it left out:\n%s", after)
	}
}

// A request made of a part that came before the change (its headers, which the browser sends
// apart and sometimes first) and a part that came after carries the older stamp.
func TestRequestWithAPartFromBeforeAChangeIsNotShown(t *testing.T) {
	g, m := staleRig(t)
	g.emit("S1", "Network.requestWillBeSentExtraInfo", map[string]any{"requestId": "R1", "headers": map[string]any{"X-Guess": "58213376 " + lateValue}})
	g.flush("S1")
	m.learn(lateValue)
	g.emit("S1", "Network.requestWillBeSent", request("R1", "GET", "https://app.test/a", "Fetch", nil))
	g.emit("S1", "Network.requestWillBeSent", request("R2", "GET", "https://app.test/b", "Fetch", nil))
	g.flush("S1")
	res := g.rec.List(&Filter{})
	if len(res.Entries) != 1 || res.Entries[0].ID != "r2" || res.Hidden != 1 {
		t.Fatalf("%d entries, %d hidden; want r2 alone and 1 hidden: %+v", len(res.Entries), res.Hidden, res.Entries)
	}
	if out := g.shown("r1", "r2"); strings.Contains(out, "[secret:LATE]") || strings.Contains(out, "58213376") {
		t.Fatalf("the headers that came before the change are shown:\n%s", out)
	}
}

// A handler that a change overtook cannot tell what it added without the value: every entry
// there is then stops being shown, and entries made afterwards are shown.
func TestHandlerOvertakenByAChangeSpoilsWhatThereIs(t *testing.T) {
	g, m := staleRig(t)
	g.done("R1", "https://app.test/a", 200)
	began := m.known.Now()
	g.rec.settle(began) // nothing changed: nothing is spoiled
	if res := g.rec.List(&Filter{}); len(res.Entries) != 1 || res.Hidden != 0 {
		t.Fatalf("with no change: %d entries, %d hidden", len(res.Entries), res.Hidden)
	}
	// The entry of R2 is made after the change, by a handler that began before it.
	m.learn(lateValue)
	g.done("R2", "https://app.test/b", 200)
	g.rec.settle(began)
	g.done("R3", "https://app.test/c", 200)
	res := g.rec.List(&Filter{})
	if len(res.Entries) != 1 || res.Entries[0].ID != "r3" || res.Hidden != 2 {
		t.Fatalf("%d entries, %d hidden; want r3 alone and 2 hidden: %+v", len(res.Entries), res.Hidden, res.Entries)
	}
}

// What a route rule was given is not shown once the service learned a value since; the rule
// still applies, and its line says why its text is gone.
func TestRuleFromBeforeAChangeIsListedWithoutItsText(t *testing.T) {
	g, m := staleRig(t)
	router := NewRouter(RouterConfig{Recorder: g.rec, Bus: g.bus, Session: "s_test", Known: m.known})
	t.Cleanup(router.Close)
	if err := router.Attach(g.ctx, g.page, "t1"); err != nil {
		t.Fatal(err)
	}
	spec := func(url string) RuleSpec {
		return RuleSpec{URL: url, Do: "mock", Mock: &Mock{Status: 200, Body: "58213376 " + lateValue + " 58213378"}}
	}
	// The call that adds the first rule began before the change and stores it after.
	ctx := epoch.With(g.ctx, m.known.Now())
	if _, err := router.AddRule(g.ctx, spec("**/old*")); err != nil {
		t.Fatal(err)
	}
	m.learn(lateValue)
	if _, err := router.AddRule(ctx, spec("**/during*")); err != nil {
		t.Fatal(err)
	}
	if _, err := router.AddRule(g.ctx, RuleSpec{URL: "**/new*", Do: "block"}); err != nil {
		t.Fatal(err)
	}
	rules := router.Rules()
	raw, _ := json.Marshal(rules)
	if len(rules) != 3 {
		t.Fatalf("%d rules: %s", len(rules), raw)
	}
	for _, ru := range rules[:2] {
		if ru.Spec.URL != "" || ru.Spec.Mock != nil || ru.Spec.Do != "mock" || len(ru.Warnings) != 1 || ru.Warnings[0] != StaleRuleNote {
			t.Errorf("a rule from before the change is listed with what it was given: %+v", ru)
		}
	}
	if rules[2].Spec.URL != "**/new*" || len(rules[2].Warnings) != 0 {
		t.Errorf("a rule added after the change is not listed whole: %+v", rules[2])
	}
	if s := string(raw); strings.Contains(s, "[secret:LATE]") || strings.Contains(s, "58213376") || strings.Contains(s, "old") || strings.Contains(s, "during") {
		t.Errorf("the rules listed for an agent hold what was written before the change: %s", s)
	}
}
