package console

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Console lines written while a person has the session under a private pause stay out of the
// agent's console list.
func TestPrivateConsoleLinesAreHidden(t *testing.T) {
	var private atomic.Bool
	g := newRig(t, cdp.ModeStandard, Config{Private: private.Load})
	line := func(text string) {
		g.emit("S1", "Log.entryAdded", map[string]any{"entry": map[string]any{"source": "other", "level": "error", "text": text, "timestamp": 1.7e12}})
		g.flush("S1")
	}
	line("before")
	private.Store(true)
	line("account statement 4711")
	private.Store(false)
	line("after")
	res, err := g.c.List(Query{Scope: "session"})
	if err != nil {
		t.Fatal(err)
	}
	out := Render(res, 0)
	if strings.Contains(out, "4711") || !strings.Contains(out, "before") || !strings.Contains(out, "after") {
		t.Errorf("console list:\n%s", out)
	}
}
