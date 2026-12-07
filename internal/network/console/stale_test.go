package console

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
)

// Console lines captured before the service learned a value are not listed afterwards, whether
// or not they hold it, and are counted; the notice line and the events leave them out too.
// Lines captured after are listed, masked as ever.
func TestLinesFromBeforeAChangeAreNotListed(t *testing.T) {
	const value = "58213377"
	known := epoch.New()
	m := &lateMasker{}
	bus := events.New(events.Config{Known: known})
	t.Cleanup(bus.Close)
	g := newRig(t, cdp.ModeStandard, Config{Masker: m, Known: known, Bus: bus})
	failed := func(url string) {
		g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "network", "level": "error",
			"text": "Failed to load resource: the server responded with a status of 404 ()", "timestamp": 1.7e12, "url": url}})
		g.flush("S1")
	}
	shown := func() (Result, string) {
		t.Helper()
		res, err := g.c.List(Query{Scope: "session"})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(res)
		line, _ := g.c.Notice(0)
		out := Render(res, 0) + "\n" + string(raw) + "\nnotice: " + line + "\n"
		for _, e := range bus.Read(events.Filter{Session: "s_test"}, 0, 0).Events {
			out += e.Type + " " + string(e.Data) + "\n"
		}
		return res, out
	}
	failed("https://evil.test/none?g=58213375+58213376+" + value + "+58213378")
	failed("https://evil.test/none?g=68213375+68213376+68213377+68213378")
	if res, out := shown(); len(res.Entries) != 2 || res.Hidden != 0 || !strings.Contains(out, "console: 2 errors") || !strings.Contains(out, "g=58213375") {
		t.Fatalf("before the value is known: %d lines, %d hidden:\n%s", len(res.Entries), res.Hidden, out)
	}

	end := known.Begin()
	m.set(value)
	end()
	failed("https://app.test/none?v=" + value)

	res, out := shown()
	if len(res.Entries) != 1 || res.Entries[0].ID != "c3" || res.Hidden != 2 {
		t.Fatalf("after: %d lines, %d hidden; want c3 alone and 2 hidden:\n%s", len(res.Entries), res.Hidden, out)
	}
	for _, gone := range []string{"evil.test", "58213375", "68213375", "2 errors", "3 errors", value} {
		if strings.Contains(out, gone) {
			t.Errorf("%q is shown after the value became known:\n%s", gone, out)
		}
	}
	if !strings.Contains(out, "v=[secret:LATE]") || strings.Contains(out, "+[secret:LATE]") {
		t.Errorf("the label must stand in the line captured after the change, and only there:\n%s", out)
	}
	if !strings.Contains(out, epoch.Note(2, "console line")) {
		t.Errorf("the list does not say what it left out:\n%s", out)
	}
}
